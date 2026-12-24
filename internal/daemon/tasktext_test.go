package daemon_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/forge/local"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
	"github.com/syllik/deep-dark-factory/test/faults"
)

const textCategory = "task-text"

// textOf returns the title and body of the forge-local task record of key.
func textOf(t *testing.T, e *engEnv, key model.TaskKey) (title, body string) {
	t.Helper()
	cands, err := e.forge.ListCandidateTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		if k, err := model.NewTaskKey(c.Source); err != nil {
			t.Fatal(err)
		} else if k == key {
			return c.Title, c.Body
		}
	}
	t.Fatalf("task %s is not listed", key)
	return "", ""
}

// editTask sets fields of the forge-local record of task, as an edit on the
// forge does.
func editTask(t *testing.T, e *engEnv, sourceID string, fields map[string]any) {
	t.Helper()
	p := filepath.Join(e.dataDir, "forge-local", engProject, "tasks", sourceID+".json")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	maps.Copy(m, fields)
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// textDigest is the digest a question about title and body must carry.
func textDigest(t *testing.T, title, body string) string {
	t.Helper()
	b, err := json.Marshal([2]string{title, body})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// takenIn returns an env whose task was just taken in.
func takenIn(t *testing.T, adjust func(*daemon.Settings, *daemon.Deps)) (*rerunEnv, model.Task) {
	t.Helper()
	r := newRerunEnv(t, adjust)
	r.addInbox(t)
	return r, r.tickUntil(t, 1, model.TaskStateInbox)
}

// put stores the task as change makes it.
func (r *rerunEnv) put(t *testing.T, change func(*model.Task)) model.Task {
	t.Helper()
	task := getTask(t, r.engEnv, r.key)
	change(&task)
	if err := r.store.UpdateTask(t.Context(), task, model.Event{Key: task.Key, Type: "transition", At: r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	return getTask(t, r.engEnv, r.key)
}

// textQuestions returns the task-text questions of the task.
func (r *rerunEnv) textQuestions(t *testing.T) []model.Question {
	t.Helper()
	return slices.DeleteFunc(questionsOf(t, r.engEnv, r.key), func(q model.Question) bool { return q.Category != textCategory })
}

// wantAsked ticks and checks that this stored exactly one more open question
// about the text now on the forge and changed nothing else. before is the task
// before the tick.
func (r *rerunEnv) wantAsked(t *testing.T, before model.Task) model.Question {
	t.Helper()
	title, body := textOf(t, r.engEnv, r.key)
	asked, calls, events := len(r.textQuestions(t)), len(r.agent.Calls()), len(r.rec.eventStrings())
	stored := eventCount(t, r.engEnv, r.key)
	got := r.next(t)
	qs := r.textQuestions(t)
	if len(qs) != asked+1 {
		t.Fatalf("task-text questions = %+v, want %d; logs:\n%s", qs, asked+1, r.logs.String())
	}
	q := qs[len(qs)-1]
	if q.AnsweredAt != nil || q.HeadSHA != "" || len(q.Paths) != 0 || len(q.Entries) != 0 ||
		q.TextDigest != textDigest(t, title, body) || !strings.Contains(q.Text, q.TextDigest) || !q.AskedAt.Equal(r.clock.Now()) {
		t.Errorf("question = %+v, want an open one with the digest of the new text, asked now", q)
	}
	for range 2 {
		got = r.next(t)
	}
	want := before
	want.Flags, want.UpdatedAt = []model.TaskFlag{model.TaskFlagNeedsOwner}, got.UpdatedAt
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("task = %s, want %s", g, w)
	}
	if n := len(r.textQuestions(t)); n != asked+1 {
		t.Errorf("task-text questions after more ticks = %d, want %d", n, asked+1)
	}
	if n := eventCount(t, r.engEnv, r.key); n != stored+1 {
		t.Errorf("new events = %d, want the flag event only", n-stored)
	}
	if n := len(r.agent.Calls()); n != calls {
		t.Errorf("new agent calls = %d, want none", n-calls)
	}
	if ev := r.rec.eventStrings(); len(ev) != events {
		t.Errorf("intents and writes = %v, want none", ev[events:])
	}
	return q
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// settle answers the open question and checks that the flag is gone and the
// state kept.
func (r *rerunEnv) settle(t *testing.T) {
	t.Helper()
	before, calls := getTask(t, r.engEnv, r.key), len(r.agent.Calls())
	r.answer(t, "go-on")
	got := r.next(t)
	if got.State != before.State || len(got.Flags) != 0 || got.HitStop != before.HitStop || got.Title != before.Title || got.Body != before.Body {
		t.Fatalf("task = %+v, want %+v without needs-owner; logs:\n%s", got, before, r.logs.String())
	}
	if n := len(r.agent.Calls()); n != calls {
		t.Errorf("the answer tick made %d agent calls, want none", n-calls)
	}
}

func TestTick_TaskTextChangeAsksInEveryState(t *testing.T) {
	for _, state := range []model.TaskState{model.TaskStateInbox, model.TaskStatePlanning, model.TaskStateReady,
		model.TaskStateWaiting, model.TaskStateRunning, model.TaskStatePublishing, model.TaskStateCI,
		model.TaskStateReview, model.TaskStateFixing} {
		t.Run(string(state), func(t *testing.T) {
			r, task := takenIn(t, nil)
			task = r.put(t, func(x *model.Task) { x.State, x.HitStop = state, state == model.TaskStateFixing })
			editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Another body."})
			r.wantAsked(t, task)
		})
	}
	t.Run("planning with a stored children plan", func(t *testing.T) {
		r, task := takenIn(t, nil)
		task = r.put(t, func(x *model.Task) {
			x.State, x.Children = model.TaskStatePlanning, []model.ChildPlan{{Title: "Child 1", Spec: "Do part 1."}}
		})
		editTask(t, r.engEnv, task.SourceID, map[string]any{"title": "Another title"})
		r.wantAsked(t, task)
	})
	t.Run("merge", func(t *testing.T) {
		r := atMerge(t)
		task := getTask(t, r.engEnv, r.key)
		editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Another body."})
		r.wantAsked(t, task)
		r.settle(t)
		r.until(t, model.TaskStateDone)
	})
}

func TestTick_TaskTextWhatCounts(t *testing.T) {
	r0, task := takenIn(t, nil)
	title, body := task.Title, task.Body
	if fTitle, fBody := textOf(t, r0.engEnv, r0.key); title != fTitle || body != fBody || body == "" {
		t.Fatalf("stored text = %q %q, want the forge text %q %q", title, body, fTitle, fBody)
	}
	for _, tc := range []struct {
		name    string
		fields  map[string]any
		changed string // empty: no question
	}{
		{"title", map[string]any{"title": "Other"}, "title"},
		{"body", map[string]any{"body": "Other"}, "body"},
		{"both", map[string]any{"title": "Other", "body": "Other"}, "title and body"},
		{"letter case", map[string]any{"title": strings.ToUpper(title[:1]) + strings.ToUpper(title[1:2]) + title[2:]}, "title"},
		{"line end", map[string]any{"body": strings.TrimRight(body, "\n") + "\r\n"}, "body"},
		{"trailing space", map[string]any{"body": body + " "}, "body"},
		{"label", map[string]any{"labels": []string{"later"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, task := takenIn(t, nil)
			task = r.put(t, func(x *model.Task) { x.State = model.TaskStateReady })
			editTask(t, r.engEnv, task.SourceID, tc.fields)
			if tc.changed == "" {
				if got := r.next(t); got.State != model.TaskStateRunning || len(got.Flags) != 0 || len(r.textQuestions(t)) != 0 {
					t.Errorf("task = %s %v, want running without a question", got.State, got.Flags)
				}
				return
			}
			q := r.wantAsked(t, task)
			if !strings.HasPrefix(q.Text, "The "+tc.changed+" of this task changed") {
				t.Errorf("question = %q, want it to name %q", q.Text, tc.changed)
			}
		})
	}
}

// A done task is never checked, and a merge that landed is brought to done
// before the text is looked at.
func TestTick_TaskTextLandedMergeFirst(t *testing.T) {
	finish := func(t *testing.T, r *rerunEnv) {
		t.Helper()
		editTask(t, r.engEnv, getTask(t, r.engEnv, r.key).SourceID, map[string]any{"title": "Other", "body": "Other"})
		if got := r.next(t); got.State != model.TaskStateDone || len(got.Flags) != 0 {
			t.Fatalf("task = %s %v, want done; logs:\n%s", got.State, got.Flags, r.logs.String())
		}
		if qs := questionsOf(t, r.engEnv, r.key); len(qs) != 0 {
			t.Errorf("questions = %+v, want none", qs)
		}
		if sha := r.lastMerge(t); sha != mainTip(t, r.engEnv) {
			t.Errorf("stored merge = %s, want the integration tip", sha)
		}
	}
	t.Run("done with an open forge task", func(t *testing.T) {
		r := atMerge(t)
		r.fault.closeFails = 1
		r.failCloseTick(t)
		if got := getTask(t, r.engEnv, r.key); got.State != model.TaskStateDone {
			t.Fatalf("state = %s, want done", got.State)
		}
		finish(t, r)
	})
	for name, point := range map[string]string{"stored merge SHA": crashDone, "merge not recorded": crashChange} {
		t.Run(name, func(t *testing.T) {
			r := atMerge(t)
			r.crash(t, point)
			r.restartNow(t, nil)
			if got := getTask(t, r.engEnv, r.key); got.State != model.TaskStateMerge {
				t.Fatalf("state = %s, want merge", got.State)
			}
			r.wantIntents(t, model.IntentOperationMerge, "succeeded")
			finish(t, r)
		})
	}
}

// failCloseTick ticks once and expects the failed close of the forge task.
func (r *rerunEnv) failCloseTick(t *testing.T) {
	t.Helper()
	if err := r.engine.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), "close task unavailable") {
		t.Fatalf("tick error = %v, want the failed close", err)
	}
}

// editAndSettle edits the text right after intake and answers the question; the
// edited text stays on the forge.
func editAndSettle(t *testing.T) (*rerunEnv, model.Task) {
	t.Helper()
	r, task := takenIn(t, nil)
	editTask(t, r.engEnv, task.SourceID, map[string]any{"title": "Edited title", "body": "Edited body."})
	r.wantAsked(t, task)
	r.settle(t)
	return r, task
}

// wantBriefs checks that every agent call had the accepted text of task and no
// owner answer from the text question, and that the runs had the purposes.
func (r *rerunEnv) wantBriefs(t *testing.T, task model.Task, purposes ...string) {
	t.Helper()
	qs := r.textQuestions(t)
	if len(qs) != 1 {
		t.Fatalf("task-text questions = %+v, want one", qs)
	}
	var got []string
	for _, c := range r.agent.Calls() {
		var b struct {
			Title        string `json:"title"`
			Body         string `json:"body"`
			Purpose      string `json:"purpose"`
			OwnerAnswers []struct {
				Question string `json:"question"`
			} `json:"ownerAnswers"`
		}
		decodeBrief(t, c.Brief, &b)
		if b.Title != task.Title || b.Body != task.Body || strings.Contains(string(c.Brief), "Edited") {
			t.Errorf("%s brief = %s, want the accepted text", c.Role, c.Brief)
		}
		if strings.Contains(string(c.Brief), qs[0].TextDigest) {
			t.Errorf("%s brief carries the text question: %s", c.Role, c.Brief)
		}
		p := string(c.Role)
		if b.Purpose != "" {
			p += " " + b.Purpose
		}
		if len(b.OwnerAnswers) > 0 {
			p += " answered"
		}
		got = append(got, p)
	}
	if !slices.Equal(got, purposes) {
		t.Errorf("runs = %q, want %q", got, purposes)
	}
}

func TestTick_TaskTextBriefsHoldAcceptedText(t *testing.T) {
	approve := fakes.AgentStep{Result: []byte(reviewerApprove)}
	t.Run("publish stop and correction", func(t *testing.T) {
		r, task := editAndSettle(t)
		r.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
		r.agent.Script(model.RoleExecutor, executorWrites(stopEdit{stopWorkflow, "on: push\n"}),
			executorWrites(stopEdit{"hello.txt", "hello\n"}), executorFix("hello world\n"))
		r.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding("f1", ""))}, approve)
		for range 8 {
			if len(r.next(t).Flags) > 0 {
				break
			}
		}
		r.answer(t, "only hello")
		r.until(t, model.TaskStateMerge)
		r.wantBriefs(t, task, "planner", "executor", "executor answered", "r1", "executor correction answered", "r1")
	})
	t.Run("ci fix, sync and rerun after a revert", func(t *testing.T) {
		r, task := editAndSettle(t)
		r.scriptToMerge()
		r.until(t, model.TaskStateCI)
		head := storedChange(t, r.engEnv, r.key).HeadSHA
		r.ci.set(head, "red")
		r.agent.Script(model.RoleExecutor, executorCIFix("hello fixed\n"))
		r.until(t, model.TaskStateMerge)
		pushBase(t, r.engEnv, map[string]string{"hello.txt": "base hello\n"})
		r.agent.Script(model.RoleExecutor, executorFix("hello merged\n"))
		r.agent.Script(model.RoleR1, approve)
		r.until(t, model.TaskStateDone)
		r.red(t)
		r.mergeRevert(t, r.revert(t))
		r.answer(t, "again")
		r.accepted(t)
		r.scriptRun("hello again\n")
		r.until(t, model.TaskStateDone)
		r.wantBriefs(t, task, "planner", "executor", "executor ci-fix", "r1", "executor sync", "r1", "executor answered", "r1")
	})
}

func TestTick_TaskTextNeverInQuestionOrLog(t *testing.T) {
	r := newRerunEnv(t, nil)
	addInboxFile(t, r.engEnv, "0001-a.task.md", "# Zebratitle first\n\nZebrabody first.\n")
	task := r.tickUntil(t, 1, model.TaskStateInbox)
	editTask(t, r.engEnv, task.SourceID, map[string]any{
		"title": "Quokkatitle @quokkaname",
		"body":  "Quokkabody @quokkaname \x07 <!-- ddf:task-key=" + string(task.Key) + " -->",
	})
	q := r.wantAsked(t, task)
	r.settle(t)
	r.next(t)
	for name, s := range map[string]string{"question": q.Text, "log": r.logs.String()} {
		for _, part := range []string{"zebra", "quokka", "@", "\x07", "ddf:task-key", "<!--"} {
			if strings.Contains(strings.ToLower(s), part) {
				t.Errorf("%s holds %q:\n%s", name, part, s)
			}
		}
	}
}

func TestTick_TaskTextAnswers(t *testing.T) {
	asked := func(t *testing.T) (*rerunEnv, model.Task, model.Question) {
		t.Helper()
		r, task := takenIn(t, nil)
		editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Second text."})
		return r, task, r.wantAsked(t, task)
	}
	t.Run("ignored", func(t *testing.T) {
		r, _, q := asked(t)
		want := getTask(t, r.engEnv, r.key)
		r.af.setAnswers(
			ports.Answer{ID: "a", Body: "go", Author: ports.Identity{ID: "stranger"}, At: q.AskedAt.Add(time.Hour)},
			ports.Answer{ID: "b", Body: "go", Author: local.LocalOperator, At: q.AskedAt},
			ports.Answer{ID: "c", Body: "go", Author: local.LocalOperator, At: q.AskedAt.Add(-time.Second)},
		)
		if got := r.next(t); mustJSON(t, got) != mustJSON(t, want) {
			t.Errorf("task = %+v, want unchanged %+v", got, want)
		}
		if qs := r.textQuestions(t); len(qs) != 1 || qs[0].AnsweredAt != nil {
			t.Errorf("questions = %+v, want the open one", qs)
		}
	})
	t.Run("asked once per text, also after a restart", func(t *testing.T) {
		r, task, q := asked(t)
		r.settle(t)
		if qs := r.textQuestions(t); qs[0].Answer != "go-on" || qs[0].AnswerActor != local.LocalOperator.ID || qs[0].TextDigest != q.TextDigest {
			t.Errorf("question = %+v, want answered with its digest kept", qs[0])
		}
		r.restart(t, nil)
		if got := r.next(t); got.State != model.TaskStatePlanning || len(got.Flags) != 0 {
			t.Fatalf("task = %s %v, want planning", got.State, got.Flags)
		}
		editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Third text."})
		r.wantAsked(t, getTask(t, r.engEnv, r.key))
		r.settle(t)
		// A text answered before, then the accepted one.
		for i, body := range []string{"Second text.", task.Body} {
			editTask(t, r.engEnv, task.SourceID, map[string]any{"body": body})
			r.put(t, func(x *model.Task) { x.State = model.TaskStateInbox })
			if got := r.next(t); got.State != model.TaskStatePlanning || len(got.Flags) != 0 || len(r.textQuestions(t)) != 2 {
				t.Errorf("restored text %d: task = %s %v, want planning without a new question", i, got.State, got.Flags)
			}
		}
	})
	t.Run("edited between question and answer", func(t *testing.T) {
		r, task, first := asked(t)
		editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Third text."})
		r.settle(t)
		if qs := r.textQuestions(t); len(qs) != 1 || qs[0].TextDigest != first.TextDigest {
			t.Errorf("questions = %+v, want the first one only, about its own text", qs)
		}
		r.wantAsked(t, getTask(t, r.engEnv, r.key))
	})
	t.Run("accepted text restored while asked", func(t *testing.T) {
		r, task, _ := asked(t)
		editTask(t, r.engEnv, task.SourceID, map[string]any{"body": task.Body})
		if got := r.next(t); len(got.Flags) != 1 {
			t.Errorf("flags = %v, want needs-owner until the answer", got.Flags)
		}
		r.settle(t)
		if got := r.next(t); got.State != model.TaskStatePlanning || len(r.textQuestions(t)) != 1 {
			t.Errorf("task = %s %v, want planning without a second question", got.State, got.Flags)
		}
	})
}

func TestTick_TaskTextWaitsForAStep(t *testing.T) {
	quiet := func(t *testing.T, r *rerunEnv) {
		t.Helper()
		for range 2 {
			r.next(t)
		}
		if qs := r.textQuestions(t); len(qs) != 0 {
			t.Fatalf("task-text questions = %+v, want none yet", qs)
		}
	}
	for _, flag := range []model.TaskFlag{model.TaskFlagNeedsOwner, model.TaskFlagHold, model.TaskFlagFailed} {
		t.Run(string(flag), func(t *testing.T) {
			r, task := takenIn(t, nil)
			r.put(t, func(x *model.Task) { x.Flags = []model.TaskFlag{flag} })
			editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Another body."})
			quiet(t, r)
			r.wantAsked(t, r.put(t, func(x *model.Task) { x.Flags = nil }))
		})
	}
	pending := func(t *testing.T, r *rerunEnv, id string) {
		t.Helper()
		if err := r.store.CreateIntent(t.Context(), model.Intent{Key: r.key, ID: id, Operation: model.IntentOperationOpenChange,
			Status: model.IntentStatusPending, Marker: daemon.Marker(r.key), HeadSHA: strings.Repeat("a", 40), CreatedAt: r.clock.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("pending intent", func(t *testing.T) {
		r, task := takenIn(t, nil)
		pending(t, r, "held")
		editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Another body."})
		quiet(t, r)
		if err := r.clock.Advance(unprovenAfter); err != nil {
			t.Fatal(err)
		}
		// The tick that ends the intent may flag the task for it.
		r.next(t)
		r.wantIntents(t, model.IntentOperationOpenChange, "failed not-applied")
		if qs := r.textQuestions(t); len(qs) != 1 {
			t.Fatalf("task-text questions = %+v, want one once the intent ended", qs)
		}
	})
	t.Run("answer waits for a pending intent", func(t *testing.T) {
		r, task := takenIn(t, nil)
		editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Another body."})
		r.wantAsked(t, task)
		pending(t, r, "held")
		r.answer(t, "go-on")
		if got := r.next(t); len(got.Flags) != 1 || r.textQuestions(t)[0].AnsweredAt != nil {
			t.Fatalf("flags = %v, want needs-owner while the intent is pending", got.Flags)
		}
		if err := r.clock.Advance(unprovenAfter); err != nil {
			t.Fatal(err)
		}
		if got := r.next(t); len(got.Flags) != 0 {
			t.Errorf("flags = %v, want none after the intent ended", got.Flags)
		}
	})
	t.Run("reverted", func(t *testing.T) {
		r := newRerunEnv(t, nil)
		rv := r.reverted(t)
		task := getTask(t, r.engEnv, r.key)
		editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Another body."})
		quiet(t, r)
		r.mergeRevert(t, rv)
		r.answer(t, "again")
		r.accepted(t)
		r.wantAsked(t, getTask(t, r.engEnv, r.key))
		if n := len(executorCalls(r.engEnv)); n != 1 {
			t.Errorf("executor calls = %d, want 1 before both answers", n)
		}
		r.settle(t)
		r.scriptRun("hello again\n")
		r.until(t, model.TaskStateDone)
		r.wantSecondDone(t)
	})
}

// markForge fails the actor read of the candidates titled title with err.
type markForge struct {
	ports.Forge
	title string
	err   error
}

func (f *markForge) ReadIntakeActor(ctx context.Context, c ports.CandidateTask) (ports.Identity, error) {
	if f.err != nil && c.Title == f.title {
		return ports.Identity{}, f.err
	}
	return f.Forge.ReadIntakeActor(ctx, c)
}

func TestTick_IntakeTextNotAccepted(t *testing.T) {
	env := func(t *testing.T, err error) (*rerunEnv, *markForge) {
		t.Helper()
		var mf *markForge
		r := newRerunEnv(t, func(_ *daemon.Settings, d *daemon.Deps) {
			mf = &markForge{Forge: d.Forge, title: "Zebratitle", err: err}
			d.Forge = mf
		})
		addInboxFile(t, r.engEnv, "0001-a.task.md", "# Zebratitle\n\nZebrabody.\n")
		addInboxFile(t, r.engEnv, "0002-b.task.md", "# Second\n\nSecond body.\n")
		return r, mf
	}
	stored := func(t *testing.T, r *rerunEnv) []model.Task {
		t.Helper()
		ts, err := r.store.ListTasks(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}
	t.Run("not covered", func(t *testing.T) {
		r, mf := env(t, errors.Join(errors.New("Zebraerror"), ports.ErrTextNotAccepted))
		mustTick(t, r.engine)
		if ts := stored(t, r); len(ts) != 1 || ts[0].Title != "Second" {
			t.Fatalf("stored tasks = %+v, want the second candidate only", ts)
		}
		if n := len(r.agent.Calls()); n != 0 {
			t.Errorf("agent calls = %d, want none", n)
		}
		logs := r.logs.String()
		if strings.Count(logs, "candidate skipped: no intake mark covers its text") != 1 || !strings.Contains(logs, "level=WARN") ||
			strings.Contains(logs, "Zebra") {
			t.Errorf("logs = %s, want one warning without the text", logs)
		}
		editTask(t, r.engEnv, "1", map[string]any{"body": "Marked body."})
		mf.err = nil
		mustTick(t, r.engine)
		ts := stored(t, r)
		i := slices.IndexFunc(ts, func(x model.Task) bool { return x.Title == "Zebratitle" })
		if len(ts) != 2 || i < 0 || ts[i].Body != "Marked body." {
			t.Errorf("stored tasks = %+v, want the first one with the text of that tick", ts)
		}
	})
	t.Run("other error", func(t *testing.T) {
		r, _ := env(t, errors.New("injected history fault"))
		r.failTick(t)
		if ts := stored(t, r); len(ts) != 0 {
			t.Errorf("stored tasks = %+v, want none", ts)
		}
	})
}

func TestTick_TaskTextOfChildren(t *testing.T) {
	r, _ := takenIn(t, nil)
	parentKey := r.key
	r.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(1)})
	r.next(t)
	r.next(t)
	parent := checkChildren(t, r.engEnv, parentKey, 1)
	r.key = parent.Children[0].Key
	child := r.put(t, func(x *model.Task) { x.State = model.TaskStateWaiting })
	if qs := append(questionsOf(t, r.engEnv, parentKey), questionsOf(t, r.engEnv, r.key)...); len(qs) != 0 {
		t.Fatalf("questions = %+v, want none", qs)
	}
	editTask(t, r.engEnv, child.SourceID, map[string]any{"body": child.Body + " And more."})
	r.wantAsked(t, child)
	if qs := questionsOf(t, r.engEnv, parentKey); len(qs) != 0 {
		t.Errorf("parent questions = %+v, want none", qs)
	}
}

func TestTick_TaskTextEmptyBody(t *testing.T) {
	r := newRerunEnv(t, nil)
	addInboxFile(t, r.engEnv, "0001-a.task.md", "# Only a title\n")
	if task := r.tickUntil(t, 1, model.TaskStateInbox); task.Body != "" {
		t.Fatalf("body = %q, want empty", task.Body)
	}
	task := r.next(t)
	if task.State != model.TaskStatePlanning || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want planning", task.State, task.Flags)
	}
	editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Now a body."})
	r.wantAsked(t, task)
}

// A fault at any of the three writes leaves one task and one question, and the
// task goes on after one answer.
func TestTick_TaskTextFaults(t *testing.T) {
	for _, method := range []string{"CreateTask", "AskQuestion", "AnswerQuestion"} {
		for _, kind := range []faults.Kind{faults.KindFail, faults.KindLoseAnswer, faults.KindCrashBefore, faults.KindCrashAfter} {
			t.Run(method+"/"+string(kind), func(t *testing.T) {
				in, err := faults.New(faults.Fault{Port: faults.PortStore, Method: method, N: 1, Kind: kind})
				if err != nil {
					t.Fatal(err)
				}
				wrap := func(_ *daemon.Settings, d *daemon.Deps) { d.Store = in.Store(d.Store) }
				r := newRerunEnv(t, wrap)
				r.addInbox(t)
				r.scriptHappyPath()
				// step ticks until done holds; it restarts after the fault.
				step := func(what string, done func() bool) {
					t.Helper()
					for range 4 {
						if err := r.clock.Advance(time.Minute); err != nil {
							t.Fatal(err)
						}
						fired := in.Fired()
						crashed, err := faults.Catch(func() error { return r.engine.Tick(t.Context()) })
						if crashed || err != nil {
							if fired || !in.Fired() {
								t.Fatalf("%s: tick crashed=%v err=%v without the fault", what, crashed, err)
							}
							r.restart(t, wrap)
						}
						if done() {
							return
						}
					}
					t.Fatalf("%s: not reached; logs:\n%s", what, r.logs.String())
				}
				step("intake", func() bool {
					ts, err := r.store.ListTasks(t.Context())
					if err != nil || len(ts) > 1 {
						t.Fatalf("stored tasks = %+v, %v; want at most one", ts, err)
					}
					if len(ts) == 1 {
						r.key = ts[0].Key
					}
					return len(ts) == 1
				})
				task := getTask(t, r.engEnv, r.key)
				title, body := textOf(t, r.engEnv, r.key)
				if task.Title != title || task.Body != body {
					t.Errorf("stored text = %q %q, want %q %q", task.Title, task.Body, title, body)
				}
				editTask(t, r.engEnv, task.SourceID, map[string]any{"body": "Another body."})
				step("question", func() bool { return len(r.textQuestions(t)) == 1 })
				r.answer(t, "go-on")
				step("answer", func() bool { return r.textQuestions(t)[0].AnsweredAt != nil })
				r.until(t, model.TaskStateCI)
				if qs := questionsOf(t, r.engEnv, r.key); len(qs) != 1 || qs[0].AnsweredAt == nil {
					t.Errorf("questions = %+v, want one answered", qs)
				}
				if !in.Fired() {
					t.Error("the fault did not fire")
				}
			})
		}
	}
}
