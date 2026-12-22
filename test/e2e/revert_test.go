package e2e

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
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

// revertEventLeft is the task event of a revert change the daemon leaves to
// a human; its Commits name the stored head of that change.
const revertEventLeft = "revert-left-to-owner"

// revertScriptExits queues one sandbox run outcome per exit code for the
// task of key: local gate, change CI, merge-commit CI, rerun, CI of the
// revert head and its rerun, in run order.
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

// revertCheckAttempt reads the first check attempt of head on forge-local.
func (e *env) revertCheckAttempt(t *testing.T, head string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.forgeRoot(), "checks", head, "1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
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

// revertAdvance moves the fake clock by a minute, so a commit never equals
// an earlier one with the same tree and parent.
func (e *env) revertAdvance(t *testing.T) {
	t.Helper()
	if err := e.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
}

// revertRecords is what the store holds about one task.
type revertRecords struct {
	Task      model.Task
	Changes   []model.Change
	Runs      []model.Run
	Reviews   []model.Review // of the revert change
	Intents   []model.Intent
	Events    []model.Event
	Global    []model.Event
	Questions []model.Question
}

// revertRecordsOf reads the records of the inbox task and of its revert
// change revertID.
func (e *env) revertRecordsOf(t *testing.T, revertID string) revertRecords {
	t.Helper()
	ctx := t.Context()
	var r revertRecords
	var errs [8]error
	r.Task, errs[0] = e.obs.GetTask(ctx, e.key)
	r.Changes, errs[1] = e.obs.ListChanges(ctx, e.key)
	r.Runs, errs[2] = e.obs.ListRuns(ctx, e.key)
	r.Reviews, errs[3] = e.obs.ListReviews(ctx, e.key, revertID)
	r.Intents, errs[4] = e.obs.ListIntents(ctx, e.key)
	r.Events, errs[5] = e.obs.ListEvents(ctx, e.key)
	r.Global, errs[6] = e.obs.ListEvents(ctx, "")
	r.Questions, errs[7] = e.obs.ListQuestions(ctx, e.key)
	if err := errors.Join(errs[:]...); err != nil {
		t.Fatal(err)
	}
	return r
}

// intentsOf returns the intents of op.
func (r revertRecords) intentsOf(op model.IntentOperation) []model.Intent {
	var out []model.Intent
	for _, in := range r.Intents {
		if in.Operation == op {
			out = append(out, in)
		}
	}
	return out
}

// revertLeft checks that the daemon left the open revert change rv of the
// task of key to a human, once, without a review of it.
func (e *env) revertLeft(t *testing.T, key model.TaskKey, rv model.Change) {
	t.Helper()
	events, err := e.obs.ListEvents(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	var left [][]string
	for _, ev := range events {
		if ev.Type == revertEventLeft {
			left = append(left, ev.Commits)
		}
	}
	if len(left) != 1 || !slices.Equal(left[0], []string{rv.HeadSHA}) {
		t.Fatalf("%s events name %v, want one for %s; logs:\n%s", revertEventLeft, left, rv.HeadSHA, e.logs.String())
	}
	if _, reverts := e.revertChanges(t, key); len(reverts) != 1 || !reverts[0].Open || reverts[0].MergeSHA != "" {
		t.Errorf("revert changes = %+v, want one open and unmerged", reverts)
	}
	if reviews, err := e.obs.ListReviews(t.Context(), key, rv.ID); err != nil || len(reviews) != 0 {
		t.Errorf("reviews of the revert = %+v, %v; want none on red checks", reviews, err)
	}
}

// revertMergedByDaemon runs the inbox task to its revert and through the
// daemon's own merge of that revert. It returns the reverted change and the
// revert change, both as stored after that merge.
func (e *env) revertMergedByDaemon(t *testing.T) (merged, rv model.Change) {
	t.Helper()
	e.addInbox(t)
	e.script()
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveR1)}) // review of the revert
	// Local gate, change CI, merge-commit CI, its rerun, CI of the revert
	// head, CI of the merge commit of the revert.
	e.scriptExits(0, 0, 1, 1, 0, 0)
	e.tickUntil(t, model.TaskStateDone)
	e.revertAdvance(t)

	// The tick that opens the revert also checks and reviews it.
	refusalWant(t, e.tickUntilNeedsOwner(t), model.TaskStateReady, model.TaskFlagNeedsOwner)
	merged, reverts := e.revertChanges(t, e.key)
	if len(reverts) != 1 {
		t.Fatalf("revert changes = %+v, want one", reverts)
	}
	rv = reverts[0]
	if !rv.Open || rv.MergeSHA != "" || rv.BaseBranch != branch {
		t.Fatalf("revert change = %+v, want open and unmerged on %s", rv, branch)
	}
	if tip := e.integrationTip(t); tip != merged.MergeSHA {
		t.Fatalf("integration tip = %s, want the merge commit %s", tip, merged.MergeSHA)
	}

	// The next tick merges it.
	e.revertAdvance(t)
	refusalWant(t, e.refusalStep(t), model.TaskStateReady, model.TaskFlagNeedsOwner)
	_, reverts = e.revertChanges(t, e.key)
	if len(reverts) != 1 || reverts[0].ID != rv.ID || reverts[0].HeadSHA != rv.HeadSHA || reverts[0].Open ||
		reverts[0].MergedAt == nil || reverts[0].MergeSHA == "" || reverts[0].MergeSHA != e.integrationTip(t) {
		t.Fatalf("revert changes = %+v, want %s merged at the integration tip; logs:\n%s", reverts, rv.ID, e.logs.String())
	}
	return merged, reverts[0]
}

// TestE2E_RevertRedMergeCommitAfterRerun: the change merges at autonomy
// merge-integration, the integration CI is red on the merge commit and
// stays red on its one rerun, so DDF opens a revert change that undoes the
// merge, reopens the forge task and moves the task to ready with
// needs-owner, without a global pause. The checks of the revert are green
// and R1 approves it, so the daemon merges it itself (#169); the task keeps
// waiting for the owner.
func TestE2E_RevertRedMergeCommitAfterRerun(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	merged, rv := e.revertMergedByDaemon(t)
	if n := e.revertReruns(t, merged.MergeSHA); n != 1 {
		t.Errorf("merge-commit reruns of %s = %d, want 1", merged.MergeSHA, n)
	}

	// The revert head and the new tip both sit on the reverted merge commit
	// and undo it back to the seed tree.
	seedTree := runGit(t, e.git, e.bare, "rev-parse", e.seed+"^{tree}")
	for what, sha := range map[string]string{"revert head": rv.HeadSHA, "integration tip": rv.MergeSHA} {
		if parent := runGit(t, e.git, e.bare, "rev-parse", sha+"^1"); parent != merged.MergeSHA {
			t.Errorf("%s parent = %s, want the merge commit %s", what, parent, merged.MergeSHA)
		}
		if files := runGit(t, e.git, e.bare, "ls-tree", "--name-only", sha); files != "README" {
			t.Errorf("%s files = %q, want only README (hello.txt removed)", what, files)
		}
		if got := runGit(t, e.git, e.bare, "rev-parse", sha+"^{tree}"); got != seedTree {
			t.Errorf("%s tree = %s, want the pre-merge tree %s", what, got, seedTree)
		}
	}

	// check holds right after the merge and after every later tick.
	check := func() revertRecords {
		t.Helper()
		r := e.revertRecordsOf(t, rv.ID)
		refusalWant(t, r.Task, model.TaskStateReady, model.TaskFlagNeedsOwner)
		if len(r.Reviews) != 1 || r.Reviews[0].Role != model.RoleR1 || r.Reviews[0].HeadSHA != rv.HeadSHA ||
			r.Reviews[0].Verdict != model.ReviewVerdictApprove {
			t.Errorf("reviews of the revert = %+v, want one r1 approval of %s", r.Reviews, rv.HeadSHA)
		}
		if r1, r2 := len(e.callsOf(model.RoleR1)), len(e.callsOf(model.RoleR2)); r1 != 2 || r2 != 0 {
			t.Errorf("r1 calls = %d, r2 calls = %d; want 2 (change and revert) and 0", r1, r2)
		}
		if n := len(e.callsOf(model.RoleExecutor)); n != 1 {
			t.Errorf("executor calls = %d, want 1", n)
		}
		merges := r.intentsOf(model.IntentOperationMerge)
		if len(merges) != 2 || merges[0].HeadSHA != merged.HeadSHA || merges[1].HeadSHA != rv.HeadSHA ||
			merges[1].Status != model.IntentStatusSucceeded || merges[1].NewSHA != rv.MergeSHA {
			t.Errorf("merge intents = %+v, want one per change, the revert's as %s", merges, rv.MergeSHA)
		}
		if n := len(r.intentsOf(model.IntentOperationRevert)); n != 1 {
			t.Errorf("revert intents = %d, want 1", n)
		}
		e.recoveryNoPendingIntents(t)
		if slices.ContainsFunc(r.Events, func(ev model.Event) bool { return ev.Type == revertEventLeft }) {
			t.Errorf("events = %+v, want no %s", r.Events, revertEventLeft)
		}
		if tip := e.integrationTip(t); tip != rv.MergeSHA {
			t.Errorf("integration tip = %s, want the merged revert %s", tip, rv.MergeSHA)
		}
		if ft, found := e.forgeTaskFile(t, 1); !found || ft.State != "open" {
			t.Errorf("forge task 1 = %+v found %v, want open", ft, found)
		}
		reasons, err := e.obs.ListPauseReasons(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(reasons) != 0 {
			t.Errorf("pause reasons = %+v, want none after the first red", reasons)
		}
		return r
	}
	want := check()

	// Later ticks read the green CI of the merged revert and change nothing:
	// no second revert, rerun, review or merge.
	for range 2 {
		e.revertAdvance(t)
		e.tick(t)
		if got := check(); !reflect.DeepEqual(got, want) {
			t.Errorf("records changed after the merge of the revert:\n got %+v\nwant %+v", got, want)
		}
	}
	if m := e.revertCheckAttempt(t, rv.MergeSHA); m["status"] != "passed" {
		t.Errorf("check of the merged revert = %v, want passed", m)
	}
}

// TestE2E_RevertMergedByDaemonThenAnswer (#169): the daemon merged the
// revert itself; an owner answer given after that runs the task again, and
// its second change is merged and closes it, without a human merge.
func TestE2E_RevertMergedByDaemonThenAnswer(t *testing.T) {
	const body = "Greet the world instead."
	e := newEnv(t, "merge-integration", "merge-integration")
	first, rv := e.revertMergedByDaemon(t)

	// Without an answer the merged revert starts nothing.
	e.revertAdvance(t)
	refusalWant(t, e.refusalStep(t), model.TaskStateReady, model.TaskFlagNeedsOwner)

	e.revertAdvance(t)
	e.writeAnswer(t, 1, "owner-answer-1", body, e.clock.Now())
	refusalWant(t, e.refusalStep(t), model.TaskStateReady)
	if qs := e.refusalQuestions(t); len(qs) != 1 || qs[0].Category != "reverted" || qs[0].Answer != body {
		t.Fatalf("questions = %+v, want the one reverted question answered", qs)
	}

	e.agent.Script(model.RoleExecutor, executorWrite("Added hello.txt.", "hello world\n"))
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveR1)})
	e.revertAdvance(t)
	if task := e.tickUntil(t, model.TaskStateDone); len(task.Flags) != 0 {
		t.Errorf("task flags = %v, want none", task.Flags)
	}

	r := e.revertRecordsOf(t, rv.ID)
	var own, reverts []model.Change
	for _, c := range r.Changes {
		if c.Kind == model.ChangeKindRevert {
			reverts = append(reverts, c)
		} else {
			own = append(own, c)
		}
	}
	if len(reverts) != 1 || reverts[0].MergeSHA != rv.MergeSHA {
		t.Errorf("stored reverts = %+v, want only the one merged as %s", reverts, rv.MergeSHA)
	}
	if len(own) != 2 || own[0].ID != first.ID || own[1].MergeSHA == "" || own[1].MergeSHA != e.integrationTip(t) {
		t.Fatalf("stored changes = %+v, want the second one merged at the integration tip", own)
	}
	if parent := runGit(t, e.git, e.bare, "rev-parse", own[1].MergeSHA+"^1"); parent != rv.MergeSHA {
		t.Errorf("parent of the second merge = %s, want the merged revert %s", parent, rv.MergeSHA)
	}
	if got := runGit(t, e.git, e.bare, "show", own[1].MergeSHA+":hello.txt"); got != "hello world" {
		t.Errorf("hello.txt on the integration tip = %q, want the second run's", got)
	}
	// All three merges are the daemon's own.
	if n := len(r.intentsOf(model.IntentOperationMerge)); n != 3 {
		t.Errorf("merge intents = %d, want 3", n)
	}
	if ft, found := e.forgeTaskFile(t, 1); !found || ft.State != "closed" {
		t.Errorf("forge task 1 = %+v found %v, want closed", ft, found)
	}
	e.recoveryNoPendingIntents(t)
}

// TestE2E_SecondRedWithin24hPausesRevertRed: task 1 is reverted after a
// red merge commit, and its revert, red too, is left to a human. Two hours
// later on the fake clock task 2 merges and its merge commit is red after
// the rerun too. That second DDF-attributed red within 24 h sets the global
// pause revert-red (stored before the second revert opens), and while paused
// the daemon takes in no new task and drives no revert.
func TestE2E_SecondRedWithin24hPausesRevertRed(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	// Local gate, change CI, merge-commit CI, rerun, CI of the revert head,
	// rerun.
	e.scriptExits(0, 0, 1, 1, 1, 1)
	e.tickUntilNeedsOwner(t)
	_, reverts := e.revertChanges(t, e.key)
	if len(reverts) != 1 {
		t.Fatalf("task 1 revert changes = %d, want 1", len(reverts))
	}
	e.tick(t) // the revert head is red after its rerun
	e.revertLeft(t, e.key, reverts[0])

	if err := e.clock.Advance(2 * time.Hour); err != nil {
		t.Fatal(err)
	}
	key2 := forgeTaskKey(t, 2)
	e.revertAddInbox(t, 2)
	// hello.txt is still on the integration branch (the red revert waits for
	// a human merge), so task 2 writes other content to make a real change.
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	e.agent.Script(model.RoleExecutor, executorWrite("Changed hello.txt.", "hello 2\n"))
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveR1)})
	e.revertScriptExits(key2, 0, 0, 1, 1, 1) // the last one is the revert head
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
	// The pause holds the second revert as well: it is neither reviewed nor
	// merged, and the first one still waits for a human.
	if _, reverts := e.revertChanges(t, key2); len(reverts) != 1 || !reverts[0].Open || reverts[0].MergeSHA != "" {
		t.Errorf("task 2 revert changes while paused = %+v, want one open", reverts)
	}
	e.revertLeft(t, e.key, reverts[0])
	if tip := e.integrationTip(t); tip != merged2.MergeSHA {
		t.Errorf("integration tip while paused = %s, want the merge of task 2 %s", tip, merged2.MergeSHA)
	}
	if !strings.Contains(e.logs.String(), "tick skipped: global pause") {
		t.Errorf("logs do not show a paused tick:\n%s", e.logs.String())
	}
}

// TestE2E_RevertedTaskRunsAgain (#168): change 1 is merged, stays red after
// its rerun and is reverted. The checks of the revert are red too, so a human
// merges it. After that merge an owner answer runs the task again: across a
// daemon restart it publishes a second change on its own branch, which is
// merged and closes the task.
func TestE2E_RevertedTaskRunsAgain(t *testing.T) {
	const body = "Greet the world instead."
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	// Local gate, change CI, merge-commit CI, rerun, CI of the revert head,
	// rerun.
	e.scriptExits(0, 0, 1, 1, 1, 1)
	e.tickUntil(t, model.TaskStateDone)
	e.revertAdvance(t)
	e.tickUntilNeedsOwner(t)
	first, reverts := e.revertChanges(t, e.key)
	if len(reverts) != 1 {
		t.Fatalf("revert changes = %+v, want one", reverts)
	}
	qs := e.refusalQuestions(t)
	if len(qs) != 1 || qs[0].Category != "reverted" || qs[0].AnsweredAt != nil || !qs[0].AskedAt.Equal(reverts[0].CreatedAt) {
		t.Fatalf("questions = %+v, want one open reverted question", qs)
	}

	// The answer comes before the merge of the revert and waits for it. The
	// same tick leaves the revert, red after its rerun, to a human.
	e.revertAdvance(t)
	e.writeAnswer(t, 1, "owner-answer-1", body, e.clock.Now())
	refusalWant(t, e.refusalStep(t), model.TaskStateReady, model.TaskFlagNeedsOwner)
	e.revertLeft(t, e.key, reverts[0])
	revertSHA := e.mergeOnForge(t, reverts[0])
	e.scriptExits(0) // CI of the merged revert
	e.revertAdvance(t)
	refusalWant(t, e.refusalStep(t), model.TaskStateReady)
	if qs := e.refusalQuestions(t); len(qs) != 1 || qs[0].Answer != body {
		t.Fatalf("questions = %+v, want the one question answered", qs)
	}

	// The daemon restarts between the answer and the second publish.
	e.reopen(t)
	e.revertAdvance(t)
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
