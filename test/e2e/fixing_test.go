package e2e

import (
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/adapters/sandbox/fake"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// scriptExits queues one sandbox run outcome per exit code for the inbox
// task. The local gate and forge-local CI both run verify through the
// sandbox, so they consume this one FIFO in run order.
func (e *env) scriptExits(codes ...int) {
	for _, c := range codes {
		e.host.ScriptRun(e.key, fake.RunStep{Outcome: ports.CellRunOutcome{ExitCode: c}})
	}
}

// rerunIntents returns the rerun-checks intents of the inbox task.
func (e *env) rerunIntents(t *testing.T) []model.Intent {
	t.Helper()
	ins, err := e.obs.ListIntents(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Intent
	for _, in := range ins {
		if in.Operation == model.IntentOperationRerunChecks {
			out = append(out, in)
		}
	}
	return out
}

// TestE2E_FixingCorrectionBatchReReviewToMerge: r1 requests changes with a
// blocking P1 finding, the Executor's correction batch publishes revision 2
// of the change, r1 re-reviews it with the prior finding in its brief and
// approves, and the corrected content is merged into the integration
// branch.
func TestE2E_FixingCorrectionBatchReReviewToMerge(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.scriptPlanAndRun()
	e.agent.Script(model.RoleR1, reviewerFinding("f1", ""), fakes.AgentStep{Result: []byte(reviewerApproveR1)})
	e.agent.Script(model.RoleExecutor, executorWrite("Fixed the greeting.", "hello world\n"))

	task := e.tickUntil(t, model.TaskStateDone)
	if len(task.Flags) != 0 || task.HitStop {
		t.Errorf("task flags %v hitStop %v, want none", task.Flags, task.HitStop)
	}
	if n := len(e.executorRuns(t, model.RunPurposeCorrection)); n != 1 {
		t.Errorf("correction runs = %d, want 1", n)
	}
	r1 := e.callsOf(model.RoleR1)
	if len(r1) != 2 {
		t.Fatalf("r1 calls = %d, want 2", len(r1))
	}
	var re struct {
		PriorFindings []struct {
			ID       string `json:"id"`
			Blocking bool   `json:"blocking"`
		} `json:"priorFindings"`
	}
	decodeBrief(t, r1[1].Brief, &re)
	if len(re.PriorFindings) != 1 || re.PriorFindings[0].ID != "f1" || !re.PriorFindings[0].Blocking {
		t.Errorf("re-review prior findings = %+v, want the blocking f1", re.PriorFindings)
	}

	tip := e.integrationTip(t)
	if got := runGit(t, e.git, e.bare, "show", tip+":hello.txt"); got != "hello world" {
		t.Errorf("hello.txt on the integration tip = %q, want the corrected %q", got, "hello world")
	}
	if c := e.change(t); c.Revision != 2 || c.MergeSHA != tip || c.Open {
		t.Errorf("stored change revision %d merge sha %q open %v, want revision 2 merged at %s",
			c.Revision, c.MergeSHA, c.Open, tip)
	}
}

// TestE2E_FixingRepeatedBlockingFindingNeedsOwner: after one correction
// batch, r1 repeats the blocking finding under a new id that continues the
// first one (priorId), so the fix loop guard sends the task to its owner
// instead of running a second correction batch.
func TestE2E_FixingRepeatedBlockingFindingNeedsOwner(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.scriptPlanAndRun()
	e.agent.Script(model.RoleR1, reviewerFinding("f1", ""), reviewerFinding("f2", "f1"))
	e.agent.Script(model.RoleExecutor, executorWrite("Fixed the greeting.", "hello world\n"))

	task := e.tickUntilNeedsOwner(t)
	if task.State != model.TaskStateReview || task.HitStop {
		t.Errorf("task = %s hitStop %v, want review with needs-owner", task.State, task.HitStop)
	}
	if !strings.Contains(e.logs.String(), "fix loop") {
		t.Errorf("logs do not name the fix loop:\n%s", e.logs.String())
	}
	for range 2 {
		e.tick(t)
	}
	if n := len(e.executorRuns(t, model.RunPurposeCorrection)); n != 1 {
		t.Errorf("correction runs = %d, want exactly 1", n)
	}
	if n := len(e.callsOf(model.RoleR1)); n != 2 {
		t.Errorf("r1 calls = %d, want 2", n)
	}
	if tip := e.integrationTip(t); tip != e.seed {
		t.Errorf("integration tip = %s, want the seed %s unchanged", tip, e.seed)
	}
}

// TestE2E_CIRedRerunGreenRecordsFlake: the local gate passes, forge-local
// CI goes red on the change head, the one automatic rerun passes, so the
// daemon records a flake of check verify at that head and the task runs on
// to its merge.
func TestE2E_CIRedRerunGreenRecordsFlake(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	e.scriptExits(0, 1, 0) // local gate, change CI, rerun

	task := e.tickUntil(t, model.TaskStateDone)
	if len(task.Flags) != 0 || task.HitStop {
		t.Errorf("task flags %v hitStop %v, want none", task.Flags, task.HitStop)
	}
	c := e.change(t)
	flakes, err := e.obs.ListFlakes(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	if len(flakes) != 1 || flakes[0].TestID != "verify" || flakes[0].HeadSHA != c.HeadSHA || flakes[0].ChangeID != c.ID {
		t.Errorf("flakes = %+v, want verify on %s at %s", flakes, c.ID, c.HeadSHA)
	}
	reruns := e.rerunIntents(t)
	if len(reruns) != 1 || reruns[0].Status != model.IntentStatusSucceeded || reruns[0].HeadSHA != c.HeadSHA || reruns[0].DryRun {
		t.Errorf("rerun-checks intents = %+v, want one succeeded live at %s", reruns, c.HeadSHA)
	}
	if n := len(e.executorRuns(t, model.RunPurposeCIFix)); n != 0 {
		t.Errorf("ci-fix runs = %d, want 0", n)
	}
}

// TestE2E_CIRedAfterRerunRunsCIFix: forge-local CI stays red on the rerun,
// so no flake is recorded and the task goes to fixing, where the Executor's
// CI-fix batch runs on the red head.
func TestE2E_CIRedAfterRerunRunsCIFix(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	e.scriptExits(0, 1, 1) // local gate, change CI, rerun

	e.tickUntil(t, model.TaskStateFixing)
	red := e.change(t)
	flakes, err := e.obs.ListFlakes(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	if len(flakes) != 0 {
		t.Errorf("flakes = %+v, want none", flakes)
	}
	if reruns := e.rerunIntents(t); len(reruns) != 1 || reruns[0].HeadSHA != red.HeadSHA {
		t.Errorf("rerun-checks intents = %+v, want one at %s", reruns, red.HeadSHA)
	}

	e.agent.Script(model.RoleExecutor, executorWrite("Fixed the check.", "hello fixed\n"))
	e.tick(t)
	runs := e.executorRuns(t, model.RunPurposeCIFix)
	if len(runs) != 1 || runs[0].HeadSHA != red.HeadSHA {
		t.Errorf("ci-fix runs = %+v, want one at %s", runs, red.HeadSHA)
	}
	if c := e.change(t); c.HeadSHA == red.HeadSHA {
		t.Errorf("stored change head = %s, want a new head after the ci-fix", c.HeadSHA)
	}
}
