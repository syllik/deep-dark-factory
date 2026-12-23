package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/forge/local"
	"github.com/syllik/deep-dark-factory/internal/adapters/sandbox/fake"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// Points of crashStore: right before a store write, or right after it.
const (
	crashBeforePush = "before create push"
	crashPush       = "after create push"
	crashOpen       = "after create open-change"
	crashOpened     = "before resolve open-change"
	crashOpenDone   = "after resolve open-change"
	crashAsk        = "before ask"
	crashAnswer     = "before answer"
	crashDone       = "before done"
	crashReview     = "before create review"
	crashChange     = "before update change"
)

// crashPanic is the panic of an armed crash point: nothing after it runs, as
// in a killed daemon.
type crashPanic struct{}

// crashStore wraps the engine store and panics once at the armed point. It
// can fail every resolve of one operation, which leaves the intent pending,
// and records the commits looked up by FindChangeByMergeSHA.
type crashStore struct {
	daemon.Store
	mu  sync.Mutex
	at  string
	ops map[string]model.IntentOperation

	failResolve model.IntentOperation
	// failChange fails the next UpdateChange.
	failChange bool
	// failEvent fails the next AppendEvent of this event type.
	failEvent string
	lookups   []string
}

func (s *crashStore) arm(point string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at = point
}

func (s *crashStore) reach(point string) {
	s.mu.Lock()
	hit := s.at == point
	if hit {
		s.at = ""
	}
	s.mu.Unlock()
	if hit {
		panic(crashPanic{})
	}
}

func (s *crashStore) CreateIntent(ctx context.Context, in model.Intent) error {
	s.reach("before create " + string(in.Operation))
	if err := s.Store.CreateIntent(ctx, in); err != nil {
		return err
	}
	s.mu.Lock()
	s.ops[in.ID] = in.Operation
	s.mu.Unlock()
	s.reach("after create " + string(in.Operation))
	return nil
}

func (s *crashStore) ResolveIntent(ctx context.Context, id string, status model.IntentStatus, out store.IntentOutcome, at time.Time) error {
	s.mu.Lock()
	op, fail := s.ops[id], s.failResolve
	s.mu.Unlock()
	s.reach("before resolve " + string(op))
	if op != "" && op == fail {
		return errors.New("injected resolve fault")
	}
	if err := s.Store.ResolveIntent(ctx, id, status, out, at); err != nil {
		return err
	}
	s.reach("after resolve " + string(op))
	return nil
}

func (s *crashStore) CreateReview(ctx context.Context, r model.Review, findings []model.Finding) error {
	s.reach(crashReview)
	return s.Store.CreateReview(ctx, r, findings)
}

func (s *crashStore) UpdateChange(ctx context.Context, c model.Change) error {
	s.reach(crashChange)
	s.mu.Lock()
	fail := s.failChange
	s.failChange = false
	s.mu.Unlock()
	if fail {
		return errors.New("injected change fault")
	}
	return s.Store.UpdateChange(ctx, c)
}

func (s *crashStore) AppendEvent(ctx context.Context, ev model.Event) error {
	s.mu.Lock()
	fail := s.failEvent != "" && s.failEvent == ev.Type
	if fail {
		s.failEvent = ""
	}
	s.mu.Unlock()
	if fail {
		return errors.New("injected event fault")
	}
	return s.Store.AppendEvent(ctx, ev)
}

func (s *crashStore) FindChangeByMergeSHA(ctx context.Context, sha string) (model.Change, error) {
	s.mu.Lock()
	s.lookups = append(s.lookups, sha)
	s.mu.Unlock()
	return s.Store.FindChangeByMergeSHA(ctx, sha)
}

// looked returns the commits looked up since the last call.
func (s *crashStore) looked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.lookups
	s.lookups = nil
	return out
}

func (s *crashStore) AskQuestion(ctx context.Context, t model.Task, q model.Question, ev model.Event) error {
	s.reach(crashAsk)
	return s.Store.AskQuestion(ctx, t, q, ev)
}

func (s *crashStore) AnswerQuestion(ctx context.Context, t model.Task, q model.Question, ev model.Event) error {
	s.reach(crashAnswer)
	return s.Store.AnswerQuestion(ctx, t, q, ev)
}

func (s *crashStore) UpdateTask(ctx context.Context, t model.Task, ev model.Event) error {
	s.reach("before " + string(t.State))
	return s.Store.UpdateTask(ctx, t, ev)
}

// rerunEnv is a merge-integration engine whose forge has scripted checks of
// chosen commits, scripted answers and failing closes, and whose store can
// crash. engine is the current engine; restart replaces it.
type rerunEnv struct {
	*engEnv
	ci    *ciForge
	af    *answerForge
	fault *faultForge
	cs    *crashStore
	logs  *syncBuffer
	lock  *fakes.Lock
	free  func() error
}

// The env shares no state, so its tests run in parallel: each one drives a
// whole task twice, which is slow in sequence.
func newRerunEnv(t *testing.T, adjust func(*daemon.Settings, *daemon.Deps)) *rerunEnv {
	t.Helper()
	t.Parallel()
	r := &rerunEnv{logs: &syncBuffer{}, lock: fakes.NewLock()}
	r.engEnv = newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		withLogs(r.logs)(s, d)
		r.fault = &faultForge{Forge: d.Forge}
		r.af = &answerForge{Forge: r.fault}
		r.ci = newCIForge(r.af)
		d.Forge = r.ci
		r.cs = &crashStore{Store: d.Store, ops: map[string]model.IntentOperation{}}
		d.Store = r.cs
		if adjust != nil {
			adjust(s, d)
		}
	})
	return r
}

// unprovenAfter is the age from which an intent without proof ends.
const unprovenAfter = 5 * time.Minute

// restart is restartNow after unprovenAfter, so recovery decides every intent
// that was pending.
func (r *rerunEnv) restart(t *testing.T, adjust func(*daemon.Settings, *daemon.Deps)) {
	t.Helper()
	if err := r.clock.Advance(unprovenAfter); err != nil {
		t.Fatal(err)
	}
	r.restartNow(t, adjust)
}

// restartNow opens the store again and recovers a new engine on it, as a
// restarted daemon does.
func (r *rerunEnv) restartNow(t *testing.T, adjust func(*daemon.Settings, *daemon.Deps)) {
	t.Helper()
	if r.free != nil {
		if err := r.free(); err != nil {
			t.Fatal(err)
		}
	}
	r.reopenStore(t)
	r.engine = r.newEngine(t, func(s *daemon.Settings, d *daemon.Deps) {
		d.Lock = r.lock
		r.cs.Store = d.Store
		d.Store = r.cs
		if adjust != nil {
			adjust(s, d)
		}
	})
	r.free = recoverOK(t, r.engine)
}

// next advances the clock by a minute, ticks once and returns the task. The
// clock moves because the store and the forge order changes by time.
func (r *rerunEnv) next(t *testing.T) model.Task {
	t.Helper()
	if err := r.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	mustTick(t, r.engine)
	return getTask(t, r.engEnv, r.key)
}

// until runs next until the task is in state without flags.
func (r *rerunEnv) until(t *testing.T, state model.TaskState) model.Task {
	t.Helper()
	var task model.Task
	for range 15 {
		if task = r.next(t); task.State == state && len(task.Flags) == 0 {
			return task
		}
	}
	t.Fatalf("task is %s %v, want %s; logs:\n%s", task.State, task.Flags, state, r.logs.String())
	return task
}

// crash runs next until the point armed panics.
func (r *rerunEnv) crash(t *testing.T, point string) {
	t.Helper()
	r.cs.arm(point)
	for range 15 {
		crashed := func() (crashed bool) {
			defer func() {
				if p := recover(); p != nil {
					if _, ok := p.(crashPanic); !ok {
						panic(p)
					}
					crashed = true
				}
			}()
			r.next(t)
			return false
		}()
		if crashed {
			return
		}
	}
	t.Fatalf("no crash at %q; logs:\n%s", point, r.logs.String())
}

// changesOf returns the stored changes of kind of the task.
func (r *rerunEnv) changesOf(t *testing.T, kind model.ChangeKind) []model.Change {
	t.Helper()
	cs, err := r.store.ListChanges(t.Context(), r.key)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(cs, func(c model.Change) bool { return c.Kind != kind })
}

// lastMerge is the merge SHA of the last stored change of kind change.
func (r *rerunEnv) lastMerge(t *testing.T) string {
	t.Helper()
	cs := r.changesOf(t, model.ChangeKindChange)
	if len(cs) == 0 || cs[len(cs)-1].MergeSHA == "" {
		t.Fatalf("stored changes = %+v, want the last one merged", cs)
	}
	return cs[len(cs)-1].MergeSHA
}

// red makes the last merge commit of the done task red and ticks the rerun.
func (r *rerunEnv) red(t *testing.T) {
	t.Helper()
	r.ci.set(r.lastMerge(t), "red")
	r.next(t)
}

// revert ticks the revert of a red merge commit and returns the revert change.
func (r *rerunEnv) revert(t *testing.T) model.Change {
	t.Helper()
	wantReadyOwner(t, r.next(t))
	rv := r.changesOf(t, model.ChangeKindRevert)
	if len(rv) == 0 {
		t.Fatal("no stored revert change")
	}
	return rv[len(rv)-1]
}

// reverted runs the first change of a new task to its open revert change.
func (r *rerunEnv) reverted(t *testing.T) model.Change {
	t.Helper()
	doneWithMerge(t, r.engEnv)
	r.red(t)
	return r.revert(t)
}

// mergeRevert merges revert change rv on the forge, as a human does.
func (r *rerunEnv) mergeRevert(t *testing.T, rv model.Change) string {
	t.Helper()
	sha, err := r.forge.Merge(t.Context(), ports.WriteModeLive, rv.ID, rv.HeadSHA)
	if err != nil {
		t.Fatalf("merge revert: %v", err)
	}
	return sha
}

// answer scripts one allowed owner answer given a minute from now.
func (r *rerunEnv) answer(t *testing.T, body string) {
	t.Helper()
	if err := r.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	r.af.setAnswers(ports.Answer{ID: "a-" + body, Body: body, Author: local.LocalOperator, At: r.clock.Now()})
}

// accepted ticks once and checks that the answer cleared the flag.
func (r *rerunEnv) accepted(t *testing.T) {
	t.Helper()
	if task := r.next(t); task.State != model.TaskStateReady || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want ready without flags; logs:\n%s", task.State, task.Flags, r.logs.String())
	}
}

// answered runs a new task to the accepted answer after its merged revert.
func (r *rerunEnv) answered(t *testing.T) {
	t.Helper()
	rv := r.reverted(t)
	r.mergeRevert(t, rv)
	r.answer(t, "again")
	r.accepted(t)
}

// scriptRun queues an Executor run writing content and an r1 approval.
func (r *rerunEnv) scriptRun(content string) {
	r.agent.Script(model.RoleExecutor, executorWrites(stopEdit{"hello.txt", content}))
	r.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApprove)})
}

// wantForgeChanges checks the number of forge-local change records on branch.
func (r *rerunEnv) wantForgeChanges(t *testing.T, branch string, n int) {
	t.Helper()
	paths, err := filepath.Glob(changeRecordPath(r.engEnv, "*"))
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var rec struct {
			Branch string `json:"branch"`
		}
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Branch == branch {
			got++
		}
	}
	if got != n {
		t.Errorf("forge changes on %s = %d, want %d", branch, got, n)
	}
}

// wantSecondDone checks that the task is done with exactly two merged changes
// of kind change, one forge change on the second branch, and nothing pending.
func (r *rerunEnv) wantSecondDone(t *testing.T) {
	t.Helper()
	cs := r.changesOf(t, model.ChangeKindChange)
	branch := "ddf/task-" + string(r.key)[:12]
	if len(cs) != 2 || cs[0].Branch != branch || cs[1].Branch != branch+"-2" || cs[0].MergeSHA == "" ||
		cs[1].MergeSHA == "" || cs[0].MergeSHA == cs[1].MergeSHA {
		t.Fatalf("stored changes = %+v, want two merged on %s and %s-2", cs, branch, branch)
	}
	if tip := mainTip(t, r.engEnv); tip != cs[1].MergeSHA {
		t.Errorf("integration tip = %s, want the second merge %s", tip, cs[1].MergeSHA)
	}
	r.wantForgeChanges(t, branch, 1)
	r.wantForgeChanges(t, branch+"-2", 1)
	if cands, err := r.forge.ListCandidateTasks(t.Context()); err != nil || len(cands) != 0 {
		t.Errorf("candidates = %v, %v; want none (forge task closed)", cands, err)
	}
	if p, err := r.store.PendingIntents(t.Context()); err != nil || len(p) != 0 {
		t.Errorf("pending intents = %+v, %v; want none", p, err)
	}
}

func TestTick_RerunAfterMergedRevert(t *testing.T) {
	r := newRerunEnv(t, nil)
	rv := r.reverted(t)
	qs := questionsOf(t, r.engEnv, r.key)
	first := r.lastMerge(t)
	if len(qs) != 1 || qs[0].Category != "reverted" || !strings.Contains(qs[0].Text, first) || !strings.Contains(qs[0].Text, rv.ID) {
		t.Fatalf("questions = %+v, want one reverted question naming %s and %s", qs, first, rv.ID)
	}

	// Answered too early: the revert is not merged, so nothing is read.
	r.answer(t, "use another greeting")
	want := getTask(t, r.engEnv, r.key)
	events := eventCount(t, r.engEnv, r.key)
	for range 3 {
		wantReadyOwner(t, r.next(t))
	}
	if got := getTask(t, r.engEnv, r.key); !got.UpdatedAt.Equal(want.UpdatedAt) || eventCount(t, r.engEnv, r.key) != events {
		t.Errorf("waiting for the revert wrote to the store: %+v", got)
	}
	if n, _ := r.af.counts(); n != 0 || len(executorCalls(r.engEnv)) != 1 {
		t.Errorf("answer reads = %d, executor calls = %d; want 0 and 1", n, len(executorCalls(r.engEnv)))
	}

	// The same answer is accepted on a tick after the merge.
	sha := r.mergeRevert(t, rv)
	r.accepted(t)
	if got := r.changesOf(t, model.ChangeKindRevert)[0]; got.MergeSHA != sha || got.MergedAt == nil || got.Open {
		t.Errorf("stored revert = %+v, want merged as %s", got, sha)
	}
	r.scriptRun("hello again\n")
	r.until(t, model.TaskStateDone)
	r.wantSecondDone(t)
	b := lastExecutorBrief(t, r.engEnv)
	if len(b.OwnerAnswers) != 1 || b.OwnerAnswers[0].Question != qs[0].Text || b.OwnerAnswers[0].Answer != "use another greeting" {
		t.Errorf("brief owner answers = %+v, want the reverted question", b.OwnerAnswers)
	}
	if n := roleCalls(r.engEnv, model.RolePlanner); n != 1 {
		t.Errorf("planner calls = %d, want 1", n)
	}
	runs := executorRuns(t, r.engEnv, r.key, model.RunPurposeInitial)
	if len(runs) != 2 || runs[0].ChangeNumber != 1 || runs[1].ChangeNumber != 2 {
		t.Errorf("initial runs = %+v, want change numbers 1 and 2", runs)
	}
}

// A revert that is not open on the forge is merged only when the integration
// branch holds its patch.
func TestTick_RerunNeedsTheRevertInGit(t *testing.T) {
	r := newRerunEnv(t, nil)
	rv := r.reverted(t)
	editChangeRecord(t, r.engEnv, rv.ID, "state", "closed")
	pushBase(t, r.engEnv, map[string]string{"other.txt": "other\n"})
	work := workClone(t, r.engEnv)
	engGit(t, r.git, work, "commit", "-q", "--allow-empty", "-m", "empty")
	engGit(t, r.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+engBranch)
	r.answer(t, "again")
	for range 2 {
		wantReadyOwner(t, r.next(t))
	}
	if got := r.changesOf(t, model.ChangeKindRevert)[0]; got.MergeSHA != "" || !got.Open {
		t.Errorf("stored revert = %+v, want unchanged", got)
	}
	if !strings.Contains(r.logs.String(), "its merge is not on the integration branch") {
		t.Errorf("logs do not warn about the closed revert:\n%s", r.logs.String())
	}
	if n, _ := r.af.counts(); n != 0 {
		t.Errorf("answer reads = %d, want 0", n)
	}

	// A human lands the same patch with plain git, on top of other commits.
	engGit(t, r.git, work, "fetch", "-q", "origin", rv.Branch)
	engGit(t, r.git, work, "cherry-pick", rv.HeadSHA)
	engGit(t, r.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+engBranch)
	landed := mainTip(t, r.engEnv)
	pushBase(t, r.engEnv, map[string]string{"later.txt": "later\n"})
	r.accepted(t)
	if got := r.changesOf(t, model.ChangeKindRevert)[0]; got.MergeSHA != landed {
		t.Errorf("stored revert merge = %q, want %s", got.MergeSHA, landed)
	}
}

// A merge that the forge reports is stored without a search in Git.
func TestTick_RerunTakesTheMergeOfTheForge(t *testing.T) {
	r := newRerunEnv(t, nil)
	rv := r.reverted(t)
	sha := r.mergeRevert(t, rv)
	r.answer(t, "again")
	r.cs.looked()
	r.accepted(t)
	if got := r.changesOf(t, model.ChangeKindRevert)[0]; got.MergeSHA != sha || got.MergedAt == nil || got.Open {
		t.Errorf("stored revert = %+v, want merged as %s", got, sha)
	}
	if l := r.cs.looked(); len(l) != 0 {
		t.Errorf("commits searched = %v, want none", l)
	}
}

// A reported merge counts only for the stored head and with a commit on the
// integration branch.
func TestTick_RerunRefusesUnprovenForgeMerge(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, r *rerunEnv, rv model.Change) (head, mergeSHA string)
	}{
		{"merge not on the integration branch", func(_ *testing.T, _ *rerunEnv, rv model.Change) (string, string) {
			return rv.HeadSHA, rv.HeadSHA
		}},
		{"merge commit unreadable", func(_ *testing.T, _ *rerunEnv, rv model.Change) (string, string) {
			return rv.HeadSHA, strings.Repeat("e", 40)
		}},
		{"another head", func(t *testing.T, r *rerunEnv, _ model.Change) (string, string) {
			return strings.Repeat("d", 40), mainTip(t, r.engEnv)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRerunEnv(t, nil)
			rv := r.reverted(t)
			head, sha := tc.edit(t, r, rv)
			editChangeRecord(t, r.engEnv, rv.ID, "headSha", head)
			editChangeRecord(t, r.engEnv, rv.ID, "mergeSha", sha)
			editChangeRecord(t, r.engEnv, rv.ID, "state", "merged")
			r.answer(t, "again")
			for range 2 {
				wantReadyOwner(t, r.next(t))
			}
			if got := r.changesOf(t, model.ChangeKindRevert)[0]; got.MergeSHA != "" || !got.Open {
				t.Errorf("stored revert = %+v, want unchanged", got)
			}
			if !strings.Contains(r.logs.String(), "the task stays with the owner") {
				t.Errorf("logs do not say why the task waits:\n%s", r.logs.String())
			}
		})
	}
}

// A revert that landed is found on the integration branch also when the merge
// commit the forge reports is unreadable.
func TestTick_RerunSearchesPastUnreadableForgeMerge(t *testing.T) {
	r := newRerunEnv(t, nil)
	rv := r.reverted(t)
	sha := r.mergeRevert(t, rv)
	editChangeRecord(t, r.engEnv, rv.ID, "mergeSha", strings.Repeat("e", 40))
	r.answer(t, "again")
	r.accepted(t)
	if got := r.changesOf(t, model.ChangeKindRevert)[0]; got.MergeSHA != sha {
		t.Errorf("stored revert = %+v, want merged as %s", got, sha)
	}
	if !strings.Contains(r.logs.String(), "commit unreadable") {
		t.Errorf("logs do not name the unreadable commit:\n%s", r.logs.String())
	}
}

// A merge already stored on the revert change needs no forge read (#169).
func TestTick_RerunAfterStoredRevertMerge(t *testing.T) {
	r := newRerunEnv(t, nil)
	rv := r.reverted(t)
	now := r.clock.Now()
	rv.Open, rv.MergeSHA, rv.MergedAt = false, strings.Repeat("e", 40), &now
	if err := r.store.UpdateChange(t.Context(), rv); err != nil {
		t.Fatal(err)
	}
	r.answer(t, "again")
	_, before := r.af.counts()
	r.accepted(t)
	if _, after := r.af.counts(); after != before {
		t.Errorf("change reads = %d, want 0", after-before)
	}
}

func TestTick_RerunCrashes(t *testing.T) {
	for _, tc := range []struct {
		name, point string
		adopted     bool // the pending open-change was applied
		failed      model.IntentOperation
	}{
		{name: "before the push intent", point: crashBeforePush},
		{name: "push not applied", point: crashPush, failed: model.IntentOperationPush},
		{name: "open-change not applied", point: crashOpen, failed: model.IntentOperationOpenChange},
		{name: "open-change applied", point: crashOpened, adopted: true},
		{name: "open-change resolved", point: crashOpenDone, adopted: true},
		{name: "merge recorded before done", point: crashDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRerunEnv(t, nil)
			r.answered(t)
			branch := "ddf/task-" + string(r.key)[:12] + "-2"
			r.scriptRun("hello again\n")
			r.crash(t, tc.point)
			r.restart(t, nil)

			if tc.failed != "" {
				ins, err := r.store.ListIntents(t.Context(), r.key)
				if err != nil {
					t.Fatal(err)
				}
				ins = slices.DeleteFunc(ins, func(in model.Intent) bool { return in.Operation != tc.failed })
				if in := ins[len(ins)-1]; in.Status != model.IntentStatusFailed || in.ErrorClass != "not-applied" {
					t.Errorf("last %s intent = %+v, want failed not-applied", tc.failed, in)
				}
			}
			switch tc.point {
			case crashBeforePush, crashPush:
				if task := r.next(t); task.State != model.TaskStateRunning || len(task.Flags) != 0 {
					t.Fatalf("task = %s %v, want running", task.State, task.Flags)
				}
				r.agent.Script(model.RoleExecutor, executorWrites(stopEdit{"hello.txt", "hello again\n"}))
				r.until(t, model.TaskStateDone)
				r.wantSecondDone(t)
			case crashOpen, crashOpened, crashOpenDone:
				// The push was applied and the patch is gone: the owner decides.
				task := r.next(t)
				wantOwner(t, task, model.TaskStatePublishing)
				if !strings.Contains(r.logs.String(), "task in publishing without its patch") {
					t.Errorf("logs do not give the publishing reason:\n%s", r.logs.String())
				}
				cs, n := r.changesOf(t, model.ChangeKindChange), 0
				if tc.adopted {
					n = 1
				}
				r.wantForgeChanges(t, branch, n)
				if len(cs) != 1+n || (tc.adopted && (cs[1].Branch != branch || !cs[1].Open || cs[1].MergeSHA != "")) {
					t.Errorf("stored changes = %+v, want %d on %s", cs, n, branch)
				}
				if p, err := r.store.PendingIntents(t.Context()); err != nil || len(p) != 0 {
					t.Errorf("pending intents = %+v, %v; want none", p, err)
				}
			case crashDone:
				sha := r.lastMerge(t)
				if task := getTask(t, r.engEnv, r.key); task.State != model.TaskStateMerge || len(r.changesOf(t, model.ChangeKindChange)) != 2 {
					t.Fatalf("task at the crash = %s, want merge with two changes", task.State)
				}
				r.until(t, model.TaskStateDone)
				r.wantSecondDone(t)
				r.wantCloseComments(t, 1, sha)
			}
		})
	}
}

// wantCloseComments checks that exactly n close-task intents name sha.
func (r *rerunEnv) wantCloseComments(t *testing.T, n int, sha string) {
	t.Helper()
	ins, err := r.store.ListIntents(t.Context(), r.key)
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for _, in := range ins {
		if in.Operation == model.IntentOperationCloseTask && strings.Contains(string(in.Args), sha) {
			got++
		}
	}
	if got != n {
		t.Errorf("close-task intents naming %s = %d, want %d", sha, got, n)
	}
}

// The merge of the revert is stored before the answer: a crash between them
// records it once and keeps the answer.
func TestTick_RerunCrashBeforeAnswerStored(t *testing.T) {
	r := newRerunEnv(t, nil)
	rv := r.reverted(t)
	sha := r.mergeRevert(t, rv)
	r.answer(t, "again")
	r.crash(t, crashAnswer)
	stored := r.changesOf(t, model.ChangeKindRevert)[0]
	if stored.MergeSHA != sha {
		t.Fatalf("stored revert = %+v, want merged as %s", stored, sha)
	}
	r.restart(t, nil)
	wantReadyOwner(t, getTask(t, r.engEnv, r.key))
	r.accepted(t)
	if got := r.changesOf(t, model.ChangeKindRevert); len(got) != 1 || !got[0].MergedAt.Equal(*stored.MergedAt) {
		t.Errorf("stored reverts = %+v, want the one recorded before the crash", got)
	}
}

func TestTick_SecondRevertPausesAndThirdChange(t *testing.T) {
	r := newRerunEnv(t, nil)
	r.answered(t)
	r.scriptRun("hello two\n")
	r.until(t, model.TaskStateDone)
	r.red(t)
	rv := r.revertPaused(t)
	if p := pauseSet(t, r.engEnv); !slices.Equal(p, []model.PauseReason{model.PauseReasonRevertRed}) {
		t.Fatalf("pause set = %v, want [revert-red]", p)
	}
	if _, err := r.engine.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantReadyOwner(t, r.next(t))
	qs := questionsOf(t, r.engEnv, r.key)
	if len(qs) != 2 || qs[1].Category != "reverted" || !qs[1].AskedAt.Equal(rv.CreatedAt) || qs[1].AnsweredAt != nil {
		t.Fatalf("questions = %+v, want a second open reverted question", qs)
	}
	// The answer to the first revert does not answer the second.
	r.mergeRevert(t, rv)
	wantReadyOwner(t, r.next(t))
	r.answer(t, "third time")
	r.accepted(t)
	r.scriptRun("hello three\n")
	r.until(t, model.TaskStateDone)
	cs := r.changesOf(t, model.ChangeKindChange)
	if len(cs) != 3 || cs[2].Branch != "ddf/task-"+string(r.key)[:12]+"-3" || cs[2].MergeSHA == "" {
		t.Errorf("stored changes = %+v, want a merged third one with suffix -3", cs)
	}
	if b := lastExecutorBrief(t, r.engEnv); len(b.OwnerAnswers) != 2 || b.OwnerAnswers[1].Answer != "third time" {
		t.Errorf("brief owner answers = %+v, want both", b.OwnerAnswers)
	}
}

// revertPaused is revert for a tick that sets the global pause.
func (r *rerunEnv) revertPaused(t *testing.T) model.Change {
	t.Helper()
	n := len(r.changesOf(t, model.ChangeKindRevert))
	rv := r.revert(t)
	if got := r.changesOf(t, model.ChangeKindRevert); len(got) != n+1 {
		t.Fatalf("stored reverts = %d, want %d", len(got), n+1)
	}
	return rv
}

func TestTick_RerunPublishStopReturnsToRunning(t *testing.T) {
	r := newRerunEnv(t, nil)
	r.answered(t)
	r.agent.Script(model.RoleExecutor, executorWrites(stopEdit{stopWorkflow, "on: push\n"}))
	task := r.next(t)
	for range 3 {
		if slices.Contains(task.Flags, model.TaskFlagNeedsOwner) {
			break
		}
		task = r.next(t)
	}
	wantPublishStop(t, r.engEnv, task, "path-policy")
	r.answer(t, "leave the workflow alone")
	if task = r.next(t); task.State != model.TaskStateRunning || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want running (the second change does not exist yet)", task.State, task.Flags)
	}
}

func TestTick_RerunDryRunStaysInCI(t *testing.T) {
	r := newRerunEnv(t, nil)
	r.answered(t)
	r.restart(t, func(s *daemon.Settings, _ *daemon.Deps) { s.Mode = ports.WriteModeDryRun })
	r.scriptRun("hello again\n")
	r.until(t, model.TaskStateCI)
	for range 2 {
		if task := r.next(t); task.State != model.TaskStateCI || len(task.Flags) != 0 {
			t.Fatalf("task = %s %v, want ci without flags", task.State, task.Flags)
		}
	}
	if cs := r.changesOf(t, model.ChangeKindChange); len(cs) != 1 {
		t.Errorf("stored changes = %+v, want only the first", cs)
	}
}

// Each change has its own correction batches (spec §5.3).
func TestTick_RerunHasOwnCorrectionBatches(t *testing.T) {
	host := newGateHost()
	r := newRerunEnv(t, func(s *daemon.Settings, d *daemon.Deps) {
		gateHost(host)(s, d)
		s.Limits.CorrectionBatches = 1
	})
	r.addInbox(t)
	r.scriptToMerge()
	r.agent.Script(model.RoleExecutor, executorFix("hello one\n"))
	r.tickUntil(t, 6, model.TaskStateRunning)
	red := fake.RunStep{Outcome: ports.CellRunOutcome{ExitCode: 2}}
	host.ScriptRun(r.key, red)
	r.until(t, model.TaskStateDone)
	r.red(t)
	r.mergeRevert(t, r.revert(t))
	r.answer(t, "again")
	r.accepted(t)
	r.scriptRun("hello bad\n")
	r.agent.Script(model.RoleExecutor, executorFix("hello two\n"))
	host.ScriptRun(r.key, red)
	r.until(t, model.TaskStateDone)
	r.wantSecondDone(t)
	runs := executorRuns(t, r.engEnv, r.key, model.RunPurposeCorrection)
	if len(runs) != 2 || runs[0].ChangeNumber != 1 || runs[1].ChangeNumber != 2 {
		t.Errorf("correction runs = %+v, want one per change", runs)
	}
}

// otherChangeForge returns another change ID for the task key while on.
type otherChangeForge struct {
	ports.Forge
	on bool
}

func (f *otherChangeForge) FindChangeByTaskKey(ctx context.Context, key model.TaskKey) (ports.ChangeInfo, bool, error) {
	info, found, err := f.Forge.FindChangeByTaskKey(ctx, key)
	if f.on {
		info.ID = "other-change"
	}
	return info, found, err
}

// A forge change of the same key that is not the stored change is never
// checked or merged in its place.
func TestTick_OtherForgeChangeIsNotFound(t *testing.T) {
	var of *otherChangeForge
	r := newRerunEnv(t, func(_ *daemon.Settings, d *daemon.Deps) {
		of = &otherChangeForge{Forge: d.Forge}
		d.Forge = of
	})
	r.addInbox(t)
	r.scriptToMerge()
	r.tickUntil(t, 10, model.TaskStateCI)
	of.on = true
	if task := r.next(t); task.State != model.TaskStateCI || len(task.Flags) != 0 {
		t.Errorf("task = %s %v, want ci", task.State, task.Flags)
	}
	if !strings.Contains(r.logs.String(), "the forge returned another change of the task") {
		t.Errorf("logs do not warn:\n%s", r.logs.String())
	}
	of.on = false
	r.until(t, model.TaskStateMerge)
	of.on = true
	r.next(t)
	if n := countCreates(r.engEnv, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
	if !strings.Contains(r.logs.String(), "change not found on the forge") {
		t.Errorf("logs do not name the failed read:\n%s", r.logs.String())
	}
}
