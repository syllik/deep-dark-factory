package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy/gate"
	"github.com/syllik/deep-dark-factory/internal/core/policy/signature"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// refusalAtMerge opens a merge-integration env and ticks the inbox task to
// merge: reviewed by r1, its checks green, so the next tick's merge step
// evaluates the gate.
func refusalAtMerge(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	e.tickUntil(t, model.TaskStateMerge)
	return e
}

// refusalStep ticks once and returns the stored inbox task.
func (e *env) refusalStep(t *testing.T) model.Task {
	t.Helper()
	e.tick(t)
	task, found := e.task(t)
	if !found {
		t.Fatal("task not in the store")
	}
	return task
}

// refusalWant fails unless task is in state with exactly flags.
func refusalWant(t *testing.T, task model.Task, state model.TaskState, flags ...model.TaskFlag) {
	t.Helper()
	if task.State != state || !slices.Equal(task.Flags, flags) {
		t.Errorf("task = %s %v, want %s %v", task.State, task.Flags, state, flags)
	}
}

// refusalNoMerge fails unless the integration tip is tip and the stored
// change is open without a merge SHA.
func (e *env) refusalNoMerge(t *testing.T, tip string) {
	t.Helper()
	if got := e.integrationTip(t); got != tip {
		t.Errorf("integration tip = %s, want %s unchanged", got, tip)
	}
	if c := e.change(t); c.MergeSHA != "" || !c.Open {
		t.Errorf("stored change merge sha %q open %v, want open and not merged", c.MergeSHA, c.Open)
	}
}

// refusalLogged fails unless one daemon log line holds both msg and
// reason.
func (e *env) refusalLogged(t *testing.T, msg, reason string) {
	t.Helper()
	logs := e.logs.String()
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, msg) && strings.Contains(line, reason) {
			return
		}
	}
	t.Errorf("no log line with %q and %q:\n%s", msg, reason, logs)
}

// refusalPushHead pushes a commit DDF did not publish to the change branch,
// writing content to path, and moves the forge-local change record's head
// to it, as the forge follows a pushed branch. It returns the new head.
func (e *env) refusalPushHead(t *testing.T, path, content string) string {
	t.Helper()
	c := e.change(t)
	head := e.pushCommit(t, c.Branch, path, content)
	e.editChange(t, c.ID, func(m map[string]any) { m["headSha"] = head })
	return head
}

// refusalGreenChecks writes check attempt 1 of head as a copy of the
// passed attempt 1 of from, as forge-local CI finishing green on head.
func (e *env) refusalGreenChecks(t *testing.T, from, head string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.forgeRoot(), "checks", from, "1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["status"] != "passed" {
		t.Fatalf("check attempt %s/1 is %v, want passed", from, m["status"])
	}
	m["headSha"] = head
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.forgeRoot(), "checks", head)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileAtomic(t, filepath.Join(dir, "1.json"), out)
}

// refusalQuestions returns the stored questions of the inbox task.
func (e *env) refusalQuestions(t *testing.T) []model.Question {
	t.Helper()
	qs, err := e.obs.ListQuestions(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	return qs
}

// TestE2E_MergeRefusals drives one row of lifecycle.md#merge-refusals per
// subtest from a task in merge whose next tick would merge, and asserts the
// row's transition and that nothing was merged. Only the not-approved row
// writes the store, through the observer handle; every other row changes
// the forge-local files, the Git remote or the daemon's pause set.
func TestE2E_MergeRefusals(t *testing.T) {
	t.Run("behind base syncs", func(t *testing.T) {
		e := refusalAtMerge(t)
		old := e.change(t).HeadSHA
		base := e.pushCommit(t, branch, "other.txt", "other\n")

		task := e.refusalStep(t)
		refusalWant(t, task, model.TaskStateCI)
		e.refusalLogged(t, "merge refused; syncing with the base", "behind-base")
		e.refusalNoMerge(t, base)
		c := e.change(t)
		bms, err := e.obs.ListBaseMerges(t.Context(), e.key, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(bms) != 1 || bms[0].MergeSHA != c.HeadSHA || bms[0].ParentHeadSHA != old || bms[0].BaseSHA != base {
			t.Errorf("base merges = %+v, want one of %s onto %s as the new head %s", bms, old, base, c.HeadSHA)
		}
	})

	t.Run("checks missing goes to ci", func(t *testing.T) {
		e := refusalAtMerge(t)
		head := e.change(t).HeadSHA
		if err := os.Remove(filepath.Join(e.forgeRoot(), "checks", head, "1.json")); err != nil {
			t.Fatal(err)
		}

		refusalWant(t, e.refusalStep(t), model.TaskStateCI)
		e.refusalLogged(t, "merge refused", "checks-missing: verify")
		e.refusalNoMerge(t, e.seed)
	})

	t.Run("checks pending goes to ci", func(t *testing.T) {
		e := refusalAtMerge(t)
		e.editCheckAttempt(t, e.change(t).HeadSHA, 1, func(m map[string]any) {
			m["status"] = "running"
			delete(m, "finishedAt")
		})

		refusalWant(t, e.refusalStep(t), model.TaskStateCI)
		e.refusalLogged(t, "merge refused", "checks-pending: verify")
		e.refusalNoMerge(t, e.seed)
	})

	t.Run("checks red goes to ci", func(t *testing.T) {
		e := refusalAtMerge(t)
		e.editCheckAttempt(t, e.change(t).HeadSHA, 1, func(m map[string]any) { m["status"] = "failed" })

		refusalWant(t, e.refusalStep(t), model.TaskStateCI)
		e.refusalLogged(t, "merge refused", "checks-failed: verify")
		e.refusalNoMerge(t, e.seed)
	})

	t.Run("review missing goes to review", func(t *testing.T) {
		e := refusalAtMerge(t)
		old := e.change(t).HeadSHA
		// A binary file raises the head's class to standard, which requires
		// an r2 review the change does not have.
		head := e.refusalPushHead(t, "blob.bin", "\x00\x01\x02binary\n")
		e.refusalGreenChecks(t, old, head)

		refusalWant(t, e.refusalStep(t), model.TaskStateReview)
		e.refusalLogged(t, "merge refused", "review-missing: r2")
		e.refusalNoMerge(t, e.seed)
	})

	t.Run("review stale goes to review", func(t *testing.T) {
		e := refusalAtMerge(t)
		old := e.change(t).HeadSHA
		head := e.refusalPushHead(t, "hello.txt", "hello again\n")
		e.refusalGreenChecks(t, old, head)

		refusalWant(t, e.refusalStep(t), model.TaskStateReview)
		e.refusalLogged(t, "merge refused", "review-stale: r1")
		e.refusalNoMerge(t, e.seed)
	})

	t.Run("review not approved goes to review", func(t *testing.T) {
		e := refusalAtMerge(t)
		ctx := t.Context()
		c := e.change(t)
		reviews, err := e.obs.ListReviews(ctx, e.key, c.ID)
		if err != nil || len(reviews) != 1 || reviews[0].Role != model.RoleR1 {
			t.Fatalf("stored reviews = %+v, %v; want one r1 review", reviews, err)
		}
		// Owner decision: a signed round-2 REQUEST_CHANGES of r1 on the
		// same head, written through the observer store handle.
		task, _ := e.task(t)
		signer, err := signature.NewSigner(ports.NewSecret([]byte(signingKey(t))))
		if err != nil {
			t.Fatal(err)
		}
		r := reviews[0]
		r.ID, r.Round, r.Verdict, r.BlockingCount, r.CreatedAt = "refusal-r1-round-2", r.Round+1,
			model.ReviewVerdictRequestChanges, 0, e.clock.Now()
		r.KeyID = signer.KeyID()
		if r.Signature, err = signer.Sign(signature.Payload{
			Version: signature.Version, KeyID: r.KeyID, TaskKey: e.key, Forge: task.Forge, Repository: task.Repository,
			ChangeID: c.ID, Head: r.HeadSHA, Role: r.Role, Round: r.Round, Verdict: r.Verdict,
			BlockingCount: r.BlockingCount, FindingsDigest: r.FindingsDigest,
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.obs.CreateReview(ctx, r, nil); err != nil {
			t.Fatal(err)
		}

		refusalWant(t, e.refusalStep(t), model.TaskStateReview)
		e.refusalLogged(t, "merge refused", "review-not-approved: r1")
		e.refusalNoMerge(t, e.seed)
	})

	t.Run("flag stays", func(t *testing.T) {
		// A flagged task never reaches the merge gate: Tick gives it no
		// step, so the row is asserted at the tick. The hold flag comes from
		// a draft, which is then undone.
		e := refusalAtMerge(t)
		id := e.change(t).ID
		e.editChange(t, id, func(m map[string]any) { m["draft"] = true })
		refusalWant(t, e.refusalStep(t), model.TaskStateMerge, model.TaskFlagHold)
		e.editChange(t, id, func(m map[string]any) { delete(m, "draft") })

		for range 3 {
			refusalWant(t, e.refusalStep(t), model.TaskStateMerge, model.TaskFlagHold)
		}
		e.refusalNoMerge(t, e.seed)
	})

	t.Run("global pause stays", func(t *testing.T) {
		e := refusalAtMerge(t)
		if err := e.daemon.Engine.Pause(t.Context(), "e2e pause"); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			refusalWant(t, e.refusalStep(t), model.TaskStateMerge)
		}
		if !strings.Contains(e.logs.String(), "tick skipped: global pause") {
			t.Errorf("logs do not name the global pause:\n%s", e.logs.String())
		}
		e.refusalNoMerge(t, e.seed)

		if _, err := e.daemon.Engine.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.tickUntil(t, model.TaskStateDone)
		if tip := e.integrationTip(t); tip == e.seed {
			t.Errorf("integration tip is still the seed %s after resume, want a merge", tip)
		}
	})

	t.Run("change draft holds", func(t *testing.T) {
		e := refusalAtMerge(t)
		e.editChange(t, e.change(t).ID, func(m map[string]any) { m["draft"] = true })

		refusalWant(t, e.refusalStep(t), model.TaskStateMerge, model.TaskFlagHold)
		e.refusalNoMerge(t, e.seed)
	})

	t.Run("change closed holds", func(t *testing.T) {
		e := refusalAtMerge(t)
		e.editChange(t, e.change(t).ID, func(m map[string]any) { m["state"] = "closed" })

		refusalWant(t, e.refusalStep(t), model.TaskStateMerge, model.TaskFlagHold)
		if got := e.integrationTip(t); got != e.seed {
			t.Errorf("integration tip = %s, want the seed %s unchanged", got, e.seed)
		}
		if c := e.change(t); c.MergeSHA != "" {
			t.Errorf("stored change merge sha = %q, want none", c.MergeSHA)
		}
	})

	t.Run("task closed leaves the conveyor", func(t *testing.T) {
		e := refusalAtMerge(t)
		e.editForgeTask(t, 1, func(m map[string]any) { m["state"] = "closed" })

		// The first tick sets hold; a flagged task gets no later step.
		for range 3 {
			refusalWant(t, e.refusalStep(t), model.TaskStateMerge, model.TaskFlagHold)
		}
		e.refusalNoMerge(t, e.seed)
		f := e.reopenForge(t)
		if cands, err := f.ListCandidateTasks(t.Context()); err != nil || len(cands) != 0 {
			t.Errorf("forge candidates = %v, %v; want none (task closed)", cands, err)
		}
		if info, found, err := f.FindChangeByTaskKey(t.Context(), e.key); err != nil || !found || !info.Open {
			t.Errorf("forge change = %+v found %v err %v, want it left open", info, found, err)
		}
	})

	t.Run("forge read error stays with backoff", func(t *testing.T) {
		e := refusalAtMerge(t)
		head := e.change(t).HeadSHA
		e.editCheckAttempt(t, head, 1, func(m map[string]any) { m["status"] = "unreadable" })

		for range 2 {
			refusalWant(t, e.refusalStep(t), model.TaskStateMerge)
		}
		e.refusalLogged(t, "merge backs off", "read-error: checks")
		e.refusalNoMerge(t, e.seed)

		e.editCheckAttempt(t, head, 1, func(m map[string]any) { m["status"] = "passed" })
		e.tickUntil(t, model.TaskStateDone)
		if tip := e.integrationTip(t); tip == e.seed {
			t.Errorf("integration tip is still the seed %s after the read recovered, want a merge", tip)
		}
	})

	t.Run("head moved during merge goes to ci", func(t *testing.T) {
		// The forge-local record still names the gate's head, so the gate
		// passes; the change branch moved, so the merge finds a new head.
		e := refusalAtMerge(t)
		c := e.change(t)
		moved := e.pushCommit(t, c.Branch, "hello.txt", "hello moved\n")

		refusalWant(t, e.refusalStep(t), model.TaskStateCI)
		e.refusalLogged(t, "change head moved during the merge", c.HeadSHA)
		e.refusalNoMerge(t, e.seed)
		if tip := runGit(t, e.git, e.bare, "rev-parse", "refs/heads/"+c.Branch); tip != moved {
			t.Errorf("change branch tip = %s, want the moved head %s", tip, moved)
		}
	})
}

// TestE2E_MergeHardStopAsksOncePerHeadAndAnswerClears: a head DDF did not
// publish adds a hard-stop path, so the merge gate flags needs-owner with
// hit_stop and stores one question for that head; later ticks ask nothing
// more. An allowed forge-local answer after the question clears
// needs-owner; hit_stop stays and nothing is merged.
func TestE2E_MergeHardStopAsksOncePerHeadAndAnswerClears(t *testing.T) {
	e := refusalAtMerge(t)
	head := e.refusalPushHead(t, "deploy/app.yaml", "replicas: 2\n")

	task := e.refusalStep(t)
	refusalWant(t, task, model.TaskStateMerge, model.TaskFlagNeedsOwner)
	if !task.HitStop {
		t.Error("hit_stop not set")
	}
	qs := e.refusalQuestions(t)
	if len(qs) != 1 || qs[0].HeadSHA != head || qs[0].Category != string(gate.ReasonHardStop) ||
		!slices.Equal(qs[0].Paths, []string{"deploy/app.yaml"}) || qs[0].AnsweredAt != nil {
		t.Fatalf("questions = %+v, want one unanswered hard-stop question on deploy/app.yaml at %s", qs, head)
	}
	for range 3 {
		e.tick(t)
	}
	if n := len(e.refusalQuestions(t)); n != 1 {
		t.Errorf("questions = %d after more ticks, want 1", n)
	}

	e.writeAnswer(t, 1, "refusal-answer", "Approved.", qs[0].AskedAt.Add(time.Minute))
	task = e.refusalStep(t)
	refusalWant(t, task, model.TaskStateMerge)
	if !task.HitStop {
		t.Error("hit_stop cleared by the answer, want it kept")
	}
	qs = e.refusalQuestions(t)
	if len(qs) != 1 || qs[0].AnsweredAt == nil || qs[0].AnswerActor != "local-operator" || qs[0].Answer != "Approved." {
		t.Errorf("questions = %+v, want the one question answered by local-operator", qs)
	}
	e.refusalNoMerge(t, e.seed)

	for range 3 {
		e.tick(t)
	}
	if n := len(e.refusalQuestions(t)); n != 1 {
		t.Errorf("questions = %d after the answer, want 1", n)
	}
	if task, _ := e.task(t); !task.HitStop {
		t.Error("hit_stop cleared after the answer, want it kept")
	}
	e.refusalNoMerge(t, e.seed)
}

// TestE2E_MergeHitStopOnlyStays: with hit_stop set (through the observer
// store handle, owner decision), green checks and an approved review, the
// only refusal is hit-stop, so the task stays in merge over several ticks
// with no question and no merge.
func TestE2E_MergeHitStopOnlyStays(t *testing.T) {
	e := refusalAtMerge(t)
	task, _ := e.task(t)
	now := e.clock.Now()
	task.HitStop, task.UpdatedAt = true, now
	if err := e.obs.UpdateTask(t.Context(), task, model.Event{Key: e.key, Type: "flag", At: now}); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		task := e.refusalStep(t)
		refusalWant(t, task, model.TaskStateMerge)
		if !task.HitStop {
			t.Error("hit_stop cleared, want it kept")
		}
	}
	e.refusalLogged(t, "merge refused", "hit-stop")
	if qs := e.refusalQuestions(t); len(qs) != 0 {
		t.Errorf("questions = %+v, want none", qs)
	}
	e.refusalNoMerge(t, e.seed)
}

// TestE2E_MergeClassRisesAfterReviewRunsR2Deep: a human adds a sensitive glob
// to the profile on the integration branch while the daemon runs with the old
// one, so the change is reviewed as standard. After a restart with the new
// profile the gate asks for r2 at deep, and only then the change is merged.
func TestE2E_MergeClassRisesAfterReviewRunsR2Deep(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	profile := slices.Concat(e.cfg.ProjectYAML, []byte("risk:\n  sensitive: [hello.txt]\n"))
	base := e.pushCommit(t, branch, ".ddf/project.yaml", string(profile))
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(strings.Replace(plannerReady,
		`"riskProposal":"low"`, `"riskProposal":"standard"`, 1))})
	e.agent.Script(model.RoleExecutor, executorWrite("Added hello.txt.", "hello\n"))
	for range 2 {
		e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveR1)})
		e.agent.Script(model.RoleR2, fakes.AgentStep{Result: []byte(reviewerApproveR2)})
	}
	efforts := func() []string {
		var out []string
		for _, c := range e.callsOf(model.RoleR2) {
			out = append(out, c.Entry.Effort)
		}
		return out
	}
	if task := e.tickUntil(t, model.TaskStateMerge); task.Risk != model.RiskClassStandard {
		t.Fatalf("task risk = %s, want standard", task.Risk)
	}
	if got := efforts(); !slices.Equal(got, []string{"medium"}) {
		t.Fatalf("r2 efforts = %v, want one medium run", got)
	}

	e.cfg.ProjectYAML = profile
	e.reopen(t)
	task := e.refusalStep(t)
	refusalWant(t, task, model.TaskStateReview)
	if task.Risk != model.RiskClassSensitive {
		t.Errorf("task risk = %s, want sensitive", task.Risk)
	}
	e.refusalLogged(t, "merge refused", "review-not-deep: r2")
	e.refusalNoMerge(t, base)

	e.tickUntil(t, model.TaskStateDone)
	if got := efforts(); !slices.Equal(got, []string{"medium", "high"}) {
		t.Errorf("r2 efforts = %v, want medium, then high", got)
	}
	if tip := e.integrationTip(t); tip == base {
		t.Errorf("integration tip is still %s, want the merge", tip)
	}
}
