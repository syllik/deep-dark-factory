package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/sandbox/fake"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// revertEventMergeCIRerun is the global event type the engine appends for
// the one automatic rerun of the integration CI on a DDF merge commit.
const revertEventMergeCIRerun = "merge-ci-rerun"

// revertScriptExits queues one sandbox run outcome per exit code for the
// task of key: local gate, change CI, merge-commit CI, rerun, in run order.
func (e *env) revertScriptExits(key model.TaskKey, codes ...int) {
	for _, c := range codes {
		e.host.ScriptRun(key, fake.RunStep{Outcome: ports.CellRunOutcome{ExitCode: c}})
	}
}

// revertAddInbox writes the n-th task file into forge-local's inbox; it
// becomes forge-local task n when the tasks are ingested in order.
func (e *env) revertAddInbox(t *testing.T, n int) {
	t.Helper()
	name := "000" + formatInt(n) + "-hello.task.md"
	body := "# Add hello " + formatInt(n) + "\n\nPlease add hello.txt.\n"
	if err := os.WriteFile(filepath.Join(e.forgeRoot(), "inbox", name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// revertTickUntil ticks at most maxTicks times until the task of key
// satisfies done.
func (e *env) revertTickUntil(t *testing.T, key model.TaskKey, want string, done func(model.Task) bool) model.Task {
	t.Helper()
	var last model.Task
	for range maxTicks {
		e.tick(t)
		task, found := e.taskOf(t, key)
		if !found {
			continue
		}
		last = task
		if done(task) {
			return task
		}
	}
	t.Fatalf("after %d ticks task %s is %q %v, want %s", maxTicks, key, last.State, last.Flags, want)
	return last
}

// revertNeedsOwner reports whether task is flagged needs-owner.
func revertNeedsOwner(task model.Task) bool {
	return slices.Contains(task.Flags, model.TaskFlagNeedsOwner)
}

// revertChanges splits the stored changes of key into the merged change
// and the revert changes.
func (e *env) revertChanges(t *testing.T, key model.TaskKey) (merged model.Change, reverts []model.Change) {
	t.Helper()
	changes, err := e.obs.ListChanges(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		switch c.Kind {
		case model.ChangeKindChange:
			merged = c
		case model.ChangeKindRevert:
			reverts = append(reverts, c)
		}
	}
	if merged.MergeSHA == "" {
		t.Fatalf("stored changes of %s = %+v, want one merged change", key, changes)
	}
	return merged, reverts
}

// revertReruns counts the merge-commit CI rerun events of sha.
func (e *env) revertReruns(t *testing.T, sha string) int {
	t.Helper()
	events, err := e.obs.ListEvents(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Type == revertEventMergeCIRerun && slices.Equal(ev.Commits, []string{sha}) {
			n++
		}
	}
	return n
}

// TestE2E_RevertRedMergeCommitAfterRerun: the change merges at autonomy
// merge-integration, the integration CI is red on the merge commit and
// stays red on its one rerun, so DDF opens a revert change that undoes the
// merge (waiting for a human merge), reopens the forge task and moves the
// task to ready with needs-owner, without a global pause.
func TestE2E_RevertRedMergeCommitAfterRerun(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	e.scriptExits(0, 0, 1, 1) // local gate, change CI, merge-commit CI, rerun

	task := e.tickUntilNeedsOwner(t)
	if task.State != model.TaskStateReady {
		t.Errorf("task = %s %v, want ready with needs-owner", task.State, task.Flags)
	}
	merged, reverts := e.revertChanges(t, e.key)
	if n := e.revertReruns(t, merged.MergeSHA); n != 1 {
		t.Errorf("merge-commit reruns of %s = %d, want 1", merged.MergeSHA, n)
	}
	if len(reverts) != 1 {
		t.Fatalf("revert changes = %+v, want one", reverts)
	}
	rv := reverts[0]
	if !rv.Open || rv.MergeSHA != "" || rv.BaseBranch != branch {
		t.Errorf("revert change = %+v, want open and unmerged on %s", rv, branch)
	}

	// The revert waits for a human merge: the integration tip is still the
	// merge commit, and the revert head undoes it back to the seed tree.
	tip := e.integrationTip(t)
	if tip != merged.MergeSHA {
		t.Errorf("integration tip = %s, want the merge commit %s", tip, merged.MergeSHA)
	}
	if got := runGit(t, e.git, e.bare, "rev-parse", "refs/heads/"+rv.Branch); got != rv.HeadSHA {
		t.Errorf("revert branch %s tip = %s, want the stored head %s", rv.Branch, got, rv.HeadSHA)
	}
	if parent := runGit(t, e.git, e.bare, "rev-parse", rv.HeadSHA+"^1"); parent != tip {
		t.Errorf("revert head parent = %s, want the merge commit %s", parent, tip)
	}
	if files := runGit(t, e.git, e.bare, "ls-tree", "--name-only", rv.HeadSHA); files != "README" {
		t.Errorf("revert head files = %q, want only README (hello.txt removed)", files)
	}
	seedTree := runGit(t, e.git, e.bare, "rev-parse", e.seed+"^{tree}")
	if got := runGit(t, e.git, e.bare, "rev-parse", rv.HeadSHA+"^{tree}"); got != seedTree {
		t.Errorf("revert head tree = %s, want the pre-merge tree %s", got, seedTree)
	}

	reasons, err := e.obs.ListPauseReasons(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(reasons) != 0 {
		t.Errorf("pause reasons = %+v, want none after the first red", reasons)
	}
	if ft, found := e.forgeTaskFile(t, 1); !found || ft.State != "open" {
		t.Errorf("forge task 1 = %+v found %v, want reopened", ft, found)
	}

	// Later ticks open no second revert and no second rerun.
	for range 2 {
		e.tick(t)
	}
	if _, reverts := e.revertChanges(t, e.key); len(reverts) != 1 {
		t.Errorf("revert changes after more ticks = %d, want 1", len(reverts))
	}
	if n := e.revertReruns(t, merged.MergeSHA); n != 1 {
		t.Errorf("merge-commit reruns after more ticks = %d, want 1", n)
	}
}

// TestE2E_SecondRedWithin24hPausesRevertRed: task 1 is reverted after a
// red merge commit; two hours later on the fake clock task 2 merges and
// its merge commit is red after the rerun too. That second DDF-attributed
// red within 24 h sets the global pause revert-red (stored before the
// second revert opens), and while paused the daemon takes in no new task.
func TestE2E_SecondRedWithin24hPausesRevertRed(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	e.scriptExits(0, 0, 1, 1) // local gate, change CI, merge-commit CI, rerun
	e.tickUntilNeedsOwner(t)
	if _, reverts := e.revertChanges(t, e.key); len(reverts) != 1 {
		t.Fatalf("task 1 revert changes = %d, want 1", len(reverts))
	}

	if err := e.clock.Advance(2 * time.Hour); err != nil {
		t.Fatal(err)
	}
	key2 := forgeTaskKey(t, 2)
	e.revertAddInbox(t, 2)
	// hello.txt is still on the integration branch (the revert waits for a
	// human merge), so task 2 writes other content to make a real change.
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	e.agent.Script(model.RoleExecutor, executorWrite("Changed hello.txt.", "hello 2\n"))
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveR1)})
	e.revertScriptExits(key2, 0, 0, 1, 1)
	task2 := e.revertTickUntil(t, key2, "needs-owner", revertNeedsOwner)
	if task2.State != model.TaskStateReady {
		t.Errorf("task 2 = %s %v, want ready with needs-owner", task2.State, task2.Flags)
	}
	merged2, reverts2 := e.revertChanges(t, key2)
	if len(reverts2) != 1 {
		t.Errorf("task 2 revert changes = %+v, want one", reverts2)
	}
	if n := e.revertReruns(t, merged2.MergeSHA); n != 1 {
		t.Errorf("task 2 merge-commit reruns = %d, want 1", n)
	}

	reasons, err := e.obs.ListPauseReasons(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(reasons) != 1 || reasons[0].Reason != model.PauseReasonRevertRed ||
		!strings.Contains(reasons[0].Detail, merged2.MergeSHA) {
		t.Fatalf("pause reasons = %+v, want revert-red for %s", reasons, merged2.MergeSHA)
	}

	// While paused, a new inbox task is not even ingested, and the paused
	// tasks do not move.
	e.revertAddInbox(t, 3)
	for range 3 {
		e.tick(t)
	}
	if _, found := e.taskOf(t, forgeTaskKey(t, 3)); found {
		t.Error("task 3 was taken in while paused")
	}
	if _, found := e.forgeTaskFile(t, 3); found {
		t.Error("task 3 was ingested by forge-local while paused")
	}
	for _, k := range []model.TaskKey{e.key, key2} {
		if task, _ := e.taskOf(t, k); task.State != model.TaskStateReady || !revertNeedsOwner(task) {
			t.Errorf("task %s = %s %v while paused, want ready with needs-owner", k, task.State, task.Flags)
		}
	}
	if !strings.Contains(e.logs.String(), "tick skipped: global pause") {
		t.Errorf("logs do not show a paused tick:\n%s", e.logs.String())
	}
}

// TestE2E_RevertedTaskRunsAgain (#168): change 1 is merged, stays red after
// its rerun and is reverted. After the revert is merged, an owner answer runs
// the task again: across a daemon restart it publishes a second change on its
// own branch, which is merged and closes the task.
func TestE2E_RevertedTaskRunsAgain(t *testing.T) {
	const body = "Greet the world instead."
	e := newEnv(t, "merge-integration", "merge-integration")
	advance := func() {
		t.Helper()
		if err := e.clock.Advance(time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	e.addInbox(t)
	e.script()
	e.scriptExits(0, 0, 1, 1) // local gate, change CI, merge-commit CI, rerun
	e.tickUntil(t, model.TaskStateDone)
	advance()
	e.tickUntilNeedsOwner(t)
	first, reverts := e.revertChanges(t, e.key)
	if len(reverts) != 1 {
		t.Fatalf("revert changes = %+v, want one", reverts)
	}
	qs := e.refusalQuestions(t)
	if len(qs) != 1 || qs[0].Category != "reverted" || qs[0].AnsweredAt != nil || !qs[0].AskedAt.Equal(reverts[0].CreatedAt) {
		t.Fatalf("questions = %+v, want one open reverted question", qs)
	}

	// The answer comes before the merge of the revert and waits for it.
	advance()
	e.writeAnswer(t, 1, "owner-answer-1", body, e.clock.Now())
	refusalWant(t, e.refusalStep(t), model.TaskStateReady, model.TaskFlagNeedsOwner)
	revertSHA := e.mergeOnForge(t, reverts[0])
	e.scriptExits(0) // CI of the merged revert
	advance()
	refusalWant(t, e.refusalStep(t), model.TaskStateReady)
	if qs := e.refusalQuestions(t); len(qs) != 1 || qs[0].Answer != body {
		t.Fatalf("questions = %+v, want the one question answered", qs)
	}

	// The daemon restarts between the answer and the second publish.
	e.reopen(t)
	advance()
	e.agent.Script(model.RoleExecutor, executorWrite("Added hello.txt.", "hello world\n"))
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveR1)})
	task := e.tickUntil(t, model.TaskStateDone)
	if len(task.Flags) != 0 {
		t.Errorf("task flags = %v, want none", task.Flags)
	}

	changes, err := e.obs.ListChanges(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	var own []model.Change
	for _, c := range changes {
		if c.Kind == model.ChangeKindChange {
			own = append(own, c)
		} else if c.MergeSHA != revertSHA || c.Open {
			t.Errorf("stored revert = %+v, want merged as %s", c, revertSHA)
		}
	}
	name := "ddf/task-" + string(e.key)[:12]
	if len(own) != 2 || own[0].ID != first.ID || own[0].Branch != name || own[1].Branch != name+"-2" ||
		own[0].MergeSHA != first.MergeSHA || own[1].MergeSHA == "" || own[1].MergeSHA == own[0].MergeSHA {
		t.Fatalf("stored changes = %+v, want two merged on %s and %s-2", own, name, name)
	}
	tip := e.integrationTip(t)
	if tip != own[1].MergeSHA {
		t.Errorf("integration tip = %s, want the second merge %s", tip, own[1].MergeSHA)
	}
	if got := runGit(t, e.git, e.bare, "show", tip+":hello.txt"); got != "hello world" {
		t.Errorf("hello.txt on the integration tip = %q, want the second run's", got)
	}
	calls := e.callsOf(model.RoleExecutor)
	var br ownerAnswerBrief
	decodeBrief(t, calls[len(calls)-1].Brief, &br)
	if len(calls) != 2 || len(br.OwnerAnswers) != 1 || br.OwnerAnswers[0].Question != qs[0].Text || br.OwnerAnswers[0].Answer != body {
		t.Errorf("executor calls = %d, last ownerAnswers = %+v; want 2 and the answered question", len(calls), br.OwnerAnswers)
	}
	if ft, found := e.forgeTaskFile(t, 1); !found || ft.State != "closed" {
		t.Errorf("forge task 1 = %+v found %v, want closed", ft, found)
	}
	e.recoveryNoPendingIntents(t)
}
