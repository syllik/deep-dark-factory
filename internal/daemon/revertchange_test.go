package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/forge/local"
	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/policy/signature"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

const (
	reviewerUnassessed = `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"REQUEST_CHANGES",` +
		`"findings":[{"id":"f1","severity":"P1","category":"correctness","evidence":"input gap: no diff"}],` +
		`"hardStopChecklist":[{"item":"secrets","status":"unassessed"}]}`
	reviewerHitAndUnassessed = `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"REQUEST_CHANGES",` +
		`"findings":[{"id":"f1","severity":"P1","category":"hard-stop","evidence":"touches a hard stop"},` +
		`{"id":"f2","severity":"P1","category":"correctness","evidence":"input gap: no diff"}],` +
		`"hardStopChecklist":[{"item":"secrets","status":"hit"},{"item":"purchases","status":"unassessed"}]}`
	reviewerHardStopFinding = `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"REQUEST_CHANGES",` +
		`"findings":[{"id":"f1","severity":"P1","category":"hard-stop","evidence":"touches a hard stop"}],` +
		`"hardStopChecklist":[{"item":"secrets","status":"clear"}]}`
	reviewerNoChecklist = `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"APPROVE","findings":[]}`
	reviewerMinor       = `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"APPROVE",` +
		`"findings":[{"id":"f1","severity":"P2","category":"docs","evidence":"minor"},{"id":"f2","severity":"P3","category":"docs","evidence":"minor"}],` +
		`"hardStopChecklist":[{"item":"secrets","status":"clear"}]}`
	// findingInputGap is the finding a reviewer adds for an unassessed item.
	findingInputGap = `{"id":"f1","severity":"P1","category":"correctness","evidence":"input gap: no diff"}`
)

// unassessedWith is a REQUEST_CHANGES of r1 with one unassessed checklist item
// and findings.
func unassessedWith(findings ...string) string {
	return `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"REQUEST_CHANGES","findings":[` + strings.Join(findings, ",") +
		`],"hardStopChecklist":[{"item":"secrets","status":"unassessed"}]}`
}

// rawR1 returns raw as the result of every r1 run while it is set.
type rawR1 struct {
	ports.Agent
	mu   sync.Mutex
	raw  []byte
	runs int
}

func (a *rawR1) Run(ctx context.Context, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
	a.mu.Lock()
	raw := a.raw
	if raw != nil && r.Role == model.RoleR1 {
		a.runs++
	}
	a.mu.Unlock()
	if raw == nil || r.Role != model.RoleR1 {
		return a.Agent.Run(ctx, r)
	}
	if _, err := r.Credentials.Credential(ctx); err != nil {
		return ports.AgentRunResult{}, err
	}
	return ports.AgentRunResult{Result: raw}, nil
}

// revertStepEnv is a rerunEnv whose task waits for its open revert change rv.
// The checks of the head of rv are missing until a test sets them.
type revertStepEnv struct {
	*rerunEnv
	rv model.Change
	// r1 and merges count the r1 runs and merge intents before the revert.
	r1, merges int
	// base is the integration tip the revert was opened on.
	base string
}

func newRevertStepEnv(t *testing.T, adjust func(*daemon.Settings, *daemon.Deps)) *revertStepEnv {
	t.Helper()
	s := &revertStepEnv{rerunEnv: newRerunEnv(t, adjust)}
	s.rv = s.reverted(t)
	s.base = mainTip(t, s.engEnv)
	s.r1, s.merges = roleCalls(s.engEnv, model.RoleR1), countCreates(s.engEnv, model.IntentOperationMerge)
	return s
}

func (s *revertStepEnv) green()              { s.ci.set(s.rv.HeadSHA, "green") }
func (s *revertStepEnv) script(rs ...string) { scriptR1(s.engEnv, rs...) }

func scriptR1(e *engEnv, results ...string) {
	for _, r := range results {
		e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(r)})
	}
}

// reviewed makes the checks green and ticks one approving review.
func (s *revertStepEnv) reviewed(t *testing.T) {
	t.Helper()
	s.green()
	s.script(reviewerApprove)
	wantReadyOwner(t, s.next(t))
	s.wantReviews(t, 1)
	s.wantOpen(t)
}

// stored is the stored revert change.
func (s *revertStepEnv) stored(t *testing.T) model.Change {
	t.Helper()
	rv := s.changesOf(t, model.ChangeKindRevert)
	if len(rv) != 1 || rv[0].ID != s.rv.ID {
		t.Fatalf("stored reverts = %+v, want only %s", rv, s.rv.ID)
	}
	return rv[0]
}

// leftEvents returns the revert-left-to-owner events of the task.
func (s *revertStepEnv) leftEvents(t *testing.T) []model.Event {
	t.Helper()
	evs, err := s.store.ListEvents(t.Context(), s.key)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(evs, func(ev model.Event) bool { return ev.Type != "revert-left-to-owner" })
}

func (s *revertStepEnv) wantReviews(t *testing.T, n int) {
	t.Helper()
	if rs := storedReviews(t, s.engEnv, getTask(t, s.engEnv, s.key), s.rv); len(rs) != n {
		t.Fatalf("reviews of the revert = %d, want %d; logs:\n%s", len(rs), n, s.logs.String())
	}
}

func (s *revertStepEnv) wantR1Runs(t *testing.T, n int) {
	t.Helper()
	if got := roleCalls(s.engEnv, model.RoleR1) - s.r1; got != n {
		t.Errorf("r1 runs on the revert = %d, want %d", got, n)
	}
}

func (s *revertStepEnv) wantMergeIntents(t *testing.T, n int) {
	t.Helper()
	if got := countCreates(s.engEnv, model.IntentOperationMerge) - s.merges; got != n {
		t.Errorf("merge intents of the revert = %d, want %d", got, n)
	}
}

// wantCommon checks what holds at every end: the task waits in ready with
// needs-owner on an open forge task, no Executor ran and there is one revert.
func (s *revertStepEnv) wantCommon(t *testing.T) {
	t.Helper()
	wantReadyOwner(t, getTask(t, s.engEnv, s.key))
	if s.candidateKey(t) != s.key {
		t.Error("the forge task is not open")
	}
	if n := len(executorCalls(s.engEnv)); n != 1 {
		t.Errorf("executor calls = %d, want 1", n)
	}
	if n := countCreates(s.engEnv, model.IntentOperationRevert); n != 1 {
		t.Errorf("revert intents = %d, want 1", n)
	}
	if qs := questionsOf(t, s.engEnv, s.key); slices.IndexFunc(qs, func(q model.Question) bool { return q.AnsweredAt == nil && q.Category != "reverted" }) >= 0 {
		t.Errorf("questions = %+v, want no new open one", qs)
	}
}

// wantOpen checks that the revert is neither merged nor left to the owner.
func (s *revertStepEnv) wantOpen(t *testing.T) {
	t.Helper()
	s.wantCommon(t)
	if rv := s.stored(t); rv.MergeSHA != "" || !rv.Open {
		t.Errorf("stored revert = %+v, want open", rv)
	}
	if evs := s.leftEvents(t); len(evs) != 0 {
		t.Errorf("left events = %+v, want none; logs:\n%s", evs, s.logs.String())
	}
}

// wantLeft checks that the revert was left to the owner once and that later
// ticks do nothing more on it.
func (s *revertStepEnv) wantLeft(t *testing.T, hitStop bool) {
	t.Helper()
	check := func() {
		t.Helper()
		s.wantCommon(t)
		rv := s.stored(t)
		if evs := s.leftEvents(t); len(evs) != 1 || !slices.Equal(evs[0].Commits, []string{rv.HeadSHA}) {
			t.Fatalf("left events = %+v, want one for %s; logs:\n%s", evs, rv.HeadSHA, s.logs.String())
		}
		if got := getTask(t, s.engEnv, s.key).HitStop; got != hitStop {
			t.Errorf("hitStop = %v, want %v", got, hitStop)
		}
	}
	check()
	calls, r1 := len(s.rec.eventStrings()), roleCalls(s.engEnv, model.RoleR1)
	for range 2 {
		s.next(t)
	}
	check()
	if got := s.rec.eventStrings(); len(got) != calls {
		t.Errorf("writes after leaving = %v, want none", got[calls:])
	}
	if n := roleCalls(s.engEnv, model.RoleR1); n != r1 {
		t.Errorf("r1 calls after leaving = %d, want %d", n, r1)
	}
}

// wantMerged checks that DDF stored the revert as merged at the integration
// tip, exactly once, and that the reverted file is gone.
func (s *revertStepEnv) wantMerged(t *testing.T) {
	t.Helper()
	s.wantCommon(t)
	rv, tip := s.stored(t), mainTip(t, s.engEnv)
	if rv.MergeSHA != tip || rv.Open || rv.MergedAt == nil {
		t.Fatalf("stored revert = %+v, want merged as %s; logs:\n%s", rv, tip, s.logs.String())
	}
	if evs := s.leftEvents(t); len(evs) != 0 {
		t.Errorf("left events = %+v, want none", evs)
	}
	if files := engGit(t, s.git, s.bare, "ls-tree", "--name-only", tip); strings.Contains(files, "hello.txt") {
		t.Errorf("files at the tip = %q, want no hello.txt", files)
	}
	s.wantCommits(t, 1)
}

// wantCommits checks the number of commits on the integration branch since the
// revert was opened that delete the reverted file.
func (s *revertStepEnv) wantCommits(t *testing.T, n int) {
	t.Helper()
	out := engGit(t, s.git, s.bare, "log", "--first-parent", "--format=%H", "--diff-filter=D", s.base+"..refs/heads/"+engBranch, "--", "hello.txt")
	if got := len(strings.Fields(out)); got != n {
		t.Errorf("merge commits of the revert = %d, want %d", got, n)
	}
}

func (s *revertStepEnv) wantPending(t *testing.T, n int) {
	t.Helper()
	p, err := s.store.PendingIntents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(p) != n {
		t.Errorf("pending intents = %+v, want %d", p, n)
	}
}

func TestTick_RevertMergedByDaemonThenRerun(t *testing.T) {
	t.Run("answer after the merge", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		s.next(t)
		s.wantMerged(t)
		s.wantR1Runs(t, 1)
		s.wantMergeIntents(t, 1)
		s.wantPending(t, 0)
		s.next(t)
		s.wantMerged(t)
		s.answer(t, "again")
		s.accepted(t)
		s.scriptRun("hello again\n")
		s.until(t, model.TaskStateDone)
		s.wantSecondDone(t)
	})
	t.Run("answer before the merge", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.answer(t, "again")
		s.reviewed(t)
		s.accepted(t) // the tick that merges the revert
		if rv := s.stored(t); rv.MergeSHA != mainTip(t, s.engEnv) {
			t.Errorf("stored revert = %+v, want merged at the tip", rv)
		}
		s.scriptRun("hello again\n")
		s.until(t, model.TaskStateDone)
		s.wantSecondDone(t)
	})
}

func TestTick_RevertChecks(t *testing.T) {
	t.Run("green after one rerun", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.ci.set(s.rv.HeadSHA, "red")
		s.next(t)
		s.wantOpen(t)
		if n := len(rerunIntents(t, s.engEnv, s.key, s.rv.HeadSHA)); n != 1 {
			t.Fatalf("rerun intents = %d, want 1", n)
		}
		s.reviewed(t)
		flakes, err := s.store.ListFlakes(t.Context(), s.key)
		if err != nil || len(flakes) != 1 || flakes[0].ChangeID != s.rv.ID || flakes[0].HeadSHA != s.rv.HeadSHA {
			t.Fatalf("flakes = %+v, %v; want one of the revert head", flakes, err)
		}
		s.next(t)
		s.wantMerged(t)
		if again, err := s.store.ListFlakes(t.Context(), s.key); err != nil || !slices.Equal(again, flakes) {
			t.Errorf("flakes = %+v, %v; want unchanged %+v", again, err, flakes)
		}
		if n := len(rerunIntents(t, s.engEnv, s.key, s.rv.HeadSHA)); n != 1 {
			t.Errorf("rerun intents = %d, want 1", n)
		}
	})
	t.Run("red after the rerun", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.ci.set(s.rv.HeadSHA, "red")
		s.next(t)
		s.wantOpen(t)
		s.next(t)
		s.wantLeft(t, false)
		s.wantR1Runs(t, 0)
		s.wantMergeIntents(t, 0)
		if n := len(rerunIntents(t, s.engEnv, s.key, s.rv.HeadSHA)); n != 1 {
			t.Errorf("rerun intents = %d, want 1", n)
		}
	})
	t.Run("required check passed and failed on the head", func(t *testing.T) {
		s := newRevertStepEnv(t, func(s *daemon.Settings, _ *daemon.Deps) { s.Profile.RequiredChecks = []string{"verify"} })
		s.ci.set(s.rv.HeadSHA, "mixed")
		s.next(t)
		s.wantOpen(t)
		if n := len(rerunIntents(t, s.engEnv, s.key, s.rv.HeadSHA)); n != 1 {
			t.Fatalf("rerun intents = %d, want 1", n)
		}
		s.next(t)
		s.wantLeft(t, false)
		s.wantR1Runs(t, 0)
		s.wantMergeIntents(t, 0)
		if n := len(rerunIntents(t, s.engEnv, s.key, s.rv.HeadSHA)); n != 1 {
			t.Errorf("rerun intents = %d, want 1", n)
		}
	})
	for _, state := range []string{"pending", "running", "stuck"} {
		t.Run(state+" up to the bound and past it", func(t *testing.T) {
			s := newRevertStepEnv(t, func(s *daemon.Settings, _ *daemon.Deps) {
				if state == "stuck" {
					s.Profile.RequiredChecks = []string{"verify"}
				}
			})
			s.ci.set(s.rv.HeadSHA, state)
			s.clock.Set(s.stored(t).CISince.Add(s.settings.Limits.CIWait))
			mustTick(t, s.engine)
			s.wantOpen(t)
			if err := s.clock.Advance(time.Millisecond); err != nil {
				t.Fatal(err)
			}
			mustTick(t, s.engine)
			s.wantLeft(t, false)
			s.wantR1Runs(t, 0)
			s.wantMergeIntents(t, 0)
		})
	}
}

func TestTick_RevertReview(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []string
		hitStop bool
	}{
		{"request changes", []string{reviewerRequestChanges}, false},
		{"hard-stop finding", []string{reviewerHardStopFinding}, true},
		{"checklist hit", []string{reviewerHardStop}, true},
		{"checklist hit next to an unassessed item", []string{reviewerHitAndUnassessed}, true},
		{"raised risk", []string{reviewerApproveRaise}, false},
		{"no checklist", []string{reviewerNoChecklist}, false},
		{"unassessed twice", []string{reviewerUnassessed, reviewerUnassessed}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRevertStepEnv(t, nil)
			s.green()
			s.script(tc.results...)
			for range len(tc.results) + 1 {
				s.next(t)
			}
			s.wantReviews(t, len(tc.results))
			s.wantLeft(t, tc.hitStop)
			s.wantR1Runs(t, len(tc.results))
			s.wantMergeIntents(t, 0)
		})
	}
	for _, tc := range []struct {
		name    string
		results []string
	}{
		{"unassessed once then clear", []string{reviewerUnassessed, reviewerApprove}},
		{"only P2 and P3 findings", []string{reviewerMinor}},
		{"unassessed next to a non-blocking security finding, then clear", []string{unassessedWith(findingInputGap,
			`{"id":"f2","severity":"P3","category":"security","securityLevel":"Low","evidence":"minor"}`), reviewerApprove}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRevertStepEnv(t, nil)
			s.green()
			s.script(tc.results...)
			for range len(tc.results) + 1 {
				s.next(t)
			}
			s.wantReviews(t, len(tc.results))
			s.wantMerged(t)
			s.wantR1Runs(t, len(tc.results))
		})
	}
	// A clear second review is scripted but must never run.
	for _, tc := range []struct {
		name, first string
	}{
		{"unassessed next to a security finding", unassessedWith(findingInputGap,
			`{"id":"f2","severity":"P2","category":"security","securityLevel":"High","evidence":"leaks a token"}`)},
		{"unassessed next to a data finding", unassessedWith(findingInputGap,
			`{"id":"f2","severity":"P1","category":"data","evidence":"drops rows"}`)},
		{"unassessed next to a second correctness finding", unassessedWith(findingInputGap,
			`{"id":"f2","severity":"P1","category":"correctness","evidence":"breaks the build"}`)},
		{"unassessed with one correctness finding of level High", unassessedWith(
			`{"id":"f1","severity":"P1","category":"correctness","securityLevel":"High","evidence":"skips the token check"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRevertStepEnv(t, nil)
			s.green()
			s.script(tc.first, reviewerApprove)
			for range 3 {
				s.next(t)
			}
			s.wantReviews(t, 1)
			s.wantLeft(t, false)
			s.wantR1Runs(t, 1)
			s.wantMergeIntents(t, 0)
			if !strings.Contains(s.logs.String(), "unassessed checklist item next to a blocking finding that is not its input gap") {
				t.Errorf("logs do not name the reason:\n%s", s.logs.String())
			}
		})
	}
	t.Run("agent failure", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.green()
		s.agent.Script(model.RoleR1, fakes.AgentStep{Failure: &ports.AgentFailure{Class: ports.AgentFailureFatal, Err: errors.New(loadedValue)}})
		s.next(t)
		s.wantLeft(t, false)
		s.wantReviews(t, 0)
		s.wantR1Runs(t, 1)
		s.wantMergeIntents(t, 0)
		wantNoLoaded(t, "log", s.logs.String())
	})
	t.Run("wrong role", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.green()
		s.script(reviewerApproveR2)
		s.next(t)
		s.wantLeft(t, false)
		s.wantReviews(t, 0)
		s.wantR1Runs(t, 1)
	})
	t.Run("invalid result twice", func(t *testing.T) {
		raw := &rawR1{}
		s := newRevertStepEnv(t, func(_ *daemon.Settings, d *daemon.Deps) {
			raw.Agent = d.Agent
			d.Agent = raw
		})
		s.green()
		raw.raw = []byte(`{}`)
		s.next(t)
		s.wantLeft(t, false)
		s.wantReviews(t, 0)
		s.wantMergeIntents(t, 0)
		if raw.runs != 2 {
			t.Errorf("r1 attempts = %d, want 2", raw.runs)
		}
	})
	t.Run("exhausted run budget", func(t *testing.T) {
		// Planner, Executor and r1 of the first change use the whole budget.
		s := newRevertStepEnv(t, func(s *daemon.Settings, _ *daemon.Deps) { s.Limits.MaxRunsPerTask = 3 })
		s.green()
		s.next(t)
		s.wantLeft(t, false)
		s.wantReviews(t, 0)
		s.wantR1Runs(t, 0)
		s.wantMergeIntents(t, 0)
	})
}

func TestTick_RevertReviewBrief(t *testing.T) {
	s := newRevertStepEnv(t, nil)
	s.reviewed(t)
	calls := r1Calls(s.engEnv)
	brief := calls[len(calls)-1].Brief
	checkReviewBrief(t, brief, "Added hello.txt.")
	merged := s.changesOf(t, model.ChangeKindChange)[0]
	for _, want := range []string{merged.MergeSHA, merged.ID} {
		if !strings.Contains(string(brief), want) {
			t.Errorf("brief does not name %s: %s", want, brief)
		}
	}
	for _, own := range []string{"Add hello", "Please add hello.txt.", "Add hello.txt with a greeting.", "hello.txt exists"} {
		if strings.Contains(string(brief), own) {
			t.Errorf("brief holds text of the reverted task %q: %s", own, brief)
		}
	}
	var b struct {
		Body, Head, Diff string
		Reviewers        []model.Role
		PriorFindings    []model.Finding
	}
	decodeBrief(t, brief, &b)
	if b.Body != "" || b.Head != s.rv.HeadSHA || !strings.Contains(b.Diff, "-hello") ||
		!slices.Equal(b.Reviewers, []model.Role{model.RoleR1}) || b.PriorFindings == nil || len(b.PriorFindings) != 0 {
		t.Errorf("brief = %+v, want the diff of %s for r1 without prior findings", b, s.rv.HeadSHA)
	}
	runs, err := s.store.ListRuns(t.Context(), s.key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := lifecycle.CountRuns(runs, 2)
	if err != nil {
		t.Fatal(err)
	}
	last := runs[len(runs)-1]
	if last.Role != model.RoleR1 || last.Purpose != model.RunPurposeReview || last.HeadSHA != s.rv.HeadSHA || c.Runs != 4 {
		t.Errorf("last run = %+v of %d, want an r1 review of %s as run 4", last, c.Runs, s.rv.HeadSHA)
	}
	verifyReview(t, s.engEnv, getTask(t, s.engEnv, s.key), s.rv, storedReviews(t, s.engEnv, getTask(t, s.engEnv, s.key), s.rv)[0])
}

// storeR1 stores an approving r1 review with a clear checklist for the revert,
// signed by signer over changeID.
func (s *revertStepEnv) storeR1(t *testing.T, signer *signature.Signer, changeID string) {
	t.Helper()
	ctx, now := t.Context(), s.clock.Now()
	run := model.Run{Key: s.key, ID: "stored-r1", Role: model.RoleR1, Purpose: model.RunPurposeReview, Attempt: 1, HeadSHA: s.rv.HeadSHA,
		Status: model.RunStatusRunning, Provider: engProvider,
		Routing: model.RoutingEntry{Adapter: "fake", Provider: engProvider, Model: "fake-model"}, StartedAt: now}
	if err := s.store.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	run.Status, run.FinishedAt = model.RunStatusSucceeded, &now
	if err := s.store.FinishRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	digest, err := signature.FindingsDigest(nil)
	if err != nil {
		t.Fatal(err)
	}
	task := getTask(t, s.engEnv, s.key)
	sig, err := signer.Sign(signature.Payload{Version: signature.Version, KeyID: signer.KeyID(), TaskKey: task.Key, Forge: task.Forge,
		Repository: task.Repository, ChangeID: changeID, Head: s.rv.HeadSHA, Role: model.RoleR1, Round: 1,
		Verdict: model.ReviewVerdictApprove, FindingsDigest: digest})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateReview(ctx, model.Review{Key: s.key, ID: "stored-review", ChangeID: s.rv.ID, Role: model.RoleR1,
		HeadSHA: s.rv.HeadSHA, Round: 1, Verdict: model.ReviewVerdictApprove, FindingsDigest: digest, SigVersion: signature.Version,
		KeyID: signer.KeyID(), Signature: sig, RunID: run.ID, CreatedAt: now,
		HardStopChecklist: json.RawMessage(`[{"item":"secrets","status":"clear"}]`)}, nil); err != nil {
		t.Fatal(err)
	}
}

// lateForge changes what the second change read and the second check read of
// head after arm return: in the tick that would merge, the reads of the gate.
type lateForge struct {
	ports.Forge
	mu              sync.Mutex
	head            string
	changes, checks int
	info            func(*ports.ChangeInfo)
	read            func(string) ([]ports.Check, error)
}

func (f *lateForge) arm(head string, info func(*ports.ChangeInfo), read func(string) ([]ports.Check, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.head, f.info, f.read, f.changes, f.checks = head, info, read, 0, 0
}

func (f *lateForge) FindChangeByTaskKey(ctx context.Context, key model.TaskKey) (ports.ChangeInfo, bool, error) {
	info, found, err := f.Forge.FindChangeByTaskKey(ctx, key)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changes++; f.changes == 2 && f.info != nil {
		f.info(&info)
	}
	return info, found, err
}

func (f *lateForge) ReadChecks(ctx context.Context, head string) ([]ports.Check, error) {
	f.mu.Lock()
	if head == f.head {
		f.checks++
	}
	late := head == f.head && f.checks == 2 && f.read != nil
	f.mu.Unlock()
	if late {
		return f.read(head)
	}
	return f.Forge.ReadChecks(ctx, head)
}

// Rows of the gate table for a forge that changes between the start of the
// step and the gate.
func TestTick_RevertGateLateChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		info func(*ports.ChangeInfo)
		read func(string) ([]ports.Check, error)
		left bool
	}{
		{name: "closed", info: func(i *ports.ChangeInfo) { i.Open = false }},
		{name: "draft", info: func(i *ports.ChangeInfo) { i.Draft = true }, left: true},
		{name: "head moved", info: func(i *ports.ChangeInfo) { i.HeadSHA = i.HeadSHA[:39] + "x" }}, // unreadable
		{name: "check red", read: func(h string) ([]ports.Check, error) {
			return []ports.Check{{Name: "verify", HeadSHA: h, Completed: true, Run: 1}}, nil
		}},
		{name: "check missing", read: func(string) ([]ports.Check, error) { return nil, nil }},
		{name: "read error", read: func(string) ([]ports.Check, error) { return nil, errors.New("injected read fault") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lf *lateForge
			s := newRevertStepEnv(t, func(_ *daemon.Settings, d *daemon.Deps) {
				lf = &lateForge{Forge: d.Forge}
				d.Forge = lf
			})
			s.reviewed(t)
			lf.arm(s.rv.HeadSHA, tc.info, tc.read)
			s.next(t)
			s.wantMergeIntents(t, 0)
			if tc.left {
				s.wantLeft(t, false)
				return
			}
			s.wantOpen(t)
			s.next(t)
			s.wantMerged(t)
			s.wantR1Runs(t, 1)
		})
	}
}

func TestTick_RevertGate(t *testing.T) {
	t.Run("task with hit_stop", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		task := getTask(t, s.engEnv, s.key)
		task.HitStop = true
		if err := s.store.UpdateTask(t.Context(), task, model.Event{Key: s.key, Type: "flag", At: s.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		s.reviewed(t)
		for range 2 {
			s.next(t)
		}
		s.wantOpen(t)
		s.wantMergeIntents(t, 0)
	})
	t.Run("autonomy propose", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.restart(t, func(st *daemon.Settings, _ *daemon.Deps) { st.Profile.Autonomy = policy.AutonomyPropose })
		s.reviewed(t)
		for range 2 {
			s.next(t)
		}
		s.wantOpen(t)
		s.wantR1Runs(t, 1)
		s.wantMergeIntents(t, 0)
	})
	t.Run("pause before the tick", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.green()
		if err := s.engine.Pause(t.Context(), "test"); err != nil {
			t.Fatal(err)
		}
		s.next(t)
		s.wantOpen(t)
		s.wantR1Runs(t, 0)
		if _, err := s.engine.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.reviewed(t)
		s.next(t)
		s.wantMerged(t)
	})
	t.Run("pause after the review", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		if err := s.engine.Pause(t.Context(), "test"); err != nil {
			t.Fatal(err)
		}
		s.next(t)
		s.wantOpen(t)
		s.wantMergeIntents(t, 0)
		if _, err := s.engine.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.next(t)
		s.wantMerged(t)
		s.wantR1Runs(t, 1)
	})
	t.Run("pause read at gate time", func(t *testing.T) {
		var gs *gatePauseStore
		s := newRevertStepEnv(t, func(_ *daemon.Settings, d *daemon.Deps) {
			gs = &gatePauseStore{Store: d.Store}
			d.Store = gs
		})
		s.reviewed(t)
		gs.arm(2, nil)
		s.next(t)
		if n := gs.count(); n != 3 {
			t.Errorf("pause reads = %d, want 3", n)
		}
		s.wantOpen(t)
		s.wantMergeIntents(t, 0)
		gs.arm(0, nil)
		s.next(t)
		s.wantMerged(t)
	})
	t.Run("second DDF-attributed red", func(t *testing.T) {
		r := newRerunEnv(t, nil)
		r.answered(t)
		r.scriptRun("hello two\n")
		r.until(t, model.TaskStateDone)
		r.red(t)
		rv := r.revertPaused(t)
		r.ci.set(rv.HeadSHA, "green")
		scriptR1(r.engEnv, reviewerApprove)
		merges := countCreates(r.engEnv, model.IntentOperationMerge)
		for range 3 {
			wantReadyOwner(t, r.next(t))
		}
		if n := countCreates(r.engEnv, model.IntentOperationMerge); n != merges {
			t.Errorf("merge intents while revert-red is set = %d, want %d", n, merges)
		}
		if _, err := r.engine.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			r.next(t)
		}
		rvs := r.changesOf(t, model.ChangeKindRevert)
		if last := rvs[len(rvs)-1]; last.ID != rv.ID || last.MergeSHA != mainTip(t, r.engEnv) {
			t.Errorf("second revert = %+v, want merged after resume; logs:\n%s", last, r.logs.String())
		}
	})
	t.Run("bad signature", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		_, forger := engSigner(t, 2)
		s.storeR1(t, forger, s.rv.ID)
		s.green()
		s.next(t)
		s.wantLeft(t, false)
		s.wantR1Runs(t, 0)
		s.wantMergeIntents(t, 0)
	})
	t.Run("review signed for the reverted change", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.storeR1(t, s.signer, s.changesOf(t, model.ChangeKindChange)[0].ID)
		s.green()
		s.next(t)
		s.wantLeft(t, false)
		s.wantMergeIntents(t, 0)
	})
	t.Run("control: the same review signed for the revert", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.storeR1(t, s.signer, s.rv.ID)
		s.green()
		s.next(t)
		s.wantMerged(t)
	})
	t.Run("forbidden path", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.restart(t, func(st *daemon.Settings, _ *daemon.Deps) { st.Profile.Forbidden = []string{"hello.txt"} })
		s.reviewed(t)
		s.next(t)
		s.wantLeft(t, true)
		s.wantMergeIntents(t, 0)
		if strings.Contains(s.logs.String(), "path-policy: hello.txt") {
			t.Error("the log holds a path of the change")
		}
	})
	t.Run("task on hold", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.green()
		task := getTask(t, s.engEnv, s.key)
		task.Flags = []model.TaskFlag{model.TaskFlagHold, model.TaskFlagNeedsOwner}
		if err := s.store.UpdateTask(t.Context(), task, model.Event{Key: s.key, Type: "flag", At: s.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			s.next(t)
		}
		s.wantR1Runs(t, 0)
		s.wantMergeIntents(t, 0)
		if evs := s.leftEvents(t); len(evs) != 0 {
			t.Errorf("left events = %+v, want none", evs)
		}
	})
}

// An approval of a hard-stop entry for the reverted task never approves the
// same entry in its revert.
func TestTick_RevertHardStopEntryNotApproved(t *testing.T) {
	r := newRerunEnv(t, nil)
	r.addInbox(t)
	r.scriptToMerge()
	r.tickUntil(t, 15, model.TaskStateMerge)
	// The change gets a Dockerfile, and a human merges it. It is then stored as
	// a DDF merge, as if the hard-stop list had become stricter since.
	pushHead(t, r.engEnv, getTask(t, r.engEnv, r.key), map[string]string{"Dockerfile": "FROM scratch\n"})
	c := r.changesOf(t, model.ChangeKindChange)[0]
	sha, err := r.forge.Merge(t.Context(), ports.WriteModeLive, c.ID, c.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	now := r.clock.Now()
	c.Open, c.MergeSHA, c.MergedAt = false, sha, &now
	if err := r.store.UpdateChange(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	task := getTask(t, r.engEnv, r.key)
	task.State = model.TaskStateDone
	q := model.Question{Key: r.key, ID: "approved", Category: "hard-stop-unapproved", Text: "t", Paths: []string{"Dockerfile"},
		HeadSHA: c.HeadSHA, Entries: []model.QuestionEntry{{Path: "Dockerfile", Deleted: true}}, AskedAt: now}
	ev := model.Event{Key: r.key, Type: "transition", At: now}
	if err := r.store.AskQuestion(t.Context(), task, q, ev); err != nil {
		t.Fatal(err)
	}
	q.Answer, q.AnswerActor, q.AnsweredAt = "yes", local.LocalOperator.ID, &now
	if err := r.store.AnswerQuestion(t.Context(), task, q, ev); err != nil {
		t.Fatal(err)
	}
	r.red(t)
	s := &revertStepEnv{rerunEnv: r, rv: r.revert(t)}
	s.r1, s.merges = roleCalls(r.engEnv, model.RoleR1), countCreates(r.engEnv, model.IntentOperationMerge)
	s.reviewed(t)
	s.next(t)
	s.wantLeft(t, true)
	s.wantMergeIntents(t, 0)
	if !strings.Contains(s.logs.String(), "merge refused: hard-stop-unapproved") {
		t.Errorf("logs do not name the refusal:\n%s", s.logs.String())
	}
}

func TestTick_RevertNotExact(t *testing.T) {
	s := newRevertStepEnv(t, nil)
	rv := s.stored(t)
	rv.PatchID = strings.Repeat("d", 40)
	if err := s.store.UpdateChange(t.Context(), rv); err != nil {
		t.Fatal(err)
	}
	s.green()
	s.next(t)
	s.wantLeft(t, false)
	s.wantR1Runs(t, 0)
	s.wantMergeIntents(t, 0)
}

func TestTick_RevertSync(t *testing.T) {
	t.Run("clean base move", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		pushBase(t, s.engEnv, map[string]string{"other.txt": "other\n"})
		s.next(t)
		s.wantOpen(t)
		rv := s.stored(t)
		if rv.HeadSHA == s.rv.HeadSHA || rv.PatchID != s.rv.PatchID || baseMerges(t, s.engEnv, rv) != 1 || !rv.CISince.Equal(s.clock.Now()) {
			t.Fatalf("stored revert = %+v, want one base merge with the same patch", rv)
		}
		// The new head needs its own checks.
		s.ci.set(rv.HeadSHA, "pending")
		s.next(t)
		s.wantOpen(t)
		s.ci.set(rv.HeadSHA, "green")
		s.next(t)
		s.wantMerged(t)
		s.wantR1Runs(t, 1)
		s.wantReviews(t, 1)
	})
	t.Run("conflict", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		pushBase(t, s.engEnv, map[string]string{"hello.txt": "base hello\n"})
		s.next(t)
		s.wantLeft(t, false)
		s.wantMergeIntents(t, 0)
	})
	t.Run("workflow files", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		pushBase(t, s.engEnv, map[string]string{".ddf/project.yaml": "integrationBranch: main\n"})
		s.next(t)
		s.wantLeft(t, false)
		s.wantMergeIntents(t, 0)
	})
	t.Run("patch changed by a clean base move", func(t *testing.T) {
		// The task changes line four of a file the base already has. The base
		// then changes line two: no conflict, but it is a context line of the
		// revert.
		r := newRerunEnv(t, nil)
		pushBase(t, r.engEnv, map[string]string{"hello.txt": "one\ntwo\nthree\nfour\nfive\n"})
		r.addInbox(t)
		r.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
		r.agent.Script(model.RoleExecutor, executorWrites(stopEdit{"hello.txt", "one\ntwo\nthree\nFOUR\nfive\n"}))
		r.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApprove)})
		r.tickUntil(t, 15, model.TaskStateDone)
		r.red(t)
		s := &revertStepEnv{rerunEnv: r, rv: r.revert(t), base: mainTip(t, r.engEnv)}
		s.r1, s.merges = roleCalls(s.engEnv, model.RoleR1), countCreates(s.engEnv, model.IntentOperationMerge)
		s.reviewed(t)

		pushBase(t, s.engEnv, map[string]string{"hello.txt": "one\nTWO\nthree\nFOUR\nfive\n"})
		s.next(t)
		s.wantOpen(t)
		rv := s.stored(t)
		if rv.HeadSHA == s.rv.HeadSHA || rv.PatchID == s.rv.PatchID || baseMerges(t, s.engEnv, rv) != 1 {
			t.Fatalf("stored revert = %+v, want one base merge with another patch", rv)
		}
		if got := engGit(t, s.git, s.bare, "show", rv.HeadSHA+":hello.txt"); got != "one\nTWO\nthree\nfour\nfive" {
			t.Fatalf("hello.txt at the new head = %q, want the base change and the revert", got)
		}
		s.ci.set(rv.HeadSHA, "green")
		s.next(t)
		s.wantLeft(t, false)
		s.wantMergeIntents(t, 0)
		s.wantR1Runs(t, 1)
		if !strings.Contains(s.logs.String(), "is not the exact reverse of merge commit") {
			t.Errorf("logs do not name the reason:\n%s", s.logs.String())
		}
	})
	t.Run("third sync", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		for _, f := range []string{"one.txt", "two.txt"} {
			pushBase(t, s.engEnv, map[string]string{f: f})
			s.next(t)
			s.wantOpen(t)
		}
		pushBase(t, s.engEnv, map[string]string{"three.txt": "three"})
		s.next(t)
		s.wantLeft(t, false)
		s.wantMergeIntents(t, 0)
		if n := baseMerges(t, s.engEnv, s.rv); n != 2 {
			t.Errorf("base merges = %d, want 2", n)
		}
	})
}

func TestTick_RevertMissingOnForge(t *testing.T) {
	var mf *missingForge
	s := newRevertStepEnv(t, func(_ *daemon.Settings, d *daemon.Deps) {
		mf = &missingForge{Forge: d.Forge}
		d.Forge = mf
	})
	s.green()
	mf.set("gone")
	s.clock.Set(s.stored(t).CISince.Add(s.settings.Limits.CIWait))
	mustTick(t, s.engine)
	s.wantOpen(t)
	if err := s.clock.Advance(time.Millisecond); err != nil {
		t.Fatal(err)
	}
	mustTick(t, s.engine)
	s.wantLeft(t, false)
	s.wantR1Runs(t, 0)
	s.wantMergeIntents(t, 0)
	if !strings.Contains(s.logs.String(), `reason="revert change not found on the forge"`) {
		t.Errorf("logs do not name the reason:\n%s", s.logs.String())
	}
	// A human merge is still found on the integration branch.
	sha := s.mergeRevert(t, s.rv)
	s.answer(t, "again")
	s.accepted(t)
	if got := s.stored(t).MergeSHA; got != sha {
		t.Errorf("stored merge of the revert = %q, want %s", got, sha)
	}
}

func TestTick_RevertHumanAction(t *testing.T) {
	t.Run("merged on the forge", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		s.mergeRevert(t, s.rv)
		s.next(t)
		s.wantMerged(t)
		s.next(t)
		s.wantMerged(t)
		s.wantMergeIntents(t, 0)
	})
	t.Run("closed", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		editChangeRecord(t, s.engEnv, s.rv.ID, "state", "closed")
		s.answer(t, "again")
		for range 2 {
			s.next(t)
		}
		s.wantOpen(t)
		s.wantMergeIntents(t, 0)
	})
	t.Run("converted to draft", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		editChangeRecord(t, s.engEnv, s.rv.ID, "draft", true)
		s.next(t)
		s.wantLeft(t, false)
		s.wantMergeIntents(t, 0)
	})
	t.Run("head pushed", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		work := workClone(t, s.engEnv)
		engGit(t, s.git, work, "fetch", "-q", "origin", s.rv.Branch)
		engGit(t, s.git, work, "checkout", "-q", "FETCH_HEAD")
		writeFiles(t, work, map[string]string{"more.txt": "more\n"})
		engGit(t, s.git, work, "add", "-A")
		engGit(t, s.git, work, "commit", "-q", "-m", "more")
		engGit(t, s.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+s.rv.Branch)
		editChangeRecord(t, s.engEnv, s.rv.ID, "headSha", engGit(t, s.git, work, "rev-parse", "HEAD"))
		s.next(t)
		s.wantLeft(t, false)
		s.wantMergeIntents(t, 0)
	})
	t.Run("landed with plain git", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		work := workClone(t, s.engEnv)
		engGit(t, s.git, work, "fetch", "-q", "origin", s.rv.Branch)
		engGit(t, s.git, work, "cherry-pick", s.rv.HeadSHA)
		engGit(t, s.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+engBranch)
		s.next(t)
		s.wantLeft(t, false)
		s.wantMergeIntents(t, 0)
		s.wantCommits(t, 1)
		if n := countCreates(s.engEnv, model.IntentOperationUpdateBranch); n != 0 {
			t.Errorf("update-branch intents = %d, want 0", n)
		}
	})
}

// writeFault fails one forge write of op, before or after it is applied.
type writeFault struct {
	ports.Forge
	op      model.IntentOperation
	applied bool
}

var errWriteFault = errors.New("injected write fault")

func (f *writeFault) fault(op model.IntentOperation, write func() error) error {
	if f.op != op {
		return write()
	}
	f.op = ""
	if f.applied {
		if err := write(); err != nil {
			return err
		}
	}
	return errWriteFault
}

func (f *writeFault) RerunChecks(ctx context.Context, mode ports.WriteMode, head string) error {
	return f.fault(model.IntentOperationRerunChecks, func() error { return f.Forge.RerunChecks(ctx, mode, head) })
}

func (f *writeFault) PostReview(ctx context.Context, mode ports.WriteMode, r ports.ReviewPost) error {
	return f.fault(model.IntentOperationPostReview, func() error { return f.Forge.PostReview(ctx, mode, r) })
}

func (f *writeFault) UpdateBranchFromBase(ctx context.Context, mode ports.WriteMode, changeID string) (sha string, err error) {
	err = f.fault(model.IntentOperationUpdateBranch, func() error { sha, err = f.Forge.UpdateBranchFromBase(ctx, mode, changeID); return err })
	return sha, err
}

func (f *writeFault) Merge(ctx context.Context, mode ports.WriteMode, changeID, head string) (sha string, err error) {
	err = f.fault(model.IntentOperationMerge, func() error { sha, err = f.Forge.Merge(ctx, mode, changeID, head); return err })
	return sha, err
}

// failTick ticks once and expects the error of an injected fault.
func (s *revertStepEnv) failTick(t *testing.T) {
	t.Helper()
	if err := s.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.engine.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("tick err = %v, want the injected fault", err)
	}
}

// lastIntent is the last intent of op of the task.
func (s *revertStepEnv) lastIntent(t *testing.T, op model.IntentOperation) model.Intent {
	t.Helper()
	ins, err := s.store.ListIntents(t.Context(), s.key)
	if err != nil {
		t.Fatal(err)
	}
	ins = slices.DeleteFunc(ins, func(in model.Intent) bool { return in.Operation != op })
	if len(ins) == 0 {
		t.Fatalf("no %s intent", op)
	}
	return ins[len(ins)-1]
}

// The ends of the four forge writes on a revert change for a crash before the
// call, after it and after the resolve (C1 to C3), and for a call error that
// was not applied, one that was, and a resolve error (C4 to C6).
func TestTick_RevertCrashes(t *testing.T) {
	const (
		merged = "merged"
		left   = "left"
		// waits is open after one tick and left at the end of the CI wait.
		waits = "waits"
	)
	for _, tc := range []struct {
		op   model.IntentOperation
		ends [6]string
	}{
		{model.IntentOperationRerunChecks, [6]string{waits, merged, merged, waits, merged, merged}},
		{model.IntentOperationPostReview, [6]string{merged, merged, merged, merged, merged, merged}},
		{model.IntentOperationUpdateBranch, [6]string{merged, left, merged, merged, left, left}},
		{model.IntentOperationMerge, [6]string{merged, merged, merged, merged, merged, merged}},
	} {
		for i, end := range tc.ends {
			column := []string{"C1 before the call", "C2 after the call", "C3 after the resolve", "C4 error not applied",
				"C5 error applied", "C6 resolve error"}[i]
			t.Run(string(tc.op)+" "+column, func(t *testing.T) {
				var wf *writeFault
				s := newRevertStepEnv(t, func(_ *daemon.Settings, d *daemon.Deps) {
					wf = &writeFault{Forge: d.Forge}
					d.Forge = wf
				})
				if tc.op == model.IntentOperationRerunChecks {
					s.ci.set(s.rv.HeadSHA, "red")
					s.ci.afterRerun = "running"
				} else if tc.op == model.IntentOperationPostReview {
					s.green()
					s.script(reviewerApprove)
				} else {
					s.reviewed(t)
				}
				if tc.op == model.IntentOperationUpdateBranch {
					pushBase(t, s.engEnv, map[string]string{"other.txt": "other\n"})
				}

				switch i {
				case 0, 1, 2:
					s.crash(t, []string{"after create ", "before resolve ", "after resolve "}[i]+string(tc.op))
					s.restart(t, nil)
				case 3, 4:
					wf.op, wf.applied = tc.op, i == 4
					s.failTick(t)
					if i == 3 {
						if err := s.clock.Advance(unprovenAfter); err != nil {
							t.Fatal(err)
						}
					}
				case 5:
					s.cs.failResolve = tc.op
					s.failTick(t)
					s.cs.failResolve = ""
					s.wantPending(t, 1)
				}
				wantReadyOwner(t, getTask(t, s.engEnv, s.key))

				if tc.op == model.IntentOperationRerunChecks && end == merged {
					s.green()
					s.script(reviewerApprove)
				}
				if end == waits {
					// The old red result proves no rerun: DDF waits for a newer run.
					s.next(t)
					s.wantOpen(t)
					s.clock.Set(s.stored(t).CISince.Add(s.settings.Limits.CIWait))
				}
				for range 3 {
					s.next(t)
				}
				switch end {
				case merged:
					s.wantMerged(t)
					s.wantPending(t, 0)
				case left, waits:
					s.wantLeft(t, false)
					s.wantPending(t, 0)
					s.wantCommits(t, 0)
				}

				in := s.lastIntent(t, tc.op)
				switch string(tc.op) {
				case string(model.IntentOperationRerunChecks):
					flakes, err := s.store.ListFlakes(t.Context(), s.key)
					if err != nil {
						t.Fatal(err)
					}
					if want := end == merged; (len(flakes) == 1) != want {
						t.Errorf("flakes = %+v, want one: %v", flakes, want)
					}
					if n := len(rerunIntents(t, s.engEnv, s.key, s.rv.HeadSHA)); n != 1 {
						t.Errorf("rerun intents = %d, want 1", n)
					}
				case string(model.IntentOperationPostReview):
					s.wantReviews(t, 1)
					s.wantR1Runs(t, 1)
				case string(model.IntentOperationMerge):
					want := 1
					if i == 0 || i == 3 {
						want = 2 // the first one is resolved as not applied
					}
					s.wantMergeIntents(t, want)
					if sha := s.stored(t).MergeSHA; end == merged && (in.Status != model.IntentStatusSucceeded || in.NewSHA != sha) {
						t.Errorf("merge intent = %+v, want succeeded with %s", in, sha)
					}
				default:
					s.wantR1Runs(t, 1)
				}
			})
		}
	}

	t.Run("after the reviewer run, before the review is stored", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.green()
		s.script(reviewerApprove)
		s.crash(t, crashReview)
		s.restart(t, nil)
		s.next(t)
		s.wantLeft(t, false)
		s.wantReviews(t, 0)
		s.wantR1Runs(t, 1)
		s.wantMergeIntents(t, 0)
	})
	t.Run("during the reviewer run", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		run := model.Run{Key: s.key, ID: "cut-off", Role: model.RoleR1, Purpose: model.RunPurposeReview, Attempt: 1, HeadSHA: s.rv.HeadSHA,
			Status: model.RunStatusRunning, Provider: engProvider,
			Routing: model.RoutingEntry{Adapter: "fake", Provider: engProvider, Model: "fake-model"}, StartedAt: s.clock.Now()}
		if err := s.store.CreateRun(t.Context(), run); err != nil {
			t.Fatal(err)
		}
		s.restart(t, nil)
		s.reviewed(t)
		s.next(t)
		s.wantMerged(t)
	})
	t.Run("after the merge is resolved, before the change is stored", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		s.crash(t, crashChange)
		if rv := s.stored(t); rv.MergeSHA != "" {
			t.Fatalf("stored revert = %+v, want unmerged at the crash", rv)
		}
		s.restart(t, nil)
		s.next(t)
		s.wantMerged(t)
		s.wantMergeIntents(t, 1)
	})
	t.Run("after the merge is resolved, on a change left to the owner", func(t *testing.T) {
		s := newRevertStepEnv(t, nil)
		s.reviewed(t)
		s.crash(t, crashChange)
		ev := model.Event{Key: s.key, Type: "revert-left-to-owner", Commits: []string{s.rv.HeadSHA}, At: s.clock.Now()}
		if err := s.store.UpdateTask(t.Context(), getTask(t, s.engEnv, s.key), ev); err != nil {
			t.Fatal(err)
		}
		s.restart(t, nil)
		s.next(t)
		if rv, tip := s.stored(t), mainTip(t, s.engEnv); rv.MergeSHA != tip || rv.Open {
			t.Errorf("stored revert = %+v, want merged as %s", rv, tip)
		}
		s.wantMergeIntents(t, 1)
	})
}

// An intent that stays pending holds the revert and the reverted question.
func TestTick_RevertHeldByPendingIntent(t *testing.T) {
	s := newRevertStepEnv(t, nil)
	in := model.Intent{ID: "held", Key: s.key, Operation: model.IntentOperationCreateTask, Status: model.IntentStatusPending,
		Marker: daemon.Marker(s.key), Args: json.RawMessage(`{}`), CreatedAt: s.clock.Now()}
	if err := s.store.CreateIntent(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	s.green()
	s.answer(t, "again")
	for range 2 {
		s.next(t)
	}
	s.wantOpen(t)
	s.wantR1Runs(t, 0)
	sha := s.mergeRevert(t, s.rv)
	for range 2 {
		s.next(t)
	}
	s.wantCommon(t)
	if rv := s.stored(t); rv.MergeSHA != sha {
		t.Errorf("stored revert = %+v, want merged as %s", rv, sha)
	}
	if n, _ := s.af.counts(); n != 0 {
		t.Errorf("answer reads = %d, want 0", n)
	}
	if err := s.store.ResolveIntent(t.Context(), in.ID, model.IntentStatusFailed, store.IntentOutcome{ErrorClass: "not-applied"}, s.clock.Now()); err != nil {
		t.Fatal(err)
	}
	s.accepted(t)
}

func TestTick_RevertDryRun(t *testing.T) {
	for _, state := range []string{"red", "green"} {
		t.Run(state, func(t *testing.T) {
			s := newRevertStepEnv(t, nil)
			if state == "green" {
				s.reviewed(t) // live control: only the merge is left
			}
			s.ci.set(s.rv.HeadSHA, state)
			s.restart(t, func(st *daemon.Settings, _ *daemon.Deps) { st.Mode = ports.WriteModeDryRun })
			before, events, calls := s.stored(t), eventCount(t, s.engEnv, s.key), len(s.rec.eventStrings())
			r1, reruns := roleCalls(s.engEnv, model.RoleR1), s.ci.rerunCount(s.rv.HeadSHA)
			task := getTask(t, s.engEnv, s.key)
			for range 2 {
				s.next(t)
			}
			if after := s.stored(t); !after.UpdatedAt.Equal(before.UpdatedAt) || after.MergeSHA != "" {
				t.Errorf("stored revert = %+v, want unchanged %+v", after, before)
			}
			if got := getTask(t, s.engEnv, s.key); !got.UpdatedAt.Equal(task.UpdatedAt) || eventCount(t, s.engEnv, s.key) != events {
				t.Errorf("task = %+v, want no write", got)
			}
			if got := s.rec.eventStrings(); len(got) != calls || s.ci.rerunCount(s.rv.HeadSHA) != reruns || roleCalls(s.engEnv, model.RoleR1) != r1 {
				t.Errorf("dry-run wrote %v, or reran checks or a reviewer", got[calls:])
			}
		})
	}
}
