package e2e

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// ownerAnswerForbidden is the forbidden path the Executor plants.
const ownerAnswerForbidden = ".github/workflows/ci.yml"

// ownerAnswerBrief is the part of an Executor brief this file reads.
type ownerAnswerBrief struct {
	OwnerAnswers []struct {
		Question string `json:"question"`
		Answer   string `json:"answer"`
	} `json:"ownerAnswers"`
}

// ownerAnswerRefused opens a merge-integration env, scripts a READY plan,
// two Executor runs writing hello.txt and r1/r2 approvals, plants the
// forbidden path in the first plants Executor runs, and ticks until the
// first run is refused at publish. It asserts the refusal (needs-owner,
// hit_stop, one unanswered headless path-policy question, nothing on the
// forge or the remote) and returns the env and that question.
func ownerAnswerRefused(t *testing.T, plants int) (*env, model.Question) {
	t.Helper()
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	e.agent.Script(model.RoleExecutor, executorWrite("Added hello.txt.", "hello\n"), executorWrite("Added hello.txt.", "hello\n"))
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveR1)})
	e.agent.Script(model.RoleR2, fakes.AgentStep{Result: []byte(reviewerApproveR2)})
	for range plants {
		e.hooks.on(model.RoleExecutor, agentHook{Plant: []fakes.FileEdit{
			{Path: ownerAnswerForbidden, Content: []byte("on: push\n")},
		}})
	}

	task := e.tickUntilNeedsOwner(t)
	refusalWant(t, task, model.TaskStatePublishing, model.TaskFlagNeedsOwner)
	if !task.HitStop {
		t.Error("hit_stop not set")
	}
	e.refusalLogged(t, "task flagged", "reason=path-policy")
	qs := e.refusalQuestions(t)
	if len(qs) != 1 {
		t.Fatalf("questions = %+v, want one", qs)
	}
	q := qs[0]
	if q.HeadSHA != "" || q.Category != "path-policy" || q.AnsweredAt != nil || q.Answer != "" ||
		q.Text == "" || !slices.Equal(q.Paths, []string{ownerAnswerForbidden}) || len(q.Entries) != 0 {
		t.Fatalf("question = %+v, want one unanswered headless path-policy question on %s", q, ownerAnswerForbidden)
	}
	if n := len(e.callsOf(model.RoleExecutor)); n != 1 {
		t.Errorf("executor calls = %d, want 1", n)
	}
	e.ownerAnswerNothingPublished(t)
	return e, q
}

// ownerAnswerNothingPublished fails unless there is no stored change, no
// forge-local change record, no branch but the integration branch on the
// remote and the integration tip is the seed.
func (e *env) ownerAnswerNothingPublished(t *testing.T) {
	t.Helper()
	if changes, err := e.obs.ListChanges(t.Context(), e.key); err != nil || len(changes) != 0 {
		t.Errorf("stored changes = %+v, %v; want none", changes, err)
	}
	entries, err := os.ReadDir(filepath.Join(e.forgeRoot(), "changes"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("forge-local change records = %d, want none", len(entries))
	}
	if refs := runGit(t, e.git, e.bare, "for-each-ref", "--format=%(refname)", "refs/heads/"); refs != "refs/heads/"+branch {
		t.Errorf("remote branches = %q, want only refs/heads/%s", refs, branch)
	}
	if tip := e.integrationTip(t); tip != e.seed {
		t.Errorf("integration tip = %s, want the seed %s unchanged", tip, e.seed)
	}
}

// ownerAnswerAccept restarts the daemon, writes an allow-listed answer
// after q and ticks once: the question is answered and the task is back in
// running with no flags and hit_stop kept.
func (e *env) ownerAnswerAccept(t *testing.T, q model.Question, body string) {
	t.Helper()
	e.reopen(t)
	e.writeAnswer(t, 1, "owner-answer-1", body, q.AskedAt.Add(time.Minute))
	task := e.refusalStep(t)
	refusalWant(t, task, model.TaskStateRunning)
	if !task.HitStop {
		t.Error("hit_stop cleared by the answer, want it kept")
	}
	qs := e.refusalQuestions(t)
	if len(qs) != 1 || qs[0].ID != q.ID || qs[0].AnsweredAt == nil || qs[0].Answer != body || qs[0].AnswerActor != "local-operator" {
		t.Fatalf("questions = %+v, want the one question answered by local-operator", qs)
	}
	e.refusalLogged(t, "owner answer accepted", "category=path-policy")
}

// TestE2E_OwnerAnswerPathPolicyRerun (Issue #180): a publish-time
// path-policy refusal stores an answerable question; after a restart an
// allow-listed answer reruns the Executor with the answer in its brief.
// A clean rerun is published and waits in merge with hit_stop; a rerun
// that plants the forbidden path again is refused with a new question.
func TestE2E_OwnerAnswerPathPolicyRerun(t *testing.T) {
	const body = "Do not touch CI; only add hello.txt."

	t.Run("clean rerun published and kept from the merge", func(t *testing.T) {
		e, q := ownerAnswerRefused(t, 1)
		var first map[string]any
		decodeBrief(t, e.callsOf(model.RoleExecutor)[0].Brief, &first)
		if _, ok := first["ownerAnswers"]; ok {
			t.Errorf("first executor brief has ownerAnswers, want none: %v", first)
		}

		e.ownerAnswerAccept(t, q, body)
		task := e.tickUntil(t, model.TaskStateMerge)
		if !task.HitStop {
			t.Error("hit_stop cleared, want it kept")
		}
		calls := e.callsOf(model.RoleExecutor)
		if len(calls) != 2 {
			t.Fatalf("executor calls = %d, want 2", len(calls))
		}
		var br ownerAnswerBrief
		decodeBrief(t, calls[1].Brief, &br)
		if len(br.OwnerAnswers) != 1 || br.OwnerAnswers[0].Question != q.Text || br.OwnerAnswers[0].Answer != body {
			t.Errorf("second executor brief ownerAnswers = %+v, want [{%q %q}]", br.OwnerAnswers, q.Text, body)
		}
		c := e.change(t)
		if files := runGit(t, e.git, e.bare, "ls-tree", "-r", "--name-only", c.HeadSHA); files != "README\nhello.txt" {
			t.Errorf("files of the published head = %q, want only README and hello.txt", files)
		}

		for range probeTicks {
			task := e.refusalStep(t)
			refusalWant(t, task, model.TaskStateMerge)
			if !task.HitStop {
				t.Error("hit_stop cleared, want it kept")
			}
		}
		e.refusalLogged(t, "merge refused", "hit-stop")
		e.refusalNoMerge(t, e.seed)
		if qs := e.refusalQuestions(t); len(qs) != 1 {
			t.Errorf("questions = %+v, want only the answered one", qs)
		}
	})

	t.Run("rerun planting the forbidden path is refused again", func(t *testing.T) {
		e, q := ownerAnswerRefused(t, 2)
		e.ownerAnswerAccept(t, q, body)

		task := e.tickUntilNeedsOwner(t)
		refusalWant(t, task, model.TaskStatePublishing, model.TaskFlagNeedsOwner)
		if !task.HitStop {
			t.Error("hit_stop not set")
		}
		if n := len(e.callsOf(model.RoleExecutor)); n != 2 {
			t.Errorf("executor calls = %d, want 2", n)
		}
		qs := e.refusalQuestions(t)
		if len(qs) != 2 || qs[0].ID != q.ID || qs[0].AnsweredAt == nil ||
			qs[1].HeadSHA != "" || qs[1].Category != "path-policy" || qs[1].AnsweredAt != nil ||
			!slices.Equal(qs[1].Paths, []string{ownerAnswerForbidden}) {
			t.Fatalf("questions = %+v, want the first answered and a second unanswered path-policy question", qs)
		}
		for range 2 {
			e.tick(t)
		}
		if n := len(e.refusalQuestions(t)); n != 2 {
			t.Errorf("questions = %d after more ticks, want 2", n)
		}
		e.ownerAnswerNothingPublished(t)
		f := e.reopenForge(t)
		if info, found, err := f.FindChangeByTaskKey(t.Context(), e.key); err != nil || found {
			t.Errorf("forge change = %+v found %v err %v, want none", info, found, err)
		}
	})

	t.Run("answer by a non-allow-listed actor ignored", func(t *testing.T) {
		e, q := ownerAnswerRefused(t, 1)
		withProjects("allowedActors: [local-operator]", "allowedActors: [owner-2]")(t, &e.cfg)
		e.reopen(t)
		e.writeAnswer(t, 1, "owner-answer-1", body, q.AskedAt.Add(time.Minute))
		for range probeTicks {
			refusalWant(t, e.refusalStep(t), model.TaskStatePublishing, model.TaskFlagNeedsOwner)
		}
		e.refusalLogged(t, "answer ignored: author not allowed", "local-operator")
		if qs := e.refusalQuestions(t); len(qs) != 1 || qs[0].AnsweredAt != nil || qs[0].Answer != "" {
			t.Errorf("questions = %+v, want the one question unanswered", qs)
		}
		if n := len(e.callsOf(model.RoleExecutor)); n != 1 {
			t.Errorf("executor calls = %d, want 1", n)
		}
		e.ownerAnswerNothingPublished(t)
	})
}
