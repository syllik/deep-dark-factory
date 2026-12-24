package daemon_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/forge/local"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy/signature"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
)

// answerForge passes every check of every head, returns scripted answers
// and counts the answer and change reads.
type answerForge struct {
	ports.Forge
	mu          sync.Mutex
	answers     []ports.Answer
	answerReads int
	changeReads int
}

func (f *answerForge) ReadChecks(_ context.Context, head string) ([]ports.Check, error) {
	return []ports.Check{{Name: "verify", HeadSHA: head, Completed: true, Passed: true, Run: 1}}, nil
}

func (f *answerForge) ReadAnswers(context.Context, model.TaskSource) ([]ports.Answer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answerReads++
	return slices.Clone(f.answers), nil
}

func (f *answerForge) FindChangeByTaskKey(ctx context.Context, key model.TaskKey) (ports.ChangeInfo, bool, error) {
	f.mu.Lock()
	f.changeReads++
	f.mu.Unlock()
	return f.Forge.FindChangeByTaskKey(ctx, key)
}

func (f *answerForge) setAnswers(as ...ports.Answer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = as
}

func (f *answerForge) counts() (answers, changes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.answerReads, f.changeReads
}

// refusalEnv is an engine that may merge over an answerForge, with its logs
// kept, and its task in merge.
func refusalEnv(t *testing.T) (*engEnv, *answerForge, *syncBuffer, model.Task) {
	t.Helper()
	logs := &syncBuffer{}
	var af *answerForge
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		withLogs(logs)(s, d)
		af = &answerForge{Forge: d.Forge}
		d.Forge = af
	})
	e.addInbox(t)
	e.scriptToMerge()
	return e, af, logs, e.tickUntil(t, 15, model.TaskStateMerge)
}

// changeRecordPath is the forge-local record of change id.
func changeRecordPath(e *engEnv, id string) string {
	return filepath.Join(e.dataDir, "forge-local", engProject, "changes", id+".json")
}

// editChangeRecord sets field of the forge-local change record id to v, as
// the operator does by editing the record.
func editChangeRecord(t *testing.T, e *engEnv, id, field string, v any) {
	t.Helper()
	p := changeRecordPath(e, id)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m[field] = v
	if b, err = json.MarshalIndent(m, "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// pushHead commits files on the change branch of key outside DDF, points
// the forge-local record and the stored change at the new head, signs
// approving r1 and r2 reviews for it and returns it.
func pushHead(t *testing.T, e *engEnv, task model.Task, files map[string]string) string {
	t.Helper()
	c := storedChange(t, e, task.Key)
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	engGit(t, e.git, dir, "clone", "-q", "--branch", c.Branch, engFileURL(e.bare), work)
	writeFiles(t, work, files)
	engGit(t, e.git, work, "add", "-A")
	engGit(t, e.git, work, "commit", "-q", "-m", "head change")
	engGit(t, e.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+c.Branch)
	head := engGit(t, e.git, work, "rev-parse", "HEAD")
	editChangeRecord(t, e, c.ID, "headSha", head)
	c.HeadSHA, c.UpdatedAt = head, e.clock.Now()
	if err := e.store.UpdateChange(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	for _, role := range []model.Role{model.RoleR1, model.RoleR2} {
		signReview(t, e, task, c, role, head)
	}
	return head
}

// signReview stores an approving review of role on head, signed with the
// engine's key, for a test run of that role. An r2 review is marked deep: the
// callers push hard-stop paths, which are sensitive.
func signReview(t *testing.T, e *engEnv, task model.Task, c model.Change, role model.Role, head string) {
	t.Helper()
	ctx := t.Context()
	runID := "test-run-" + string(role) + "-" + head[:12]
	if err := e.store.CreateRun(ctx, model.Run{
		Key: task.Key, ID: runID, Role: role, Purpose: model.RunPurposeReview, Attempt: 1, HeadSHA: head,
		Status: model.RunStatusRunning, Provider: engProvider,
		Routing:   model.RoutingEntry{Adapter: "fake", Provider: engProvider, Model: "fake-model"},
		StartedAt: e.clock.Now(),
	}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	round, err := e.store.NextReviewRound(ctx, task.Key, c.ID, role)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := signature.FindingsDigest(nil)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := e.signer.Sign(signature.Payload{
		Version: signature.Version, KeyID: e.signer.KeyID(), TaskKey: task.Key, Forge: task.Forge,
		Repository: task.Repository, ChangeID: c.ID, Head: head, Role: role, Round: round,
		Verdict: model.ReviewVerdictApprove, FindingsDigest: digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreateReview(ctx, model.Review{
		Key: task.Key, ID: runID + "-review", ChangeID: c.ID, Role: role, HeadSHA: head, Round: round,
		Verdict: model.ReviewVerdictApprove, FindingsDigest: digest, SigVersion: signature.Version, KeyID: e.signer.KeyID(),
		Signature: sig, Deep: role == model.RoleR2, RunID: runID, CreatedAt: e.clock.Now(),
	}, nil); err != nil {
		t.Fatalf("store review: %v", err)
	}
}

func questionsOf(t *testing.T, e *engEnv, key model.TaskKey) []model.Question {
	t.Helper()
	qs, err := e.store.ListQuestions(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	return qs
}

func tickN(t *testing.T, e *engEnv, n int) {
	t.Helper()
	for i := range n {
		if err := e.engine.Tick(t.Context()); err != nil {
			t.Fatalf("tick %d: %v", i+1, err)
		}
	}
}

func eventCount(t *testing.T, e *engEnv, key model.TaskKey) int {
	t.Helper()
	evs, err := e.store.ListEvents(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

// askedEnv is a refusalEnv whose task was asked about a head with files.
func askedEnv(t *testing.T, files map[string]string) (*engEnv, *answerForge, *syncBuffer, model.Task, model.Question) {
	t.Helper()
	e, af, logs, task := refusalEnv(t)
	head := pushHead(t, e, task, files)
	tickN(t, e, 1)
	task = getTask(t, e, task.Key)
	qs := questionsOf(t, e, task.Key)
	if len(qs) != 1 || qs[0].HeadSHA != head || qs[0].AnsweredAt != nil {
		t.Fatalf("questions = %+v, want one open question on %s", qs, head)
	}
	if !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) || !task.HitStop {
		t.Fatalf("task flags %v hitStop %v, want needs-owner with hit_stop", task.Flags, task.HitStop)
	}
	return e, af, logs, task, qs[0]
}

// answer scripts an accepted owner answer after q and runs the answer tick.
func answerQuestion(t *testing.T, e *engEnv, af *answerForge, q model.Question) {
	t.Helper()
	if err := e.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	af.setAnswers(ports.Answer{ID: "a-ok", Body: "approved", Author: local.LocalOperator, At: q.AskedAt.Add(time.Second)})
	tickN(t, e, 1)
}

func TestTick_AnswerIgnoredThenAccepted(t *testing.T) {
	e, af, _, task, q := askedEnv(t, map[string]string{"Dockerfile": "FROM scratch\n"})
	af.setAnswers(
		ports.Answer{ID: "a-stranger", Body: "go", Author: ports.Identity{ID: "stranger"}, At: q.AskedAt.Add(time.Hour)},
		ports.Answer{ID: "a-early", Body: "go", Author: local.LocalOperator, At: q.AskedAt},
		ports.Answer{ID: "a-before", Body: "go", Author: local.LocalOperator, At: q.AskedAt.Add(-time.Second)},
	)
	nEvents := eventCount(t, e, task.Key)
	tickN(t, e, 2)
	if got := getTask(t, e, task.Key); !reflect.DeepEqual(got, task) {
		t.Errorf("task = %+v, want unchanged %+v", got, task)
	}
	if got := questionsOf(t, e, task.Key); !reflect.DeepEqual(got, []model.Question{q}) {
		t.Errorf("questions = %+v, want unchanged %+v", got, q)
	}
	if n := eventCount(t, e, task.Key); n != nEvents {
		t.Errorf("events = %d, want %d", n, nEvents)
	}
	if reads, _ := af.counts(); reads != 2 {
		t.Errorf("answer reads = %d, want 2", reads)
	}

	if err := e.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	af.setAnswers(
		ports.Answer{ID: "a-stranger", Body: "go", Author: ports.Identity{ID: "stranger"}, At: q.AskedAt.Add(time.Hour)},
		ports.Answer{ID: "a-ok", Body: "approved", Author: local.LocalOperator, At: q.AskedAt.Add(time.Second)},
		ports.Answer{ID: "a-later", Body: "later", Author: local.LocalOperator, At: q.AskedAt.Add(2 * time.Second)},
	)
	_, changesBefore := af.counts()
	tickN(t, e, 1)
	got := getTask(t, e, task.Key)
	if len(got.Flags) != 0 || !got.HitStop || got.State != model.TaskStateMerge {
		t.Errorf("task = %s %v hitStop %v, want merge without flags and with hit_stop", got.State, got.Flags, got.HitStop)
	}
	qs := questionsOf(t, e, task.Key)
	now := e.clock.Now().UTC()
	if len(qs) != 1 || qs[0].Answer != "approved" || qs[0].AnswerActor != local.LocalOperator.ID ||
		qs[0].AnsweredAt == nil || !qs[0].AnsweredAt.Equal(now) {
		t.Errorf("questions = %+v, want q answered by %s at %s", qs, local.LocalOperator.ID, now)
	}
	if n := eventCount(t, e, task.Key); n != nEvents+1 {
		t.Errorf("events = %d, want %d", n, nEvents+1)
	}
	if _, changes := af.counts(); changes != changesBefore {
		t.Errorf("change reads in the answer tick = %d, want 0 (no other step)", changes-changesBefore)
	}
	if n := countCreates(e, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
}

func TestTick_AnswerNotReadWithoutQuestion(t *testing.T) {
	e, af, _, task := refusalEnv(t)
	// A needs-owner flag that records no question, as a Planner ASK sets it.
	task.Flags, task.UpdatedAt = []model.TaskFlag{model.TaskFlagNeedsOwner}, e.clock.Now()
	if err := e.store.UpdateTask(t.Context(), task, model.Event{Key: task.Key, Type: "flag", At: e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	task = getTask(t, e, task.Key)
	af.setAnswers(ports.Answer{ID: "a-ok", Body: "go", Author: local.LocalOperator, At: e.clock.Now().Add(time.Hour)})
	nEvents := eventCount(t, e, task.Key)
	tickN(t, e, 2)
	if got := getTask(t, e, task.Key); !reflect.DeepEqual(got, task) {
		t.Errorf("task = %+v, want unchanged %+v", got, task)
	}
	if reads, _ := af.counts(); reads != 0 {
		t.Errorf("answer reads = %d, want 0", reads)
	}
	if n := eventCount(t, e, task.Key); n != nEvents {
		t.Errorf("events = %d, want %d", n, nEvents)
	}
}

func TestTick_AnsweredHeadStaysAtHitStop(t *testing.T) {
	for _, tc := range []struct {
		name     string
		files    map[string]string
		refusals string
	}{
		{"hard stop", map[string]string{"Dockerfile": "FROM scratch\n"}, "refusals=hit-stop\n"},
		{"path policy", map[string]string{".github/workflows/ci.yml": "on: push\n"}, "refusals=hit-stop,path-policy\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, af, logs, task, q := askedEnv(t, tc.files)
			answerQuestion(t, e, af, q)
			before := len(logs.String())
			tickN(t, e, 2)
			got := getTask(t, e, task.Key)
			if got.State != model.TaskStateMerge || len(got.Flags) != 0 || !got.HitStop {
				t.Errorf("task = %s %v hitStop %v, want merge without flags and with hit_stop", got.State, got.Flags, got.HitStop)
			}
			if qs := questionsOf(t, e, task.Key); len(qs) != 1 {
				t.Errorf("questions = %+v, want only the answered one", qs)
			}
			if n := countCreates(e, model.IntentOperationMerge); n != 0 {
				t.Errorf("merge intents = %d, want 0", n)
			}
			out := logs.String()[before:]
			if n := strings.Count(out, tc.refusals); n != 2 {
				t.Errorf("merge refusals logged %d times as %q, want 2; logs:\n%s", n, tc.refusals, out)
			}
			if strings.Contains(out, "hard-stop-unapproved") {
				t.Errorf("logs after the answer name hard-stop-unapproved:\n%s", out)
			}
		})
	}
}

func TestTick_ApprovedEntriesCarryToLaterHeads(t *testing.T) {
	e, af, _, task, q := askedEnv(t, map[string]string{"Dockerfile": "FROM scratch\n"})
	answerQuestion(t, e, af, q)

	// A new head with the same Dockerfile entry asks nothing new.
	pushHead(t, e, task, map[string]string{"hello.txt": "hello again\n"})
	tickN(t, e, 1)
	got := getTask(t, e, task.Key)
	if got.State != model.TaskStateMerge || len(got.Flags) != 0 {
		t.Errorf("task = %s %v, want merge without flags", got.State, got.Flags)
	}
	if qs := questionsOf(t, e, task.Key); len(qs) != 1 {
		t.Fatalf("questions = %+v, want only the answered one", qs)
	}

	// Another Dockerfile blob asks once for that head.
	h3 := pushHead(t, e, task, map[string]string{"Dockerfile": "FROM scratch\nRUN true\n"})
	tickN(t, e, 2)
	got = getTask(t, e, task.Key)
	if !slices.Equal(got.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) || !got.HitStop || got.State != model.TaskStateMerge {
		t.Errorf("task = %s %v hitStop %v, want merge with needs-owner", got.State, got.Flags, got.HitStop)
	}
	qs := questionsOf(t, e, task.Key)
	if len(qs) != 2 || qs[1].HeadSHA != h3 || qs[1].AnsweredAt != nil || qs[1].Category != "hard-stop-unapproved" ||
		len(qs[1].Entries) != 1 || qs[1].Entries[0].BlobID == q.Entries[0].BlobID {
		t.Errorf("questions = %+v, want a second open question on %s with another Dockerfile blob", qs, h3)
	}
	if n := countCreates(e, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
}

// A flagged reverted task without a stored question gets exactly one, asked
// as of the revert; only an allowed answer strictly after that time counts.
func TestTick_RevertedQuestionAskedOnce(t *testing.T) {
	r := newRerunEnv(t, nil)
	doneWithMerge(t, r.engEnv)
	r.red(t)
	r.crash(t, crashAsk)
	r.restart(t, nil)
	wantReadyOwner(t, getTask(t, r.engEnv, r.key))
	if qs := questionsOf(t, r.engEnv, r.key); len(qs) != 0 {
		t.Fatalf("questions = %+v, want none before the tick", qs)
	}
	for range 2 {
		wantReadyOwner(t, r.next(t))
	}
	r.restart(t, nil)
	wantReadyOwner(t, r.next(t))

	rv := r.changesOf(t, model.ChangeKindRevert)[0]
	qs := questionsOf(t, r.engEnv, r.key)
	if len(qs) != 1 || qs[0].Category != "reverted" || !qs[0].AskedAt.Equal(rv.CreatedAt) || qs[0].HeadSHA != "" ||
		len(qs[0].Entries) != 0 || len(qs[0].Paths) != 0 || qs[0].AnsweredAt != nil {
		t.Fatalf("questions = %+v, want one open reverted question asked at %s", qs, rv.CreatedAt)
	}

	r.mergeRevert(t, rv)
	r.af.setAnswers(
		ports.Answer{ID: "a-stranger", Body: "go", Author: ports.Identity{ID: "stranger"}, At: r.clock.Now()},
		ports.Answer{ID: "a-early", Body: "go", Author: local.LocalOperator, At: rv.CreatedAt},
	)
	for range 2 {
		wantReadyOwner(t, r.next(t))
	}
	if got := questionsOf(t, r.engEnv, r.key); !reflect.DeepEqual(got, qs) {
		t.Errorf("questions = %+v, want unchanged %+v", got, qs)
	}
	r.af.setAnswers(ports.Answer{ID: "a-ok", Body: "go", Author: local.LocalOperator, At: rv.CreatedAt.Add(time.Millisecond)})
	r.accepted(t)
}

// A reverted question on a task that is not in ready is left alone.
func TestTick_RevertedQuestionOutsideReadyLeftAlone(t *testing.T) {
	r := newRerunEnv(t, nil)
	r.mergeRevert(t, r.reverted(t))
	task := getTask(t, r.engEnv, r.key)
	task.State = model.TaskStateRunning
	if err := r.store.UpdateTask(t.Context(), task, model.Event{Key: task.Key, Type: "transition", At: r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	r.answer(t, "again")
	wantOwner(t, r.next(t), model.TaskStateRunning)
	if !strings.Contains(r.logs.String(), "reverted question on a task not in ready left alone") {
		t.Errorf("logs do not warn:\n%s", r.logs.String())
	}
}

// closedRevert runs a new task to its revert, closed on the forge without a
// merge, and forgets the commits looked up so far.
func closedRevert(t *testing.T, adjust func(*daemon.Settings, *daemon.Deps)) (*rerunEnv, model.Change) {
	t.Helper()
	r := newRerunEnv(t, adjust)
	rv := r.reverted(t)
	editChangeRecord(t, r.engEnv, rv.ID, "state", "closed")
	r.cs.looked()
	return r, rv
}

// wantLooked ticks once and checks which commits the search for a merged
// revert looked at.
func (r *rerunEnv) wantLooked(t *testing.T, what string, want ...string) {
	t.Helper()
	wantReadyOwner(t, r.next(t))
	if got := r.cs.looked(); !slices.Equal(got, want) {
		t.Errorf("%s: commits checked = %v, want %v", what, got, want)
	}
}

// The search for a merged revert checks each commit once per process (#243).
func TestTick_RevertSearchIsBounded(t *testing.T) {
	r, _ := closedRevert(t, nil)
	one := pushBase(t, r.engEnv, map[string]string{"one.txt": "one\n"})
	two := pushBase(t, r.engEnv, map[string]string{"two.txt": "two\n"})
	r.wantLooked(t, "first search", one, two)
	r.wantLooked(t, "unchanged tip")
	three := pushBase(t, r.engEnv, map[string]string{"three.txt": "three\n"})
	r.wantLooked(t, "one new commit", three)

	work := workClone(t, r.engEnv)
	engGit(t, r.git, work, "reset", "-q", "--hard", one)
	writeFiles(t, work, map[string]string{"four.txt": "four\n"})
	engGit(t, r.git, work, "add", "-A")
	engGit(t, r.git, work, "commit", "-q", "-m", "rewritten")
	engGit(t, r.git, work, "push", "-q", "--force-with-lease", "origin", "HEAD:refs/heads/"+engBranch)
	r.wantLooked(t, "rewritten branch", one, mainTip(t, r.engEnv))

	r.restart(t, nil)
	r.cs.looked()
	r.wantLooked(t, "after a restart", one, mainTip(t, r.engEnv))
}

// A commit that has the patch of the revert but is older than the revert
// change is not its merge.
func TestTick_RevertSearchStartsAtTheRevert(t *testing.T) {
	r := newRerunEnv(t, nil)
	doneWithMerge(t, r.engEnv)
	work := workClone(t, r.engEnv)
	engGit(t, r.git, work, "revert", "--no-edit", "HEAD")
	engGit(t, r.git, work, "revert", "--no-edit", "HEAD")
	engGit(t, r.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+engBranch)
	r.red(t)
	rv := r.revert(t)
	if older := engGit(t, r.git, work, "rev-parse", "HEAD~1^{tree}"); older != engGit(t, r.git, r.bare, "rev-parse", rv.HeadSHA+"^{tree}") {
		t.Fatal("the older commit does not undo the merge as the revert does")
	}
	editChangeRecord(t, r.engEnv, rv.ID, "state", "closed")
	r.answer(t, "again")
	for range 2 {
		wantReadyOwner(t, r.next(t))
	}
	if got := r.changesOf(t, model.ChangeKindRevert)[0]; got.MergeSHA != "" {
		t.Errorf("stored revert = %+v, want unmerged", got)
	}
}

// An unreadable commit holds only the task whose revert is searched.
func TestTick_RevertSearchUnreadableCommit(t *testing.T) {
	r, _ := closedRevert(t, nil)
	readable := pushBase(t, r.engEnv, map[string]string{"one.txt": "one\n"})
	broken := pushBase(t, r.engEnv, map[string]string{"broken.txt": "broken\n"})
	if err := r.git.Fetch(t.Context(), r.settings.CloneDir); err != nil {
		t.Fatal(err)
	}
	blob := engGit(t, r.git, r.bare, "rev-parse", broken+":broken.txt")
	if err := os.Remove(filepath.Join(r.settings.CloneDir, "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	addInboxFile(t, r.engEnv, "0002-world.task.md", "# Add world\n\nPlease add world.txt.\n")
	r.wantLooked(t, "first search", readable, broken) // takes in the second task
	tasks, err := r.store.ListTasks(t.Context())
	if err != nil || len(tasks) != 2 || tasks[1].State != model.TaskStateInbox {
		t.Fatalf("tasks = %+v, %v; want the second one in inbox", tasks, err)
	}
	r.wantLooked(t, "second search", broken)
	if got := getTask(t, r.engEnv, tasks[1].Key); got.State != model.TaskStatePlanning {
		t.Errorf("second task = %s, want planning (its step ran)", got.State)
	}
	if !strings.Contains(r.logs.String(), "the merge of the revert change cannot be searched") {
		t.Errorf("logs do not warn:\n%s", r.logs.String())
	}
}
