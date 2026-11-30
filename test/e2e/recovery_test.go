package e2e

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// recoveryCrash is the panic value a simulated crash raises: the daemon
// stops at that point with no deferred engine work after it, as a killed
// process would leave the store, the forge and the sandbox.
type recoveryCrash struct{}

// recoveryCrashWhen arms the clock trap on every Now call until cond holds;
// on the first Now call where it does, at runs and the call panics with
// recoveryCrash.
func (e *env) recoveryCrashWhen(cond func() bool, at func()) {
	var hook func()
	hook = func() {
		if cond() {
			if at != nil {
				at()
			}
			panic(recoveryCrash{})
		}
		e.trap.trap(1, hook)
	}
	e.trap.trap(1, hook)
}

// recoveryTickCrashes runs one tick and reports whether the armed crash
// stopped it; any other panic propagates.
func (e *env) recoveryTickCrashes(t *testing.T) (crashed bool) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(recoveryCrash); !ok {
				panic(r)
			}
			crashed = true
		}
	}()
	e.tick(t)
	return false
}

// recoveryTickUntilCrash ticks at most maxTicks times until the armed crash
// stops a tick.
func (e *env) recoveryTickUntilCrash(t *testing.T) {
	t.Helper()
	for range maxTicks {
		if e.recoveryTickCrashes(t) {
			return
		}
	}
	t.Fatalf("no crash after %d ticks", maxTicks)
}

// recoveryCount counts the regular .json files in forge-local subdirectory
// dir; a missing directory counts zero.
func (e *env) recoveryCount(t *testing.T, dir ...string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(append([]string{e.forgeRoot()}, dir...)...))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, en := range entries {
		if en.Type().IsRegular() && filepath.Ext(en.Name()) == ".json" {
			n++
		}
	}
	return n
}

// recoveryOpenChangeIntents returns the open-change intents of the inbox
// task.
func (e *env) recoveryOpenChangeIntents(t *testing.T) []model.Intent {
	t.Helper()
	ins, err := e.obs.ListIntents(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Intent
	for _, in := range ins {
		if in.Operation == model.IntentOperationOpenChange {
			out = append(out, in)
		}
	}
	return out
}

// recoveryNoPendingIntents fails the test when any intent is still pending.
func (e *env) recoveryNoPendingIntents(t *testing.T) {
	t.Helper()
	pending, err := e.obs.PendingIntents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Errorf("pending intents after recovery = %+v, want none", pending)
	}
}

// TestE2E_RestartMidRunRecovers: the daemon dies inside the initial
// Executor run, after the agent returned and before its outcome is
// recorded, with a sandbox cell of that run still live. Reopen and Recover
// kill the cell's container and discard the interrupted run (spec §4.5,
// §9); the next tick runs the Executor again within the run budget and the
// task is merged. A later restart tears down the done task's resources.
func TestE2E_RestartMidRunRecovers(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()

	// The fake agent runs no cell, so the crash point plants one labelled
	// with the run, as a sandboxed agent adapter holds while it runs.
	var runID, cellID string
	e.recoveryCrashWhen(func() bool { return len(e.callsOf(model.RoleExecutor)) == 1 }, func() {
		runID = e.callsOf(model.RoleExecutor)[0].RunID
		id, err := e.ports.Sandbox.CreateCell(context.Background(), ports.CellSpec{Key: e.key, RunID: runID})
		if err != nil {
			t.Errorf("create the run's cell: %v", err)
		}
		cellID = id
	})
	e.recoveryTickUntilCrash(t)

	runs := e.executorRuns(t, model.RunPurposeInitial)
	if len(runs) != 1 || runs[0].ID != runID || runs[0].Status != model.RunStatusRunning {
		t.Fatalf("executor runs at the crash = %+v, want run %s still running", runs, runID)
	}
	if live := e.host.Stats().Live; live != 1 {
		t.Fatalf("live cells at the crash = %d, want the run's cell", live)
	}

	e.reopen(t)

	runs = e.executorRuns(t, model.RunPurposeInitial)
	if len(runs) != 1 || runs[0].Status != model.RunStatusDiscarded || runs[0].FinishedAt == nil {
		t.Fatalf("executor runs after recovery = %+v, want the interrupted run discarded", runs)
	}
	if s := e.host.Stats(); s.Live != 0 || s.Killed < 1 {
		t.Errorf("cells after recovery = %+v, want the run's cell killed", s)
	}

	e.agent.Script(model.RoleExecutor, executorWrite("Added hello.txt.", "hello\n"))
	task := e.tickUntil(t, model.TaskStateDone)
	if len(task.Flags) != 0 || task.HitStop {
		t.Errorf("task flags %v hitStop %v, want none", task.Flags, task.HitStop)
	}
	runs = e.executorRuns(t, model.RunPurposeInitial)
	if len(runs) != 2 || runs[0].Status != model.RunStatusDiscarded || runs[1].Status != model.RunStatusSucceeded {
		t.Errorf("executor runs = %+v, want the discarded run and one succeeded retry", runs)
	}
	all, err := e.obs.ListRuns(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(all); n > 12 {
		t.Errorf("runs of the task = %d, want within maxRunsPerTask 12", n)
	}
	tip := e.integrationTip(t)
	if got := runGit(t, e.git, e.bare, "show", tip+":hello.txt"); got != "hello" {
		t.Errorf("hello.txt on the integration tip = %q, want %q", got, "hello")
	}

	// A restart with the task done destroys every resource of its key,
	// the interrupted run's cell included.
	e.reopen(t)
	res, err := e.ports.Sandbox.ListResources(t.Context(), ports.ResourceFilter{Key: e.key})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 0 {
		t.Errorf("resources of the done task = %+v, want none (cell %s destroyed)", res, cellID)
	}
	if task, _ := e.task(t); task.TeardownAt == nil {
		t.Errorf("task teardownAt not set after the restart")
	}
}

// TestE2E_RestartMidIntentNoDuplicateTaskOrChange (spec §14.1 probe 7):
// the daemon dies inside the open-change write, once before the forge call
// and once after it but before the intent's outcome is recorded. Reopen and
// Recover reconcile the pending intent from forge reads (failed not-applied
// before the write; succeeded, with the published change adopted into the
// store, after it), so no intent is left pending, and the ticks after the
// restart create no second task and no second change.
//
// The crash leaves the task in publishing. Its patch is never stored, so
// after the restart only the owner can decide (#146): the engine flags the
// task needs-owner instead of publishing again.
func TestE2E_RestartMidIntentNoDuplicateTaskOrChange(t *testing.T) {
	cases := []struct {
		name string
		// crash reports whether this Now call is the crash point.
		crash     func(t *testing.T, e *env) bool
		want      model.IntentStatus
		published bool
	}{{
		// The first Now call after the intent is committed is forge-local's
		// change record time, read before it writes the record.
		name: "before the forge write",
		crash: func(t *testing.T, e *env) bool {
			ins := e.recoveryOpenChangeIntents(t)
			return len(ins) == 1 && ins[0].Status == model.IntentStatusPending
		},
		want: model.IntentStatusFailed,
	}, {
		// The change record and its check attempt are written; the next
		// Now call is the intent's resolve time.
		name: "after the forge write",
		crash: func(t *testing.T, e *env) bool {
			if e.recoveryCount(t, "changes") == 0 {
				return false
			}
			entries, err := os.ReadDir(filepath.Join(e.forgeRoot(), "checks"))
			return err == nil && len(entries) > 0
		},
		want:      model.IntentStatusSucceeded,
		published: true,
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "merge-integration", "merge-integration")
			e.addInbox(t)
			e.script()
			e.recoveryCrashWhen(func() bool { return tc.crash(t, e) }, nil)
			e.recoveryTickUntilCrash(t)

			ins := e.recoveryOpenChangeIntents(t)
			if len(ins) != 1 || ins[0].Status != model.IntentStatusPending {
				t.Fatalf("open-change intents at the crash = %+v, want one pending", ins)
			}
			crashed := ins[0]
			wantChanges := 0
			if tc.published {
				wantChanges = 1
			}
			if n := e.recoveryCount(t, "changes"); n != wantChanges {
				t.Fatalf("forge-local change records at the crash = %d, want %d", n, wantChanges)
			}

			e.reopen(t)
			for range 3 {
				e.tick(t)
			}

			task, found := e.task(t)
			if !found || task.State != model.TaskStatePublishing || !slices.Contains(task.Flags, model.TaskFlagNeedsOwner) {
				t.Errorf("task after the restart = %s %v found %v, want publishing with needs-owner", task.State, task.Flags, found)
			}
			if !strings.Contains(e.logs.String(), "task in publishing without its patch") {
				t.Errorf("logs do not give the publishing reason:\n%s", e.logs.String())
			}

			e.recoveryNoPendingIntents(t)
			ins = e.recoveryOpenChangeIntents(t)
			if len(ins) != 1 || ins[0].ID != crashed.ID || ins[0].Status != tc.want {
				t.Fatalf("open-change intents = %+v, want only %s, resolved %s", ins, crashed.ID, tc.want)
			}
			tasks, err := e.obs.ListTasks(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(tasks) != 1 || tasks[0].Key != e.key {
				t.Errorf("stored tasks = %+v, want only %s", tasks, e.key)
			}
			if n := e.forgeTaskCount(t); n != 1 {
				t.Errorf("forge-local task records = %d, want 1", n)
			}
			if n := e.recoveryCount(t, "changes"); n != wantChanges {
				t.Errorf("forge-local change records = %d, want %d", n, wantChanges)
			}
			stored, err := e.obs.ListChanges(t.Context(), e.key)
			if err != nil {
				t.Fatal(err)
			}
			f := e.reopenForge(t)
			info, found, err := f.FindChangeByTaskKey(t.Context(), e.key)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.published {
				if found || len(stored) != 0 {
					t.Errorf("forge change %+v found %v, stored changes %+v; want none", info, found, stored)
				}
				return
			}
			if !found || !info.Open || ins[0].ObjectID != info.ID {
				t.Errorf("forge change = %+v found %v, want the open change %s of intent %s", info, found, ins[0].ObjectID, crashed.ID)
			}
			if len(stored) != 1 || stored[0].ID != info.ID || stored[0].HeadSHA != info.HeadSHA {
				t.Errorf("stored changes = %+v, want the adopted change %s at %s", stored, info.ID, info.HeadSHA)
			}
		})
	}
}
