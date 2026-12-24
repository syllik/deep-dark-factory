package store_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/store"
)

// askedTask is task flagged needs-owner with hit_stop, as a merge-refusal
// ask writes it.
func askedTask(task model.Task) model.Task {
	task.Flags, task.HitStop, task.UpdatedAt = []model.TaskFlag{model.TaskFlagNeedsOwner}, true, t0.Add(time.Minute)
	return task
}

func newQuestion(key model.TaskKey, id string, at time.Time) model.Question {
	return model.Question{
		Key: key, ID: id, Category: "hard-stop-unapproved", Text: "hard-stop-unapproved: Dockerfile at h1",
		Paths: []string{"Dockerfile"}, HeadSHA: "h1",
		Entries: []model.QuestionEntry{
			{Path: "Dockerfile", Mode: "100644", BlobID: "b1"},
			{Path: "go.sum", Deleted: true},
		},
		AskedAt: at,
	}
}

func mustListQuestions(t *testing.T, s *store.Store, key model.TaskKey) []model.Question {
	t.Helper()
	qs, err := s.ListQuestions(t.Context(), key)
	if err != nil {
		t.Fatalf("ListQuestions: %v", err)
	}
	return qs
}

func countQuestions(t *testing.T, path string) int {
	t.Helper()
	var n int
	if err := rawDB(t, path).QueryRowContext(t.Context(), "SELECT COUNT(*) FROM questions").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func utcQuestion(q model.Question) model.Question {
	q.AskedAt = q.AskedAt.UTC()
	if q.AnsweredAt != nil {
		u := q.AnsweredAt.UTC()
		q.AnsweredAt = &u
	}
	return q
}

func TestQuestion_AskAnswerListRoundTrip(t *testing.T) {
	s, _ := newTestStore(t)
	task := newTask(t, "1")
	mustCreate(t, s, task)
	other := newTask(t, "2")
	mustCreate(t, s, other)

	asked := askedTask(task)
	// q2 is asked earlier than q1; equal asked_at ties go to the lower id.
	q2 := newQuestion(task.Key, "q2", t0)
	if err := s.AskQuestion(t.Context(), asked, q2, taskEvent(asked, "flag")); err != nil {
		t.Fatalf("AskQuestion q2: %v", err)
	}
	answeredAt := t0.Add(2 * time.Minute)
	cleared := asked
	cleared.Flags, cleared.UpdatedAt = nil, answeredAt
	ans := model.Question{Key: task.Key, ID: "q2", Answer: "approved", AnswerActor: "owner", AnsweredAt: &answeredAt}
	if err := s.AnswerQuestion(t.Context(), cleared, ans, taskEvent(cleared, "flag")); err != nil {
		t.Fatalf("AnswerQuestion q2: %v", err)
	}
	q1 := newQuestion(task.Key, "q1", t0.Add(time.Hour))
	q1.Category, q1.HeadSHA, q1.Entries, q1.Paths = "path-policy", "h2", nil, []string{".github/x.yml"}
	reasked := askedTask(cleared)
	if err := s.AskQuestion(t.Context(), reasked, q1, taskEvent(reasked, "flag")); err != nil {
		t.Fatalf("AskQuestion q1: %v", err)
	}
	otherQ := newQuestion(other.Key, "qx", t0)
	oa := askedTask(other)
	if err := s.AskQuestion(t.Context(), oa, otherQ, taskEvent(oa, "flag")); err != nil {
		t.Fatalf("AskQuestion other: %v", err)
	}

	got := mustListQuestions(t, s, task.Key)
	wantQ2 := q2
	wantQ2.Answer, wantQ2.AnswerActor, wantQ2.AnsweredAt = "approved", "owner", &answeredAt
	want := []model.Question{utcQuestion(wantQ2), utcQuestion(q1)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("questions =\n%+v\nwant\n%+v", got, want)
	}
	if got := mustListQuestions(t, s, other.Key); len(got) != 1 || got[0].ID != "qx" {
		t.Errorf("other task questions = %+v", got)
	}
	stored, err := s.GetTask(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, utcTask(reasked)) {
		t.Errorf("task = %+v, want %+v", stored, utcTask(reasked))
	}
	if evs := mustEvents(t, s, task.Key); len(evs) != 4 {
		t.Errorf("events = %d, want 4 (create, ask, answer, ask)", len(evs))
	}
}

// The answer keeps the stored digest, whatever digest it brings.
func TestQuestion_TextDigestKept(t *testing.T) {
	s, _ := newTestStore(t)
	task := newTask(t, "1")
	mustCreate(t, s, task)
	asked := askedTask(task)
	q := model.Question{Key: task.Key, ID: "q", Category: "task-text", Text: "text", TextDigest: "d1", AskedAt: t0}
	if err := s.AskQuestion(t.Context(), asked, q, taskEvent(asked, "flag")); err != nil {
		t.Fatalf("AskQuestion: %v", err)
	}
	if got := mustListQuestions(t, s, task.Key); len(got) != 1 || !reflect.DeepEqual(got[0], utcQuestion(q)) {
		t.Fatalf("questions = %+v, want %+v", got, q)
	}
	at := t0.Add(time.Minute)
	ans := q
	ans.TextDigest, ans.Answer, ans.AnswerActor, ans.AnsweredAt = "d2", "go", "owner", &at
	if err := s.AnswerQuestion(t.Context(), asked, ans, taskEvent(asked, "flag")); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	if got := mustListQuestions(t, s, task.Key); len(got) != 1 || got[0].TextDigest != "d1" || got[0].Answer != "go" {
		t.Errorf("questions = %+v, want the answered one with digest d1", got)
	}
}

func TestQuestion_ListOrderTieOnID(t *testing.T) {
	s, _ := newTestStore(t)
	task := newTask(t, "1")
	mustCreate(t, s, task)
	cur := task
	for _, id := range []string{"qb", "qa"} {
		cur = askedTask(cur)
		if err := s.AskQuestion(t.Context(), cur, newQuestion(task.Key, id, t0), taskEvent(cur, "flag")); err != nil {
			t.Fatalf("AskQuestion %s: %v", id, err)
		}
		at := t0.Add(time.Minute)
		cur.Flags = nil
		if err := s.AnswerQuestion(t.Context(), cur, model.Question{Key: task.Key, ID: id, AnswerActor: "owner", AnsweredAt: &at},
			taskEvent(cur, "flag")); err != nil {
			t.Fatalf("AnswerQuestion %s: %v", id, err)
		}
	}
	got := mustListQuestions(t, s, task.Key)
	if len(got) != 2 || got[0].ID != "qa" || got[1].ID != "qb" {
		t.Fatalf("questions = %+v, want qa then qb", got)
	}
}

func TestQuestion_AskRefusedWritesNothing(t *testing.T) {
	s, path := newTestStore(t)
	task := newTask(t, "1")
	mustCreate(t, s, task)
	asked := askedTask(task)
	if err := s.AskQuestion(t.Context(), asked, newQuestion(task.Key, "q1", t0), taskEvent(asked, "flag")); err != nil {
		t.Fatalf("AskQuestion: %v", err)
	}
	missing := askedTask(newTask(t, "missing"))
	at := t0
	for _, tc := range []struct {
		name    string
		task    model.Task
		q       model.Question
		wantErr error
	}{
		{"open question", asked, newQuestion(task.Key, "q2", t0), store.ErrQuestionOpen},
		{"missing task", missing, newQuestion(missing.Key, "q3", t0), store.ErrNotFound},
		{"empty id", asked, newQuestion(task.Key, "", t0), nil},
		{"empty category", asked, func() model.Question { q := newQuestion(task.Key, "q4", t0); q.Category = ""; return q }(), nil},
		{"zero asked at", asked, newQuestion(task.Key, "q5", time.Time{}), nil},
		{"foreign key", asked, newQuestion(missing.Key, "q6", t0), nil},
		{"answer set", asked, func() model.Question { q := newQuestion(task.Key, "q7", t0); q.Answer = "x"; return q }(), nil},
		{"answered at set", asked, func() model.Question { q := newQuestion(task.Key, "q8", t0); q.AnsweredAt = &at; return q }(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := s.GetTask(t.Context(), task.Key)
			if err != nil {
				t.Fatal(err)
			}
			nEvents := len(mustEvents(t, s, task.Key))
			next := tc.task
			next.State = model.TaskStatePlanning
			err = s.AskQuestion(t.Context(), next, tc.q, taskEvent(next, "flag"))
			if err == nil {
				t.Fatal("AskQuestion: want error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("AskQuestion: %v, want %v", err, tc.wantErr)
			}
			if n := countQuestions(t, path); n != 1 {
				t.Errorf("questions = %d, want 1", n)
			}
			after, err := s.GetTask(t.Context(), task.Key)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(after, before) {
				t.Errorf("task changed: %+v, want %+v", after, before)
			}
			if n := len(mustEvents(t, s, task.Key)); n != nEvents {
				t.Errorf("events = %d, want %d", n, nEvents)
			}
			if n := len(mustEvents(t, s, missing.Key)); n != 0 {
				t.Errorf("missing task events = %d, want 0", n)
			}
		})
	}
}

func TestQuestion_AnswerRefusedWritesNothing(t *testing.T) {
	s, _ := newTestStore(t)
	task := newTask(t, "1")
	mustCreate(t, s, task)
	asked := askedTask(task)
	if err := s.AskQuestion(t.Context(), asked, newQuestion(task.Key, "q1", t0), taskEvent(asked, "flag")); err != nil {
		t.Fatalf("AskQuestion: %v", err)
	}
	at := t0.Add(time.Minute)
	cleared := asked
	cleared.Flags = nil
	if err := s.AnswerQuestion(t.Context(), cleared, model.Question{Key: task.Key, ID: "q1", Answer: "yes", AnswerActor: "owner", AnsweredAt: &at},
		taskEvent(cleared, "flag")); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	reasked := askedTask(cleared)
	if err := s.AskQuestion(t.Context(), reasked, newQuestion(task.Key, "q2", t0.Add(time.Hour)), taskEvent(reasked, "flag")); err != nil {
		t.Fatalf("AskQuestion q2: %v", err)
	}
	later := t0.Add(2 * time.Hour)
	for _, tc := range []struct {
		name    string
		q       model.Question
		wantErr error
	}{
		{"missing question", model.Question{Key: task.Key, ID: "nope", AnswerActor: "owner", AnsweredAt: &later}, store.ErrNotFound},
		{"answered question", model.Question{Key: task.Key, ID: "q1", Answer: "again", AnswerActor: "owner", AnsweredAt: &later}, store.ErrQuestionAnswered},
		{"no actor", model.Question{Key: task.Key, ID: "q2", AnsweredAt: &later}, nil},
		{"no answered at", model.Question{Key: task.Key, ID: "q2", AnswerActor: "owner"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeQ := mustListQuestions(t, s, task.Key)
			before, err := s.GetTask(t.Context(), task.Key)
			if err != nil {
				t.Fatal(err)
			}
			nEvents := len(mustEvents(t, s, task.Key))
			next := before
			next.Flags, next.UpdatedAt = nil, later
			err = s.AnswerQuestion(t.Context(), next, tc.q, taskEvent(next, "flag"))
			if err == nil {
				t.Fatal("AnswerQuestion: want error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("AnswerQuestion: %v, want %v", err, tc.wantErr)
			}
			if got := mustListQuestions(t, s, task.Key); !reflect.DeepEqual(got, beforeQ) {
				t.Errorf("questions changed: %+v, want %+v", got, beforeQ)
			}
			after, err := s.GetTask(t.Context(), task.Key)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(after, before) {
				t.Errorf("task changed: %+v, want %+v", after, before)
			}
			if n := len(mustEvents(t, s, task.Key)); n != nEvents {
				t.Errorf("events = %d, want %d", n, nEvents)
			}
		})
	}
}

func TestQuestion_AnswerMissingTaskWritesNothing(t *testing.T) {
	s, _ := newTestStore(t)
	task := newTask(t, "1")
	mustCreate(t, s, task)
	asked := askedTask(task)
	if err := s.AskQuestion(t.Context(), asked, newQuestion(task.Key, "q1", t0), taskEvent(asked, "flag")); err != nil {
		t.Fatalf("AskQuestion: %v", err)
	}
	missing := newTask(t, "missing")
	at := t0.Add(time.Minute)
	err := s.AnswerQuestion(t.Context(), missing, model.Question{Key: missing.Key, ID: "q1", AnswerActor: "owner", AnsweredAt: &at},
		taskEvent(missing, "flag"))
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("AnswerQuestion: %v, want ErrNotFound", err)
	}
	if got := mustListQuestions(t, s, task.Key); len(got) != 1 || got[0].AnsweredAt != nil {
		t.Errorf("questions = %+v, want q1 unanswered", got)
	}
}
