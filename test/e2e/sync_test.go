package e2e

import (
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// syncPlannerStandard is a READY plan with risk proposal standard, so both
// r1 and r2 are required reviewers (spec §6.2).
const syncPlannerStandard = `{"schema":"ddf.planner.result/v1","verdict":"READY","spec":"Change line six of README.",` +
	`"acceptance":["README line six changed"],"riskProposal":"standard","zones":["greetings"]}`

// syncReadme is a ten-line README; syncReadmeLines returns it with line n
// (1-based) replaced by repl when n > 0.
func syncReadmeLines(n int, repl string) string {
	lines := []string{"one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten"}
	if n > 0 {
		lines[n-1] = repl
	}
	return strings.Join(lines, "\n") + "\n"
}

// syncRemoteTip is the tip of branch ref on the bare remote.
func (e *env) syncRemoteTip(t *testing.T, ref string) string {
	t.Helper()
	return runGit(t, e.git, e.bare, "rev-parse", "--verify", "refs/heads/"+ref+"^{commit}")
}

// syncParents returns the parents of commit sha on the bare remote.
func (e *env) syncParents(t *testing.T, sha string) []string {
	t.Helper()
	return strings.Fields(runGit(t, e.git, e.bare, "rev-list", "--parents", "-n", "1", sha))[1:]
}

// TestE2E_SyncCleanBaseMergeToDone: the integration branch moves without a
// conflict while the reviewed change waits in merge, so the gate refuses
// the merge as behind base, the daemon merges the base into the change
// branch with a two-parent merge commit, the approval carries over to the
// merge head (same patch-id) and the change is merged.
func TestE2E_SyncCleanBaseMergeToDone(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()

	e.tickUntil(t, model.TaskStateMerge)
	old := e.change(t)
	base := e.pushCommit(t, branch, "base.txt", "base moved\n")

	task := e.tickUntil(t, model.TaskStateDone)
	if len(task.Flags) != 0 || task.HitStop {
		t.Errorf("task flags %v hitStop %v, want none", task.Flags, task.HitStop)
	}
	c := e.change(t)
	if c.HeadSHA == old.HeadSHA {
		t.Fatalf("stored change head = %s, want a base merge head", c.HeadSHA)
	}
	if got, want := e.syncParents(t, c.HeadSHA), []string{old.HeadSHA, base}; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("base merge %s parents = %v, want %v", c.HeadSHA, got, want)
	}
	if tip := e.syncRemoteTip(t, c.Branch); tip != c.HeadSHA {
		t.Errorf("remote %s tip = %s, want the base merge %s", c.Branch, tip, c.HeadSHA)
	}
	if n := len(e.executorRuns(t, model.RunPurposeSync)); n != 0 {
		t.Errorf("sync runs = %d, want 0", n)
	}
	if n := len(e.callsOf(model.RoleR1)); n != 1 {
		t.Errorf("r1 calls = %d, want 1 (approval carried over the base merge)", n)
	}
	tip := e.integrationTip(t)
	if c.MergeSHA != tip || c.Open {
		t.Errorf("stored change merge sha %q open %v, want merged at %s", c.MergeSHA, c.Open, tip)
	}
	if parent := runGit(t, e.git, e.bare, "rev-parse", tip+"^1"); parent != base {
		t.Errorf("integration tip first parent = %s, want the base push %s", parent, base)
	}
	for path, want := range map[string]string{"hello.txt": "hello", "base.txt": "base moved"} {
		if got := runGit(t, e.git, e.bare, "show", tip+":"+path); got != want {
			t.Errorf("%s on the integration tip = %q, want %q", path, got, want)
		}
	}
}

// TestE2E_SyncBaseMergeStalePatchIDReReviews: the base changes a README
// line inside the diff context of the change's hunk without conflicting,
// so the daemon's base merge changes the change's patch-id: the earlier
// approvals are stale and every required reviewer (r1 and r2 at risk
// standard) reviews the merge head again before the merge.
func TestE2E_SyncBaseMergeStalePatchIDReReviews(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.pushCommit(t, branch, "README", syncReadmeLines(0, ""))
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(syncPlannerStandard)})
	run := executorWrite("Changed line six.", "")
	run.Edits = []fakes.FileEdit{{Path: "README", Content: []byte(syncReadmeLines(6, "six changed"))}}
	e.agent.Script(model.RoleExecutor, run)
	approve1, approve2 := fakes.AgentStep{Result: []byte(reviewerApproveR1)}, fakes.AgentStep{Result: []byte(reviewerApproveR2)}
	e.agent.Script(model.RoleR1, approve1, approve1)
	e.agent.Script(model.RoleR2, approve2, approve2)

	e.tickUntil(t, model.TaskStateMerge)
	old := e.change(t)
	if n1, n2 := len(e.callsOf(model.RoleR1)), len(e.callsOf(model.RoleR2)); n1 != 1 || n2 != 1 {
		t.Fatalf("reviews before the sync: r1 %d r2 %d, want 1 each", n1, n2)
	}
	base := e.pushCommit(t, branch, "README", syncReadmeLines(3, "three on base"))

	task := e.tickUntil(t, model.TaskStateDone)
	if len(task.Flags) != 0 || task.HitStop {
		t.Errorf("task flags %v hitStop %v, want none", task.Flags, task.HitStop)
	}
	c := e.change(t)
	if got := e.syncParents(t, c.HeadSHA); len(got) != 2 || got[0] != old.HeadSHA || got[1] != base {
		t.Errorf("synced head %s parents = %v, want [%s %s]", c.HeadSHA, got, old.HeadSHA, base)
	}
	if c.PatchID == old.PatchID {
		t.Errorf("patch-id %s unchanged by the base merge, want a new one", c.PatchID)
	}
	if n := len(e.executorRuns(t, model.RunPurposeSync)); n != 0 {
		t.Errorf("sync runs = %d, want 0", n)
	}
	for _, role := range []model.Role{model.RoleR1, model.RoleR2} {
		calls := e.callsOf(role)
		if len(calls) != 2 {
			t.Errorf("%s calls = %d, want 2 (full re-review)", role, len(calls))
			continue
		}
		var br struct {
			Head string `json:"head"`
		}
		decodeBrief(t, calls[1].Brief, &br)
		if br.Head != c.HeadSHA {
			t.Errorf("%s re-review head = %s, want the synced head %s", role, br.Head, c.HeadSHA)
		}
	}
	tip := e.integrationTip(t)
	if c.MergeSHA != tip || c.Open {
		t.Errorf("stored change merge sha %q open %v, want merged at %s", c.MergeSHA, c.Open, tip)
	}
	if got, want := runGit(t, e.git, e.bare, "show", tip+":README"),
		strings.TrimSuffix(strings.Replace(syncReadmeLines(6, "six changed"), "three", "three on base", 1), "\n"); got != want {
		t.Errorf("README on the integration tip = %q, want %q", got, want)
	}
}

// TestE2E_SyncConflictBatchReReviewToDone: the base adds hello.txt with
// other content while the change waits in merge, so merging the base
// conflicts: the Executor's sync batch resolves the conflict on the
// daemon's merge commit, the new head goes through a full re-review and is
// merged.
func TestE2E_SyncConflictBatchReReviewToDone(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	e.agent.Script(model.RoleExecutor, executorWrite("Resolved the conflict with the base.", "hello\nbase hello\n"))
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveR1)})

	e.tickUntil(t, model.TaskStateMerge)
	old := e.change(t)
	base := e.pushCommit(t, branch, "hello.txt", "base hello\n")

	task := e.tickUntil(t, model.TaskStateDone)
	if len(task.Flags) != 0 || task.HitStop {
		t.Errorf("task flags %v hitStop %v, want none", task.Flags, task.HitStop)
	}
	runs := e.executorRuns(t, model.RunPurposeSync)
	if len(runs) != 1 || runs[0].HeadSHA != old.HeadSHA || runs[0].Status != model.RunStatusSucceeded {
		t.Errorf("sync runs = %+v, want one succeeded at %s", runs, old.HeadSHA)
	}
	if n := len(e.callsOf(model.RoleR1)); n != 2 {
		t.Errorf("r1 calls = %d, want 2 (full re-review after the sync batch)", n)
	}
	c := e.change(t)
	if c.HeadSHA == old.HeadSHA || c.Revision != 2 {
		t.Errorf("stored change head %s revision %d, want a new head at revision 2", c.HeadSHA, c.Revision)
	}
	if ok := runGit(t, e.git, e.bare, "merge-base", c.HeadSHA, base); ok != base {
		t.Errorf("merge base of the synced head and the base push = %s, want the base push %s", ok, base)
	}
	tip := e.integrationTip(t)
	if c.MergeSHA != tip || c.Open {
		t.Errorf("stored change merge sha %q open %v, want merged at %s", c.MergeSHA, c.Open, tip)
	}
	if got := runGit(t, e.git, e.bare, "show", tip+":hello.txt"); got != "hello\nbase hello" {
		t.Errorf("hello.txt on the integration tip = %q, want the resolved content", got)
	}
}

// TestE2E_SyncWorkflowChangeNeedsOwnerNoSyncBatch: the base changes the
// workflow path .ddf/project.yaml while the change is behind, so the
// daemon makes no forge call: needs-owner with the workflow reason, no
// sync batch runs and the change branch tip on the remote is unchanged.
func TestE2E_SyncWorkflowChangeNeedsOwnerNoSyncBatch(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()

	e.tickUntil(t, model.TaskStateMerge)
	old := e.change(t)
	base := e.pushCommit(t, branch, ".ddf/project.yaml", "version: ddf.project/v1\n")

	task := e.tickUntilNeedsOwner(t)
	if task.State != model.TaskStateMerge {
		t.Errorf("task state = %s, want merge with needs-owner", task.State)
	}
	if !strings.Contains(e.logs.String(), "base changed workflow files") {
		t.Errorf("logs do not name the workflow files:\n%s", e.logs.String())
	}
	for range 2 {
		e.tick(t)
	}
	if n := len(e.executorRuns(t, model.RunPurposeSync)); n != 0 {
		t.Errorf("sync runs = %d, want 0", n)
	}
	if tip := e.syncRemoteTip(t, old.Branch); tip != old.HeadSHA {
		t.Errorf("remote %s tip = %s, want the unchanged head %s", old.Branch, tip, old.HeadSHA)
	}
	if c := e.change(t); c.HeadSHA != old.HeadSHA || !c.Open || c.MergeSHA != "" {
		t.Errorf("stored change head %s open %v merge %q, want unchanged open %s", c.HeadSHA, c.Open, c.MergeSHA, old.HeadSHA)
	}
	if tip := e.integrationTip(t); tip != base {
		t.Errorf("integration tip = %s, want the base push %s", tip, base)
	}
}
