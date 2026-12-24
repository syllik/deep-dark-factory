package daemon_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
)

// secondCheckForge adds a second check named verify to every head whose real
// checks completed while state is "failed" or "running". The rerun of a head
// clears state when clearOnRerun is set.
type secondCheckForge struct {
	ports.Forge
	mu           sync.Mutex
	state        string
	clearOnRerun bool
}

func (f *secondCheckForge) set(state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = state
}

func (f *secondCheckForge) ReadChecks(ctx context.Context, head string) ([]ports.Check, error) {
	cs, err := f.Forge.ReadChecks(ctx, head)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil || f.state == "" || len(cs) == 0 || !cs[0].Completed {
		return cs, err
	}
	return append(slices.Clone(cs), ports.Check{Name: "verify", HeadSHA: head, Completed: f.state == "failed", Run: cs[0].Run}), nil
}

func (f *secondCheckForge) RerunChecks(ctx context.Context, mode ports.WriteMode, head string) error {
	if f.clearOnRerun {
		f.set("")
	}
	return f.Forge.RerunChecks(ctx, mode, head)
}

// secondCheckEnv is an engine that may merge, requires the check verify and
// reads it twice per head, the second time in state.
func secondCheckEnv(t *testing.T, state string) (*engEnv, *secondCheckForge) {
	t.Helper()
	var sf *secondCheckForge
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		s.Profile.RequiredChecks = []string{"verify"}
		sf = &secondCheckForge{Forge: d.Forge, state: state}
		d.Forge = sf
	})
	e.addInbox(t)
	e.scriptToMerge()
	return e, sf
}

func wantNoReviewOrMerge(t *testing.T, e *engEnv) {
	t.Helper()
	if n := roleCalls(e, model.RoleR1); n != 0 {
		t.Errorf("r1 runs = %d, want 0", n)
	}
	if n := countCreates(e, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
}

func TestTick_FailedNextToPassedCheckEndsInFixing(t *testing.T) {
	e, _ := secondCheckEnv(t, "failed")
	e.agent.Script(model.RoleExecutor, executorFix("hello 1\n"), executorFix("hello 2\n"))
	task := e.tickUntil(t, 10, model.TaskStateCI)
	heads := []string{storedChange(t, e, task.Key).HeadSHA}
	for i := 0; i < 15 && len(task.Flags) == 0; i++ {
		task = tickOnce(t, e)
		if h := storedChange(t, e, task.Key).HeadSHA; !slices.Contains(heads, h) {
			heads = append(heads, h)
		}
	}
	wantOwner(t, task, model.TaskStateFixing)
	if n := len(executorRuns(t, e, task.Key, model.RunPurposeCIFix)); n != 2 || len(heads) != 3 {
		t.Errorf("ci-fix runs = %d on heads %v, want 2 runs and 3 heads", n, heads)
	}
	for _, h := range heads {
		if n := len(rerunIntents(t, e, task.Key, h)); n != 1 {
			t.Errorf("rerun intents on %s = %d, want 1", h, n)
		}
	}
	wantNoReviewOrMerge(t, e)
}

func TestTick_FailedNextToPassedCheckRerunPasses(t *testing.T) {
	e, sf := secondCheckEnv(t, "failed")
	sf.clearOnRerun = true
	task := e.tickUntil(t, 15, model.TaskStateReview)
	head := storedChange(t, e, task.Key).HeadSHA
	if n := len(rerunIntents(t, e, task.Key, head)); n != 1 {
		t.Errorf("rerun intents = %d, want 1", n)
	}
	flakes, err := e.store.ListFlakes(t.Context(), task.Key)
	if err != nil || len(flakes) != 1 || flakes[0].TestID != "verify" || flakes[0].HeadSHA != head {
		t.Errorf("flakes = %+v, %v; want verify on %s", flakes, err, head)
	}
}

// wantCIWaitThenOwner checks that the task in ci stays there up to the end of
// the CI wait of its head and is flagged just after it.
func wantCIWaitThenOwner(t *testing.T, e *engEnv) {
	t.Helper()
	e.clock.Set(storedChange(t, e, e.key).CISince.Add(e.settings.Limits.CIWait))
	if task := tickOnce(t, e); task.State != model.TaskStateCI || len(task.Flags) != 0 {
		t.Fatalf("at exactly CIWait task = %s %v, want ci without flags", task.State, task.Flags)
	}
	if err := e.clock.Advance(1); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, tickOnce(t, e), model.TaskStateCI)
	if n := countCreates(e, model.IntentOperationRerunChecks); n != 0 {
		t.Errorf("rerun intents = %d, want 0", n)
	}
}

func TestTick_PendingNextToPassedCheckWaits(t *testing.T) {
	e, _ := secondCheckEnv(t, "running")
	e.tickUntil(t, 10, model.TaskStateCI)
	wantCIWaitThenOwner(t, e)
	wantNoReviewOrMerge(t, e)
}

func TestTick_PendingNextToPassedCheckOnBaseMergeWaits(t *testing.T) {
	e, sf := secondCheckEnv(t, "")
	task := e.tickUntil(t, 15, model.TaskStateMerge)
	pushBase(t, e, map[string]string{"other.txt": "other\n"})
	sf.set("running")
	if task = tickOnce(t, e); task.State != model.TaskStateCI || baseMerges(t, e, storedChange(t, e, task.Key)) != 1 {
		t.Fatalf("task = %s %v, want ci on a base merge", task.State, task.Flags)
	}
	states := len(e.rec.states)
	for range 4 {
		tickOnce(t, e)
	}
	if got := e.rec.states[states:]; len(got) != 0 {
		t.Errorf("states after the base merge = %v, want the task to stay in ci", got)
	}
	wantCIWaitThenOwner(t, e)
	if n := countCreates(e, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
}
