package daemon_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// restartEngine replaces the engine of e by a new one on the reopened store.
func restartEngine(t *testing.T, e *engEnv) {
	t.Helper()
	e.reopenStore(t)
	e.engine = e.newEngine(t, nil)
}

// oldRedHead runs a task to ci and reruns its red head once; after that the
// forge still returns the old red result.
func oldRedHead(t *testing.T) (*engEnv, *ciForge, model.Change) {
	t.Helper()
	e, cf, _ := revertEnv(t, nil)
	e.addInbox(t)
	e.scriptToMerge()
	task := e.tickUntil(t, 12, model.TaskStateCI)
	c := storedChange(t, e, task.Key)
	cf.set(c.HeadSHA, "red")
	cf.afterRerun = "old-red"
	tickOnce(t, e)
	return e, cf, c
}

// wantOneRerun checks that the task waits in ci after one rerun of head.
func wantOneRerun(t *testing.T, e *engEnv, task model.Task, head string) {
	t.Helper()
	if task.State != model.TaskStateCI || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want ci without flags", task.State, task.Flags)
	}
	if n := len(rerunIntents(t, e, e.key, head)); n != 1 {
		t.Errorf("rerun intents = %d, want 1", n)
	}
	if n := len(executorRuns(t, e, e.key, model.RunPurposeCIFix)); n != 0 {
		t.Errorf("ci-fix runs = %d, want 0", n)
	}
}

func TestTick_OldRedAfterRerunWaits(t *testing.T) {
	waiting := func(t *testing.T) (*engEnv, *ciForge, model.Change) {
		t.Helper()
		e, cf, c := oldRedHead(t)
		for range 3 {
			wantOneRerun(t, e, tickOnce(t, e), c.HeadSHA)
		}
		restartEngine(t, e)
		for range 2 {
			wantOneRerun(t, e, tickOnce(t, e), c.HeadSHA)
		}
		return e, cf, c
	}
	for _, tc := range []struct {
		name, state string
		want        model.TaskState
		flakes      int
	}{
		{"red of the newer run", "red", model.TaskStateFixing, 0},
		{"pass of the newer run", "green", model.TaskStateReview, 1},
		{"pass of the old run", "old-green", model.TaskStateReview, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, cf, c := waiting(t)
			cf.set(c.HeadSHA, tc.state)
			if task := tickOnce(t, e); task.State != tc.want || len(task.Flags) != 0 {
				t.Fatalf("task = %s %v, want %s", task.State, task.Flags, tc.want)
			}
			flakes, err := e.store.ListFlakes(t.Context(), e.key)
			if err != nil || len(flakes) != tc.flakes {
				t.Errorf("flakes = %+v, %v; want %d", flakes, err, tc.flakes)
			}
		})
	}
	t.Run("end of the CI wait", func(t *testing.T) {
		e, _, c := waiting(t)
		e.clock.Set(c.CISince.Add(e.settings.Limits.CIWait))
		wantOneRerun(t, e, tickOnce(t, e), c.HeadSHA)
		if err := e.clock.Advance(1); err != nil {
			t.Fatal(err)
		}
		wantOwner(t, tickOnce(t, e), model.TaskStateCI)
		if n := len(executorRuns(t, e, e.key, model.RunPurposeCIFix)); n != 0 {
			t.Errorf("ci-fix runs = %d, want 0", n)
		}
	})
}

func TestTick_OldRedInFixingIsNoCIFix(t *testing.T) {
	e, cf, _ := revertEnv(t, nil)
	e.addInbox(t)
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding("f1", ""))})
	e.scriptHappyPath()
	e.agent.Script(model.RoleExecutor, executorFix("hello fixed\n"))
	head := storedChange(t, e, e.tickUntil(t, 12, model.TaskStateCI).Key).HeadSHA
	cf.set(head, "red")
	cf.afterRerun = "green"
	tickOnce(t, e)
	task := e.tickUntil(t, 3, model.TaskStateFixing)
	if n := len(rerunIntents(t, e, task.Key, head)); n != 1 {
		t.Fatalf("rerun intents = %d, want 1", n)
	}
	cf.set(head, "old-red")
	if task = tickOnce(t, e); task.State != model.TaskStateCI {
		t.Fatalf("task = %s %v, want ci after the correction", task.State, task.Flags)
	}
	if n := len(executorRuns(t, e, task.Key, model.RunPurposeCIFix)); n != 0 {
		t.Errorf("ci-fix runs = %d, want 0", n)
	}
	if n := len(executorRuns(t, e, task.Key, model.RunPurposeCorrection)); n != 1 {
		t.Errorf("correction runs = %d, want 1", n)
	}
}

// refusedRerunForge refuses every rerun of checks.
type refusedRerunForge struct {
	ports.Forge
}

func (refusedRerunForge) RerunChecks(context.Context, ports.WriteMode, string) error {
	return fmt.Errorf("a commit status cannot be rerun: %w", ports.ErrNotApplied)
}

func TestTick_RefusedRerunGoesToFixing(t *testing.T) {
	e, cf, _ := revertEnv(t, func(_ *daemon.Settings, d *daemon.Deps) { d.Forge = refusedRerunForge{Forge: d.Forge} })
	e.addInbox(t)
	e.scriptToMerge()
	task := e.tickUntil(t, 12, model.TaskStateCI)
	head := storedChange(t, e, task.Key).HeadSHA
	cf.set(head, "red")
	if err := e.engine.Tick(t.Context()); !errors.Is(err, ports.ErrNotApplied) {
		t.Fatalf("tick error = %v, want the refusal", err)
	}
	ins := rerunIntents(t, e, task.Key, head)
	if len(ins) != 1 || ins[0].Status != model.IntentStatusFailed || ins[0].ErrorClass != "refused" {
		t.Fatalf("rerun intents = %+v, want one failed as refused", ins)
	}
	if task = tickOnce(t, e); task.State != model.TaskStateFixing || len(task.Flags) != 0 {
		t.Errorf("task = %s %v, want fixing", task.State, task.Flags)
	}
}

// wantRerunEvent checks that sha has one merge-ci-rerun event with run 1.
func wantRerunEvent(t *testing.T, e *engEnv, sha string) {
	t.Helper()
	evs := slices.DeleteFunc(globalEvents(t, e, "merge-ci-rerun"), func(ev model.Event) bool { return !slices.Equal(ev.Commits, []string{sha}) })
	if len(evs) != 1 || !maps.Equal(evs[0].Checks, map[string]uint64{"verify": 1}) {
		t.Errorf("merge-ci-rerun events of %s = %+v, want one with verify at run 1", sha, evs)
	}
}

func TestTick_OldRedMergeCommitWaits(t *testing.T) {
	change := func(t *testing.T) (*engEnv, *ciForge, string) {
		t.Helper()
		e, cf, _ := revertEnv(t, nil)
		before, sha := doneWithMerge(t, e)
		cf.set(sha, "red")
		cf.afterRerun = "old-red"
		for range 4 {
			mustTick(t, e.engine)
		}
		restartEngine(t, e)
		for range 2 {
			mustTick(t, e.engine)
		}
		if n := cf.rerunCount(sha); n != 1 {
			t.Errorf("reruns = %d, want 1", n)
		}
		wantRerunEvent(t, e, sha)
		if n := countCreates(e, model.IntentOperationRevert); n != 0 {
			t.Errorf("revert intents = %d, want 0", n)
		}
		if p := pauseSet(t, e); len(p) != 0 {
			t.Errorf("pause set = %v, want empty", p)
		}
		if got := getTask(t, e, before.Key); got.State != model.TaskStateDone || len(got.Flags) != 0 || !got.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("task = %s %v, want done without a change", got.State, got.Flags)
		}
		return e, cf, sha
	}
	t.Run("change, red of the newer run", func(t *testing.T) {
		e, cf, sha := change(t)
		cf.set(sha, "red")
		mustTick(t, e.engine)
		if n := len(revertChanges(t, e, e.key)); n != 1 {
			t.Errorf("revert changes = %d, want 1", n)
		}
		wantReadyOwner(t, getTask(t, e, e.key))
		if n := cf.rerunCount(sha); n != 1 {
			t.Errorf("reruns = %d, want 1", n)
		}
	})
	t.Run("change, end of the window", func(t *testing.T) {
		e, _, _ := change(t)
		calls, events := len(e.rec.eventStrings()), eventCount(t, e, e.key)
		pastWindow(e, *storedChange(t, e, e.key).MergedAt)
		for range 2 {
			mustTick(t, e.engine)
		}
		if got := getTask(t, e, e.key); got.State != model.TaskStateDone || len(got.Flags) != 0 {
			t.Errorf("task = %s %v, want done without flags", got.State, got.Flags)
		}
		if got := e.rec.eventStrings(); len(got) != calls || eventCount(t, e, e.key) != events {
			t.Errorf("writes after the window = %v, want none", got[calls:])
		}
	})
	t.Run("revert", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		s.next(t)
		s.wantMerged(t)
		sha := s.stored(t).MergeSHA
		s.ci.set(sha, "red")
		s.ci.afterRerun = "old-red"
		task, events := getTask(t, s.engEnv, s.key), eventCount(t, s.engEnv, s.key)
		for range 4 {
			s.next(t)
		}
		s.restartNow(t, nil)
		for range 2 {
			s.next(t)
		}
		if n := s.ci.rerunCount(sha); n != 1 {
			t.Errorf("reruns = %d, want 1", n)
		}
		wantRerunEvent(t, s.engEnv, sha)
		s.wantPaused(t, false)
		s.wantCommitEvents(t, "revert-merge-red", sha, 0)
		s.wantMerged(t) // with the one revert intent of the first merge
		if got := getTask(t, s.engEnv, s.key); !got.UpdatedAt.Equal(task.UpdatedAt) || eventCount(t, s.engEnv, s.key) != events {
			t.Errorf("task = %+v, want no write", got)
		}
		s.ci.set(sha, "red")
		s.next(t)
		s.wantPaused(t, true)
		s.wantCommitEvents(t, "revert-merge-red", sha, 1)
	})
}

func TestTick_OldRedRevertChangeWaits(t *testing.T) {
	waiting := func(t *testing.T) *revertStepEnv {
		t.Helper()
		s := newRevertStepEnv(t, nil)
		s.ci.set(s.rv.HeadSHA, "red")
		s.ci.afterRerun = "old-red"
		for range 4 {
			s.next(t)
		}
		s.restartNow(t, nil)
		s.next(t)
		s.wantOpen(t)
		if n := len(rerunIntents(t, s.engEnv, s.key, s.rv.HeadSHA)); n != 1 {
			t.Errorf("rerun intents = %d, want 1", n)
		}
		return s
	}
	t.Run("red of the newer run", func(t *testing.T) {
		s := waiting(t)
		s.ci.set(s.rv.HeadSHA, "red")
		s.next(t)
		s.wantLeft(t, false)
	})
	t.Run("end of the CI wait", func(t *testing.T) {
		s := waiting(t)
		s.clock.Set(s.stored(t).CISince.Add(s.settings.Limits.CIWait))
		mustTick(t, s.engine)
		s.wantOpen(t)
		if err := s.clock.Advance(time.Millisecond); err != nil {
			t.Fatal(err)
		}
		mustTick(t, s.engine)
		s.wantLeft(t, false)
		s.wantMergeIntents(t, 0)
	})
}

// A newer run proves the rerun at once, also when it is red already.
func TestRecover_NewerRedRunProvesRerun(t *testing.T) {
	r := flakeRecEnv(t, false)
	pending := r.pending(t)
	if len(pending) != 1 || pending[0].Operation != model.IntentOperationRerunChecks {
		t.Fatalf("pending intents = %+v, want one rerun-checks", pending)
	}
	if err := r.forge.RunChecks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if task := tickOnce(t, r.engEnv); task.State != model.TaskStateFixing {
		t.Errorf("task = %s %v, want fixing", task.State, task.Flags)
	}
	if st, _ := r.rs.outcome(pending[0].ID); st != model.IntentStatusSucceeded {
		t.Errorf("rerun-checks outcome = %q, want succeeded", st)
	}
}
