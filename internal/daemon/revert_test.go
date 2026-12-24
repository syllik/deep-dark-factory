package daemon_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// ciForge overrides the checks of chosen commits ("red", "running", "mixed",
// which is the same check once passed and once failed, "stuck", which is it
// once passed and once not completed, "old-red" and "old-green", which are the
// completed check of run 1, or "pending", which is no check at all), counts
// check reads and reruns per commit, can fail Revert and ReopenTask and records the change IDs Revert
// returns. The head of a new revert change is "pending" until a test sets
// another state, so DDF does not review or merge it on its own. afterRerun,
// when set, is the state of a commit once its rerun reached the forge. The run
// of every check is 1 plus the reruns of its commit, except in the old states.
type ciForge struct {
	ports.Forge
	mu        sync.Mutex
	ci        map[string]string
	reads     map[string]int
	reruns    map[string]int
	revertErr error
	reopenErr error
	revertIDs []string

	afterRerun string
}

func newCIForge(inner ports.Forge) *ciForge {
	return &ciForge{Forge: inner, ci: map[string]string{}, reads: map[string]int{}, reruns: map[string]int{}}
}

func (f *ciForge) set(sha, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ci[sha] = state
}

func (f *ciForge) readCount(sha string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[sha]
}

func (f *ciForge) rerunCount(sha string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reruns[sha]
}

func (f *ciForge) ReadChecks(ctx context.Context, head string) ([]ports.Check, error) {
	f.mu.Lock()
	f.reads[head]++
	state, run := f.ci[head], uint64(1+f.reruns[head])
	f.mu.Unlock()
	cs, err := f.checksOf(ctx, head, state)
	if state == "old-red" || state == "old-green" {
		run = 1
	}
	cs = slices.Clone(cs)
	for i := range cs {
		cs[i].Run = run
	}
	return cs, err
}

func (f *ciForge) checksOf(ctx context.Context, head, state string) ([]ports.Check, error) {
	switch state {
	case "old-green":
		return []ports.Check{{Name: "verify", HeadSHA: head, Completed: true, Passed: true}}, nil
	case "red", "old-red":
		return []ports.Check{{Name: "verify", HeadSHA: head, Completed: true}}, nil
	case "mixed":
		return []ports.Check{
			{Name: "verify", HeadSHA: head, Completed: true, Passed: true},
			{Name: "verify", HeadSHA: head, Completed: true},
		}, nil
	case "stuck":
		return []ports.Check{
			{Name: "verify", HeadSHA: head, Completed: true, Passed: true},
			{Name: "verify", HeadSHA: head},
		}, nil
	case "running":
		return []ports.Check{{Name: "verify", HeadSHA: head}}, nil
	case "pending":
		return []ports.Check{}, nil
	}
	return f.Forge.ReadChecks(ctx, head)
}

func (f *ciForge) RerunChecks(ctx context.Context, mode ports.WriteMode, head string) error {
	f.mu.Lock()
	f.reruns[head]++
	if f.afterRerun != "" {
		f.ci[head] = f.afterRerun
	}
	f.mu.Unlock()
	return f.Forge.RerunChecks(ctx, mode, head)
}

func (f *ciForge) Revert(ctx context.Context, mode ports.WriteMode, key model.TaskKey, mergeSHA string) (ports.ChangeInfo, error) {
	f.mu.Lock()
	err := f.revertErr
	f.mu.Unlock()
	if err != nil {
		return ports.ChangeInfo{}, err
	}
	info, err := f.Forge.Revert(ctx, mode, key, mergeSHA)
	if err == nil {
		f.mu.Lock()
		f.revertIDs = append(f.revertIDs, info.ID)
		if f.ci[info.HeadSHA] == "" {
			f.ci[info.HeadSHA] = "pending"
		}
		f.mu.Unlock()
	}
	return info, err
}

func (f *ciForge) ReopenTask(ctx context.Context, mode ports.WriteMode, source model.TaskSource, comment string) error {
	f.mu.Lock()
	err := f.reopenErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.Forge.ReopenTask(ctx, mode, source, comment)
}

// revertStore wraps the engine store: it fails the next CreateChange of a
// revert change or the next done -> ready UpdateTask, and records the pause
// set size at every revert intent creation.
type revertStore struct {
	daemon.Store
	mu               sync.Mutex
	failRevertCreate int
	failReopenUpdate int
	pauseAtRevert    []int
}

func (s *revertStore) CreateChange(ctx context.Context, c model.Change) error {
	s.mu.Lock()
	fail := c.Kind == model.ChangeKindRevert && s.failRevertCreate > 0
	if fail {
		s.failRevertCreate--
	}
	s.mu.Unlock()
	if fail {
		return errors.New("injected revert change fault")
	}
	return s.Store.CreateChange(ctx, c)
}

func (s *revertStore) UpdateTask(ctx context.Context, t model.Task, ev model.Event) error {
	s.mu.Lock()
	fail := t.State == model.TaskStateReady && slices.Contains(t.Flags, model.TaskFlagNeedsOwner) && s.failReopenUpdate > 0
	if fail {
		s.failReopenUpdate--
	}
	s.mu.Unlock()
	if fail {
		return errors.New("injected reopen update fault")
	}
	return s.Store.UpdateTask(ctx, t, ev)
}

func (s *revertStore) CreateIntent(ctx context.Context, in model.Intent) error {
	if in.Operation == model.IntentOperationRevert {
		reasons, err := s.Store.ListPauseReasons(ctx)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.pauseAtRevert = append(s.pauseAtRevert, len(reasons))
		s.mu.Unlock()
	}
	return s.Store.CreateIntent(ctx, in)
}

// revertEnv is a merge-integration engine whose forge is a ciForge and whose
// store is a revertStore; extra, when set, adjusts further.
func revertEnv(t *testing.T, extra func(*daemon.Settings, *daemon.Deps)) (*engEnv, *ciForge, *revertStore) {
	t.Helper()
	var cf *ciForge
	var rs *revertStore
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		cf = newCIForge(d.Forge)
		d.Forge = cf
		rs = &revertStore{Store: d.Store}
		d.Store = rs
		if extra != nil {
			extra(s, d)
		}
	})
	return e, cf, rs
}

// doneWithMerge runs the inbox task to done and returns it with its merge
// commit.
func doneWithMerge(t *testing.T, e *engEnv) (model.Task, string) {
	t.Helper()
	e.addInbox(t)
	e.scriptToMerge()
	task := e.tickUntil(t, 15, model.TaskStateDone)
	sha := storedChange(t, e, task.Key).MergeSHA
	if sha == "" {
		t.Fatal("done task without a merge sha")
	}
	return task, sha
}

func mustTick(t *testing.T, eng *daemon.Engine) {
	t.Helper()
	if err := eng.Tick(t.Context()); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

func getTask(t *testing.T, e *engEnv, key model.TaskKey) model.Task {
	t.Helper()
	task, err := e.store.GetTask(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// globalEvents returns the global events of type typ.
func globalEvents(t *testing.T, e *engEnv, typ string) []model.Event {
	t.Helper()
	evs, err := e.store.ListEvents(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Event
	for _, ev := range evs {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func revertChanges(t *testing.T, e *engEnv, key model.TaskKey) []model.Change {
	t.Helper()
	cs, err := e.store.ListChanges(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Change
	for _, c := range cs {
		if c.Kind == model.ChangeKindRevert {
			out = append(out, c)
		}
	}
	return out
}

func pauseSet(t *testing.T, e *engEnv) []model.PauseReason {
	t.Helper()
	rows, err := e.store.ListPauseReasons(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var out []model.PauseReason
	for _, r := range rows {
		out = append(out, r.Reason)
	}
	return out
}

func wantReadyOwner(t *testing.T, task model.Task) {
	t.Helper()
	if task.State != model.TaskStateReady || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
		t.Errorf("task = %s %v, want ready with needs-owner", task.State, task.Flags)
	}
}

// addInboxFile writes one more inbox task file.
func addInboxFile(t *testing.T, e *engEnv, name, content string) {
	t.Helper()
	p := filepath.Join(e.dataDir, "forge-local", engProject, "inbox", name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTick_RevertOnRedAfterRerun(t *testing.T) {
	e, cf, _ := revertEnv(t, nil)
	task, sha := doneWithMerge(t, e)
	cf.set(sha, "red")

	mustTick(t, e.engine)
	if !slices.Equal(e.rec.outside, []string{"rerun-checks"}) {
		t.Errorf("writes outside an intent = %q, want one rerun", e.rec.outside)
	}
	if n := cf.rerunCount(sha); n != 1 {
		t.Errorf("reruns of %s = %d, want 1", sha, n)
	}
	reruns := globalEvents(t, e, "merge-ci-rerun")
	if len(reruns) != 1 || !slices.Equal(reruns[0].Commits, []string{sha}) {
		t.Errorf("merge-ci-rerun events = %+v, want one for %s", reruns, sha)
	}
	if got := getTask(t, e, task.Key); got.State != model.TaskStateDone || len(got.Flags) != 0 {
		t.Errorf("task after rerun = %s %v, want done", got.State, got.Flags)
	}
	if n := countCreates(e, model.IntentOperationRevert); n != 0 {
		t.Errorf("revert intents after rerun = %d, want 0", n)
	}

	before := len(e.rec.eventStrings())
	mustTick(t, e.engine)
	tail := e.rec.eventStrings()[before:]
	want := []string{
		"create revert dryRun=false", "write revert live", "resolve revert succeeded",
		"create reopen-task dryRun=false", "write reopen-task live", "resolve reopen-task succeeded",
	}
	if !slices.Equal(tail, want) {
		t.Errorf("revert tick calls = %v, want %v", tail, want)
	}
	intents, err := e.store.ListIntents(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(intents, func(in model.Intent) bool {
		return in.Operation == model.IntentOperationReopenTask && strings.Contains(string(in.Args), "after that, an owner answer on this task runs it again")
	}) {
		t.Error("the reopen comment does not say how the task runs again")
	}
	rv := revertChanges(t, e, task.Key)
	if len(rv) != 1 || !rv[0].Open || rv[0].Revision != 1 || rv[0].PatchID == "" || rv[0].ID == "" {
		t.Fatalf("revert changes = %+v, want one open revision 1", rv)
	}
	wantReadyOwner(t, getTask(t, e, task.Key))
	if e.candidateKey(t) != task.Key {
		t.Error("reopened task is not listed")
	}
	if p := pauseSet(t, e); len(p) != 0 {
		t.Errorf("pause set = %v, want empty", p)
	}
	if n := cf.rerunCount(sha); n != 1 {
		t.Errorf("reruns of %s = %d, want 1", sha, n)
	}

	// Later ticks do not merge the revert change without checks.
	for range 2 {
		mustTick(t, e.engine)
	}
	if n := countCreates(e, model.IntentOperationMerge); n != 1 {
		t.Errorf("merge intents = %d, want 1 (the task's own)", n)
	}
	if n := countCreates(e, model.IntentOperationRevert); n != 1 {
		t.Errorf("revert intents = %d, want 1", n)
	}
}

func TestTick_MergeCommitGreenOrPendingNoAction(t *testing.T) {
	for _, state := range []string{"green", "pending"} {
		t.Run(state, func(t *testing.T) {
			e, cf, _ := revertEnv(t, nil)
			task, sha := doneWithMerge(t, e)
			if state == "pending" {
				cf.set(sha, "pending")
			}
			for range 3 {
				mustTick(t, e.engine)
			}
			if cf.readCount(sha) == 0 {
				t.Errorf("checks of %s never read", sha)
			}
			for _, op := range []model.IntentOperation{model.IntentOperationRevert, model.IntentOperationReopenTask} {
				if n := countCreates(e, op); n != 0 {
					t.Errorf("%s intents = %d, want 0", op, n)
				}
			}
			if n := countCreates(e, model.IntentOperationCloseTask); n != 1 {
				t.Errorf("close-task intents = %d, want 1", n)
			}
			if len(e.rec.outside) != 0 || cf.rerunCount(sha) != 0 {
				t.Errorf("writes outside an intent = %q, reruns %d; want none", e.rec.outside, cf.rerunCount(sha))
			}
			if got := getTask(t, e, task.Key); got.State != model.TaskStateDone || len(got.Flags) != 0 {
				t.Errorf("task = %s %v, want done", got.State, got.Flags)
			}
		})
	}
}

// Every check of a required name counts on a merge commit, not only one.
func TestTick_MergeCommitTwoChecksOfOneName(t *testing.T) {
	for _, tc := range []struct {
		state           string
		reruns, reverts int
	}{{"mixed", 1, 1}, {"stuck", 0, 0}} {
		t.Run(tc.state, func(t *testing.T) {
			e, cf, _ := revertEnv(t, func(s *daemon.Settings, _ *daemon.Deps) { s.Profile.RequiredChecks = []string{"verify"} })
			task, sha := doneWithMerge(t, e)
			cf.set(sha, tc.state)
			mustTick(t, e.engine)
			if n := countCreates(e, model.IntentOperationRevert); n != 0 {
				t.Errorf("revert intents after the first read = %d, want 0", n)
			}
			for range 2 {
				mustTick(t, e.engine)
			}
			if n := cf.rerunCount(sha); n != tc.reruns {
				t.Errorf("reruns of %s = %d, want %d", sha, n, tc.reruns)
			}
			if n := countCreates(e, model.IntentOperationRevert); n != tc.reverts {
				t.Errorf("revert intents = %d, want %d", n, tc.reverts)
			}
			if n := len(revertChanges(t, e, task.Key)); n != tc.reverts {
				t.Errorf("revert changes = %d, want %d", n, tc.reverts)
			}
		})
	}
}

func TestTick_MergeCIRerunSurvivesRestart(t *testing.T) {
	e, cf, _ := revertEnv(t, nil)
	task, sha := doneWithMerge(t, e)
	cf.set(sha, "red")
	mustTick(t, e.engine)
	if n := cf.rerunCount(sha); n != 1 {
		t.Fatalf("reruns = %d, want 1", n)
	}

	e.reopenStore(t)
	eng := e.newEngine(t, nil)
	mustTick(t, eng)
	if n := cf.rerunCount(sha); n != 1 {
		t.Errorf("reruns after restart = %d, want 1", n)
	}
	if rv := revertChanges(t, e, task.Key); len(rv) != 1 {
		t.Errorf("revert changes = %+v, want one", rv)
	}
	wantReadyOwner(t, getTask(t, e, task.Key))
}

// tickKey ticks eng until the task of key is in want, at most n times.
func tickKey(t *testing.T, e *engEnv, eng *daemon.Engine, key model.TaskKey, n int, want model.TaskState) model.Task {
	t.Helper()
	var task model.Task
	for range n {
		mustTick(t, eng)
		task = getTask(t, e, key)
		if task.State == want {
			return task
		}
	}
	t.Fatalf("after %d ticks task is %s %v, want %s", n, task.State, task.Flags, want)
	return task
}

// revertFirst runs the first task to its revert and returns its revert
// change.
func revertFirst(t *testing.T, e *engEnv, cf *ciForge) (model.Task, model.Change) {
	t.Helper()
	task, sha := doneWithMerge(t, e)
	cf.set(sha, "red")
	mustTick(t, e.engine)
	mustTick(t, e.engine)
	rv := revertChanges(t, e, task.Key)
	if len(rv) != 1 {
		t.Fatalf("revert changes = %+v, want one", rv)
	}
	return task, rv[0]
}

// secondDone takes in a second task and runs it to done; it returns the
// task and its merge commit.
func secondDone(t *testing.T, e *engEnv, first model.TaskKey) (model.Task, string) {
	t.Helper()
	addInboxFile(t, e, "0002-world.task.md", "# Add world\n\nPlease add world.txt.\n")
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(strings.Replace(plannerReady, `"greetings"`, `"world"`, 1))})
	e.agent.Script(model.RoleExecutor, fakes.AgentStep{Result: []byte(executorComplete),
		Edits: []fakes.FileEdit{{Path: "world.txt", Content: []byte("world\n")}}})
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApprove)})
	mustTick(t, e.engine)
	cands, err := e.forge.ListCandidateTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var key model.TaskKey
	for _, c := range cands {
		k, err := model.NewTaskKey(c.Source)
		if err != nil {
			t.Fatal(err)
		}
		if k != first {
			key = k
		}
	}
	if key == "" {
		t.Fatalf("second task not listed: %v", cands)
	}
	task := tickKey(t, e, e.engine, key, 15, model.TaskStateDone)
	sha := storedChange(t, e, key).MergeSHA
	if sha == "" {
		t.Fatal("second task without a merge sha")
	}
	return task, sha
}

func TestTick_SecondRedWithin24hPausesRevertRed(t *testing.T) {
	cases := []struct {
		name  string
		after time.Duration
		pause bool
	}{
		{"at 24 h", 24 * time.Hour, true},
		{"at 24 h + 1 ms", 24*time.Hour + time.Millisecond, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, cf, rs := revertEnv(t, nil)
			first, rv1 := revertFirst(t, e, cf)
			if err := e.clock.Advance(23 * time.Hour); err != nil {
				t.Fatal(err)
			}
			second, sha2 := secondDone(t, e, first.Key)
			cf.set(sha2, "red")
			mustTick(t, e.engine) // the rerun
			if n := cf.rerunCount(sha2); n != 1 {
				t.Fatalf("reruns of the second merge = %d, want 1", n)
			}
			e.clock.Set(rv1.CreatedAt.Add(tc.after))
			mustTick(t, e.engine)

			if rv := revertChanges(t, e, second.Key); len(rv) != 1 {
				t.Fatalf("second revert changes = %+v, want one", rv)
			}
			wantReadyOwner(t, getTask(t, e, second.Key))
			events := globalEvents(t, e, "pause-revert-red")
			if !tc.pause {
				if p := pauseSet(t, e); len(p) != 0 || len(events) != 0 {
					t.Errorf("pause set = %v, events %v; want none", p, events)
				}
				return
			}
			if p := pauseSet(t, e); !slices.Equal(p, []model.PauseReason{model.PauseReasonRevertRed}) {
				t.Errorf("pause set = %v, want [revert-red]", p)
			}
			if len(events) != 1 || !slices.Equal(events[0].Commits, []string{sha2}) {
				t.Errorf("pause-revert-red events = %+v, want one for %s", events, sha2)
			}
			if !slices.Equal(rs.pauseAtRevert, []int{0, 1}) {
				t.Errorf("pause set size at the revert intents = %v, want [0 1]", rs.pauseAtRevert)
			}

			// Paused: no intent, no intake, no task change.
			addInboxFile(t, e, "0003-more.task.md", "# More\n\nPlease add more.\n")
			calls, states := len(e.rec.eventStrings()), len(e.rec.states)
			tasks, err := e.store.ListTasks(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			mustTick(t, e.engine)
			if got := e.rec.eventStrings(); len(got) != calls {
				t.Errorf("paused tick calls = %v", got[calls:])
			}
			if len(e.rec.states) != states {
				t.Errorf("paused tick changed task states: %v", e.rec.states[states:])
			}
			after, err := e.store.ListTasks(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(after) != len(tasks) {
				t.Errorf("tasks = %d, want %d (no intake while paused)", len(after), len(tasks))
			}
		})
	}
}

func TestTick_RevertReplayNoSelfAttribution(t *testing.T) {
	e, cf, rs := revertEnv(t, nil)
	task, sha := doneWithMerge(t, e)
	cf.set(sha, "red")
	mustTick(t, e.engine)
	rs.failRevertCreate = 1
	if err := e.engine.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), "injected revert change fault") {
		t.Fatalf("tick err = %v, want the injected fault", err)
	}
	if n := countCreates(e, model.IntentOperationRevert); n != 1 {
		t.Fatalf("revert intents = %d, want 1", n)
	}
	mustTick(t, e.engine)
	if n := countCreates(e, model.IntentOperationRevert); n != 1 {
		t.Errorf("revert intents = %d, want 1 (the open revert is adopted)", n)
	}
	if len(cf.revertIDs) != 1 {
		t.Fatalf("revert change ids = %v, want one", cf.revertIDs)
	}
	rv := revertChanges(t, e, task.Key)
	if len(rv) != 1 || rv[0].ID != cf.revertIDs[0] {
		t.Errorf("revert changes = %+v, want one with id %v", rv, cf.revertIDs)
	}
	if heads := remoteHeads(t, e.git, e.bare); strings.Count(heads, "refs/heads/revert/") != 1 {
		t.Errorf("remote heads = %s, want one revert branch", heads)
	}
	if p := pauseSet(t, e); len(p) != 0 {
		t.Errorf("pause set = %v, want empty", p)
	}
	wantReadyOwner(t, getTask(t, e, task.Key))
}

func TestTick_RevertedDoneTaskNotClosedAgain(t *testing.T) {
	e, cf, rs := revertEnv(t, nil)
	task, sha := doneWithMerge(t, e)
	cf.set(sha, "red")
	mustTick(t, e.engine)
	rs.failReopenUpdate = 1
	if err := e.engine.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), "injected reopen update fault") {
		t.Fatalf("tick err = %v, want the injected fault", err)
	}
	if got := getTask(t, e, task.Key); got.State != model.TaskStateDone {
		t.Fatalf("task = %s, want done", got.State)
	}
	if e.candidateKey(t) != task.Key {
		t.Fatal("reopened task is not listed")
	}
	closes := countCreates(e, model.IntentOperationCloseTask)

	mustTick(t, e.engine)
	if n := countCreates(e, model.IntentOperationCloseTask); n != closes {
		t.Errorf("close-task intents = %d, want %d", n, closes)
	}
	if n := countCreates(e, model.IntentOperationReopenTask); n != 1 {
		t.Errorf("reopen-task intents = %d, want 1 (no second reopen)", n)
	}
	wantReadyOwner(t, getTask(t, e, task.Key))
	if e.candidateKey(t) != task.Key {
		t.Error("forge task is not open")
	}
}

// wantNoRerun checks that an owner answer does nothing for a done task whose
// revert DDF did not record.
func wantNoRerun(t *testing.T, e *engEnv, key model.TaskKey) {
	t.Helper()
	dir := filepath.Join(e.dataDir, "forge-local", engProject, "answers", "1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"schema":"ddf.forge-local.answer/v1","body":"again","author":"local-operator","time":%q}`,
		e.clock.Now().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, "a-1.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	src := getTask(t, e, key)
	if err := e.forge.ReopenTask(t.Context(), ports.WriteModeLive, model.TaskSource{Forge: src.Forge, Repository: src.Repository,
		SourceKind: src.SourceKind, SourceID: src.SourceID}, "reopened by a human"); err != nil {
		t.Fatal(err)
	}
	if err := e.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		mustTick(t, e.engine)
	}
	wantOwner(t, getTask(t, e, key), model.TaskStateDone)
	if qs := questionsOf(t, e, key); len(qs) != 0 {
		t.Errorf("questions = %+v, want none", qs)
	}
}

// A refused revert goes to the owner at once, one with an unknown outcome only
// when it is proven not applied; both are tried once.
func TestTick_RevertFailureNeedsOwner(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		unknown bool
	}{
		{"refused", fmt.Errorf("test forge: %w", ports.ErrRevertConflict), false},
		{"unknown", errors.New("test forge: revert unavailable"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			e, cf, _ := revertEnv(t, withLogs(logs))
			task, sha := doneWithMerge(t, e)
			cf.set(sha, "red")
			mustTick(t, e.engine)
			cf.revertErr = tc.err
			mustTick(t, e.engine)
			if tc.unknown {
				mustTick(t, e.engine)
				if got := getTask(t, e, task.Key); got.State != model.TaskStateDone || len(got.Flags) != 0 {
					t.Errorf("task = %s %v, want done without flags while the outcome is unknown", got.State, got.Flags)
				}
				if err := e.clock.Advance(unprovenAfter); err != nil {
					t.Fatal(err)
				}
				mustTick(t, e.engine)
			}
			wantOwner(t, getTask(t, e, task.Key), model.TaskStateDone)
			if !strings.Contains(logs.String(), "revert of merge commit "+sha+" failed") {
				t.Errorf("logs do not name the failed revert of %s", sha)
			}
			if rv := revertChanges(t, e, task.Key); len(rv) != 0 {
				t.Errorf("revert changes = %+v, want none", rv)
			}
			mustTick(t, e.engine)
			if n := countCreates(e, model.IntentOperationRevert); n != 1 {
				t.Errorf("revert intents = %d, want 1", n)
			}
			wantNoRerun(t, e, task.Key)
		})
	}
}

// seedDoneMerged stores a done task whose change has merge commit sha.
func seedDoneMerged(t *testing.T, e *engEnv, sha string) model.TaskKey {
	t.Helper()
	ctx := t.Context()
	src := model.TaskSource{Forge: "local", Repository: engProject, SourceKind: "task", SourceID: "seeded"}
	key, err := model.NewTaskKey(src)
	if err != nil {
		t.Fatal(err)
	}
	now := e.clock.Now()
	task := model.Task{Key: key, Forge: src.Forge, Repository: src.Repository, SourceKind: src.SourceKind, SourceID: src.SourceID,
		Kind: model.TaskKindTask, State: model.TaskStateDone, Priority: model.PriorityNormal, Title: "seeded",
		CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateTask(ctx, task, model.Event{Key: key, Type: "intake", At: now}); err != nil {
		t.Fatal(err)
	}
	c := model.Change{Key: key, ID: "seeded-change", Kind: model.ChangeKindChange, Branch: "ddf/task-seeded",
		BaseBranch: engBranch, HeadSHA: strings.Repeat("b", 40), Revision: 1, PatchID: "pid",
		MergeSHA: sha, MergedAt: &now, CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateChange(ctx, c); err != nil {
		t.Fatal(err)
	}
	return key
}

// changesStore changes the ListChanges result of the task key.
type changesStore struct {
	daemon.Store
	key    model.TaskKey
	change func([]model.Change) ([]model.Change, error)
}

func (s *changesStore) ListChanges(ctx context.Context, key model.TaskKey) ([]model.Change, error) {
	cs, err := s.Store.ListChanges(ctx, key)
	if err != nil || s.change == nil || key != s.key {
		return cs, err
	}
	return s.change(cs)
}

// Inconsistent stored changes of a parked task do not stop the scan of the
// other tasks; everything else still ends the tick.
func TestTick_RevertScanInconsistentChanges(t *testing.T) {
	errRead := errors.New("injected list changes fault")
	twoUnmerged := func(cs []model.Change) ([]model.Change, error) {
		for _, id := range []string{"unmerged-1", "unmerged-2"} {
			c := cs[0]
			c.ID, c.MergeSHA, c.MergedAt, c.Open = id, "", nil, true
			cs = append(cs, c)
		}
		return cs, nil
	}
	revertWithoutTime := func(cs []model.Change) ([]model.Change, error) {
		c := cs[0]
		c.ID, c.Kind, c.MergeSHA, c.MergedAt = "seeded-revert", model.ChangeKindRevert, strings.Repeat("d", 40), nil
		return append(cs, c), nil
	}
	for _, tc := range []struct {
		name    string
		state   model.TaskState
		flags   []model.TaskFlag
		pending bool
		change  func([]model.Change) ([]model.Change, error)
		// warn is in the Warn line of the skipped task, fails in the tick error.
		warn, fails string
	}{
		{name: "review with hold", state: model.TaskStateReview, flags: []model.TaskFlag{model.TaskFlagHold},
			change: twoUnmerged, warn: "both unmerged"},
		{name: "done with needs-owner", state: model.TaskStateDone, flags: []model.TaskFlag{model.TaskFlagNeedsOwner},
			change: twoUnmerged, warn: "both unmerged"},
		{name: "done with a pending intent", state: model.TaskStateDone, pending: true, change: twoUnmerged, warn: "both unmerged"},
		{name: "revert without a merge time", state: model.TaskStateDone, flags: []model.TaskFlag{model.TaskFlagNeedsOwner},
			change: revertWithoutTime, warn: "revertChangeId=seeded-revert"},
		{name: "done", state: model.TaskStateDone, change: twoUnmerged, fails: "both unmerged"},
		{name: "done, revert without a merge time", state: model.TaskStateDone, change: revertWithoutTime, fails: "without a merge time"},
		{name: "read error of a parked task", state: model.TaskStateReview, flags: []model.TaskFlag{model.TaskFlagHold},
			change: func([]model.Change) ([]model.Change, error) { return nil, errRead }, fails: errRead.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			var cs *changesStore
			e, cf, _ := revertEnv(t, func(s *daemon.Settings, d *daemon.Deps) {
				withLogs(logs)(s, d)
				cs = &changesStore{Store: d.Store}
				d.Store = cs
			})
			_, sha := doneWithMerge(t, e)
			cf.set(sha, "red")
			key := seedDoneMerged(t, e, strings.Repeat("c", 40))
			seeded := getTask(t, e, key)
			seeded.State, seeded.Flags = tc.state, tc.flags
			if err := e.store.UpdateTask(t.Context(), seeded, model.Event{Key: key, Type: "seeded", At: e.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			if tc.pending {
				// Without a child key it can never be proven, so it stays pending.
				in := model.Intent{ID: "held", Key: key, Operation: model.IntentOperationCreateTask, Status: model.IntentStatusPending,
					Marker: daemon.Marker(key), Args: []byte(`{}`), CreatedAt: e.clock.Now()}
				if err := e.store.CreateIntent(t.Context(), in); err != nil {
					t.Fatal(err)
				}
			}
			cs.key, cs.change = key, tc.change

			err := e.engine.Tick(t.Context())
			if tc.fails != "" {
				if err == nil || !strings.Contains(err.Error(), tc.fails) {
					t.Fatalf("tick error = %v, want one with %q", err, tc.fails)
				}
				return
			}
			if err != nil {
				t.Fatalf("tick: %v", err)
			}
			if tc.pending {
				p, err := e.store.PendingIntents(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if len(p) != 1 || p[0].ID != "held" {
					t.Errorf("pending intents = %+v, want only the seeded one", p)
				}
			}
			if n := cf.rerunCount(sha); n != 1 {
				t.Errorf("reruns of the red merge commit = %d, want 1", n)
			}
			if !slices.ContainsFunc(strings.Split(logs.String(), "\n"), func(l string) bool {
				return strings.Contains(l, "level=WARN") && strings.Contains(l, "key="+string(key)) && strings.Contains(l, tc.warn)
			}) {
				t.Errorf("no warning for task %s with %q; logs:\n%s", key, tc.warn, logs.String())
			}
		})
	}
}

func TestTick_RevertScanDryRun(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, mode := range []ports.WriteMode{ports.WriteModeDryRun, ports.WriteModeLive} {
		t.Run(string(mode), func(t *testing.T) {
			var cf *ciForge
			e := newEngEnv(t, mode, func(_ *daemon.Settings, d *daemon.Deps) {
				cf = newCIForge(d.Forge)
				d.Forge = cf
			})
			seedDoneMerged(t, e, sha)
			cf.set(sha, "pending")
			for range 2 {
				mustTick(t, e.engine)
			}
			wantReads := 0
			if mode == ports.WriteModeLive {
				// Control: the live scan reads the merge commit.
				wantReads = 2
			}
			if n := cf.readCount(sha); n != wantReads {
				t.Errorf("check reads of %s = %d, want %d", sha, n, wantReads)
			}
			if n := cf.rerunCount(sha); n != 0 {
				t.Errorf("reruns = %d, want 0", n)
			}
			for _, op := range []model.IntentOperation{model.IntentOperationRevert, model.IntentOperationReopenTask} {
				if n := countCreates(e, op); n != 0 {
					t.Errorf("%s intents = %d, want 0", op, n)
				}
			}
		})
	}
}

// pastWindow sets the clock 1 ms past the revert window of a merge at
// mergedAt.
func pastWindow(e *engEnv, mergedAt time.Time) {
	e.clock.Set(mergedAt.Add(lifecycle.RevertRedWindow + time.Millisecond))
}

func TestTick_RevertResumesAfterWindow(t *testing.T) {
	cases := []struct {
		name   string
		inject func(*ciForge, *revertStore)
		clear  func(*ciForge, *revertStore)
		fault  string
		// reopens are the reopen-task intents: a succeeded one is not repeated.
		reopens int
	}{
		{"reopen intent fails",
			func(cf *ciForge, _ *revertStore) {
				cf.mu.Lock()
				cf.reopenErr = errors.New("injected reopen fault")
				cf.mu.Unlock()
			},
			func(cf *ciForge, _ *revertStore) {
				cf.mu.Lock()
				cf.reopenErr = nil
				cf.mu.Unlock()
			},
			"injected reopen fault", 2},
		{"task update fails",
			func(_ *ciForge, rs *revertStore) {
				rs.mu.Lock()
				rs.failReopenUpdate = 1
				rs.mu.Unlock()
			},
			func(_ *ciForge, rs *revertStore) {
				rs.mu.Lock()
				rs.failReopenUpdate = 0
				rs.mu.Unlock()
			},
			"injected reopen update fault", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, cf, rs := revertEnv(t, nil)
			task, sha := doneWithMerge(t, e)
			mergedAt := *storedChange(t, e, task.Key).MergedAt
			cf.set(sha, "red")
			mustTick(t, e.engine) // the rerun
			tc.inject(cf, rs)
			if err := e.engine.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), tc.fault) {
				t.Fatalf("tick err = %v, want %q", err, tc.fault)
			}
			if rv := revertChanges(t, e, task.Key); len(rv) != 1 {
				t.Fatalf("revert changes = %+v, want one", rv)
			}
			if got := getTask(t, e, task.Key); got.State != model.TaskStateDone || len(got.Flags) != 0 {
				t.Fatalf("task = %s %v, want done without flags", got.State, got.Flags)
			}

			tc.clear(cf, rs)
			pastWindow(e, mergedAt)
			closes, reads := countCreates(e, model.IntentOperationCloseTask), cf.readCount(sha)
			mustTick(t, e.engine)
			wantReadyOwner(t, getTask(t, e, task.Key))
			if n := countCreates(e, model.IntentOperationReopenTask); n != tc.reopens {
				t.Errorf("reopen-task intents = %d, want %d", n, tc.reopens)
			}
			if n := countCreates(e, model.IntentOperationRevert); n != 1 {
				t.Errorf("revert intents = %d, want 1", n)
			}
			if n := countCreates(e, model.IntentOperationCloseTask); n != closes {
				t.Errorf("close-task intents = %d, want %d", n, closes)
			}
			if n := cf.readCount(sha); n != reads {
				t.Errorf("check reads of %s = %d, want %d (no read past the window)", sha, n, reads)
			}
			if e.candidateKey(t) != task.Key {
				t.Error("reopened task is not listed")
			}
		})
	}
}

func TestTick_RevertReplayPastWindowNeedsOwner(t *testing.T) {
	logs := &syncBuffer{}
	e, cf, rs := revertEnv(t, withLogs(logs))
	task, sha := doneWithMerge(t, e)
	mergedAt := *storedChange(t, e, task.Key).MergedAt
	cf.set(sha, "red")
	mustTick(t, e.engine) // the rerun
	rs.mu.Lock()
	rs.failRevertCreate = 1
	rs.mu.Unlock()
	if err := e.engine.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), "injected revert change fault") {
		t.Fatalf("tick err = %v, want the injected fault", err)
	}

	pastWindow(e, mergedAt)
	reads := cf.readCount(sha)
	mustTick(t, e.engine)
	got := getTask(t, e, task.Key)
	if got.State != model.TaskStateDone || !slices.Equal(got.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
		t.Errorf("task = %s %v, want done with needs-owner", got.State, got.Flags)
	}
	if rv := revertChanges(t, e, task.Key); len(rv) != 0 {
		t.Errorf("revert changes = %+v, want none", rv)
	}
	if n := countCreates(e, model.IntentOperationRevert); n != 1 {
		t.Errorf("revert intents = %d, want 1", n)
	}
	if n := countCreates(e, model.IntentOperationReopenTask); n != 0 {
		t.Errorf("reopen-task intents = %d, want 0", n)
	}
	if n := cf.readCount(sha); n != reads {
		t.Errorf("check reads of %s = %d, want %d", sha, n, reads)
	}
	cf.mu.Lock()
	ids := slices.Clone(cf.revertIDs)
	cf.mu.Unlock()
	if len(ids) != 1 {
		t.Fatalf("revert change ids = %v, want one", ids)
	}
	if out := logs.String(); !strings.Contains(out, sha) || !strings.Contains(out, ids[0]) {
		t.Errorf("logs do not name merge commit %s and revert change %s", sha, ids[0])
	}

	calls := len(e.rec.eventStrings())
	mustTick(t, e.engine)
	if tail := e.rec.eventStrings()[calls:]; slices.ContainsFunc(tail, func(s string) bool { return strings.HasPrefix(s, "create ") }) {
		t.Errorf("later tick created intents: %v", tail)
	}
	if again := getTask(t, e, task.Key); again.State != got.State || !slices.Equal(again.Flags, got.Flags) {
		t.Errorf("task after a later tick = %s %v, want %s %v", again.State, again.Flags, got.State, got.Flags)
	}
	wantNoRerun(t, e, task.Key)
}

func TestTick_MergeCommitPastWindowNoAction(t *testing.T) {
	e, cf, _ := revertEnv(t, nil)
	task, sha := doneWithMerge(t, e)
	mergedAt := *storedChange(t, e, task.Key).MergedAt
	cf.set(sha, "red")
	mustTick(t, e.engine) // the rerun
	cf.set(sha, "green")
	mustTick(t, e.engine)

	pastWindow(e, mergedAt)
	reads := cf.readCount(sha)
	for range 2 {
		mustTick(t, e.engine)
	}
	if got := getTask(t, e, task.Key); got.State != model.TaskStateDone || len(got.Flags) != 0 {
		t.Errorf("task = %s %v, want done without flags", got.State, got.Flags)
	}
	for _, op := range []model.IntentOperation{model.IntentOperationRevert, model.IntentOperationReopenTask} {
		if n := countCreates(e, op); n != 0 {
			t.Errorf("%s intents = %d, want 0", op, n)
		}
	}
	if n := cf.readCount(sha); n != reads {
		t.Errorf("check reads of %s = %d, want %d", sha, n, reads)
	}
}

// A red merge commit of a revert that DDF merged is rerun once and then only
// pauses the daemon, once; a revert is never reverted.
func TestTick_RevertMergeCommitRed(t *testing.T) {
	t.Run("answered merge", func(t *testing.T) { testRevertMergeCommitRed(t, false) })
	t.Run("lost answer of the merge", func(t *testing.T) { testRevertMergeCommitRed(t, true) })
}

func testRevertMergeCommitRed(t *testing.T, lost bool) {
	s := newRevertStepEnv(t, nil)
	s.reviewed(t)
	if lost {
		s.fault.loseMerge = true
		s.failTick(t)
	}
	s.next(t)
	s.wantMerged(t)
	sha := s.stored(t).MergeSHA
	s.ci.set(sha, "red")
	task, events := getTask(t, s.engEnv, s.key), eventCount(t, s.engEnv, s.key)

	s.next(t)
	if n := s.ci.rerunCount(sha); n != 1 {
		t.Errorf("reruns = %d, want 1", n)
	}
	if p := pauseSet(t, s.engEnv); len(p) != 0 {
		t.Errorf("pause set after the rerun = %v, want empty", p)
	}
	s.next(t)
	if p := pauseSet(t, s.engEnv); !slices.Equal(p, []model.PauseReason{model.PauseReasonRevertRed}) {
		t.Errorf("pause set = %v, want [revert-red]", p)
	}
	rows, err := s.store.ListPauseReasons(t.Context())
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0].Detail, sha) || !strings.Contains(rows[0].Detail, s.rv.ID) {
		t.Errorf("pause reasons = %+v, %v; want one naming %s and %s", rows, err, sha, s.rv.ID)
	}
	if !strings.Contains(s.logs.String(), "owner notification: global pause revert-red") {
		t.Error("the owner is not notified")
	}
	s.next(t)
	if _, err := s.engine.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s.next(t)
	}
	if p := pauseSet(t, s.engEnv); len(p) != 0 {
		t.Errorf("pause set after resume = %v, want empty", p)
	}
	for _, typ := range []string{"pause-revert-red", "revert-merge-red", "merge-ci-rerun"} {
		n := 0
		for _, ev := range globalEvents(t, s.engEnv, typ) {
			if slices.Equal(ev.Commits, []string{sha}) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s events for %s = %d, want 1", typ, sha, n)
		}
	}
	s.wantMerged(t)
	if got := getTask(t, s.engEnv, s.key); !got.UpdatedAt.Equal(task.UpdatedAt) || eventCount(t, s.engEnv, s.key) != events {
		t.Errorf("task = %+v, want no write", got)
	}
}

func TestTick_RevertMergedByHumanRedNoAction(t *testing.T) {
	s := newRevertStepEnv(t, nil)
	// Another time than the head commit, else both commits are the same.
	if err := s.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	sha := s.mergeRevert(t, s.rv)
	s.ci.set(sha, "red")
	for range 4 {
		s.next(t)
	}
	s.wantMerged(t)
	if n := s.ci.rerunCount(sha); n != 0 || s.ci.readCount(sha) != 0 {
		t.Errorf("reruns = %d, check reads = %d; want none", n, s.ci.readCount(sha))
	}
	if p := pauseSet(t, s.engEnv); len(p) != 0 {
		t.Errorf("pause set = %v, want empty", p)
	}
}

// wantPaused checks that the pause set is only revert-red, or empty.
func (r *rerunEnv) wantPaused(t *testing.T, paused bool) {
	t.Helper()
	var want []model.PauseReason
	if paused {
		want = []model.PauseReason{model.PauseReasonRevertRed}
	}
	if p := pauseSet(t, r.engEnv); !slices.Equal(p, want) {
		t.Fatalf("pause set = %v, want %v; logs:\n%s", p, want, r.logs.String())
	}
}

// wantCommitEvents checks the number of global events of type typ for sha.
func (r *rerunEnv) wantCommitEvents(t *testing.T, typ, sha string, want int) {
	t.Helper()
	n := 0
	for _, ev := range globalEvents(t, r.engEnv, typ) {
		if slices.Equal(ev.Commits, []string{sha}) {
			n++
		}
	}
	if n != want {
		t.Errorf("%s events for %s = %d, want %d", typ, sha, n, want)
	}
}

func (r *rerunEnv) resume(t *testing.T) {
	t.Helper()
	if _, err := r.engine.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// secondRed runs the second change of a reverted task to a red merge commit
// that was rerun once; the next tick routes it as the second red.
func (r *rerunEnv) secondRed(t *testing.T) string {
	t.Helper()
	r.answered(t)
	r.scriptRun("hello two\n")
	r.until(t, model.TaskStateDone)
	r.red(t)
	return r.lastMerge(t)
}

// thirdRed seeds a done task with a red merge commit that was rerun once.
func (r *rerunEnv) thirdRed(t *testing.T) string {
	t.Helper()
	sha := strings.Repeat("c", 40)
	seedDoneMerged(t, r.engEnv, sha)
	if err := r.store.AppendEvent(t.Context(), model.Event{Type: "merge-ci-rerun", Commits: []string{sha}, At: r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	r.ci.set(sha, "red")
	return sha
}

// The revert-red pause is set once per merge commit, also while the opened
// revert of that commit cannot be read and the commit is routed in every tick.
func TestTick_RevertRedPauseOncePerCommit(t *testing.T) {
	const pauseEvent = "pause-revert-red"
	// unreadable returns a paused env whose second revert is open on the forge,
	// not stored, and has a head git cannot read. restore sets the head back.
	unreadable := func(t *testing.T) (r *rerunEnv, sha string, reverts int, restore func()) {
		t.Helper()
		r = newRerunEnv(t, nil)
		sha = r.secondRed(t)
		reverts = r.forgeWrites(model.IntentOperationRevert)
		r.crash(t, "after resolve revert")
		info, found, err := r.forge.FindChangeByTaskKey(t.Context(), r.key)
		if err != nil || !found {
			t.Fatalf("forge change: %v, %v", found, err)
		}
		editChangeRecord(t, r.engEnv, info.ID, "headSha", strings.Repeat("e", 40))
		r.restartNow(t, nil)
		r.next(t)
		r.wantPaused(t, true)
		r.wantState(t, model.TaskStateDone)
		return r, sha, reverts, func() { editChangeRecord(t, r.engEnv, info.ID, "headSha", info.HeadSHA) }
	}
	t.Run("resume holds", func(t *testing.T) {
		r, sha, reverts, restore := unreadable(t)
		r.resume(t)
		for range 2 {
			r.next(t)
			r.wantPaused(t, false)
		}
		r.restartNow(t, nil)
		r.next(t)
		r.wantPaused(t, false)
		r.wantCommitEvents(t, pauseEvent, sha, 1)
		if n := r.forgeWrites(model.IntentOperationRevert) - reverts; n != 1 {
			t.Errorf("revert calls for the second merge = %d, want 1", n)
		}
		r.wantState(t, model.TaskStateDone)
		stored := len(r.changesOf(t, model.ChangeKindRevert))
		restore()
		wantReadyOwner(t, r.next(t))
		if n := len(r.changesOf(t, model.ChangeKindRevert)); n != stored+1 {
			t.Errorf("stored reverts = %d, want %d", n, stored+1)
		}
		if n := r.forgeWrites(model.IntentOperationRevert) - reverts; n != 1 {
			t.Errorf("revert calls after the adoption = %d, want 1", n)
		}
		r.wantPaused(t, false)
	})
	t.Run("a third red commit pauses again", func(t *testing.T) {
		r, sha, _, _ := unreadable(t)
		r.resume(t)
		third := r.thirdRed(t)
		r.next(t)
		r.wantPaused(t, true)
		r.wantCommitEvents(t, pauseEvent, third, 1)
		r.wantCommitEvents(t, pauseEvent, sha, 1)
	})
	t.Run("a third red commit while paused", func(t *testing.T) {
		r, sha, _, _ := unreadable(t)
		third := r.thirdRed(t)
		r.next(t)
		r.wantPaused(t, true)
		r.wantCommitEvents(t, pauseEvent, third, 1)
		r.resume(t)
		for range 2 {
			r.next(t)
			r.wantPaused(t, false)
		}
		r.wantCommitEvents(t, pauseEvent, third, 1)
		r.wantCommitEvents(t, pauseEvent, sha, 1)
	})
}

func TestTick_RevertRedEventWriteFails(t *testing.T) {
	const pauseEvent, mergeEvent = "pause-revert-red", "revert-merge-red"
	t.Run("change route", func(t *testing.T) {
		r := newRerunEnv(t, nil)
		sha := r.secondRed(t)
		intents := len(r.intentsOf(t, model.IntentOperationRevert))
		r.cs.failEvent = pauseEvent
		r.failTick(t)
		r.wantPaused(t, true)
		r.wantCommitEvents(t, pauseEvent, sha, 0)
		if n := len(r.intentsOf(t, model.IntentOperationRevert)); n != intents {
			t.Errorf("revert intents = %d, want %d", n, intents)
		}
		r.revertPaused(t)
		r.wantPaused(t, true)
		r.wantCommitEvents(t, pauseEvent, sha, 1)
	})
	t.Run("revert change route", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		s.next(t)
		s.wantMerged(t)
		sha := s.stored(t).MergeSHA
		s.ci.set(sha, "red")
		s.next(t) // the rerun
		s.cs.failEvent = mergeEvent
		s.failTick(t)
		s.wantPaused(t, true)
		s.wantCommitEvents(t, mergeEvent, sha, 0)
		s.resume(t)
		for range 2 {
			s.next(t)
			s.wantPaused(t, false)
		}
		s.wantCommitEvents(t, pauseEvent, sha, 1)
		s.wantCommitEvents(t, mergeEvent, sha, 1)
	})
}
