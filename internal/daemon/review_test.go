package daemon_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/config"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy/signature"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
	"github.com/syllik/deep-dark-factory/test/faults"
)

const (
	reviewerApproveRaise = `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"APPROVE","raiseRisk":"standard",` +
		`"findings":[],"hardStopChecklist":[{"item":"secrets","status":"clear"}]}`
	reviewerApproveR2 = `{"schema":"ddf.reviewer.result/v1","role":"r2","verdict":"APPROVE","findings":[],` +
		`"hardStopChecklist":[{"item":"secrets","status":"clear"}]}`
	reviewerHardStop = `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"REQUEST_CHANGES",` +
		`"findings":[{"id":"f1","severity":"P1","category":"hard-stop","evidence":"hello.txt touches a hard-stop zone."}],` +
		`"hardStopChecklist":[{"item":"secrets","status":"hit"}]}`
)

// storedChange returns the only stored change of key.
func storedChange(t *testing.T, e *engEnv, key model.TaskKey) model.Change {
	t.Helper()
	cs, err := e.store.ListChanges(t.Context(), key)
	if err != nil || len(cs) != 1 {
		t.Fatalf("stored changes = %v, %v; want one", cs, err)
	}
	return cs[0]
}

// storedReviews returns the stored reviews of the change of task.
func storedReviews(t *testing.T, e *engEnv, task model.Task, c model.Change) []model.Review {
	t.Helper()
	rs, err := e.store.ListReviews(t.Context(), task.Key, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// verifyReview checks the signature of the stored row r against the payload
// rebuilt from that row with the engine's verifier.
func verifyReview(t *testing.T, e *engEnv, task model.Task, c model.Change, r model.Review) {
	t.Helper()
	p := signature.Payload{
		Version: r.SigVersion, KeyID: r.KeyID, TaskKey: task.Key,
		Forge: task.Forge, Repository: task.Repository, ChangeID: c.ID, Head: r.HeadSHA, Role: r.Role,
		Round: r.Round, Verdict: r.Verdict, BlockingCount: r.BlockingCount, FindingsDigest: r.FindingsDigest,
	}
	if err := e.verifier.Verify(p, r.Signature); err != nil {
		t.Errorf("verify stored %s review round %d: %v", r.Role, r.Round, err)
	}
}

func TestTick_ReviewRequestChangesToFixing(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, nil)
	e.addInbox(t)
	e.scriptHappyPath()
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerRequestChanges)})
	task := e.tickUntil(t, 12, model.TaskStateFixing)

	c := storedChange(t, e, task.Key)
	rs := storedReviews(t, e, task, c)
	if len(rs) != 1 {
		t.Fatalf("stored reviews = %+v, want one", rs)
	}
	r := rs[0]
	if r.Role != model.RoleR1 || r.Round != 1 || r.Verdict != model.ReviewVerdictRequestChanges || r.BlockingCount != 1 ||
		r.HeadSHA != c.HeadSHA || r.KeyID != e.signer.KeyID() || r.SigVersion != signature.Version {
		t.Errorf("stored review = %+v, want r1 round 1 REQUEST_CHANGES with 1 blocking on %s", r, c.HeadSHA)
	}
	fs, err := e.store.ListFindings(t.Context(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 || fs[0].ID != "f1" || !fs[0].Blocking || fs[0].Severity != model.SeverityP1 || fs[0].Routed != "" {
		t.Errorf("stored findings = %+v, want blocking f1", fs)
	}
	verifyReview(t, e, task, c, r)
	if len(task.Flags) != 0 {
		t.Errorf("task flags = %v, want none", task.Flags)
	}
	if !slices.Contains(e.rec.eventStrings(), "resolve post-review succeeded") {
		t.Errorf("intent and write calls = %v, want a post-review", e.rec.eventStrings())
	}
}

func TestTick_ReviewRaiseRiskAddsR2(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, nil)
	e.addInbox(t)
	e.scriptHappyPath()
	// The raise reruns the whole standard set: r1 again, then r2.
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveRaise)},
		fakes.AgentStep{Result: []byte(reviewerApprove)})
	e.agent.Script(model.RoleR2, fakes.AgentStep{Result: []byte(reviewerApproveR2)})
	task := e.tickUntil(t, 12, model.TaskStateReview)

	// The first review tick raises the risk and stays in review.
	if err := e.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	task, err := e.store.GetTask(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != model.TaskStateReview || task.Risk != model.RiskClassStandard || len(task.Flags) != 0 {
		t.Fatalf("task = %s risk %s %v, want review with risk standard", task.State, task.Risk, task.Flags)
	}
	roles := func() []model.Role {
		var out []model.Role
		for _, c := range e.agent.Calls() {
			out = append(out, c.Role)
		}
		return out
	}
	if got := roles(); slices.Contains(got, model.RoleR2) {
		t.Fatalf("agent roles = %v, want no r2 yet", got)
	}

	// The next tick runs r2 as well and the task reaches merge.
	if err := e.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if task, err = e.store.GetTask(t.Context(), task.Key); err != nil {
		t.Fatal(err)
	}
	if task.State != model.TaskStateMerge || len(task.Flags) != 0 {
		t.Errorf("task = %s %v, want merge", task.State, task.Flags)
	}
	if got := roles(); !slices.Contains(got, model.RoleR2) {
		t.Errorf("agent roles = %v, want an r2 run", got)
	}
	c := storedChange(t, e, task.Key)
	for _, r := range storedReviews(t, e, task, c) {
		verifyReview(t, e, task, c, r)
		if r.Role == model.RoleR2 && (r.Round != 1 || r.Verdict != model.ReviewVerdictApprove) {
			t.Errorf("stored r2 review = %+v, want round 1 APPROVE", r)
		}
	}
}

func TestTick_ReviewHardStopNeedsOwner(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, nil)
	e.addInbox(t)
	e.scriptHappyPath()
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerHardStop)})
	task := e.tickUntil(t, 12, model.TaskStateReview)
	for range 2 {
		if err := e.engine.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	task, err := e.store.GetTask(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != model.TaskStateReview || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) || !task.HitStop {
		t.Errorf("task = %s %v hitStop %v, want review with needs-owner and hit_stop", task.State, task.Flags, task.HitStop)
	}
	c := storedChange(t, e, task.Key)
	rs := storedReviews(t, e, task, c)
	if len(rs) != 1 || rs[0].BlockingCount != 1 {
		t.Errorf("stored reviews = %+v, want one with 1 blocking finding", rs)
	}
}

const deepModel = "fake-deep-model"

// withDeepTier adds a deep tier entry whose model differs from the standard
// one.
func withDeepTier(s *daemon.Settings, _ *daemon.Deps) {
	s.Routing.Tiers.Deep = []config.Entry{{Adapter: "fake", Provider: engProvider, Model: deepModel}}
}

// reviewStep is a reviewer result of role with a raise (empty for none), one
// checklist item of status item and at most one P1 finding of category.
func reviewStep(role model.Role, raise model.RiskClass, item string, category model.FindingCategory) fakes.AgentStep {
	verdict, finding, risk := "APPROVE", "", ""
	if category != "" {
		verdict = "REQUEST_CHANGES"
		finding = fmt.Sprintf(`{"id":"f1","severity":"P1","category":%q,"evidence":"hello.txt is not right."}`, category)
	}
	if raise != "" {
		risk = fmt.Sprintf(`"raiseRisk":%q,`, raise)
	}
	return fakes.AgentStep{Result: fmt.Appendf(nil,
		`{"schema":"ddf.reviewer.result/v1","role":%q,"verdict":%q,%s"findings":[%s],"hardStopChecklist":[{"item":"secrets","status":%q}]}`,
		role, verdict, risk, finding, item)}
}

// approveRaise is a clean APPROVE of role with a raise.
func approveRaise(role model.Role, raise model.RiskClass) fakes.AgentStep {
	return reviewStep(role, raise, "clear", "")
}

// standardInReview brings a task of class standard to review.
func standardInReview(t *testing.T, e *engEnv) {
	t.Helper()
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(strings.Replace(plannerReady,
		`"riskProposal":"low"`, `"riskProposal":"standard"`, 1))})
	e.agent.Script(model.RoleExecutor, fakes.AgentStep{Result: []byte(executorComplete),
		Edits: []fakes.FileEdit{{Path: "hello.txt", Content: []byte("hello\n")}}})
	if task := e.tickUntil(t, 12, model.TaskStateReview); task.Risk != model.RiskClassStandard {
		t.Fatalf("task risk = %s, want standard", task.Risk)
	}
}

// r2Runs returns "head model" of every stored r2 run in start order.
func r2Runs(t *testing.T, e *engEnv) []string {
	t.Helper()
	runs, err := e.store.ListRuns(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range runs {
		if r.Role == model.RoleR2 {
			out = append(out, r.HeadSHA+" "+r.Routing.Model)
		}
	}
	return out
}

// r2Marks returns the deep mark of every stored r2 review in round order.
func r2Marks(t *testing.T, e *engEnv) []bool {
	t.Helper()
	var out []bool
	for _, r := range storedReviews(t, e, model.Task{Key: e.key}, storedChange(t, e, e.key)) {
		if r.Role == model.RoleR2 {
			out = append(out, r.Deep)
		}
	}
	return out
}

// checkTask checks state, risk class and flags of task.
func checkTask(t *testing.T, task model.Task, state model.TaskState, risk model.RiskClass, flags ...model.TaskFlag) {
	t.Helper()
	if task.State != state || task.Risk != risk || !slices.Equal(task.Flags, flags) {
		t.Fatalf("task = %s risk %s %v, want %s risk %s %v", task.State, task.Risk, task.Flags, state, risk, flags)
	}
}

func TestTick_ReviewRaiseToSensitiveRunsR2Deep(t *testing.T) {
	const sensitive = model.RiskClassSensitive
	for _, tc := range []struct {
		name   string
		r1, r2 model.RiskClass
	}{
		{"raised by r1", sensitive, ""},
		{"raised by r2", "", sensitive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
				mergeIntegration(s, d)
				withDeepTier(s, d)
			})
			standardInReview(t, e)
			e.agent.Script(model.RoleR1, approveRaise(model.RoleR1, tc.r1), approveRaise(model.RoleR1, sensitive))
			e.agent.Script(model.RoleR2, approveRaise(model.RoleR2, tc.r2), approveRaise(model.RoleR2, sensitive))

			checkTask(t, tickOnce(t, e), model.TaskStateReview, sensitive)
			events, err := e.store.ListEvents(t.Context(), e.key)
			if err != nil {
				t.Fatal(err)
			}
			if ev := events[len(events)-1]; ev.Type != "risk" || ev.Role != model.RoleR2 {
				t.Errorf("last event = %+v, want a risk event of the r2 run", ev)
			}

			checkTask(t, tickOnce(t, e), model.TaskStateMerge, sensitive)
			task := e.tickUntil(t, 3, model.TaskStateDone)
			c := storedChange(t, e, task.Key)
			if got, want := r2Runs(t, e), []string{c.HeadSHA + " fake-model", c.HeadSHA + " " + deepModel}; !slices.Equal(got, want) {
				t.Errorf("r2 runs = %v, want %v", got, want)
			}
			var rounds []int
			for _, r := range storedReviews(t, e, task, c) {
				verifyReview(t, e, task, c, r)
				if r.Role == model.RoleR2 && r.HeadSHA == c.HeadSHA {
					rounds = append(rounds, r.Round)
				}
			}
			if slices.Sort(rounds); !slices.Equal(rounds, []int{1, 2}) {
				t.Errorf("r2 rounds on the head = %v, want 1 and 2", rounds)
			}
			if got := r2Marks(t, e); !slices.Equal(got, []bool{false, true}) {
				t.Errorf("r2 deep marks by round = %v, want false and true", got)
			}
		})
	}
}

func TestTick_ReviewRaiseSurvivesFixing(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, withDeepTier)
	standardInReview(t, e)
	first := storedChange(t, e, e.key).HeadSHA
	e.agent.Script(model.RoleR1, approveRaise(model.RoleR1, model.RiskClassSensitive), approveRaise(model.RoleR1, ""))
	e.agent.Script(model.RoleR2, reviewStep(model.RoleR2, "", "clear", model.FindingCategoryCorrectness), approveRaise(model.RoleR2, ""))
	e.agent.Script(model.RoleExecutor, executorFix("hello world\n"))

	checkTask(t, tickOnce(t, e), model.TaskStateFixing, model.RiskClassSensitive)
	checkTask(t, e.tickUntil(t, 5, model.TaskStateMerge), model.TaskStateMerge, model.RiskClassSensitive)
	second := storedChange(t, e, e.key).HeadSHA
	if first == second {
		t.Fatalf("change head = %s, want a new head after the correction", second)
	}
	if got, want := r2Runs(t, e), []string{first + " fake-model", second + " " + deepModel}; !slices.Equal(got, want) {
		t.Errorf("r2 runs = %v, want %v", got, want)
	}
}

func TestTick_ReviewRaiseSurvivesLostTaskWrite(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, withDeepTier)
	standardInReview(t, e)
	e.agent.Script(model.RoleR1, approveRaise(model.RoleR1, model.RiskClassSensitive), approveRaise(model.RoleR1, ""))
	e.agent.Script(model.RoleR2, approveRaise(model.RoleR2, ""), approveRaise(model.RoleR2, ""))

	inj, err := faults.New(faults.Fault{Port: faults.PortStore, Method: "UpdateTask", N: 1, Kind: faults.KindFail})
	if err != nil {
		t.Fatal(err)
	}
	faulty := e.newEngine(t, func(_ *daemon.Settings, d *daemon.Deps) { d.Store = inj.Store(d.Store) })
	if err := faulty.Tick(t.Context()); !errors.Is(err, faults.ErrInjected) || !inj.Fired() {
		t.Fatalf("tick = %v, fired %v; want the injected fault", err, inj.Fired())
	}
	e.reopenStore(t)
	checkTask(t, getTask(t, e, e.key), model.TaskStateReview, model.RiskClassStandard)

	e.engine = e.newEngine(t, nil)
	checkTask(t, tickOnce(t, e), model.TaskStateMerge, model.RiskClassSensitive)
	head := storedChange(t, e, e.key).HeadSHA
	if got, want := r2Runs(t, e), []string{head + " fake-model", head + " " + deepModel}; !slices.Equal(got, want) {
		t.Errorf("r2 runs = %v, want %v", got, want)
	}
}

func TestTick_ReviewRaiseKeptOnRerunAndHardStop(t *testing.T) {
	lowInReview := func(t *testing.T) *engEnv {
		e := newEngEnv(t, ports.WriteModeLive, withDeepTier)
		e.addInbox(t)
		e.scriptHappyPath()
		if task := e.tickUntil(t, 12, model.TaskStateReview); task.Risk != model.RiskClassLow {
			t.Fatalf("task risk = %s, want low", task.Risk)
		}
		return e
	}
	t.Run("unassessed item", func(t *testing.T) {
		e := lowInReview(t)
		e.agent.Script(model.RoleR1, reviewStep(model.RoleR1, model.RiskClassStandard, "unassessed", model.FindingCategoryCorrectness),
			approveRaise(model.RoleR1, ""))
		e.agent.Script(model.RoleR2, approveRaise(model.RoleR2, ""))
		checkTask(t, tickOnce(t, e), model.TaskStateReview, model.RiskClassStandard)
		if got := r2Runs(t, e); len(got) != 0 {
			t.Fatalf("r2 runs = %v, want none yet", got)
		}
		tickOnce(t, e)
		if got := r2Runs(t, e); len(got) != 1 {
			t.Errorf("r2 runs = %v, want one", got)
		}
	})
	t.Run("hard stop", func(t *testing.T) {
		e := lowInReview(t)
		e.agent.Script(model.RoleR1, reviewStep(model.RoleR1, model.RiskClassSensitive, "hit", model.FindingCategoryHardStop))
		task := tickOnce(t, e)
		checkTask(t, task, model.TaskStateReview, model.RiskClassSensitive, model.TaskFlagNeedsOwner)
		if !task.HitStop {
			t.Error("hit_stop not set")
		}
	})
}

func TestTick_ReviewRaiseWithoutDeepTierNeverMerges(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		// Planner, executor, r1 and r2, then two more r1 runs.
		s.Limits.MaxRunsPerTask = 6
	})
	standardInReview(t, e)
	e.agent.Script(model.RoleR1, approveRaise(model.RoleR1, model.RiskClassSensitive),
		approveRaise(model.RoleR1, ""), approveRaise(model.RoleR1, ""))
	e.agent.Script(model.RoleR2, approveRaise(model.RoleR2, ""))
	checkTask(t, tickOnce(t, e), model.TaskStateReview, model.RiskClassSensitive)
	for range 2 {
		if err := e.engine.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), "deep-tier entry for role r2") {
			t.Fatalf("tick = %v, want a missing deep-tier entry", err)
		}
		checkTask(t, getTask(t, e, e.key), model.TaskStateReview, model.RiskClassSensitive)
	}
	checkTask(t, tickOnce(t, e), model.TaskStateReview, model.RiskClassSensitive, model.TaskFlagNeedsOwner)
	if got := r2Runs(t, e); len(got) != 1 {
		t.Errorf("r2 runs = %v, want only the first", got)
	}
	if n := countCreates(e, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
}
