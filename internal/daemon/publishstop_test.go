package daemon_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/forge/local"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

const (
	stopWorkflow   = ".github/workflows/ci.yml"
	stopDockerfile = "Dockerfile"
	stopDocker1    = "FROM scratch\n"
	stopDocker2    = "FROM scratch\nRUN true\n"
)

// stopEnv is an engine over an answerForge with its logs kept, for a task
// whose revision the Publisher refuses at publish time.
type stopEnv struct {
	*engEnv
	af   *answerForge
	logs *syncBuffer
}

// newStopEnv takes one inbox task; adjust, when set, changes the settings
// and deps first.
func newStopEnv(t *testing.T, adjust func(*daemon.Settings, *daemon.Deps)) *stopEnv {
	t.Helper()
	logs := &syncBuffer{}
	var af *answerForge
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		if adjust != nil {
			adjust(s, d)
		}
		withLogs(logs)(s, d)
		af = &answerForge{Forge: d.Forge}
		d.Forge = af
	})
	e.addInbox(t)
	return &stopEnv{engEnv: e, af: af, logs: logs}
}

// stopEdit is one file an Executor step writes.
type stopEdit struct{ path, content string }

// executorWrites is a COMPLETE Executor step writing files in order.
func executorWrites(files ...stopEdit) fakes.AgentStep {
	var edits []fakes.FileEdit
	for _, f := range files {
		edits = append(edits, fakes.FileEdit{Path: f.path, Content: []byte(f.content)})
	}
	return fakes.AgentStep{Result: []byte(executorComplete), Edits: edits}
}

// tickUntilFlagged ticks until the task is flagged needs-owner, at most n
// times, and returns it.
func (s *stopEnv) tickUntilFlagged(t *testing.T, n int) model.Task {
	t.Helper()
	for i := range n {
		if err := s.engine.Tick(t.Context()); err != nil {
			t.Fatalf("tick %d: %v", i+1, err)
		}
		if s.key == "" {
			s.key = s.candidateKey(t)
		}
		task := getTask(t, s.engEnv, s.key)
		if slices.Contains(task.Flags, model.TaskFlagNeedsOwner) {
			return task
		}
	}
	task := getTask(t, s.engEnv, s.key)
	t.Fatalf("after %d ticks task is %s %v, want needs-owner", n, task.State, task.Flags)
	return task
}

// blobOf is the git blob ID of content.
func blobOf(t *testing.T, e *engEnv, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "blob")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return engGit(t, e.git, dir, "hash-object", "--no-filters", p)
}

// ownerBriefOf decodes the owner answers of an Executor brief.
type ownerBriefOf struct {
	Purpose      model.RunPurpose `json:"purpose"`
	OwnerAnswers []struct {
		Question string `json:"question"`
		Answer   string `json:"answer"`
	} `json:"ownerAnswers"`
}

// lastExecutorBrief decodes the brief of the latest Executor call.
func lastExecutorBrief(t *testing.T, e *engEnv) ownerBriefOf {
	t.Helper()
	calls := executorCalls(e)
	if len(calls) == 0 {
		t.Fatal("no executor calls")
	}
	var b ownerBriefOf
	decodeBrief(t, calls[len(calls)-1].Brief, &b)
	return b
}

// wantPublishStop checks that the task waits in publishing with needs-owner
// and hit_stop on one open publish-time question of category, and returns
// that question.
func wantPublishStop(t *testing.T, e *engEnv, task model.Task, category string) model.Question {
	t.Helper()
	if task.State != model.TaskStatePublishing || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) || !task.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want publishing with needs-owner and hit_stop", task.State, task.Flags, task.HitStop)
	}
	qs := questionsOf(t, e, task.Key)
	q := qs[len(qs)-1]
	if q.HeadSHA != "" || q.Category != category || q.AnsweredAt != nil || q.Answer != "" || q.AnswerActor != "" ||
		q.Text == "" || !q.AskedAt.Equal(e.clock.Now()) {
		t.Fatalf("last question = %+v, want an open publish-time %s question asked now", q, category)
	}
	return q
}

// wantNoChange checks that no change exists in the store or on the forge.
func wantNoChange(t *testing.T, e *engEnv, key model.TaskKey) {
	t.Helper()
	if cs, err := e.store.ListChanges(t.Context(), key); err != nil || len(cs) != 0 {
		t.Errorf("stored changes = %v, %v; want none", cs, err)
	}
	if _, found, err := e.forge.FindChangeByTaskKey(t.Context(), key); err != nil || found {
		t.Errorf("forge change found=%v err=%v, want none", found, err)
	}
}

func TestTick_PublishPathPolicyAsksQuestion(t *testing.T) {
	s := newStopEnv(t, nil)
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{stopWorkflow, "on: push\n"}))
	task := s.tickUntilFlagged(t, 8)
	q := wantPublishStop(t, s.engEnv, task, "path-policy")
	if qs := questionsOf(t, s.engEnv, task.Key); len(qs) != 1 {
		t.Errorf("questions = %+v, want one", qs)
	}
	if !slices.Equal(q.Paths, []string{stopWorkflow}) || len(q.Entries) != 0 {
		t.Errorf("question paths %v entries %+v, want [%s] and none", q.Paths, q.Entries, stopWorkflow)
	}
	if !strings.Contains(q.Text, stopWorkflow) || !strings.Contains(q.Text, "never authorizes") {
		t.Errorf("question text = %q, want the path and that it is never authorized", q.Text)
	}
	if got := s.rec.eventStrings(); len(got) != 0 {
		t.Errorf("intent and write calls = %v, want none", got)
	}
	wantNoChange(t, s.engEnv, task.Key)
	if out := s.logs.String(); !strings.Contains(out, "task flagged") || !strings.Contains(out, "reason=path-policy") {
		t.Errorf("logs do not flag the task with reason=path-policy:\n%s", out)
	}
	// The flagged task waits: no answer, no step.
	tickN(t, s.engEnv, 2)
	if got := getTask(t, s.engEnv, task.Key); !reflect.DeepEqual(got, task) {
		t.Errorf("task = %+v, want unchanged %+v", got, task)
	}
	if n := len(executorCalls(s.engEnv)); n != 1 {
		t.Errorf("executor calls = %d, want 1", n)
	}
}

func TestTick_PublishHardStopAsksQuestion(t *testing.T) {
	s := newStopEnv(t, nil)
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{stopDockerfile, stopDocker1}))
	task := s.tickUntilFlagged(t, 8)
	q := wantPublishStop(t, s.engEnv, task, "hard-stop")
	want := []model.QuestionEntry{{Path: stopDockerfile, Mode: "100644", BlobID: blobOf(t, s.engEnv, stopDocker1)}}
	if !slices.Equal(q.Paths, []string{stopDockerfile}) || !reflect.DeepEqual(q.Entries, want) {
		t.Errorf("question paths %v entries %+v, want [%s] and %+v", q.Paths, q.Entries, stopDockerfile, want)
	}
	if !strings.Contains(q.Text, want[0].BlobID) || !strings.Contains(q.Text, "approves exactly these entries") {
		t.Errorf("question text = %q, want the entry and its effect", q.Text)
	}
	wantNoChange(t, s.engEnv, task.Key)
	if got := s.rec.eventStrings(); len(got) != 0 {
		t.Errorf("intent and write calls = %v, want none", got)
	}
}

func TestTick_PublishSecretsStopAsksNothing(t *testing.T) {
	s := newStopEnv(t, nil)
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	token := "gh" + "p_" + strings.Repeat("Y8", 18)
	s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{"src/tok.txt", "const k = \"" + token + "\"\n"}))
	task := s.tickUntilFlagged(t, 8)
	if task.State != model.TaskStatePublishing || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) || !task.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want publishing with needs-owner and hit_stop", task.State, task.Flags, task.HitStop)
	}
	if qs := questionsOf(t, s.engEnv, task.Key); len(qs) != 0 {
		t.Errorf("questions = %+v, want none", qs)
	}
	if !strings.Contains(s.logs.String(), "reason=secrets") {
		t.Errorf("logs do not flag the task with reason=secrets:\n%s", s.logs.String())
	}
	wantNoChange(t, s.engEnv, task.Key)
}

func TestTick_PublishStopAnswerReturnsToRunning(t *testing.T) {
	s := newStopEnv(t, nil)
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{stopWorkflow, "on: push\n"}),
		executorWrites(stopEdit{"hello.txt", "hello\n"}))
	task := s.tickUntilFlagged(t, 8)
	q := wantPublishStop(t, s.engEnv, task, "path-policy")

	answerQuestion(t, s.engEnv, s.af, q)
	got := getTask(t, s.engEnv, task.Key)
	if got.State != model.TaskStateRunning || len(got.Flags) != 0 || !got.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want running without flags and with hit_stop", got.State, got.Flags, got.HitStop)
	}
	qs := questionsOf(t, s.engEnv, task.Key)
	now := s.clock.Now().UTC()
	if len(qs) != 1 || qs[0].Answer != "approved" || qs[0].AnswerActor != local.LocalOperator.ID ||
		qs[0].AnsweredAt == nil || !qs[0].AnsweredAt.Equal(now) {
		t.Fatalf("questions = %+v, want q answered by %s at %s", qs, local.LocalOperator.ID, now)
	}
	if n := len(executorCalls(s.engEnv)); n != 1 {
		t.Fatalf("executor calls after the answer tick = %d, want 1", n)
	}
	evs, err := s.store.ListEvents(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if last := evs[len(evs)-1]; last.Type != "transition" {
		t.Errorf("last event = %s, want transition", last.Type)
	}

	got = tickOnce(t, s.engEnv)
	if got.State != model.TaskStateCI || len(got.Flags) != 0 || !got.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want ci with hit_stop", got.State, got.Flags, got.HitStop)
	}
	if runs := executorRuns(t, s.engEnv, task.Key, model.RunPurposeInitial); len(runs) != 2 {
		t.Errorf("initial runs = %d, want 2", len(runs))
	}
	b := lastExecutorBrief(t, s.engEnv)
	if len(b.OwnerAnswers) != 1 || b.OwnerAnswers[0].Question != q.Text || b.OwnerAnswers[0].Answer != "approved" {
		t.Errorf("brief owner answers = %+v, want the answered question", b.OwnerAnswers)
	}
	calls := executorCalls(s.engEnv)
	if strings.Contains(string(calls[0].Brief), "ownerAnswers") {
		t.Errorf("first executor brief = %s, want no ownerAnswers key", calls[0].Brief)
	}
	for _, c := range s.agent.Calls() {
		if c.Role == model.RolePlanner && strings.Contains(string(c.Brief), "ownerAnswers") {
			t.Errorf("planner brief = %s, want no ownerAnswers key", c.Brief)
		}
	}
	if len(questionsOf(t, s.engEnv, task.Key)) != 1 {
		t.Errorf("a clean rerun asked a new question")
	}
}

func TestTick_PublishStopAnswerWithChangeReturnsToFixing(t *testing.T) {
	s := newStopEnv(t, nil)
	s.scriptHappyPath()
	s.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding("f1", ""))})
	s.agent.Script(model.RoleExecutor,
		executorWrites(stopEdit{stopDockerfile, stopDocker1}, stopEdit{"hello.txt", "hello world\n"}),
		executorWrites(stopEdit{stopDockerfile, stopDocker1}, stopEdit{"hello.txt", "hello world\n"}))
	task := s.tickUntilFlagged(t, 12)
	q := wantPublishStop(t, s.engEnv, task, "hard-stop")
	rev1 := storedChange(t, s.engEnv, task.Key)
	opens := countCreates(s.engEnv, model.IntentOperationOpenChange)

	answerQuestion(t, s.engEnv, s.af, q)
	got := getTask(t, s.engEnv, task.Key)
	if got.State != model.TaskStateFixing || len(got.Flags) != 0 || !got.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want fixing without flags and with hit_stop", got.State, got.Flags, got.HitStop)
	}

	got = tickOnce(t, s.engEnv)
	if got.State != model.TaskStateCI || len(got.Flags) != 0 || !got.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want ci with hit_stop", got.State, got.Flags, got.HitStop)
	}
	cr := executorRuns(t, s.engEnv, task.Key, model.RunPurposeCorrection)
	if len(cr) != 2 || cr[1].HeadSHA != rev1.HeadSHA {
		t.Errorf("correction runs = %+v, want a second one on %s", cr, rev1.HeadSHA)
	}
	b := lastExecutorBrief(t, s.engEnv)
	if b.Purpose != model.RunPurposeCorrection || len(b.OwnerAnswers) != 1 || b.OwnerAnswers[0].Question != q.Text ||
		b.OwnerAnswers[0].Answer != "approved" {
		t.Errorf("correction brief = %+v, want the owner answer", b)
	}
	rev2 := storedChange(t, s.engEnv, task.Key)
	if rev2.ID != rev1.ID || rev2.Revision != 2 || rev2.HeadSHA == rev1.HeadSHA {
		t.Errorf("stored change = %+v, want revision 2 of %s", rev2, rev1.ID)
	}
	if n := countCreates(s.engEnv, model.IntentOperationOpenChange); n != opens {
		t.Errorf("open-change intents = %d, want %d (no new change)", n, opens)
	}
	if qs := questionsOf(t, s.engEnv, task.Key); len(qs) != 1 {
		t.Errorf("questions = %+v, want only the answered one", qs)
	}
}

func TestTick_PublishStopAnswersIgnored(t *testing.T) {
	s := newStopEnv(t, nil)
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{stopWorkflow, "on: push\n"}))
	task := s.tickUntilFlagged(t, 8)
	q := wantPublishStop(t, s.engEnv, task, "path-policy")
	s.af.setAnswers(
		ports.Answer{ID: "a-stranger", Body: "go", Author: ports.Identity{ID: "stranger"}, At: q.AskedAt.Add(time.Hour)},
		ports.Answer{ID: "a-early", Body: "go", Author: local.LocalOperator, At: q.AskedAt},
	)
	before := len(s.logs.String())
	nEvents := eventCount(t, s.engEnv, task.Key)
	tickN(t, s.engEnv, 1)
	if got := getTask(t, s.engEnv, task.Key); !reflect.DeepEqual(got, task) {
		t.Errorf("task = %+v, want unchanged %+v", got, task)
	}
	if got := questionsOf(t, s.engEnv, task.Key); !reflect.DeepEqual(got, []model.Question{q}) {
		t.Errorf("questions = %+v, want unchanged %+v", got, q)
	}
	if n := eventCount(t, s.engEnv, task.Key); n != nEvents {
		t.Errorf("events = %d, want %d", n, nEvents)
	}
	if n := len(executorCalls(s.engEnv)); n != 1 {
		t.Errorf("executor calls = %d, want 1", n)
	}
	out := s.logs.String()[before:]
	for _, line := range []string{"answer ignored: author not allowed", "answer ignored: not after the question"} {
		if n := strings.Count(out, line); n != 1 {
			t.Errorf("%q logged %d times, want 1; logs:\n%s", line, n, out)
		}
	}
}

func TestTick_HeadlessQuestionFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, category, log string
	}{
		{"unknown category", "other", "headless question of an unknown category left alone"},
		{"publish-time question outside publishing", "path-policy", "publish-time question on a task not in publishing left alone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStopEnv(t, nil)
			tickN(t, s.engEnv, 1)
			s.key = s.candidateKey(t)
			task := getTask(t, s.engEnv, s.key)
			now := s.clock.Now()
			task.Flags, task.UpdatedAt = []model.TaskFlag{model.TaskFlagNeedsOwner}, now
			q := model.Question{Key: task.Key, ID: "q-test", Category: tc.category, Text: "test question", AskedAt: now}
			if err := s.store.AskQuestion(t.Context(), task, q, model.Event{Key: task.Key, Type: "flag", At: now}); err != nil {
				t.Fatal(err)
			}
			task = getTask(t, s.engEnv, task.Key)
			qs := questionsOf(t, s.engEnv, task.Key)
			if err := s.clock.Advance(time.Minute); err != nil {
				t.Fatal(err)
			}
			s.af.setAnswers(ports.Answer{ID: "a-ok", Body: "go", Author: local.LocalOperator, At: now.Add(time.Second)})
			nEvents := eventCount(t, s.engEnv, task.Key)
			tickN(t, s.engEnv, 2)
			if got := getTask(t, s.engEnv, task.Key); !reflect.DeepEqual(got, task) {
				t.Errorf("task = %+v, want unchanged %+v", got, task)
			}
			if got := questionsOf(t, s.engEnv, task.Key); !reflect.DeepEqual(got, qs) {
				t.Errorf("questions = %+v, want unchanged %+v", got, qs)
			}
			if n := eventCount(t, s.engEnv, task.Key); n != nEvents {
				t.Errorf("events = %d, want %d", n, nEvents)
			}
			if n := len(s.agent.Calls()); n != 0 {
				t.Errorf("agent calls = %d, want 0", n)
			}
			if !strings.Contains(s.logs.String(), tc.log) {
				t.Errorf("logs do not say %q:\n%s", tc.log, s.logs.String())
			}
		})
	}
}

func TestTick_PublishStopApprovedRerunPublishes(t *testing.T) {
	s := newStopEnv(t, nil)
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{stopDockerfile, stopDocker1}),
		executorWrites(stopEdit{stopDockerfile, stopDocker1}))
	task := s.tickUntilFlagged(t, 8)
	q := wantPublishStop(t, s.engEnv, task, "hard-stop")

	// A restart between the ask and the answer keeps both.
	s.reopenStore(t)
	s.engine = s.newEngine(t, nil)
	answerQuestion(t, s.engEnv, s.af, q)
	if got := getTask(t, s.engEnv, task.Key); got.State != model.TaskStateRunning || len(got.Flags) != 0 {
		t.Fatalf("task = %s %v, want running without flags", got.State, got.Flags)
	}

	got := tickOnce(t, s.engEnv)
	if got.State != model.TaskStateCI || len(got.Flags) != 0 || !got.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want ci with hit_stop", got.State, got.Flags, got.HitStop)
	}
	c := storedChange(t, s.engEnv, task.Key)
	if out := engGit(t, s.git, s.bare, "show", c.HeadSHA+":"+stopDockerfile); out+"\n" != stopDocker1 {
		t.Errorf("published Dockerfile = %q, want %q", out, stopDocker1)
	}
	if qs := questionsOf(t, s.engEnv, task.Key); len(qs) != 1 || qs[0].AnsweredAt == nil {
		t.Errorf("questions = %+v, want only the answered one", qs)
	}
}

func TestTick_PublishStopRefusedAgain(t *testing.T) {
	t.Run("forbidden path again", func(t *testing.T) {
		s := newStopEnv(t, nil)
		s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
		s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{stopWorkflow, "on: push\n"}),
			executorWrites(stopEdit{stopWorkflow, "on: push\n"}, stopEdit{"hello.txt", "hello\n"}),
			executorWrites(stopEdit{"hello.txt", "hello\n"}))
		task := s.tickUntilFlagged(t, 8)
		q1 := wantPublishStop(t, s.engEnv, task, "path-policy")
		answerQuestion(t, s.engEnv, s.af, q1)
		task = tickOnce(t, s.engEnv)
		q2 := wantPublishStop(t, s.engEnv, task, "path-policy")
		qs := questionsOf(t, s.engEnv, task.Key)
		if len(qs) != 2 || qs[0].AnsweredAt == nil || qs[1].ID != q2.ID {
			t.Fatalf("questions = %+v, want the first answered and a second open one", qs)
		}
		wantNoChange(t, s.engEnv, task.Key)

		// The second answer reruns with both answers, oldest first.
		if err := s.clock.Advance(time.Minute); err != nil {
			t.Fatal(err)
		}
		s.af.setAnswers(
			ports.Answer{ID: "a-ok", Body: "approved", Author: local.LocalOperator, At: q1.AskedAt.Add(time.Second)},
			ports.Answer{ID: "a-two", Body: "drop the workflow", Author: local.LocalOperator, At: q2.AskedAt.Add(time.Second)},
		)
		tickN(t, s.engEnv, 1)
		got := tickOnce(t, s.engEnv)
		if got.State != model.TaskStateCI || !got.HitStop {
			t.Fatalf("task = %s %v hitStop %v, want ci with hit_stop", got.State, got.Flags, got.HitStop)
		}
		b := lastExecutorBrief(t, s.engEnv)
		if len(b.OwnerAnswers) != 2 || b.OwnerAnswers[0].Question != q1.Text || b.OwnerAnswers[0].Answer != "approved" ||
			b.OwnerAnswers[1].Question != q2.Text || b.OwnerAnswers[1].Answer != "drop the workflow" {
			t.Errorf("brief owner answers = %+v, want both in asked order", b.OwnerAnswers)
		}
	})
	t.Run("hard stop with other content", func(t *testing.T) {
		s := newStopEnv(t, nil)
		s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
		s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{stopDockerfile, stopDocker1}),
			executorWrites(stopEdit{stopDockerfile, stopDocker2}))
		task := s.tickUntilFlagged(t, 8)
		q1 := wantPublishStop(t, s.engEnv, task, "hard-stop")
		answerQuestion(t, s.engEnv, s.af, q1)
		task = tickOnce(t, s.engEnv)
		q2 := wantPublishStop(t, s.engEnv, task, "hard-stop")
		blob := blobOf(t, s.engEnv, stopDocker2)
		if len(q2.Entries) != 1 || q2.Entries[0].BlobID != blob || q2.Entries[0].BlobID == q1.Entries[0].BlobID {
			t.Errorf("second question entries = %+v, want the new blob %s", q2.Entries, blob)
		}
		if qs := questionsOf(t, s.engEnv, task.Key); len(qs) != 2 {
			t.Errorf("questions = %d, want 2", len(qs))
		}
		wantNoChange(t, s.engEnv, task.Key)
	})
}

func TestTick_PublishStopSyncBriefCarriesAnswer(t *testing.T) {
	s := newStopEnv(t, mergeIntegration)
	s.scriptToMerge()
	s.agent.Script(model.RoleExecutor,
		executorWrites(stopEdit{"hello.txt", "hello merged\n"}, stopEdit{stopWorkflow, "on: push\n"}),
		executorWrites(stopEdit{"hello.txt", "hello merged\n"}))
	task := s.tickUntil(t, 15, model.TaskStateMerge)
	pushBase(t, s.engEnv, map[string]string{"hello.txt": "base hello\n"})
	tickOnce(t, s.engEnv) // merge sees the conflict: fixing
	task = tickOnce(t, s.engEnv)
	q := wantPublishStop(t, s.engEnv, task, "path-policy")
	rev1 := storedChange(t, s.engEnv, task.Key)

	answerQuestion(t, s.engEnv, s.af, q)
	if got := getTask(t, s.engEnv, task.Key); got.State != model.TaskStateFixing || len(got.Flags) != 0 {
		t.Fatalf("task = %s %v, want fixing without flags", got.State, got.Flags)
	}
	got := tickOnce(t, s.engEnv)
	if got.State != model.TaskStateCI || !got.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want ci with hit_stop", got.State, got.Flags, got.HitStop)
	}
	b := lastExecutorBrief(t, s.engEnv)
	if b.Purpose != model.RunPurposeSync || len(b.OwnerAnswers) != 1 || b.OwnerAnswers[0].Question != q.Text {
		t.Errorf("sync brief = %+v, want the owner answer", b)
	}
	if c := storedChange(t, s.engEnv, task.Key); c.Revision != rev1.Revision+1 {
		t.Errorf("stored change revision = %d, want %d", c.Revision, rev1.Revision+1)
	}
}

func TestTick_PublishStopAnsweredRevisionNeverMergesAlone(t *testing.T) {
	s := newStopEnv(t, func(st *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(st, d)
		// A Dockerfile revision is sensitive: r2 runs on the deep tier.
		st.Routing.Tiers.Deep = st.Routing.Tiers.Standard
	})
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	s.agent.Script(model.RoleExecutor,
		executorWrites(stopEdit{stopDockerfile, stopDocker1}, stopEdit{"hello.txt", "hello\n"}),
		executorWrites(stopEdit{stopDockerfile, stopDocker1}, stopEdit{"hello.txt", "hello\n"}))
	s.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApprove)})
	s.agent.Script(model.RoleR2, fakes.AgentStep{Result: []byte(reviewerApproveR2)})
	before := mainTip(t, s.engEnv)
	task := s.tickUntilFlagged(t, 8)
	q := wantPublishStop(t, s.engEnv, task, "hard-stop")
	answerQuestion(t, s.engEnv, s.af, q)
	task = s.tickUntil(t, 8, model.TaskStateMerge)
	tickN(t, s.engEnv, 3)
	got := getTask(t, s.engEnv, task.Key)
	if got.State != model.TaskStateMerge || len(got.Flags) != 0 || !got.HitStop {
		t.Errorf("task = %s %v hitStop %v, want merge without flags and with hit_stop", got.State, got.Flags, got.HitStop)
	}
	if n := countCreates(s.engEnv, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
	if after := mainTip(t, s.engEnv); after != before {
		t.Errorf("integration tip = %s, want unchanged %s", after, before)
	}
	if qs := questionsOf(t, s.engEnv, task.Key); len(qs) != 1 {
		t.Errorf("questions = %+v, want only the answered one", qs)
	}
	for _, c := range s.agent.Calls() {
		if (c.Role == model.RoleR1 || c.Role == model.RoleR2) && strings.Contains(string(c.Brief), "ownerAnswers") {
			t.Errorf("reviewer brief = %s, want no ownerAnswers key", c.Brief)
		}
	}
}
