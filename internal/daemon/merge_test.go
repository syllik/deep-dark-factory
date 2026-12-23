package daemon_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/config"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/policy/signature"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/faults"
)

// mergeIntegration lets the engine merge: the profile requests
// merge-integration under the default operator maximum merge-integration.
func mergeIntegration(s *daemon.Settings, _ *daemon.Deps) {
	s.Profile.Autonomy = policy.AutonomyMergeIntegration
}

// faultForge fails chosen forge writes before they reach the inner forge.
type faultForge struct {
	ports.Forge
	mu         sync.Mutex
	mergeErr   error // returned by every Merge when set
	loseMerge  bool  // the next Merge is applied, but its answer is lost
	closeFails int   // CloseTask calls still to fail
}

func (f *faultForge) Merge(ctx context.Context, mode ports.WriteMode, changeID, headSHA string) (string, error) {
	if f.mergeErr != nil {
		return "", f.mergeErr
	}
	if f.loseMerge {
		f.loseMerge = false
		if _, err := f.Forge.Merge(ctx, mode, changeID, headSHA); err != nil {
			return "", err
		}
		return "", errors.New("injected lost answer")
	}
	return f.Forge.Merge(ctx, mode, changeID, headSHA)
}

func (f *faultForge) CloseTask(ctx context.Context, mode ports.WriteMode, src model.TaskSource, comment string) error {
	f.mu.Lock()
	fail := f.closeFails > 0
	if fail {
		f.closeFails--
	}
	f.mu.Unlock()
	if fail {
		return errors.New("test forge: close task unavailable")
	}
	return f.Forge.CloseTask(ctx, mode, src, comment)
}

// countCreates counts the intents of op the engine created.
func countCreates(e *engEnv, op model.IntentOperation) int {
	n := 0
	for _, s := range e.rec.eventStrings() {
		if s == fmt.Sprintf("create %s dryRun=false", op) {
			n++
		}
	}
	return n
}

func mainTip(t *testing.T, e *engEnv) string {
	t.Helper()
	return engGit(t, e.git, e.bare, "rev-parse", "--verify", "refs/heads/"+engBranch+"^{commit}")
}

func TestTick_HappyPathToDone(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, mergeIntegration)
	e.addInbox(t)
	e.scriptToMerge()
	seed := mainTip(t, e)
	task := e.tickUntil(t, 15, model.TaskStateDone)

	wantStates := []model.TaskState{model.TaskStateInbox, model.TaskStatePlanning, model.TaskStateReady,
		model.TaskStateRunning, model.TaskStatePublishing, model.TaskStateCI, model.TaskStateReview,
		model.TaskStateMerge, model.TaskStateDone}
	if !slices.Equal(e.rec.states, wantStates) {
		t.Errorf("stored states = %v, want %v", e.rec.states, wantStates)
	}
	var wantEvents []string
	for _, op := range []string{"push", "open-change", "post-review", "merge", "close-task"} {
		wantEvents = append(wantEvents, "create "+op+" dryRun=false", "write "+op+" live", "resolve "+op+" succeeded")
	}
	if got := e.rec.eventStrings(); !slices.Equal(got, wantEvents) {
		t.Errorf("intent and write calls = %v, want %v", got, wantEvents)
	}
	if len(e.rec.outside) != 0 {
		t.Errorf("writes outside an intent: %v", e.rec.outside)
	}
	if pending, err := e.store.PendingIntents(t.Context()); err != nil || len(pending) != 0 {
		t.Errorf("pending intents = %v, %v; want none", pending, err)
	}

	c := storedChange(t, e, task.Key)
	tip := mainTip(t, e)
	if c.MergeSHA == "" || tip != c.MergeSHA {
		t.Errorf("bare main tip = %s, stored merge sha = %q", tip, c.MergeSHA)
	}
	if parent := engGit(t, e.git, e.bare, "rev-parse", tip+"^"); parent != seed {
		t.Errorf("merge parent = %s, want seed %s", parent, seed)
	}
	if got := engGit(t, e.git, e.bare, "show", tip+":hello.txt"); got != "hello" {
		t.Errorf("merged hello.txt = %q", got)
	}
	if c.Open || c.MergedAt == nil {
		t.Errorf("stored change open %v mergedAt %v, want closed with mergedAt", c.Open, c.MergedAt)
	}
	if cands, err := e.forge.ListCandidateTasks(t.Context()); err != nil || len(cands) != 0 {
		t.Errorf("candidates = %v, %v; want none (task closed)", cands, err)
	}
	rs := storedReviews(t, e, task, c)
	if len(rs) != 1 || rs[0].Role != model.RoleR1 || rs[0].Round != 1 || rs[0].KeyID != e.signer.KeyID() {
		t.Fatalf("stored reviews = %+v, want r1 round 1 signed by the engine key", rs)
	}
	verifyReview(t, e, task, c, rs[0])
}

func TestTick_ProposeStopsAtMerge(t *testing.T) {
	cases := []struct {
		name              string
		profile, operator policy.Autonomy
	}{
		{"profile propose under operator merge-integration", policy.AutonomyPropose, policy.AutonomyMergeIntegration},
		{"profile merge-integration under operator propose", policy.AutonomyMergeIntegration, policy.AutonomyPropose},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, _ *daemon.Deps) {
				s.Profile.Autonomy, s.OperatorMax = tc.profile, tc.operator
			})
			e.addInbox(t)
			e.scriptToMerge()
			before := mainTip(t, e)
			task := e.tickUntil(t, 15, model.TaskStateMerge)
			for range 2 {
				if err := e.engine.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			task, err := e.store.GetTask(t.Context(), task.Key)
			if err != nil {
				t.Fatal(err)
			}
			if task.State != model.TaskStateMerge || len(task.Flags) != 0 || task.HitStop {
				t.Errorf("task = %s %v hitStop %v, want merge without flags", task.State, task.Flags, task.HitStop)
			}
			if n := countCreates(e, model.IntentOperationMerge); n != 0 {
				t.Errorf("merge intents = %d, want 0", n)
			}
			info, found, err := e.forge.FindChangeByTaskKey(t.Context(), task.Key)
			if err != nil || !found || !info.Open {
				t.Errorf("forge change = %+v found %v err %v, want open", info, found, err)
			}
			if after := mainTip(t, e); after != before {
				t.Errorf("bare main = %s, want unchanged %s", after, before)
			}
		})
	}
}

func TestTick_MergeGateRefusesForgedReview(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, mergeIntegration)
	e.addInbox(t)
	e.scriptToMerge()
	before := mainTip(t, e)
	task := e.tickUntil(t, 15, model.TaskStateMerge)

	c := storedChange(t, e, task.Key)
	runs, err := e.store.ListRuns(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(runs, func(r model.Run) bool { return r.Role == model.RoleR1 })
	if i < 0 {
		t.Fatalf("stored runs = %+v, want an r1 run", runs)
	}
	_, forger := engSigner(t, 2)
	digest, err := signature.FindingsDigest(nil)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := forger.Sign(signature.Payload{
		Version: signature.Version, KeyID: forger.KeyID(), TaskKey: task.Key, Forge: task.Forge,
		Repository: task.Repository, ChangeID: c.ID, Head: c.HeadSHA, Role: model.RoleR1, Round: 2,
		Verdict: model.ReviewVerdictApprove, FindingsDigest: digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreateReview(t.Context(), model.Review{
		Key: task.Key, ID: "forged-review", ChangeID: c.ID, Role: model.RoleR1, HeadSHA: c.HeadSHA, Round: 2,
		Verdict: model.ReviewVerdictApprove, FindingsDigest: digest, SigVersion: signature.Version, KeyID: forger.KeyID(),
		Signature: sig, RunID: runs[i].ID, CreatedAt: e.clock.Now(),
	}, nil); err != nil {
		t.Fatalf("store forged review: %v", err)
	}

	if err := e.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	task, err = e.store.GetTask(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != model.TaskStateReview || len(task.Flags) != 0 {
		t.Errorf("task = %s %v, want review", task.State, task.Flags)
	}
	if n := countCreates(e, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
	if after := mainTip(t, e); after != before {
		t.Errorf("bare main = %s, want unchanged %s", after, before)
	}
}

func TestTick_MergeHeadMovedToCI(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		d.Forge = &faultForge{Forge: d.Forge, mergeErr: fmt.Errorf("test forge: %w", ports.ErrHeadMoved)}
	})
	e.addInbox(t)
	e.scriptToMerge()
	task := e.tickUntil(t, 15, model.TaskStateMerge)
	if err := e.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	task, err := e.store.GetTask(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != model.TaskStateCI || len(task.Flags) != 0 {
		t.Errorf("task = %s %v, want ci", task.State, task.Flags)
	}
	if got := e.rec.eventStrings(); !slices.Contains(got, "resolve merge failed") {
		t.Errorf("intent and write calls = %v, want resolve merge failed", got)
	}
	if c := storedChange(t, e, task.Key); c.MergeSHA != "" || !c.Open {
		t.Errorf("stored change = %+v, want open and unmerged", c)
	}
}

func TestTick_MergeResumesCloseAfterError(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		d.Forge = &faultForge{Forge: d.Forge, closeFails: 1}
	})
	e.addInbox(t)
	e.scriptToMerge()
	task := e.tickUntil(t, 15, model.TaskStateMerge)

	err := e.engine.Tick(t.Context())
	if err == nil || !strings.Contains(err.Error(), "close task unavailable") {
		t.Fatalf("merge tick err = %v, want the close-task error", err)
	}
	if task, err = e.store.GetTask(t.Context(), task.Key); err != nil {
		t.Fatal(err)
	}
	if task.State != model.TaskStateDone || len(task.Flags) != 0 {
		t.Errorf("task = %s %v, want done without flags after the failed close", task.State, task.Flags)
	}
	c := storedChange(t, e, task.Key)
	if c.MergeSHA == "" || c.MergedAt == nil || c.Open {
		t.Fatalf("stored change = %+v, want merged", c)
	}
	if pending, err := e.store.PendingIntents(t.Context()); err != nil || len(pending) != 1 {
		t.Fatalf("pending intents = %v, %v; want the close with an unknown outcome", pending, err)
	}
	if cands, err := e.forge.ListCandidateTasks(t.Context()); err != nil || len(cands) != 1 {
		t.Fatalf("candidates = %v, %v; want the still open forge task", cands, err)
	}

	// The forge task is closed again only once the first close is proven not
	// applied.
	mustTick(t, e.engine)
	if n := countCreates(e, model.IntentOperationCloseTask); n != 1 {
		t.Errorf("close-task intents of a young intent = %d, want 1", n)
	}
	if err := e.clock.Advance(unprovenAfter); err != nil {
		t.Fatal(err)
	}
	mustTick(t, e.engine)
	if task, err = e.store.GetTask(t.Context(), task.Key); err != nil {
		t.Fatal(err)
	}
	if task.State != model.TaskStateDone {
		t.Errorf("task = %s, want done", task.State)
	}
	if cands, err := e.forge.ListCandidateTasks(t.Context()); err != nil || len(cands) != 0 {
		t.Errorf("candidates = %v, %v; want none (forge task closed)", cands, err)
	}
	// A done task no longer listed is left alone.
	if err := e.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := countCreates(e, model.IntentOperationMerge); n != 1 {
		t.Errorf("merge intents = %d, want 1", n)
	}
	if n := countCreates(e, model.IntentOperationCloseTask); n != 2 {
		t.Errorf("close-task intents = %d, want 2", n)
	}
	if tip := mainTip(t, e); tip != c.MergeSHA {
		t.Errorf("bare main = %s, want merge sha %s", tip, c.MergeSHA)
	}
}

// A merge whose error has no class is made again only after it is proven not
// applied and the gate judged the change again.
func TestTick_MergeUnknownOutcome(t *testing.T) {
	const op = model.IntentOperationMerge
	failed := func(t *testing.T) *rerunEnv {
		t.Helper()
		r := atMerge(t)
		r.fault.mergeErr = errors.New("injected merge fault")
		r.failTick(t)
		r.fault.mergeErr = nil
		for range 4 {
			r.next(t)
			r.wantState(t, model.TaskStateMerge)
			r.wantIntents(t, op, "pending")
		}
		return r
	}
	t.Run("merged again", func(t *testing.T) {
		r := failed(t)
		r.next(t)
		r.wantState(t, model.TaskStateDone)
		r.wantIntents(t, op, "failed not-applied", "succeeded")
		if c := storedChange(t, r.engEnv, r.key); c.MergeSHA != mainTip(t, r.engEnv) {
			t.Errorf("stored change = %+v, want merged", c)
		}
	})
	t.Run("paused", func(t *testing.T) {
		r := failed(t)
		if err := r.engine.Pause(t.Context(), "test"); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			r.next(t)
		}
		r.wantState(t, model.TaskStateMerge)
		r.wantIntents(t, op, "failed not-applied")
	})
	t.Run("refused by the gate", func(t *testing.T) {
		r := failed(t)
		editChangeRecord(t, r.engEnv, storedChange(t, r.engEnv, r.key).ID, "draft", true)
		for range 3 {
			r.next(t)
		}
		if got := getTask(t, r.engEnv, r.key); !slices.Equal(got.Flags, []model.TaskFlag{model.TaskFlagHold}) {
			t.Errorf("flags = %v, want hold", got.Flags)
		}
		r.wantIntents(t, op, "failed not-applied")
	})
}

// stateAtClose records the stored task state at every CloseTask call.
type stateAtClose struct {
	ports.Forge
	st     *store.Store
	key    *model.TaskKey
	states []model.TaskState
}

func (f *stateAtClose) CloseTask(ctx context.Context, mode ports.WriteMode, src model.TaskSource, comment string) error {
	task, err := f.st.GetTask(ctx, *f.key)
	if err != nil {
		return err
	}
	f.states = append(f.states, task.State)
	return f.Forge.CloseTask(ctx, mode, src, comment)
}

func TestTick_MergeMovesToDoneBeforeClose(t *testing.T) {
	var sac *stateAtClose
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		sac = &stateAtClose{Forge: d.Forge}
		d.Forge = sac
	})
	sac.st, sac.key = e.store, &e.key
	e.addInbox(t)
	e.scriptToMerge()
	e.tickUntil(t, 15, model.TaskStateDone)
	if !slices.Equal(sac.states, []model.TaskState{model.TaskStateDone}) {
		t.Errorf("stored task states at close-task = %v, want [done]", sac.states)
	}
	evs := e.rec.eventStrings()
	if i, j := slices.Index(evs, "create merge dryRun=false"), slices.Index(evs, "create close-task dryRun=false"); i < 0 || j < i {
		t.Errorf("intent and write calls = %v, want merge before close-task", evs)
	}
}

func TestTick_MergeDraftChangeHolds(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, mergeIntegration)
	e.addInbox(t)
	e.scriptToMerge()
	before := mainTip(t, e)
	task := e.tickUntil(t, 15, model.TaskStateMerge)
	c := storedChange(t, e, task.Key)
	if c.Draft {
		t.Fatalf("stored change draft, want not draft")
	}
	editChangeRecord(t, e, c.ID, "draft", true)
	if err := e.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	task, err := e.store.GetTask(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != model.TaskStateMerge || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagHold}) || task.HitStop {
		t.Errorf("task = %s %v hitStop %v, want merge with hold", task.State, task.Flags, task.HitStop)
	}
	if n := countCreates(e, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
	if after := mainTip(t, e); after != before {
		t.Errorf("bare main = %s, want unchanged %s", after, before)
	}
	if c := storedChange(t, e, task.Key); c.Draft {
		t.Errorf("stored change draft, want the stored row unchanged")
	}
}

func TestTick_MergeRefusalAsksOncePerHead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		files    map[string]string
		category string
		paths    []string
		entries  int
	}{
		{"unapproved hard stop", map[string]string{"Dockerfile": "FROM scratch\n"}, "hard-stop-unapproved", []string{"Dockerfile"}, 1},
		{"forbidden path", map[string]string{".github/workflows/ci.yml": "on: push\n"}, "path-policy", []string{".github/workflows/ci.yml"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, _, task := refusalEnv(t)
			head := pushHead(t, e, task, tc.files)
			// The flagged task takes no further merge step.
			tickN(t, e, 3)
			got := getTask(t, e, task.Key)
			if got.State != model.TaskStateMerge || !slices.Equal(got.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) || !got.HitStop {
				t.Errorf("task = %s %v hitStop %v, want merge with needs-owner and hit_stop", got.State, got.Flags, got.HitStop)
			}
			qs := questionsOf(t, e, task.Key)
			if len(qs) != 1 {
				t.Fatalf("questions = %+v, want one", qs)
			}
			q := qs[0]
			if q.HeadSHA != head || q.Category != tc.category || !slices.Equal(q.Paths, tc.paths) || len(q.Entries) != tc.entries ||
				q.AnsweredAt != nil || !strings.Contains(q.Text, head) || q.AskedAt.IsZero() {
				t.Errorf("question = %+v, want %s on %s for %v", q, tc.category, head, tc.paths)
			}
			if tc.entries == 1 {
				if en := q.Entries[0]; en.Path != "Dockerfile" || en.Deleted || en.Mode != "100644" || en.BlobID == "" {
					t.Errorf("entry = %+v, want the Dockerfile blob", en)
				}
			}
			if n := countCreates(e, model.IntentOperationMerge); n != 0 {
				t.Errorf("merge intents = %d, want 0", n)
			}
		})
	}
}

// The stored revert of change 1 does not keep a failed close after the merge
// of change 2 from being repeated.
func TestTick_SecondMergeResumesCloseAfterError(t *testing.T) {
	r := newRerunEnv(t, nil)
	r.answered(t)
	r.scriptRun("hello again\n")
	r.until(t, model.TaskStateMerge)
	r.fault.closeFails = 1
	if err := r.engine.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), "close task unavailable") {
		t.Fatalf("merge tick err = %v, want the close-task error", err)
	}
	if task := getTask(t, r.engEnv, r.key); task.State != model.TaskStateDone {
		t.Fatalf("task = %s, want done", task.State)
	}
	if err := r.clock.Advance(unprovenAfter); err != nil {
		t.Fatal(err)
	}
	r.next(t)
	r.wantSecondDone(t)
	r.wantCloseComments(t, 2, r.lastMerge(t))
}

// helloSensitive is a profile whose sensitive globs cover the test change.
func helloSensitive(s *daemon.Settings, _ *daemon.Deps) {
	s.Profile.Sensitive = []string{"hello.txt"}
}

// approveBoth scripts n clean approvals of r1 and of r2.
func approveBoth(e *engEnv, n int) {
	for range n {
		e.agent.Script(model.RoleR1, approveRaise(model.RoleR1, ""))
		e.agent.Script(model.RoleR2, approveRaise(model.RoleR2, ""))
	}
}

// checkUnmerged checks that the engine made no merge intent and that the
// integration branch is at tip.
func checkUnmerged(t *testing.T, e *engEnv, tip string) {
	t.Helper()
	if n := countCreates(e, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
	if got := mainTip(t, e); got != tip {
		t.Errorf("bare main = %s, want unchanged %s", got, tip)
	}
}

// refusedToReview runs the tick in which the gate refuses for reason: the task
// moves to review and to class risk in one write, and nothing is merged.
func refusedToReview(t *testing.T, e *engEnv, logs *syncBuffer, reason string, risk model.RiskClass) {
	t.Helper()
	before, tip := eventCount(t, e, e.key), mainTip(t, e)
	checkTask(t, tickOnce(t, e), model.TaskStateReview, risk)
	events, err := e.store.ListEvents(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != before+1 || events[len(events)-1].Type != "transition" {
		t.Errorf("events after the refusal = %+v, want one new transition", events[before:])
	}
	if out := logs.String(); !strings.Contains(out, "merge refused") || !strings.Contains(out, reason) {
		t.Errorf("logs do not name the refusal %q:\n%s", reason, out)
	}
	checkUnmerged(t, e, tip)
}

// The profile changes after the review, so the gate asks for a higher class
// than the one that was reviewed: the task is reviewed once more and merged.
func TestTick_MergeClassRisesAfterReview(t *testing.T) {
	const preferred = "fake-preferred-model"
	setup := func(t *testing.T, adjust func(*daemon.Settings, *daemon.Deps)) (*engEnv, *syncBuffer) {
		logs := &syncBuffer{}
		return newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
			mergeIntegration(s, d)
			withDeepTier(s, d)
			withLogs(logs)(s, d)
			if adjust != nil {
				adjust(s, d)
			}
		}), logs
	}
	standardAtMerge := func(t *testing.T, e *engEnv) {
		t.Helper()
		standardInReview(t, e)
		approveBoth(e, 2)
		checkTask(t, tickOnce(t, e), model.TaskStateMerge, model.RiskClassStandard)
	}
	// finish runs the second review and the merge.
	finish := func(t *testing.T, e *engEnv, risk model.RiskClass, runs []string, marks []bool) {
		t.Helper()
		tip := mainTip(t, e)
		checkTask(t, tickOnce(t, e), model.TaskStateMerge, risk)
		checkUnmerged(t, e, tip)
		checkTask(t, tickOnce(t, e), model.TaskStateDone, risk)
		if got := r2Runs(t, e); !slices.Equal(got, runs) {
			t.Errorf("r2 runs = %v, want %v", got, runs)
		}
		if got := r2Marks(t, e); !slices.Equal(got, marks) {
			t.Errorf("r2 deep marks by round = %v, want %v", got, marks)
		}
		if n := roleCalls(e, model.RoleR1); n != 2 {
			t.Errorf("r1 runs = %d, want 2", n)
		}
	}

	t.Run("sensitive after a standard review", func(t *testing.T) {
		e, logs := setup(t, nil)
		standardAtMerge(t, e)
		head := storedChange(t, e, e.key).HeadSHA
		e.engine = e.newEngine(t, helloSensitive)
		refusedToReview(t, e, logs, "review-not-deep: r2", model.RiskClassSensitive)
		finish(t, e, model.RiskClassSensitive, []string{head + " fake-model", head + " " + deepModel}, []bool{false, true})
	})
	t.Run("clean base merge in between", func(t *testing.T) {
		e, logs := setup(t, nil)
		standardAtMerge(t, e)
		old := storedChange(t, e, e.key).HeadSHA
		pushBase(t, e, map[string]string{"other.txt": "other\n"})
		e.engine = e.newEngine(t, helloSensitive)
		checkTask(t, tickOnce(t, e), model.TaskStateCI, model.RiskClassStandard)
		checkTask(t, e.tickUntil(t, 3, model.TaskStateMerge), model.TaskStateMerge, model.RiskClassStandard)
		head := storedChange(t, e, e.key).HeadSHA
		if head == old {
			t.Fatalf("change head = %s, want the base merge", head)
		}
		refusedToReview(t, e, logs, "review-not-deep: r2", model.RiskClassSensitive)
		finish(t, e, model.RiskClassSensitive, []string{old + " fake-model", head + " " + deepModel}, []bool{false, true})
	})
	t.Run("preferred r2 entry", func(t *testing.T) {
		e, logs := setup(t, func(s *daemon.Settings, _ *daemon.Deps) {
			s.Routing.Roles.R2.Prefer = []config.Entry{{Adapter: "fake", Provider: engProvider, Model: preferred}}
		})
		standardAtMerge(t, e)
		head := storedChange(t, e, e.key).HeadSHA
		e.engine = e.newEngine(t, helloSensitive)
		refusedToReview(t, e, logs, "review-not-deep: r2", model.RiskClassSensitive)
		finish(t, e, model.RiskClassSensitive, []string{head + " " + preferred, head + " " + preferred}, []bool{false, true})
	})
	t.Run("low to standard", func(t *testing.T) {
		e, logs := setup(t, nil)
		e.addInbox(t)
		e.scriptHappyPath()
		approveBoth(e, 2)
		checkTask(t, e.tickUntil(t, 15, model.TaskStateMerge), model.TaskStateMerge, model.RiskClassLow)
		head := storedChange(t, e, e.key).HeadSHA
		e.engine = e.newEngine(t, func(s *daemon.Settings, _ *daemon.Deps) { s.Profile.LowMaxLines = 0 })
		refusedToReview(t, e, logs, "review-missing: r2", model.RiskClassStandard)
		finish(t, e, model.RiskClassStandard, []string{head + " fake-model"}, []bool{false})
	})
}

func TestTick_MergeClassRiseEndsAtRunBudget(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		withDeepTier(s, d)
		// Planner, executor, r1 and r2.
		s.Limits.MaxRunsPerTask = 4
	})
	standardInReview(t, e)
	approveBoth(e, 1)
	checkTask(t, tickOnce(t, e), model.TaskStateMerge, model.RiskClassStandard)
	tip := mainTip(t, e)
	e.engine = e.newEngine(t, helloSensitive)
	checkTask(t, tickOnce(t, e), model.TaskStateReview, model.RiskClassSensitive)
	checkTask(t, tickOnce(t, e), model.TaskStateReview, model.RiskClassSensitive, model.TaskFlagNeedsOwner)
	checkTask(t, tickOnce(t, e), model.TaskStateReview, model.RiskClassSensitive, model.TaskFlagNeedsOwner)
	if got := r2Runs(t, e); len(got) != 1 {
		t.Errorf("r2 runs = %v, want only the first", got)
	}
	checkUnmerged(t, e, tip)
}

func TestTick_MergeClassRiseSurvivesLostTaskWrite(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		withDeepTier(s, d)
	})
	standardInReview(t, e)
	approveBoth(e, 1)
	checkTask(t, tickOnce(t, e), model.TaskStateMerge, model.RiskClassStandard)
	tip := mainTip(t, e)

	inj, err := faults.New(faults.Fault{Port: faults.PortStore, Method: "UpdateTask", N: 1, Kind: faults.KindFail})
	if err != nil {
		t.Fatal(err)
	}
	faulty := e.newEngine(t, func(s *daemon.Settings, d *daemon.Deps) {
		helloSensitive(s, d)
		d.Store = inj.Store(d.Store)
	})
	if err := faulty.Tick(t.Context()); !errors.Is(err, faults.ErrInjected) || !inj.Fired() {
		t.Fatalf("tick = %v, fired %v; want the injected fault", err, inj.Fired())
	}
	e.reopenStore(t)
	checkTask(t, getTask(t, e, e.key), model.TaskStateMerge, model.RiskClassStandard)
	checkUnmerged(t, e, tip)

	e.engine = e.newEngine(t, helloSensitive)
	checkTask(t, tickOnce(t, e), model.TaskStateReview, model.RiskClassSensitive)
	checkUnmerged(t, e, tip)
}
