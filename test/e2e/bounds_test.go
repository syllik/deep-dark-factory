package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// boundsExecutorComplete is a COMPLETE Executor result with no patch.
const boundsExecutorComplete = `{"schema":"ddf.executor.result/v1","verdict":"COMPLETE","summary":"Done.",` +
	`"verify":{"commands":["make verify"],"passed":true}}`

// boundsRunsOf returns the stored runs of role of the inbox task.
func (e *env) boundsRunsOf(t *testing.T, role model.Role) []model.Run {
	t.Helper()
	runs, err := e.obs.ListRuns(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Run
	for _, r := range runs {
		if r.Role == role {
			out = append(out, r)
		}
	}
	return out
}

// boundsRunCount counts every stored run of the inbox task, any role.
func (e *env) boundsRunCount(t *testing.T) int {
	t.Helper()
	runs, err := e.obs.ListRuns(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	return len(runs)
}

// boundsNeedsOwner fails unless task is in state flagged needs-owner only
// and a "task flagged" log line names reason.
func (e *env) boundsNeedsOwner(t *testing.T, task model.Task, state model.TaskState, reason string) {
	t.Helper()
	refusalWant(t, task, state, model.TaskFlagNeedsOwner)
	e.refusalLogged(t, "task flagged", reason)
}

// boundsPendingAttempt writes check attempt 2 of head as a running copy of
// attempt 1 with another run id: a forge-local CI attempt this daemon
// instance did not start and never finishes, so the verify check of head
// stays pending.
func (e *env) boundsPendingAttempt(t *testing.T, head string) {
	t.Helper()
	dir := filepath.Join(e.forgeRoot(), "checks", head)
	b, err := os.ReadFile(filepath.Join(dir, "1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["attempt"], m["runId"], m["status"] = 2, "bounds-pending", "running"
	delete(m, "finishedAt")
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	writeFileAtomic(t, filepath.Join(dir, "2.json"), out)
}

// TestE2E_BoundsExceededNeedsOwner drives one row of
// lifecycle.md#bounds per subtest past its default and asserts the task
// goes to needs-owner with the bound named in the logs, after exactly the
// runs, batches or wait the bound allows. Every subtest has its own env, so
// they run in parallel.
func TestE2E_BoundsExceededNeedsOwner(t *testing.T) {
	// A run timeout or an invalid result is retried once (Attempt 2), then
	// needs-owner. A timed-out run returns a valid result, which is
	// discarded.
	runRows := []struct {
		name  string
		role  model.Role
		state model.TaskState
		setup func(e *env)
		hook  agentHook
		err   string
	}{
		{"planner invalid result", model.RolePlanner, model.TaskStatePlanning, func(*env) {},
			agentHook{Raw: []byte("not a result")}, "invalid result"},
		{"planner run timeout", model.RolePlanner, model.TaskStatePlanning, func(*env) {},
			agentHook{Advance: 30*time.Minute + time.Second, Raw: []byte(plannerReady)}, "run timeout"},
		{"executor invalid result", model.RoleExecutor, model.TaskStateRunning, boundsScriptPlan,
			agentHook{Raw: []byte("not a result")}, "invalid result"},
		{"executor run timeout", model.RoleExecutor, model.TaskStateRunning, boundsScriptPlan,
			agentHook{Advance: 3*time.Hour + time.Second, Raw: []byte(boundsExecutorComplete)}, "run timeout"},
		{"reviewer invalid result", model.RoleR1, model.TaskStateReview, (*env).scriptPlanAndRun,
			agentHook{Raw: []byte("not a result")}, "invalid result"},
		{"reviewer run timeout", model.RoleR1, model.TaskStateReview, (*env).scriptPlanAndRun,
			agentHook{Advance: time.Hour + time.Second, Raw: []byte(reviewerApproveR1)}, "run timeout"},
	}
	for _, row := range runRows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, "merge-integration", "merge-integration")
			e.addInbox(t)
			row.setup(e)
			e.hooks.on(row.role, row.hook, row.hook)

			task := e.tickUntilNeedsOwner(t)
			e.boundsNeedsOwner(t, task, row.state, "bound exceeded: "+string(row.role)+" invalid-result retries (1)")
			e.refusalLogged(t, "retrying", "attempt=1")
			for range 2 {
				e.tick(t)
			}
			runs := e.boundsRunsOf(t, row.role)
			if len(runs) != 2 {
				t.Fatalf("%s runs = %d, want 2 (one retry)", row.role, len(runs))
			}
			for i, r := range runs {
				if r.Attempt != i+1 || r.Status != model.RunStatusFailed || r.Error != row.err {
					t.Errorf("%s run %d = attempt %d %s %q, want attempt %d failed %q",
						row.role, i, r.Attempt, r.Status, r.Error, i+1, row.err)
				}
			}
		})
	}

	t.Run("ci wait for one head", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, "merge-integration", "merge-integration")
		e.addInbox(t)
		e.script()
		e.tickUntil(t, model.TaskStateCI)
		head := e.change(t).HeadSHA
		e.boundsPendingAttempt(t, head)

		// The first tick finishes attempt 1; attempt 2 stays pending. Elapsed
		// equal to the 2 h wait is within it.
		refusalWant(t, e.refusalStep(t), model.TaskStateCI)
		if err := e.clock.Advance(2 * time.Hour); err != nil {
			t.Fatal(err)
		}
		refusalWant(t, e.refusalStep(t), model.TaskStateCI)
		if err := e.clock.Advance(time.Second); err != nil {
			t.Fatal(err)
		}
		e.boundsNeedsOwner(t, e.refusalStep(t), model.TaskStateCI, "bound exceeded: ci wait for one head (2h0m0s)")
		if c := e.change(t); c.HeadSHA != head {
			t.Errorf("stored change head = %s, want %s", c.HeadSHA, head)
		}
		if n := len(e.callsOf(model.RoleR1)); n != 0 {
			t.Errorf("r1 calls = %d, want 0", n)
		}
	})

	t.Run("ci-fix attempts per revision", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, "merge-integration", "merge-integration")
		e.addInbox(t)
		e.scriptPlanAndRun()
		e.agent.Script(model.RoleExecutor,
			executorWrite("Fixed the check.", "hello fix 1\n"), executorWrite("Fixed the check again.", "hello fix 2\n"))
		// Per head: local gate, change CI, rerun; the head stays red.
		e.scriptExits(0, 1, 1, 0, 1, 1, 0, 1, 1)

		for range 3 {
			e.tickUntil(t, model.TaskStateFixing)
		}
		task := e.tickUntilNeedsOwner(t)
		e.boundsNeedsOwner(t, task, model.TaskStateFixing, "bound exceeded: ci-fix attempts per revision (2)")
		e.tick(t)
		runs := e.executorRuns(t, model.RunPurposeCIFix)
		if len(runs) != 2 {
			t.Fatalf("ci-fix runs = %d, want exactly 2", len(runs))
		}
		for _, r := range runs {
			if r.Revision == nil || *r.Revision != 1 {
				t.Errorf("ci-fix run %s revision = %v, want 1", r.ID, r.Revision)
			}
		}
		if runs[0].HeadSHA == runs[1].HeadSHA {
			t.Errorf("ci-fix runs share head %s, want one per red head", runs[0].HeadSHA)
		}
		if c := e.change(t); c.Revision != 1 {
			t.Errorf("stored change revision = %d, want 1 (a ci-fix keeps the revision)", c.Revision)
		}
		if n := len(e.rerunIntents(t)); n != 3 {
			t.Errorf("rerun-checks intents = %d, want 3 (one per red head)", n)
		}
	})

	t.Run("correction batches per change", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, "merge-integration", "merge-integration")
		e.addInbox(t)
		e.scriptPlanAndRun()
		e.agent.Script(model.RoleR1,
			reviewerFinding("f1", ""), reviewerFinding("f2", ""), reviewerFinding("f3", ""), reviewerFinding("f4", ""))
		e.agent.Script(model.RoleExecutor,
			executorWrite("Fix 1.", "hello 1\n"), executorWrite("Fix 2.", "hello 2\n"), executorWrite("Fix 3.", "hello 3\n"))

		for range 4 {
			e.tickUntil(t, model.TaskStateFixing)
		}
		task := e.tickUntilNeedsOwner(t)
		e.boundsNeedsOwner(t, task, model.TaskStateFixing, "bound exceeded: correction batches per change (3)")
		e.tick(t)
		if n := len(e.executorRuns(t, model.RunPurposeCorrection)); n != 3 {
			t.Errorf("correction runs = %d, want exactly 3", n)
		}
		if n := len(e.callsOf(model.RoleR1)); n != 4 {
			t.Errorf("r1 calls = %d, want 4", n)
		}
		if c := e.change(t); c.Revision != 4 || !c.Open || c.MergeSHA != "" {
			t.Errorf("stored change revision %d open %v merge %q, want open revision 4", c.Revision, c.Open, c.MergeSHA)
		}
	})

	t.Run("sync batches per change", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, "merge-integration", "merge-integration")
		e.addInbox(t)
		e.script()
		approve := fakes.AgentStep{Result: []byte(reviewerApproveR1)}
		e.agent.Script(model.RoleR1, approve, approve)
		e.agent.Script(model.RoleExecutor,
			executorWrite("Resolved conflict 1.", "resolved 1\n"), executorWrite("Resolved conflict 2.", "resolved 2\n"))

		e.tickUntil(t, model.TaskStateMerge)
		// Each base push rewrites hello.txt, so merging the base conflicts.
		for _, content := range []string{"base 1\n", "base 2\n"} {
			e.pushCommit(t, branch, "hello.txt", content)
			e.tickUntil(t, model.TaskStateMerge)
		}
		old := e.change(t)
		e.pushCommit(t, branch, "hello.txt", "base 3\n")

		task := e.tickUntilNeedsOwner(t)
		e.boundsNeedsOwner(t, task, model.TaskStateMerge, "bound exceeded: sync batches per change (2)")
		e.tick(t)
		if n := len(e.executorRuns(t, model.RunPurposeSync)); n != 2 {
			t.Errorf("sync runs = %d, want exactly 2", n)
		}
		if n := len(e.callsOf(model.RoleR1)); n != 3 {
			t.Errorf("r1 calls = %d, want 3", n)
		}
		if c := e.change(t); c.HeadSHA != old.HeadSHA || c.Revision != 3 || !c.Open {
			t.Errorf("stored change head %s revision %d open %v, want open %s at revision 3", c.HeadSHA, c.Revision, c.Open, old.HeadSHA)
		}
		if tip := e.syncRemoteTip(t, old.Branch); tip != old.HeadSHA {
			t.Errorf("remote %s tip = %s, want the unchanged head %s", old.Branch, tip, old.HeadSHA)
		}
	})

	t.Run("agent runs per task", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, "merge-integration", "merge-integration", withProjects("maxRunsPerTask: 12", "maxRunsPerTask: 3"))
		e.addInbox(t)
		e.scriptPlanAndRun()
		e.agent.Script(model.RoleR1, reviewerFinding("f1", ""))

		task := e.tickUntilNeedsOwner(t)
		e.boundsNeedsOwner(t, task, model.TaskStateFixing, "bound exceeded: agent runs per task (3)")
		e.tick(t)
		if n := e.boundsRunCount(t); n != 3 {
			t.Errorf("stored runs = %d, want exactly 3 (maxRunsPerTask)", n)
		}
		if n := len(e.executorRuns(t, model.RunPurposeCorrection)); n != 0 {
			t.Errorf("correction runs = %d, want 0", n)
		}
	})
}

// boundsScriptPlan queues a READY plan.
func boundsScriptPlan(e *env) {
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
}
