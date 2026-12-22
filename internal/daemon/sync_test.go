package daemon_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// intentCapture records every intent the engine creates.
type intentCapture struct {
	daemon.Store
	mu      sync.Mutex
	created []model.Intent
}

func (s *intentCapture) CreateIntent(ctx context.Context, in model.Intent) error {
	if err := s.Store.CreateIntent(ctx, in); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.created = append(s.created, in)
	return nil
}

func (s *intentCapture) of(op model.IntentOperation) []model.Intent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Intent
	for _, in := range s.created {
		if in.Operation == op {
			out = append(out, in)
		}
	}
	return out
}

// syncEnv is an engine that may merge, with its intents captured and its
// logs kept.
func syncEnv(t *testing.T) (*engEnv, *intentCapture, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	var ic *intentCapture
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		withLogs(logs)(s, d)
		ic = &intentCapture{Store: d.Store}
		d.Store = ic
	})
	return e, ic, logs
}

// workClone clones the bare remote at the integration branch.
func workClone(t *testing.T, e *engEnv) string {
	t.Helper()
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	engGit(t, e.git, dir, "clone", "-q", "--branch", engBranch, engFileURL(e.bare), work)
	return work
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// pushBase commits files on the integration branch of the remote, outside
// DDF, and returns the new tip.
func pushBase(t *testing.T, e *engEnv, files map[string]string) string {
	t.Helper()
	work := workClone(t, e)
	writeFiles(t, work, files)
	engGit(t, e.git, work, "add", "-A")
	engGit(t, e.git, work, "commit", "-q", "-m", "base change")
	engGit(t, e.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+engBranch)
	return engGit(t, e.git, work, "rev-parse", "HEAD")
}

func parents(t *testing.T, e *engEnv, sha string) []string {
	t.Helper()
	return strings.Fields(engGit(t, e.git, e.bare, "rev-list", "--parents", "-n", "1", sha))[1:]
}

func baseMerges(t *testing.T, e *engEnv, c model.Change) int {
	t.Helper()
	bms, err := e.store.ListBaseMerges(t.Context(), c.Key, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(bms)
}

func roleCalls(e *engEnv, role model.Role) int {
	n := 0
	for _, c := range e.agent.Calls() {
		if c.Role == role {
			n++
		}
	}
	return n
}

func syncBatches(t *testing.T, e *engEnv) int {
	t.Helper()
	runs, err := e.store.ListRuns(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := lifecycle.CountRuns(runs, 1)
	if err != nil {
		t.Fatal(err)
	}
	return c.SyncBatches
}

func wantOwner(t *testing.T, task model.Task, state model.TaskState) {
	t.Helper()
	if task.State != state || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
		t.Fatalf("task = %s %v, want %s with needs-owner", task.State, task.Flags, state)
	}
}

func TestTick_SyncCleanBaseMergeToDone(t *testing.T) {
	e, ic, _ := syncEnv(t)
	e.addInbox(t)
	e.scriptToMerge()
	task := e.tickUntil(t, 15, model.TaskStateMerge)
	old := storedChange(t, e, task.Key)
	tip := pushBase(t, e, map[string]string{"other.txt": "other\n"})
	statesBefore := len(e.rec.states)

	task = tickOnce(t, e)
	if task.State != model.TaskStateCI || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want ci after the base merge", task.State, task.Flags)
	}
	ub := ic.of(model.IntentOperationUpdateBranch)
	branchRef := "refs/heads/" + old.Branch
	if len(ub) != 1 || ub[0].TargetRef != branchRef || ub[0].ExpectedOldSHA != old.HeadSHA {
		t.Fatalf("update-branch intents = %+v, want one on %s expecting %s", ub, branchRef, old.HeadSHA)
	}
	bms, err := e.store.ListBaseMerges(t.Context(), task.Key, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	c := storedChange(t, e, task.Key)
	if len(bms) != 1 || bms[0].IntentID != ub[0].ID || bms[0].MergeSHA != c.HeadSHA ||
		bms[0].ParentHeadSHA != old.HeadSHA || bms[0].BaseSHA != tip {
		t.Fatalf("base merges = %+v, want one citing intent %s for head %s", bms, ub[0].ID, c.HeadSHA)
	}
	if ps := parents(t, e, c.HeadSHA); !slices.Equal(ps, []string{old.HeadSHA, tip}) {
		t.Errorf("base merge parents = %v, want [%s %s]", ps, old.HeadSHA, tip)
	}
	if c.Revision != old.Revision || c.CISince == nil || !c.CISince.Equal(e.clock.Now()) || c.PatchID != old.PatchID {
		t.Errorf("stored change = %+v, want revision %d, ci wait reset and the patch-id kept", c, old.Revision)
	}
	if n := len(executorRuns(t, e, task.Key, model.RunPurposeSync)); n != 0 {
		t.Errorf("sync runs = %d, want 0", n)
	}

	e.tickUntil(t, 4, model.TaskStateDone)
	if got, want := e.rec.states[statesBefore:], []model.TaskState{model.TaskStateCI, model.TaskStateMerge, model.TaskStateDone}; !slices.Equal(got, want) {
		t.Errorf("states after the sync = %v, want %v", got, want)
	}
	if n := roleCalls(e, model.RoleR1); n != 1 {
		t.Errorf("r1 calls = %d, want 1 (gate rule 4 keeps the approval)", n)
	}
	c = storedChange(t, e, task.Key)
	if got := engGit(t, e.git, e.bare, "show", c.MergeSHA+":other.txt"); got != "other" {
		t.Errorf("merged other.txt = %q", got)
	}
}

func TestTick_SyncOutsideMergeCommitNoRecord(t *testing.T) {
	e, ic, logs := syncEnv(t)
	e.addInbox(t)
	e.scriptToMerge()
	task := e.tickUntil(t, 15, model.TaskStateMerge)
	old := storedChange(t, e, task.Key)
	pushBase(t, e, map[string]string{"other.txt": "other\n"})

	// A human merges the base into the change branch outside DDF.
	work := workClone(t, e)
	engGit(t, e.git, work, "fetch", "-q", "origin", "refs/heads/"+old.Branch)
	engGit(t, e.git, work, "checkout", "-q", "-b", "outside", "FETCH_HEAD")
	engGit(t, e.git, work, "merge", "-q", "--no-edit", "origin/"+engBranch)
	engGit(t, e.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+old.Branch)

	for range 3 {
		if err := e.engine.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	task, err := e.store.GetTask(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	wantOwner(t, task, model.TaskStateMerge)
	if !strings.Contains(logs.String(), "change head moved outside DDF") {
		t.Errorf("logs do not name the moved head:\n%s", logs.String())
	}
	if got := e.rec.eventStrings(); !slices.Contains(got, "resolve update-branch failed") {
		t.Errorf("intent and write calls = %v, want a failed update-branch", got)
	}
	if n := baseMerges(t, e, old); n != 0 {
		t.Errorf("base merges = %d, want 0", n)
	}
	if c := storedChange(t, e, task.Key); c.HeadSHA != old.HeadSHA {
		t.Errorf("stored head = %s, want unchanged %s", c.HeadSHA, old.HeadSHA)
	}
	for _, in := range ic.of(model.IntentOperationUpdateBranch) {
		if in.ExpectedOldSHA != old.HeadSHA {
			t.Errorf("update-branch intent %+v does not expect the stored head", in)
		}
	}
}

func TestTick_SyncWorkflowChangedNeedsOwner(t *testing.T) {
	e, ic, logs := syncEnv(t)
	e.addInbox(t)
	e.scriptToMerge()
	task := e.tickUntil(t, 15, model.TaskStateMerge)
	old := storedChange(t, e, task.Key)
	pushBase(t, e, map[string]string{".ddf/project.yaml": "integrationBranch: main\n"})

	task = tickOnce(t, e)
	wantOwner(t, task, model.TaskStateMerge)
	if !strings.Contains(logs.String(), lifecycle.ReasonWorkflowFiles) {
		t.Errorf("logs do not name the workflow reason:\n%s", logs.String())
	}
	if n := len(ic.of(model.IntentOperationUpdateBranch)); n != 0 {
		t.Errorf("update-branch intents = %d, want 0", n)
	}
	if n := countCreates(e, model.IntentOperationUpdateBranch); n != 0 {
		t.Errorf("update-branch creates = %d, want 0", n)
	}
	if n := len(executorRuns(t, e, task.Key, model.RunPurposeSync)); n != 0 {
		t.Errorf("sync runs = %d, want 0", n)
	}
	if n := baseMerges(t, e, old); n != 0 {
		t.Errorf("base merges = %d, want 0", n)
	}
}

// syncBriefOf decodes the brief of a sync batch.
type syncBriefOf struct {
	Purpose   model.RunPurpose `json:"purpose"`
	Head      string           `json:"head"`
	Base      string           `json:"base"`
	Conflicts []string         `json:"conflicts"`
}

func TestTick_SyncConflictBatchToDone(t *testing.T) {
	e, ic, _ := syncEnv(t)
	e.addInbox(t)
	e.scriptToMerge()
	e.agent.Script(model.RoleExecutor, executorFix("hello merged\n"))
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApprove)})
	task := e.tickUntil(t, 15, model.TaskStateMerge)
	old := storedChange(t, e, task.Key)
	tip := pushBase(t, e, map[string]string{"hello.txt": "base hello\n"})

	task = tickOnce(t, e)
	if task.State != model.TaskStateFixing || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want fixing after the conflict", task.State, task.Flags)
	}
	if n := len(ic.of(model.IntentOperationUpdateBranch)); n != 0 {
		t.Errorf("update-branch intents = %d, want 0", n)
	}

	task = tickOnce(t, e)
	if task.State != model.TaskStateCI || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want ci after the sync batch", task.State, task.Flags)
	}
	calls := executorCalls(e)
	var b syncBriefOf
	decodeBrief(t, calls[len(calls)-1].Brief, &b)
	if b.Purpose != model.RunPurposeSync || b.Head != old.HeadSHA || b.Base != tip || !slices.Equal(b.Conflicts, []string{"hello.txt"}) {
		t.Errorf("sync brief = %+v, want sync of %s into %s on hello.txt", b, tip, old.HeadSHA)
	}
	runs := executorRuns(t, e, task.Key, model.RunPurposeSync)
	if len(runs) != 1 || runs[0].Status != model.RunStatusSucceeded || runs[0].Revision == nil ||
		*runs[0].Revision != old.Revision || runs[0].HeadSHA != old.HeadSHA || runs[0].FinishedAt == nil {
		t.Errorf("sync runs = %+v, want one succeeded on revision %d at %s", runs, old.Revision, old.HeadSHA)
	}
	c := storedChange(t, e, task.Key)
	if c.Revision != old.Revision+1 || c.CISince == nil || !c.CISince.Equal(e.clock.Now()) {
		t.Errorf("stored change = %+v, want revision %d with the ci wait reset", c, old.Revision+1)
	}
	if tipNow := engGit(t, e.git, e.bare, "rev-parse", "refs/heads/"+c.Branch); tipNow != c.HeadSHA {
		t.Errorf("remote branch = %s, want %s", tipNow, c.HeadSHA)
	}
	rp := parents(t, e, c.HeadSHA)
	if len(rp) != 1 {
		t.Fatalf("revision parents = %v, want one (M)", rp)
	}
	m := rp[0]
	if mp := parents(t, e, m); !slices.Equal(mp, []string{old.HeadSHA, tip}) {
		t.Errorf("M parents = %v, want [%s %s]", mp, old.HeadSHA, tip)
	}
	if got := engGit(t, e.git, e.bare, "show", m+":hello.txt"); !strings.Contains(got, "<<<<<<<") {
		t.Errorf("M hello.txt = %q, want conflict markers", got)
	}
	if got := engGit(t, e.git, e.bare, "show", c.HeadSHA+":hello.txt"); got != "hello merged" {
		t.Errorf("revision hello.txt = %q", got)
	}
	pushes := ic.of(model.IntentOperationPush)
	if len(pushes) != 2 || pushes[1].ExpectedOldSHA != old.HeadSHA || pushes[1].HeadSHA != c.HeadSHA {
		t.Errorf("push intents = %+v, want the sync push expecting %s", pushes, old.HeadSHA)
	}
	if n := baseMerges(t, e, c); n != 0 {
		t.Errorf("base merges = %d, want 0", n)
	}

	// ci, then a full re-review of the sync revision, then merge.
	e.tickUntil(t, 3, model.TaskStateReview)
	e.tickUntil(t, 2, model.TaskStateMerge)
	if n := roleCalls(e, model.RoleR1); n != 2 {
		t.Errorf("r1 calls = %d, want 2", n)
	}
	e.tickUntil(t, 2, model.TaskStateDone)
}

func TestTick_SyncBatchBound(t *testing.T) {
	e, _, logs := syncEnv(t)
	e.addInbox(t)
	e.scriptToMerge()
	for i := 1; i <= 2; i++ {
		e.agent.Script(model.RoleExecutor, executorFix(fmt.Sprintf("hello merged %d\n", i)))
		e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApprove)})
	}
	e.tickUntil(t, 15, model.TaskStateMerge)
	for i := 1; i <= 2; i++ {
		pushBase(t, e, map[string]string{"hello.txt": fmt.Sprintf("base %d\n", i)})
		e.tickUntil(t, 1, model.TaskStateFixing)
		e.tickUntil(t, 1, model.TaskStateCI)
		e.tickUntil(t, 3, model.TaskStateMerge)
	}
	if n := syncBatches(t, e); n != 2 {
		t.Fatalf("sync batches = %d, want 2", n)
	}
	pushBase(t, e, map[string]string{"hello.txt": "base 3\n"})
	task := tickOnce(t, e)
	wantOwner(t, task, model.TaskStateMerge)
	if !strings.Contains(logs.String(), "sync batches per change") {
		t.Errorf("logs do not name the bound:\n%s", logs.String())
	}
	if n := len(executorRuns(t, e, task.Key, model.RunPurposeSync)); n != 2 {
		t.Errorf("sync runs = %d, want 2", n)
	}
}

func TestTick_SyncBatchWorkflowChangedDiscardsRun(t *testing.T) {
	e, ic, logs := syncEnv(t)
	e.addInbox(t)
	e.scriptToMerge()
	e.agent.Script(model.RoleExecutor, executorFix("hello merged\n"))
	task := e.tickUntil(t, 15, model.TaskStateMerge)
	old := storedChange(t, e, task.Key)
	pushBase(t, e, map[string]string{"hello.txt": "base hello\n"})
	e.tickUntil(t, 1, model.TaskStateFixing)
	before := syncBatches(t, e)
	pushBase(t, e, map[string]string{".ddf/project.yaml": "integrationBranch: main\n"})

	task = tickOnce(t, e)
	wantOwner(t, task, model.TaskStatePublishing)
	if !strings.Contains(logs.String(), lifecycle.ReasonWorkflowFiles) {
		t.Errorf("logs do not name the workflow reason:\n%s", logs.String())
	}
	runs := executorRuns(t, e, task.Key, model.RunPurposeSync)
	if len(runs) != 1 || runs[0].Status != model.RunStatusDiscarded || runs[0].FinishedAt == nil {
		t.Errorf("sync runs = %+v, want one discarded", runs)
	}
	if n := syncBatches(t, e); n != before {
		t.Errorf("sync batches = %d, want unchanged %d", n, before)
	}
	if n := len(ic.of(model.IntentOperationPush)); n != 1 {
		t.Errorf("push intents = %d, want only the first revision's", n)
	}
	if n := len(ic.of(model.IntentOperationUpdateBranch)); n != 0 {
		t.Errorf("update-branch intents = %d, want 0", n)
	}
	if c := storedChange(t, e, task.Key); c.HeadSHA != old.HeadSHA || c.Revision != old.Revision {
		t.Errorf("stored change = %+v, want unchanged", c)
	}
	if tip := engGit(t, e.git, e.bare, "rev-parse", "refs/heads/"+old.Branch); tip != old.HeadSHA {
		t.Errorf("remote branch = %s, want unchanged %s", tip, old.HeadSHA)
	}
}

// A sync batch of change 1 does not count for change 2.
func TestTick_SyncBatchBoundPerChange(t *testing.T) {
	r := newRerunEnv(t, func(s *daemon.Settings, _ *daemon.Deps) { s.Limits.SyncBatches = 1 })
	r.answered(t)
	now := r.clock.Now()
	run := model.Run{Key: r.key, ID: "sync-of-change-1", Role: model.RoleExecutor, Purpose: model.RunPurposeSync, ChangeNumber: 1,
		Attempt: 1, Status: model.RunStatusRunning, Provider: engProvider,
		Routing: model.RoutingEntry{Adapter: "fake", Provider: engProvider, Model: "fake-model"}, StartedAt: now}
	if err := r.store.CreateRun(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	run.Status, run.FinishedAt = model.RunStatusSucceeded, &now
	if err := r.store.FinishRun(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	r.scriptRun("hello again\n")
	r.until(t, model.TaskStateMerge)
	pushBase(t, r.engEnv, map[string]string{"hello.txt": "base hello\n"})
	r.scriptRun("hello merged\n")
	r.until(t, model.TaskStateFixing)
	r.until(t, model.TaskStateDone)
	runs := executorRuns(t, r.engEnv, r.key, model.RunPurposeSync)
	if len(runs) != 2 || runs[1].ChangeNumber != 2 {
		t.Errorf("sync runs = %+v, want a second one for change 2", runs)
	}
}
