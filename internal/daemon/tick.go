package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/policy/gate"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
	"github.com/syllik/deep-dark-factory/internal/core/scheduler"
	"github.com/syllik/deep-dark-factory/internal/core/store"
)

// Event types the engine journals with a task change.
const (
	eventIntake     = "intake"
	eventTransition = "transition"
	eventFlag       = "flag"
	eventRisk       = "risk"
)

// tickTask is one stored task of this tick with the forge candidate it came
// from. The text for an agent is always the accepted one in task; the title and
// body of cand are only compared with it (askTextChange).
type tickTask struct {
	task model.Task
	cand ports.CandidateTask
}

// runInfo is what an event records about the run behind a change.
type runInfo struct {
	role  model.Role
	usage ports.AgentUsage
}

// plannerResult covers every field of ddf.planner.result/v1.
type plannerResult struct {
	Schema       string               `json:"schema"`
	Verdict      model.PlannerVerdict `json:"verdict"`
	Spec         string               `json:"spec"`
	Acceptance   []string             `json:"acceptance"`
	RiskProposal string               `json:"riskProposal"`
	Zones        []string             `json:"zones"`
	DependsOn    []string             `json:"dependsOn"`
	Children     []struct {
		Title string `json:"title"`
		Spec  string `json:"spec"`
	} `json:"children"`
	Question      string `json:"question"`
	Reason        string `json:"reason"`
	AgentDefaults []struct {
		Question string `json:"question"`
		Choice   string `json:"choice"`
	} `json:"agentDefaults"`
}

// executorResult is the part of ddf.executor.result/v1 the engine reads.
type executorResult struct {
	Verdict model.ExecutorVerdict `json:"verdict"`
	Summary string                `json:"summary"`
	WontFix []wontFix             `json:"wontFix"`
}

// wontFix is one finding the Executor declined, with its reason.
type wontFix struct {
	FindingID string `json:"findingId"`
	Reason    string `json:"reason"`
}

// Tick runs one pass: the reconciliation of the pending intents (reconcile),
// in live mode the revert scan, then, unless the persisted global pause set is
// non-empty, ingest, intake of new candidates,
// the answer step for every listed task flagged needs-owner, preceded by the
// step of its open revert change (driveRevert), and at most one step for every
// listed task without flags and without a pending intent, each on the task
// re-read from the store right before it. A step first asks the owner when the
// text on the forge is not the accepted one (askTextChange). Before the steps,
// every stored task without flags, not in done and without a pending
// intent whose key is not among the candidates and whose forge task reads as
// closed or missing leaves the conveyor with hold and no forge write (one that
// reads as open only gets no step). Any error ends
// the tick (fail closed); the next tick starts from the stored state. With
// a Lock set, Tick refuses to run until Recover has succeeded on this
// engine.
func (e *Engine) Tick(ctx context.Context) error {
	if e.deps.Lock != nil && !e.recovered.Load() {
		return errors.New("tick: recovery has not succeeded on this engine")
	}
	pause, err := e.readPause(ctx)
	if err != nil {
		return fmt.Errorf("tick: %w", err)
	}
	// Before the scan, so a write that a crash or a store error left pending
	// parks its task no longer than needed; also while paused, since it writes
	// nothing to the forge.
	if err := e.reconcile(ctx); err != nil {
		return fmt.Errorf("tick: %w", err)
	}
	if e.settings.Mode == ports.WriteModeLive {
		// The scan runs even while paused, so an in-flight revert converges.
		if err := e.revertScan(ctx, lifecycle.Paused(pause)); err != nil {
			return fmt.Errorf("tick: %w", err)
		}
	}
	if pause, err = e.readPause(ctx); err != nil {
		return fmt.Errorf("tick: %w", err)
	}
	if lifecycle.Paused(pause) {
		e.deps.Logger.Info("tick skipped: global pause", "reasons", fmt.Sprint(pauseStrings(pause)))
		return nil
	}
	forge := e.deps.Forge
	if e.deps.Ingest != nil {
		if err := e.deps.Ingest(ctx, e.settings.Mode); err != nil {
			return fmt.Errorf("tick: ingest: %w", err)
		}
	}
	cands, err := forge.ListCandidateTasks(ctx)
	if err != nil {
		return fmt.Errorf("tick: list candidate tasks: %w", err)
	}
	var items []tickTask
	listed := map[model.TaskKey]bool{}
	for _, c := range cands {
		key, err := model.NewTaskKey(c.Source)
		if err != nil {
			return fmt.Errorf("tick: %w", err)
		}
		listed[key] = true
		t, err := e.deps.Store.GetTask(ctx, key)
		switch {
		case err == nil:
			items = append(items, tickTask{task: t, cand: c})
		case errors.Is(err, store.ErrNotFound):
			// Intake is the new task's step for this tick.
			if err := e.intake(ctx, key, c); err != nil {
				return fmt.Errorf("tick: %w", err)
			}
		default:
			return fmt.Errorf("tick: %w", err)
		}
	}
	dec, err := e.schedule(items, pause)
	if err != nil {
		return fmt.Errorf("tick: %w", err)
	}
	pending, err := e.deps.Store.PendingIntents(ctx)
	if err != nil {
		return fmt.Errorf("tick: %w", err)
	}
	held := map[model.TaskKey]string{}
	for _, in := range pending {
		if _, ok := held[in.Key]; !ok {
			held[in.Key] = in.ID
		}
	}
	if err := e.leaveClosed(ctx, listed, held); err != nil {
		return fmt.Errorf("tick: %w", err)
	}
	for _, it := range items {
		// An earlier step of this tick may have rewritten the task (a parent repairing its child, #179).
		t, err := e.deps.Store.GetTask(ctx, it.task.Key)
		if err != nil {
			return fmt.Errorf("tick: task %s: %w", it.task.Key, err)
		}
		it.task = t
		if slices.Contains(it.task.Flags, model.TaskFlagNeedsOwner) {
			// The answer step is the step of a task flagged needs-owner. The
			// revert goes first, so an answer given before its merge is
			// accepted in the tick that records it. An intent that reconcile
			// left pending holds the revert (spec §9).
			_, isHeld := held[t.Key]
			if !isHeld {
				if t, err = e.driveRevert(ctx, t); err != nil {
					return fmt.Errorf("tick: task %s: %w", it.task.Key, err)
				}
			}
			if err := e.answer(ctx, t, isHeld); err != nil {
				return fmt.Errorf("tick: task %s: %w", it.task.Key, err)
			}
			continue
		}
		if len(it.task.Flags) > 0 {
			continue
		}
		if id, ok := held[it.task.Key]; ok {
			e.deps.Logger.Info("task step held by a pending intent", "key", string(it.task.Key), "intentId", id)
			continue
		}
		if err := e.step(ctx, it, dec); err != nil {
			return fmt.Errorf("tick: task %s: %w", it.task.Key, err)
		}
	}
	return nil
}

// intake stores candidate c as a new task in inbox when an intake mark covers
// its text and the intake actor is allowed; any other candidate is logged,
// without its text, and skipped. The stored title and body are the accepted
// text of the task for its whole life.
func (e *Engine) intake(ctx context.Context, key model.TaskKey, c ports.CandidateTask) error {
	forge := e.deps.Forge
	actor, err := forge.ReadIntakeActor(ctx, c)
	if errors.Is(err, ports.ErrTextNotAccepted) {
		e.deps.Logger.Warn("candidate skipped: no intake mark covers its text", "key", string(key), "sourceId", c.Source.SourceID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("intake %s: %w", key, err)
	}
	if !slices.Contains(e.settings.AllowedActors, actor.ID) {
		e.deps.Logger.Info("candidate skipped: intake actor not allowed",
			"key", string(key), "sourceId", c.Source.SourceID, "actor", actor.ID)
		return nil
	}
	now := e.deps.Clock.Now()
	t := model.Task{
		Key: key, Forge: c.Source.Forge, Repository: c.Source.Repository,
		SourceKind: c.Source.SourceKind, SourceID: c.Source.SourceID,
		Kind: model.TaskKindTask, State: model.TaskStateInbox, Priority: model.PriorityNormal,
		Title: c.Title, Body: c.Body, CreatedAt: now, UpdatedAt: now,
	}
	if err := e.deps.Store.CreateTask(ctx, t, model.Event{Key: key, Type: eventIntake, At: now}); err != nil {
		return fmt.Errorf("intake %s: %w", key, err)
	}
	e.deps.Logger.Info("task taken in", "key", string(key), "sourceId", c.Source.SourceID)
	return nil
}

// schedule decides admission over every task of the tick under the global
// pause set pause.
func (e *Engine) schedule(items []tickTask, pause []lifecycle.PauseReason) (scheduler.Decision, error) {
	in := scheduler.Input{Pause: pauseStrings(pause)}
	if n := e.settings.Routing.Limits.MaxConcurrentContainers; n > 0 {
		in.MaxConcurrentContainers = &n
	}
	for _, it := range items {
		t := it.task
		in.Tasks = append(in.Tasks, scheduler.Task{
			Key: t.Key, State: t.State, Flags: t.Flags, Zones: t.Zones, Priority: t.Priority, Kind: t.Kind,
			CreatedAt: t.CreatedAt, WantsRun: t.State == model.TaskStateReady, Containers: 1,
		})
	}
	d, err := scheduler.Decide(in)
	if err != nil {
		return scheduler.Decision{}, fmt.Errorf("schedule: %w", err)
	}
	return d, nil
}

func statusOf(t model.Task) lifecycle.Status {
	return lifecycle.Status{State: t.State, Flags: t.Flags, HitStop: t.HitStop}
}

// step advances one task without flags by at most one step. The question about
// a changed text is such a step. A task in done is never checked, and merge
// checks only after a landed merge was recorded.
func (e *Engine) step(ctx context.Context, it tickTask, dec scheduler.Decision) error {
	t := it.task
	if t.State != model.TaskStateDone && t.State != model.TaskStateMerge {
		if asked, err := e.askTextChange(ctx, it); err != nil || asked {
			return err
		}
	}
	switch t.State {
	case model.TaskStateInbox:
		o, err := lifecycle.Advance(statusOf(t))
		if err != nil {
			return err
		}
		_, err = e.apply(ctx, t, o, nil)
		return err
	case model.TaskStatePlanning:
		return e.plan(ctx, it)
	case model.TaskStateReady, model.TaskStateWaiting:
		return e.admit(ctx, t, dec)
	case model.TaskStateRunning:
		return e.execute(ctx, it)
	case model.TaskStateCI:
		return e.checkCI(ctx, t)
	case model.TaskStatePublishing:
		return e.recoverPublishing(ctx, t)
	case model.TaskStateReview:
		return e.review(ctx, it)
	case model.TaskStateMerge:
		return e.merge(ctx, it)
	case model.TaskStateFixing:
		return e.fix(ctx, it)
	case model.TaskStateDone:
		return e.closeDone(ctx, t)
	}
	return fmt.Errorf("step: unknown state %q", t.State)
}

// apply writes outcome o to t with one UpdateTask and its event; an outcome
// that changes nothing writes nothing. o.Risk only ever raises the class. It
// returns the stored task.
func (e *Engine) apply(ctx context.Context, t model.Task, o lifecycle.Outcome, run *runInfo) (model.Task, error) {
	next := t
	evType := ""
	if o.Risk != "" {
		risk, err := policy.Raise(t.Risk, o.Risk)
		if err != nil {
			return model.Task{}, fmt.Errorf("apply: raise risk: %w", err)
		}
		next.Risk = risk
	}
	if o.State != "" && o.State != t.State {
		next.State = o.State
		evType = eventTransition
	}
	if o.Flag != "" {
		st, err := lifecycle.SetFlag(statusOf(t), o.Flag)
		if err != nil {
			return model.Task{}, fmt.Errorf("apply: %w", err)
		}
		next.Flags = st.Flags
		if evType == "" {
			evType = eventFlag
		}
		e.deps.Logger.Warn("task flagged", "key", string(t.Key), "flag", string(o.Flag), "reason", o.Reason)
	}
	if o.SetHitStop {
		next.HitStop = true // sticky: only ever set
		if evType == "" {
			evType = eventFlag
		}
	}
	if next.Risk != t.Risk {
		if evType == "" {
			evType = eventRisk
		}
		e.deps.Logger.Info("risk class raised", "key", string(t.Key), "from", string(t.Risk), "to", string(next.Risk))
	}
	if evType == "" {
		return t, nil
	}
	now := e.deps.Clock.Now()
	next.UpdatedAt = now
	ev := model.Event{Key: t.Key, Type: evType, At: now}
	if run != nil {
		ev.Role = run.role
		ev.Model = run.usage.ModelID
		ev.Usage = &model.Usage{InputTokens: run.usage.InputTokens, OutputTokens: run.usage.OutputTokens}
	}
	if err := e.deps.Store.UpdateTask(ctx, next, ev); err != nil {
		return model.Task{}, fmt.Errorf("apply: %w", err)
	}
	return next, nil
}

// brief is the run brief of a task: its accepted title and body, spec and
// acceptance.
func brief(it tickTask) ([]byte, error) {
	b, err := json.Marshal(struct {
		Title      string   `json:"title"`
		Body       string   `json:"body"`
		Spec       string   `json:"spec"`
		Acceptance []string `json:"acceptance"`
	}{it.task.Title, it.task.Body, it.task.Spec, it.task.Acceptance})
	if err != nil {
		return nil, fmt.Errorf("encode brief: %w", err)
	}
	return b, nil
}

// agentLogText is agent text s in the only form that may reach the daemon
// log: cleaned with the credential values loaded into the run that wrote it,
// or publisher.Withheld when no value was recorded, the text does not settle
// or nothing is left.
func agentLogText(loaded []ports.Secret, s string) string {
	if len(loaded) == 0 {
		return publisher.Withheld
	}
	text := publisher.NewRedactor(loaded).Clean(s)
	if strings.TrimSpace(text) == "" {
		return publisher.Withheld
	}
	return text
}

// plan runs the Planner on a task in planning and routes its verdict; a
// DECOMPOSE within maxAutoChildren stores the children plan and creates the
// children. A task with a stored plan only creates its missing children.
//
// The children plan holds only redacted, sanitized text (spec §8.4), and the
// parent stores nothing else of such a result. A child text that is unusable
// after cleaning, or a Planner run that recorded no credential value, sets
// needs-owner with nothing of the result stored or written to the forge; an
// error instead would run the Planner again on every tick.
func (e *Engine) plan(ctx context.Context, it tickTask) error {
	t := it.task
	if len(t.Children) > 0 {
		// A stored DECOMPOSE plan is never planned again.
		return e.createChildren(ctx, it)
	}
	status := statusOf(t)
	br, err := brief(it)
	if err != nil {
		return err
	}
	ar, owner, err := e.runAgent(ctx, t, status, runSpec{Role: model.RolePlanner, Purpose: model.RunPurposePlanning, Brief: br})
	if err != nil {
		return err
	}
	run := &runInfo{role: model.RolePlanner, usage: ar.res.Usage}
	if owner != nil {
		_, err := e.apply(ctx, t, *owner, run)
		return err
	}
	var r plannerResult
	if err := decodeResult(model.ResultKindPlanner, ar.res.Result, &r); err != nil {
		return err
	}
	// Cleaned before routing, so a text that ends up blank still reaches the
	// owner instead of failing the tick.
	reason := ""
	switch r.Verdict {
	case model.PlannerVerdictAsk:
		reason = agentLogText(ar.loaded, r.Question)
	case model.PlannerVerdictReject:
		reason = agentLogText(ar.loaded, r.Reason)
	case model.PlannerVerdictReady, model.PlannerVerdictDecompose:
	}
	o, err := lifecycle.RoutePlanner(status, r.Verdict, len(r.Children), e.settings.Project.Planning.MaxAutoChildren, reason)
	if err != nil {
		return fmt.Errorf("route planner verdict: %w", err)
	}
	t.Spec, t.Acceptance, t.Zones, t.DependsOn = r.Spec, r.Acceptance, r.Zones, r.DependsOn
	if r.RiskProposal != "" {
		risk, err := model.ParseRiskClass(r.RiskProposal)
		if err != nil {
			return fmt.Errorf("planner risk proposal: %w", err)
		}
		t.PlannerRisk = risk
	}
	now := e.deps.Clock.Now()
	t.AgentDefaults = nil
	for _, d := range r.AgentDefaults {
		t.AgentDefaults = append(t.AgentDefaults, model.Decision{Key: t.Key, Question: d.Question, Choice: d.Choice, CreatedAt: now})
	}
	if o.Action == lifecycle.ActionCreateChildren {
		// Only it.task is written here: t carries raw fields of the result.
		if len(ar.loaded) == 0 {
			_, err := e.apply(ctx, it.task, *ownerOutcome(status, "decompose: no credential recorded for the run"), run)
			return err
		}
		raw := make([]model.ChildPlan, len(r.Children))
		for i, c := range r.Children {
			raw[i].Title, raw[i].Spec = c.Title, c.Spec
		}
		plans, refused := childPlans(publisher.NewRedactor(ar.loaded), raw)
		if refused != "" {
			_, err := e.apply(ctx, it.task, *ownerOutcome(status, refused), run)
			return err
		}
		it.task.Children = plans
		return e.decompose(ctx, it, run)
	}
	_, err = e.apply(ctx, t, o, run)
	return err
}

// admit applies the scheduling decision to a task in ready or waiting.
func (e *Engine) admit(ctx context.Context, t model.Task, dec scheduler.Decision) error {
	has := func(keys []model.TaskKey) bool { return slices.Contains(keys, t.Key) }
	var admitted, toWaiting, toReady []model.TaskKey
	for _, a := range dec.Admit {
		admitted = append(admitted, a.Key)
	}
	for _, tr := range dec.ToWaiting {
		toWaiting = append(toWaiting, tr.Key)
	}
	for _, tr := range dec.ToReady {
		toReady = append(toReady, tr.Key)
	}
	var o lifecycle.Outcome
	switch {
	case t.State == model.TaskStateReady && has(admitted):
		var err error
		if o, err = lifecycle.Advance(statusOf(t)); err != nil {
			return err
		}
	case t.State == model.TaskStateReady && has(toWaiting):
		o = lifecycle.Outcome{State: model.TaskStateWaiting}
	case t.State == model.TaskStateWaiting && has(toReady):
		o = lifecycle.Outcome{State: model.TaskStateReady}
	default:
		return nil
	}
	_, err := e.apply(ctx, t, o, nil)
	return err
}

// integrationTip returns the commit at the integration branch tip of the
// clean clone.
func (e *Engine) integrationTip(ctx context.Context) (string, error) {
	branch := e.settings.Project.IntegrationBranch
	out, err := e.deps.Git.Run(ctx, e.settings.CloneDir, nil, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("read integration branch tip: %w", err)
	}
	return string(bytes.TrimSpace(out)), nil
}

// execute runs the Executor on a task in running as the initial batch on
// the integration tip and publishes its patch in the same step, so the patch
// is never stored.
func (e *Engine) execute(ctx context.Context, it tickTask) error {
	if err := e.deps.Git.Fetch(ctx, e.settings.CloneDir); err != nil {
		return err
	}
	base, err := e.integrationTip(ctx)
	if err != nil {
		return err
	}
	answers, err := e.ownerAnswers(ctx, it.task.Key)
	if err != nil {
		return err
	}
	br, err := executorBrief(it, answers)
	if err != nil {
		return err
	}
	return e.runBatch(ctx, it, it.task, batch{purpose: model.RunPurposeInitial, base: base, brief: br})
}

// revision is one Executor patch to publish: kind is the batch purpose
// (initial, correction, ci-fix or sync) and change the stored change it
// revises, nil for the first revision. base is the commit the patch was
// exported against: the integration tip for the first revision, the change
// head later, and for a sync batch the daemon's local merge commit M of the
// integration tip syncTip into the change head.
type revision struct {
	runID string
	// loaded are the credential values the Executor run that produced patch
	// received: the publish redacts and refuses them (#200, #211). They live
	// in memory only; never pass a revision to a log or fmt call.
	loaded  []ports.Secret
	kind    model.RunPurpose
	change  *model.Change
	base    string
	syncTip string
	patch   []byte
	summary string
	wontFix []wontFix
}

// errNoLoaded means that the run of a revision recorded no credential value,
// so its text and patch cannot be checked for it.
var errNoLoaded = errors.New("no credential value was recorded for the run")

// agentNotes is the summary plus, when wontFix is non-empty, a daemon-written
// 'Won't fix:' list with one line per entry. Each id and reason is cleaned
// with red before it is joined to one line, because joining changes a loaded
// value that holds whitespace; one that may hold a part of a secret becomes
// publisher.Withheld. The summary stays raw: the Publisher cleans the whole
// notes, so it still sees a private key that spans lines.
func agentNotes(red publisher.Redactor, summary string, wontFix []wontFix) string {
	if len(wontFix) == 0 {
		return summary
	}
	line := func(s string) string {
		out, ok := red.SettleLine(s)
		if !ok {
			return publisher.Withheld
		}
		return out
	}
	var b strings.Builder
	b.WriteString(summary)
	b.WriteString("\n\nWon't fix:\n")
	for _, w := range wontFix {
		fmt.Fprintf(&b, "- %s: %s\n", line(w.FindingID), line(w.Reason))
	}
	return b.String()
}

// publish prepares the revision rv of a task in publishing and, when it is
// Ready, publishes it through the intents (open-change for the first
// revision, update-change later) and moves the task to ci. On a local gate
// failure the task moves to fixing and the stored task and the failure are
// returned, so the caller runs a correction batch. The entries of every
// answered question are passed as approved hard-stop entries; a path-policy
// or hard-stop refusal records one publish-time question (askPublishStop).
func (e *Engine) publish(ctx context.Context, t model.Task, rv revision) (model.Task, *publisher.GateFailed, error) {
	// Checked before any store, intent or forge write (fail closed).
	if len(rv.loaded) == 0 {
		return t, nil, fmt.Errorf("publish: %w", errNoLoaded)
	}
	red := publisher.NewRedactor(rv.loaded)
	forge := e.deps.Forge
	s := e.settings
	key := string(t.Key)
	branch, branchHead, changedFrom, tip := "", "", rv.base, rv.base
	sync := rv.kind == model.RunPurposeSync
	pusher := e.intents.Pusher(t.Key, e.deps.Pusher)
	var err error
	if c := rv.change; c != nil {
		if tip, err = e.integrationTip(ctx); err != nil {
			return t, nil, err
		}
		switch {
		case sync:
			// The revision builds on M; the push is leased on the real
			// head, which M's first parent must be.
			if rv.syncTip == "" || rv.base == c.HeadSHA {
				return t, nil, fmt.Errorf("publish: sync revision on %s without its merge commit", c.HeadSHA)
			}
			changedFrom, branchHead = rv.syncTip, rv.base
			pusher = &syncPusher{inner: pusher, git: e.deps.Git, clone: e.settings.CloneDir, merge: rv.base, head: c.HeadSHA}
		case rv.base != c.HeadSHA:
			return t, nil, fmt.Errorf("publish: base %s is not the change head %s", rv.base, c.HeadSHA)
		default:
			if changedFrom, err = e.mergeBase(ctx, tip, c.HeadSHA); err != nil {
				return t, nil, fmt.Errorf("publish: %w", err)
			}
			branchHead = c.HeadSHA
		}
		branch = c.Branch
	} else if sync {
		return t, nil, errors.New("publish: sync revision without a change")
	} else {
		tc, err := e.storedChanges(ctx, t.Key)
		if err != nil {
			return t, nil, fmt.Errorf("publish: %w", err)
		}
		if branch, err = changeBranch(t.Key, tc.number()); err != nil {
			return t, nil, fmt.Errorf("publish: %w", err)
		}
	}
	if rv.kind == model.RunPurposeCorrection && rv.change != nil && s.Mode == ports.WriteModeLive {
		// Stored before any forge write, so a crash after the push cannot
		// lose it; the change body's list is lost to a later CI-fix (#166).
		if err := e.storeWontFix(ctx, t, *rv.change, rv.wontFix, red); err != nil {
			return t, nil, err
		}
	}
	// The hard-stop entries the owner approved: an answered publish-time
	// question lets the rerun revision with the same entries publish.
	questions, err := e.deps.Store.ListQuestions(ctx, t.Key)
	if err != nil {
		return t, nil, fmt.Errorf("publish: %w", err)
	}
	out, err := e.deps.Publisher.Prepare(ctx, publisher.Input{
		Key: t.Key, RunID: rv.runID, TaskRef: t.SourceID, Title: t.Title,
		Branch: branch, BaseBranch: s.Project.IntegrationBranch, BranchHead: branchHead,
		Base: rv.base, ChangedFrom: changedFrom, Patch: rv.patch, Profile: s.Profile, PlannerRisk: t.PlannerRisk,
		Template: s.ChangeTemplate, Verify: s.Project.Verify, Registries: s.Project.Registries,
		AgentNotes: agentNotes(red, rv.summary, rv.wontFix), Identity: s.Identity, Approved: approvedEntries(questions),
		Loaded: rv.loaded,
	})
	if err != nil {
		return t, nil, err
	}
	status := statusOf(t)
	var o lifecycle.Outcome
	switch r := out.(type) {
	case publisher.Ready:
		// The risk class is never lowered by a later revision.
		risk := r.Class
		if t.Risk != "" {
			if risk, err = policy.Raise(t.Risk, r.Class); err != nil {
				return t, nil, fmt.Errorf("publish: raise risk: %w", err)
			}
		}
		t.Risk = risk
		cw := e.intents.ChangeWriter(t.Key, e.intents.Forge(forge), rv.change != nil)
		info, err := publisher.Publish(ctx, s.Mode, pusher, cw, r)
		if err != nil {
			return t, nil, err
		}
		e.deps.Logger.Info("revision published", "key", key, "changeId", info.ID, "head", r.Commit,
			"kind", string(rv.kind), "mode", string(s.Mode))
		if s.Mode == ports.WriteModeLive {
			if rv.change == nil {
				err = e.recordChange(ctx, t, info.ID, branch, rv.base, r.Commit)
			} else {
				err = e.updateChange(ctx, *rv.change, rv.kind, tip, r.Commit)
			}
			if err != nil {
				return t, nil, err
			}
		}
		if o, err = lifecycle.Advance(status); err != nil {
			return t, nil, err
		}
	case publisher.NeedsOwner:
		if r.Stop == publisher.StopPathPolicy || r.Stop == publisher.StopHardStop {
			// An answerable stop: one question with the flag (spec §6.4, §6.5).
			next, err := e.askPublishStop(ctx, t, r)
			return next, nil, err
		}
		o = lifecycle.Outcome{State: t.State, Flag: model.TaskFlagNeedsOwner, SetHitStop: r.HitStop, Reason: string(r.Stop)}
	case publisher.Failed:
		o = lifecycle.Outcome{State: t.State, Flag: model.TaskFlagFailed, Reason: string(r.Reason)}
	case publisher.GateFailed:
		if sync {
			// A sync revision has no correction loop.
			o = *ownerOutcome(status, fmt.Sprintf("local gate failed on a sync revision at verify command %d", r.Index))
			break
		}
		e.deps.Logger.Info("local gate failed; correction batch next", "key", key, "index", r.Index,
			"exitCode", r.Outcome.ExitCode, "timedOut", r.Outcome.TimedOut)
		next, err := e.apply(ctx, t, lifecycle.Outcome{State: model.TaskStateFixing,
			Reason: fmt.Sprintf("local gate failed at verify command %d", r.Index)}, nil)
		if err != nil {
			return t, nil, err
		}
		return next, &r, nil
	default:
		return t, nil, fmt.Errorf("publish: unknown publisher outcome %T", out)
	}
	next, err := e.apply(ctx, t, o, nil)
	return next, nil, err
}

// updateChange stores head as the new head of change c: revision + 1 for a
// correction or sync batch and unchanged for a CI-fix, the patch-id of head
// against tip and its CI wait starting now.
func (e *Engine) updateChange(ctx context.Context, c model.Change, kind model.RunPurpose, tip, head string) error {
	switch kind {
	case model.RunPurposeCorrection, model.RunPurposeSync:
		c.Revision++
	case model.RunPurposeCIFix:
	case model.RunPurposePlanning, model.RunPurposeInitial, model.RunPurposeReview:
		return fmt.Errorf("update change: revision kind %q on an existing change", kind)
	default:
		return fmt.Errorf("update change: unknown revision kind %q", kind)
	}
	pid, err := e.deps.Git.PatchID(ctx, e.settings.CloneDir, tip, head)
	if err != nil {
		return fmt.Errorf("update change: %w", err)
	}
	now := e.deps.Clock.Now()
	c.HeadSHA, c.PatchID, c.CISince, c.UpdatedAt = head, pid, &now, now
	if err := e.deps.Store.UpdateChange(ctx, c); err != nil {
		return fmt.Errorf("update change: %w", err)
	}
	return nil
}

// recordChange stores the published change of t as revision 1, open, with
// the patch-id of head against base and its CI wait starting now.
func (e *Engine) recordChange(ctx context.Context, t model.Task, id, branch, base, head string) error {
	pid, err := e.deps.Git.PatchID(ctx, e.settings.CloneDir, base, head)
	if err != nil {
		return fmt.Errorf("record change: %w", unreadable(ctx, "change head "+head, err))
	}
	now := e.deps.Clock.Now()
	c := model.Change{
		Key: t.Key, ID: id, Kind: model.ChangeKindChange, Branch: branch,
		BaseBranch: e.settings.Project.IntegrationBranch, HeadSHA: head, Revision: 1, Open: true,
		PatchID: pid, CISince: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := e.deps.Store.CreateChange(ctx, c); err != nil {
		return fmt.Errorf("record change: %w", err)
	}
	return nil
}

// checkCI routes a task in ci by the checks of its stored change head:
// passing checks move it to review, or to merge when the head is a base
// merge the daemon recorded (the merge gate's rule 4 decides whether the
// earlier approvals still hold), otherwise it stays until the CI wait
// bound. Without a current change it stays in dry-run, where none exists, and
// goes to the owner in live mode. A change the forge does not return is left
// to changeMissing.
//
// spec §5.2 CI: the first red of a head reruns its failed checks once
// through a rerun-checks intent and the task stays in ci; a red that counts
// (newRed) on a head that already has a rerun-checks intent (any status) moves
// it to fixing (the CI-fix batch runs on the next tick). A red of the run that
// was rerun waits up to the CI wait bound. Checks that pass in a newer run
// after a succeeded live rerun are recorded as flakes.
func (e *Engine) checkCI(ctx context.Context, t model.Task) error {
	forge := e.deps.Forge
	status := statusOf(t)
	change, found, err := e.currentChange(ctx, t.Key)
	if err != nil {
		return err
	}
	if !found {
		if e.settings.Mode != ports.WriteModeLive {
			return nil
		}
		_, err := e.apply(ctx, t, *ownerOutcome(status, "task in ci has no stored change"), nil)
		return err
	}
	info, found, err := e.forgeChange(ctx, t.Key, change)
	if err != nil {
		return err
	}
	if !found {
		return e.changeMissing(ctx, t, change)
	}
	if !info.Open {
		_, err := e.apply(ctx, t, lifecycle.Outcome{State: t.State, Flag: model.TaskFlagHold, Reason: "change closed by a human"}, nil)
		return err
	}
	head := change.HeadSHA
	if info.HeadSHA != head {
		_, err := e.apply(ctx, t, *ownerOutcome(status, "change head moved outside DDF"), nil)
		return err
	}
	if e.deps.Checks != nil && e.settings.Mode == ports.WriteModeLive {
		if err := e.deps.Checks.RunChecks(ctx); err != nil {
			return err
		}
	}
	checks, err := forge.ReadChecks(ctx, head)
	if err != nil {
		return err
	}
	required := e.settings.Profile.RequiredChecks
	red, rerun, err := e.newRed(ctx, t.Key, head, checks)
	if err != nil {
		return err
	}
	var o lifecycle.Outcome
	switch {
	case checksPass(required, head, checks):
		if err := e.recordFlakes(ctx, t.Key, change, head, checks); err != nil {
			return err
		}
		bms, err := e.deps.Store.ListBaseMerges(ctx, t.Key, change.ID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(bms, func(bm store.BaseMerge) bool { return bm.MergeSHA == head }) {
			o = lifecycle.Outcome{State: model.TaskStateMerge, Reason: "checks passed on a daemon base merge"}
			break
		}
		if o, err = lifecycle.Advance(status); err != nil {
			return err
		}
	case len(red) > 0:
		if !rerun {
			if err := e.intents.Forge(forge).RerunChecks(ctx, t.Key, head, red); err != nil {
				return err
			}
			e.deps.Logger.Info("required check red; checks rerun once", "key", string(t.Key), "head", head, "checks", red)
			return nil
		}
		o = lifecycle.Outcome{State: model.TaskStateFixing, Reason: "checks failed"}
	case change.CISince == nil:
		o = *ownerOutcome(status, "change has no ci wait start")
	default:
		if o, err = lifecycle.CheckCIWait(status, change, e.settings.Limits, e.deps.Clock.Now()); err != nil {
			return fmt.Errorf("check ci wait: %w", err)
		}
	}
	_, err = e.apply(ctx, t, o, nil)
	return err
}

// headReruns returns the rerun-checks intents of key on head, of any
// status, dry-run included.
func (e *Engine) headReruns(ctx context.Context, key model.TaskKey, head string) ([]model.Intent, error) {
	intents, err := e.deps.Store.ListIntents(ctx, key)
	if err != nil {
		return nil, err
	}
	var out []model.Intent
	for _, in := range intents {
		if in.Operation == model.IntentOperationRerunChecks && in.HeadSHA == head {
			out = append(out, in)
		}
	}
	return out, nil
}

// newRed returns the failed runs of head that count, and whether head has a
// rerun-checks intent of any status, dry-run included. After an intent that may
// have started a rerun, a red counts only from a newer run than the one that
// was rerun. An intent proven not to have started one (dry-run, or failed with
// another class than unproven) drops nothing.
func (e *Engine) newRed(ctx context.Context, key model.TaskKey, head string, checks []ports.Check) (red map[string]uint64, rerun bool, err error) {
	red = failedRuns(e.settings.Profile.RequiredChecks, head, checks)
	if len(red) == 0 {
		return nil, false, nil
	}
	reruns, err := e.headReruns(ctx, key, head)
	if err != nil {
		return nil, false, err
	}
	for _, in := range reruns {
		if in.DryRun || (in.Status == model.IntentStatusFailed && in.ErrorClass != string(errorClassUnproven)) {
			continue
		}
		var args rerunArgs
		if err := json.Unmarshal(in.Args, &args); err != nil {
			return nil, false, fmt.Errorf("red checks: intent %s args: %w", in.ID, err)
		}
		dropOld(red, args.Checks)
	}
	return red, len(reruns) > 0, nil
}

// recordFlakes records each check named by a succeeded live rerun-checks
// intent of key on head as a flake of change (spec §5.2 CI): it was red,
// and it passed in a newer run. A pass of the old run is no flake.
func (e *Engine) recordFlakes(ctx context.Context, key model.TaskKey, change model.Change, head string, checks []ports.Check) error {
	reruns, err := e.headReruns(ctx, key, head)
	if err != nil {
		return err
	}
	for _, in := range reruns {
		if in.Status != model.IntentStatusSucceeded || in.DryRun {
			continue
		}
		var args rerunArgs
		if err := json.Unmarshal(in.Args, &args); err != nil {
			return fmt.Errorf("record flakes: intent %s args: %w", in.ID, err)
		}
		now := e.deps.Clock.Now()
		for _, name := range slices.Sorted(maps.Keys(args.Checks)) {
			if !slices.ContainsFunc(checks, func(c ports.Check) bool {
				return c.Name == name && c.HeadSHA == head && c.Completed && c.Passed && c.Run > args.Checks[name]
			}) {
				continue
			}
			f := store.Flake{TestID: name, Key: key, ChangeID: change.ID, HeadSHA: head, SeenAt: now}
			if err := e.deps.Store.RecordFlake(ctx, f); err != nil {
				return err
			}
			e.deps.Logger.Info("flake recorded", "key", string(key), "head", head, "check", name)
		}
	}
	return nil
}

// failedChecks returns the names of the required checks (every check when
// none is required) that completed and failed on head, sorted, each once.
func failedChecks(required []string, head string, checks []ports.Check) []string {
	var out []string
	for _, r := range gate.CheckRefusals(required, head, checks) {
		if r.Reason == gate.ReasonChecksFailed {
			out = append(out, r.Detail)
		}
	}
	return out
}

// failedRuns returns, for each name of failedChecks, the highest run number of
// its completed failed checks on head.
func failedRuns(required []string, head string, checks []ports.Check) map[string]uint64 {
	out := map[string]uint64{}
	for _, name := range failedChecks(required, head, checks) {
		for _, c := range checks {
			if c.Name == name && c.HeadSHA == head && c.Completed && !c.Passed {
				out[name] = max(out[name], c.Run)
			}
		}
	}
	return out
}

// dropOld removes from red each name whose run is not newer than its run in
// rerun: that red is the result the rerun replaces. A name that rerun does not
// hold stays.
func dropOld(red, rerun map[string]uint64) {
	maps.DeleteFunc(red, func(name string, run uint64) bool {
		old, ok := rerun[name]
		return ok && run <= old
	})
}

// checksPass reports whether the merge gate accepts the checks of head.
func checksPass(required []string, head string, checks []ports.Check) bool {
	return len(gate.CheckRefusals(required, head, checks)) == 0
}
