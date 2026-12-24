package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// taskTextAsked edits the body on the forge, ticks and returns the new open
// question; n is the number of questions the task then has.
func (e *env) taskTextAsked(t *testing.T, body string, n int) model.Question {
	t.Helper()
	e.editForgeTask(t, 1, func(m map[string]any) { m["body"] = body })
	e.tick(t)
	qs := e.refusalQuestions(t)
	if len(qs) != n {
		t.Fatalf("questions = %+v, want %d", qs, n)
	}
	q := qs[n-1]
	if q.Category != "task-text" || q.AnsweredAt != nil || q.TextDigest == "" || strings.Contains(q.Text, body) {
		t.Fatalf("question = %+v, want an open task-text question without the text", q)
	}
	return q
}

// taskTextMerged ticks to done and checks that every brief held the accepted
// body and the forge task its edited one.
func (e *env) taskTextMerged(t *testing.T, accepted string, questions int) {
	t.Helper()
	e.tickUntil(t, model.TaskStateDone)
	if e.change(t).MergeSHA != e.integrationTip(t) {
		t.Error("the change is not merged at the integration tip")
	}
	if n := len(e.refusalQuestions(t)); n != questions {
		t.Errorf("questions = %d, want %d", n, questions)
	}
	calls := e.agent.Calls()
	if len(calls) < 3 {
		t.Fatalf("agent calls = %d, want the Planner, the Executor and a reviewer", len(calls))
	}
	for _, c := range calls {
		var b struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		}
		decodeBrief(t, c.Brief, &b)
		if b.Title != "Add hello" || b.Body != accepted || strings.Contains(string(c.Brief), "Edited") {
			t.Errorf("%s brief = %s, want the accepted text", c.Role, c.Brief)
		}
	}
}

// TestE2E_TaskTextEditedAfterIntake (Issue #228): a body edited after intake
// gives one question; after a restart an accepted answer continues to the
// merge with the accepted text. Another edit before the answer needs its own.
func TestE2E_TaskTextEditedAfterIntake(t *testing.T) {
	start := func(t *testing.T) (*env, string) {
		t.Helper()
		e := newEnv(t, "merge-integration", "merge-integration")
		e.addInbox(t)
		e.script()
		e.tick(t)
		task, found := e.task(t)
		if !found || !strings.Contains(task.Body, "Please add hello.txt.") {
			t.Fatalf("task = %+v found %v, want it taken in with its body", task, found)
		}
		return e, task.Body
	}
	t.Run("one edit", func(t *testing.T) {
		e, accepted := start(t)
		q := e.taskTextAsked(t, "Edited body.", 1)
		e.reopen(t)
		e.writeAnswer(t, 1, "text-1", "go on", q.AskedAt.Add(time.Minute))
		e.taskTextMerged(t, accepted, 1)
	})
	t.Run("edited again before the answer", func(t *testing.T) {
		e, accepted := start(t)
		q := e.taskTextAsked(t, "Edited body.", 1)
		e.editForgeTask(t, 1, func(m map[string]any) { m["body"] = "Edited body two." })
		e.reopen(t)
		e.writeAnswer(t, 1, "text-1", "go on", q.AskedAt.Add(time.Minute))
		refusalWant(t, e.refusalStep(t), model.TaskStateInbox)
		q = e.taskTextAsked(t, "Edited body two.", 2)
		for range 2 {
			refusalWant(t, e.refusalStep(t), model.TaskStateInbox, model.TaskFlagNeedsOwner)
		}
		if n := len(e.agent.Calls()); n != 0 {
			t.Errorf("agent calls = %d before the second answer, want none", n)
		}
		e.writeAnswer(t, 1, "text-2", "go on", q.AskedAt.Add(time.Minute))
		e.taskTextMerged(t, accepted, 2)
	})
}
