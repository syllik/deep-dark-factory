package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/policy/gate"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
)

// eventRevertLeftToOwner is the task event of a revert change DDF no longer
// acts on; its Commits name the stored head of that change. A human merges or
// closes the change.
const eventRevertLeftToOwner = "revert-left-to-owner"

// maxRevertReviews is the first review of a revert change plus the one repeat
// for an unassessed checklist item (lifecycle.md#review).
const maxRevertReviews = 2

// revertStep is one step of driveRevert on the open revert change of task,
// which undoes the merge commit of merged.
type revertStep struct {
	e              *Engine
	task           model.Task
	merged, revert model.Change
}

// driveRevert advances the stored, open revert change of t by at most one
// checks rerun, reviewer run, base sync or merge (spec §5.2 Revert,
// lifecycle.md#revert): checks, one R1 review with the hard-stop checklist and
// the merge gate. t itself stays in ready with needs-owner. The caller must
// not call it for a task with a pending intent or while DDF is paused.
//
// The position is derived from the store on every call, so a restart
// continues or stops and never repeats a write. Every doubt leaves the change
// to the owner (leave) and is final for it; no Executor ever works on a
// revert. It returns the stored task.
func (e *Engine) driveRevert(ctx context.Context, t model.Task) (model.Task, error) {
	if e.settings.Mode != ports.WriteModeLive || t.State != model.TaskStateReady ||
		!slices.Equal(t.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
		return t, nil
	}
	tc, err := e.storedChanges(ctx, t.Key)
	if err != nil {
		return t, fmt.Errorf("revert change: %w", err)
	}
	merged, revert, found := tc.pendingRevert()
	if !found || revert.MergeSHA != "" {
		return t, nil
	}
	// A merge DDF made is recorded even on a change left to the owner.
	if _, adopted, err := e.adoptMerge(ctx, revert); err != nil || adopted {
		if err != nil {
			err = fmt.Errorf("revert change %s: %w", revert.ID, err)
		}
		return t, err
	}
	events, err := e.deps.Store.ListEvents(ctx, t.Key)
	if err != nil {
		return t, fmt.Errorf("revert change: %w", err)
	}
	if slices.ContainsFunc(events, func(ev model.Event) bool {
		return ev.Type == eventRevertLeftToOwner && slices.Equal(ev.Commits, []string{revert.HeadSHA})
	}) {
		return t, nil
	}
	s := &revertStep{e: e, task: t, merged: merged, revert: revert}
	if err := s.run(ctx); err != nil {
		return s.task, fmt.Errorf("revert change %s: %w", revert.ID, err)
	}
	return s.task, nil
}

// run takes the parts of the step in order; each part reports whether the
// next one may run. A base sync that DDF made but could not record is the
// whole step.
func (s *revertStep) run(ctx context.Context) error {
	if r, adopted, err := s.e.adoptBaseSync(ctx, s.revert); err != nil {
		return err
	} else if adopted {
		return s.synced(ctx, r)
	}
	for _, part := range []func(context.Context) (bool, error){s.untouched, s.exact, s.untried, s.checks, s.review} {
		if next, err := part(ctx); err != nil || !next {
			return err
		}
	}
	return s.merge(ctx)
}

func (s *revertStep) log(msg string, args ...any) {
	s.e.deps.Logger.Info(msg, append([]any{"key", string(s.task.Key), "revertChangeId", s.revert.ID, "head", s.revert.HeadSHA}, args...)...)
}

// leave leaves the revert change to the owner for good: one event naming its
// stored head, with the run behind it when there is one. The state and the
// flags of the task stay; hitStop also sets the sticky hit_stop. reason is
// daemon text, never agent text.
func (s *revertStep) leave(ctx context.Context, reason string, hitStop bool, run *runInfo) error {
	now := s.e.deps.Clock.Now()
	next := s.task
	next.HitStop = next.HitStop || hitStop
	next.UpdatedAt = now
	ev := model.Event{Key: next.Key, Type: eventRevertLeftToOwner, Commits: []string{s.revert.HeadSHA}, At: now}
	if run != nil {
		ev.Role = run.role
		ev.Model = run.usage.ModelID
		ev.Usage = &model.Usage{InputTokens: run.usage.InputTokens, OutputTokens: run.usage.OutputTokens}
	}
	if err := s.e.deps.Store.UpdateTask(ctx, next, ev); err != nil {
		return fmt.Errorf("leave to the owner: %w", err)
	}
	s.task = next
	s.e.deps.Logger.Warn("revert change left to the owner", "key", string(next.Key), "revertChangeId", s.revert.ID,
		"head", s.revert.HeadSHA, "reason", reason, "hitStop", hitStop)
	return nil
}

// stop is leave as the end of a part of the step.
func (s *revertStep) stop(ctx context.Context, reason string) (bool, error) {
	return false, s.leave(ctx, reason, false, nil)
}

// wait ends the step without a write when err wraps errUnreadableCommit: the
// next tick reads again. A git that ran out of memory would do so again, so it
// leaves the change to the owner.
func (s *revertStep) wait(ctx context.Context, err error) (bool, error) {
	if !errors.Is(err, errUnreadableCommit) {
		return false, err
	}
	if errors.Is(err, git.ErrMemoryLimit) {
		return s.stop(ctx, "git ran out of memory on a commit of the revert")
	}
	s.e.deps.Logger.Warn("revert change waits for an unreadable commit", "key", string(s.task.Key), "revertChangeId", s.revert.ID, "err", err)
	return false, nil
}

// untouched checks that the change is open, no draft and at the stored head
// on the forge, and that its patch is not on the integration branch yet. A
// change that is not open belongs to revertMerged. One that the forge does not
// return is left to the owner once the CI wait of its head is over.
func (s *revertStep) untouched(ctx context.Context) (bool, error) {
	info, found, err := s.e.forgeChange(ctx, s.task.Key, s.revert)
	switch {
	case err != nil:
		return false, err
	case !found:
		over, err := s.e.ciWaitOver(s.revert)
		if err != nil {
			return false, err
		}
		if over {
			return s.stop(ctx, "revert change not found on the forge")
		}
		s.log("revert change not found on the forge")
		return false, nil
	case !info.Open:
		return false, nil
	case info.Draft:
		return s.stop(ctx, "revert change converted to draft")
	case info.HeadSHA != s.revert.HeadSHA:
		return s.stop(ctx, reasonHeadMoved)
	}
	sha, found, err := s.e.revertCommit(ctx, s.merged, s.revert)
	if err != nil {
		return s.wait(ctx, err)
	}
	if found {
		return s.stop(ctx, "the revert is already on the integration branch as "+sha+" while its change is open")
	}
	return true, nil
}

// exact checks that the change is the exact reverse of the merge commit: risk
// class revert means nothing else (policy.md#risk-classes).
func (s *revertStep) exact(ctx context.Context) (bool, error) {
	pid, found, err := s.e.reversePatchID(ctx, s.merged.MergeSHA)
	if err != nil {
		return s.wait(ctx, err)
	}
	if !found || pid != s.revert.PatchID {
		return s.stop(ctx, "revert change is not the exact reverse of merge commit "+s.merged.MergeSHA)
	}
	return true, nil
}

// reversePatchID is the 'git patch-id --verbatim' of the diff from commit m to
// its only parent, with the diff flags and the memory limit of
// git.Runner.PatchID, because the two ids are compared. found is false
// when m has not exactly one parent or changes nothing. A git error wraps
// errUnreadableCommit.
func (e *Engine) reversePatchID(ctx context.Context, m string) (pid string, found bool, err error) {
	run := func(stdin []byte, args ...string) ([]byte, error) {
		out, err := e.deps.Git.RunLimited(ctx, e.settings.CloneDir, git.MaxMemory, stdin, args...)
		if err != nil {
			return nil, unreadable(ctx, "reverse of merge commit "+m, err)
		}
		return out, nil
	}
	out, err := run(nil, "rev-list", "--parents", "-n", "1", m)
	if err != nil {
		return "", false, err
	}
	parents := strings.Fields(string(out))
	if len(parents) != 2 || parents[0] != m {
		return "", false, nil
	}
	diff, err := run(nil, "diff", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", m, parents[1])
	if err != nil {
		return "", false, err
	}
	if out, err = run(diff, "patch-id", "--verbatim"); err != nil {
		return "", false, err
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 {
		return "", false, nil
	}
	return fields[0], true, nil
}

// intents returns the live intents of op whose sha is the stored head.
func (s *revertStep) intents(ctx context.Context, op model.IntentOperation, sha func(model.Intent) string) ([]model.Intent, error) {
	all, err := s.e.deps.Store.ListIntents(ctx, s.task.Key)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(in model.Intent) bool {
		return in.Operation != op || in.DryRun || sha(in) != s.revert.HeadSHA
	}), nil
}

// tried reports whether in may have been applied: every intent except one
// that reconcile proved was not.
func tried(in model.Intent) bool {
	return in.Status != model.IntentStatusFailed || in.ErrorClass != string(errorClassNotApplied)
}

// untried checks that no merge and no failed base sync of this head was tried
// before: each forge write runs at most once per head.
func (s *revertStep) untried(ctx context.Context) (bool, error) {
	merges, err := s.intents(ctx, model.IntentOperationMerge, func(in model.Intent) string { return in.HeadSHA })
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(merges, tried) {
		return s.stop(ctx, "a merge of this head was tried and the change is still open")
	}
	syncs, err := s.syncs(ctx)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(syncs, func(in model.Intent) bool { return tried(in) && in.Status != model.IntentStatusSucceeded }) {
		return s.stop(ctx, "a base sync of this head failed")
	}
	return true, nil
}

// syncs returns the live update-branch intents that expect the stored head.
func (s *revertStep) syncs(ctx context.Context) ([]model.Intent, error) {
	return s.intents(ctx, model.IntentOperationUpdateBranch, func(in model.Intent) string { return in.ExpectedOldSHA })
}

// checks reads the checks of the head: green goes on, the first red reruns
// once, a red of a newer run and the end of the CI wait go to the owner. A red
// of the run that was rerun waits.
func (s *revertStep) checks(ctx context.Context) (bool, error) {
	e, head := s.e, s.revert.HeadSHA
	if e.deps.Checks != nil {
		if err := e.deps.Checks.RunChecks(ctx); err != nil {
			return false, err
		}
	}
	checks, err := e.deps.Forge.ReadChecks(ctx, head)
	if err != nil {
		return false, err
	}
	required := e.settings.Profile.RequiredChecks
	red, rerun, err := e.newRed(ctx, s.task.Key, head, checks)
	if err != nil {
		return false, err
	}
	switch {
	case len(red) > 0:
		if rerun {
			return s.stop(ctx, "checks red after one rerun")
		}
		if err := e.intents.Forge(e.deps.Forge).RerunChecks(ctx, s.task.Key, head, red); err != nil {
			return false, err
		}
		s.log("required check of the revert change red; checks rerun once", "checks", red)
		return false, nil
	case checksPass(required, head, checks):
		return true, s.recordFlakes(ctx, checks)
	case s.revert.CISince == nil:
		return s.stop(ctx, "revert change has no ci wait start")
	}
	o, err := lifecycle.CheckCIWait(lifecycle.Status{State: model.TaskStateCI}, s.revert, e.settings.Limits, e.deps.Clock.Now())
	if err != nil {
		return false, fmt.Errorf("check ci wait: %w", err)
	}
	if o.Flag != "" {
		return s.stop(ctx, o.Reason)
	}
	return false, nil
}

// recordFlakes records the flakes of the head once: the step sees a green
// head again on every tick until it is merged.
func (s *revertStep) recordFlakes(ctx context.Context, checks []ports.Check) error {
	flakes, err := s.e.deps.Store.ListFlakes(ctx, s.task.Key)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(flakes, func(f store.Flake) bool { return f.ChangeID == s.revert.ID && f.HeadSHA == s.revert.HeadSHA }) {
		return nil
	}
	return s.e.recordFlakes(ctx, s.task.Key, s.revert, s.revert.HeadSHA, checks)
}

// review routes the latest stored review of the change and goes on only when
// it leads to the merge. Without one, or once after an unassessed checklist
// item when onlyInputGap holds, it runs the reviewer and ends the step: the
// next tick routes the stored review, as after a restart.
func (s *revertStep) review(ctx context.Context) (bool, error) {
	required, err := policy.Reviewers(model.RiskClassRevert)
	if err != nil {
		return false, err
	}
	if len(required) != 1 {
		return false, fmt.Errorf("reviewer set of class revert has %d roles, want 1", len(required))
	}
	reviews, err := s.e.deps.Store.ListReviews(ctx, s.task.Key, s.revert.ID)
	if err != nil {
		return false, err
	}
	role := required[0].Role
	latest, found := latestReview(reviews, role, func(string) bool { return true })
	if !found {
		return false, s.runReviewer(ctx, required, reviews)
	}
	findings, err := s.e.deps.Store.ListFindings(ctx, latest.ID)
	if err != nil {
		return false, err
	}
	checklist, err := lifecycle.ParseChecklist(latest.HardStopChecklist)
	if err != nil {
		return s.stop(ctx, "stored review has an invalid hard-stop checklist")
	}
	// Judged before the routing, which first asks for the repeat of an
	// unassessed review: a clear second review must not hide either of them.
	if slices.ContainsFunc(findings, func(f model.Finding) bool { return f.Category == model.FindingCategoryHardStop }) ||
		slices.ContainsFunc(checklist, func(it lifecycle.ChecklistItem) bool { return it.Status == lifecycle.ChecklistHit }) {
		return false, s.leave(ctx, "hard stop found in review", true, nil)
	}
	if latest.RaiseRisk != "" {
		return s.stop(ctx, "review raised the risk")
	}
	o, err := lifecycle.RouteReview(lifecycle.Status{State: model.TaskStateReview}, latest.HeadSHA, required, []lifecycle.ReviewResult{{
		Role: role, Head: latest.HeadSHA, Verdict: latest.Verdict, Findings: findings, Checklist: checklist,
	}})
	if errors.Is(err, lifecycle.ErrInvalidInput) {
		return s.stop(ctx, "stored review is an invalid combination")
	}
	if err != nil {
		return false, fmt.Errorf("route review: %w", err)
	}
	switch {
	case o.Action == lifecycle.ActionRerunReviewer && !onlyInputGap(findings):
		return s.stop(ctx, "unassessed checklist item next to a blocking finding that is not its input gap")
	case o.Action == lifecycle.ActionRerunReviewer && len(reviews) < maxRevertReviews:
		return false, s.runReviewer(ctx, required, reviews)
	case o.Action == lifecycle.ActionRerunReviewer:
		return s.stop(ctx, "hard-stop checklist item unassessed twice")
	case o.Action == lifecycle.ActionNone && o.Flag == "" && o.State == model.TaskStateMerge:
		return true, nil
	case o.State == model.TaskStateFixing:
		return s.stop(ctx, "review found a blocking finding")
	}
	return s.stop(ctx, "review does not allow the merge")
}

// onlyInputGap reports whether the blocking findings can all be the input gap
// a reviewer reports with an unassessed checklist item: at most one, of
// category correctness or acceptance and without a security level
// (prompts/reviewer-correctness.md, When blocked). An invalid finding gives
// false. A real finding of that form cannot be told from the gap.
func onlyInputGap(findings []model.Finding) bool {
	blocking := 0
	for _, f := range findings {
		b, err := policy.IsBlocking(f)
		if err != nil {
			return false
		}
		if !b {
			continue
		}
		blocking++
		if blocking > 1 || f.SecurityLevel != "" ||
			(f.Category != model.FindingCategoryCorrectness && f.Category != model.FindingCategoryAcceptance) {
			return false
		}
	}
	return true
}

// runReviewer runs the only reviewer of required once on the head and stores
// its signed review. A run without a stored review goes to the owner, both
// when it ends now and when an earlier step lost it.
func (s *revertStep) runReviewer(ctx context.Context, required []policy.Reviewer, reviews []model.Review) error {
	e, head := s.e, s.revert.HeadSHA
	runs, err := e.deps.Store.ListRuns(ctx, s.task.Key)
	if err != nil {
		return err
	}
	if reviewLost(runs, reviews, required[0].Role, head) {
		return s.leave(ctx, "the latest reviewer run has no stored review", false, nil)
	}
	checks, err := e.deps.Forge.ReadChecks(ctx, head)
	if err != nil {
		return err
	}
	diff, err := e.reviewDiff(ctx, head)
	if err != nil {
		return err
	}
	br, err := reviewBrief(tickTask{task: s.briefTask()}, head, diff, checks, required, []model.Finding{})
	if err != nil {
		return err
	}
	res, owner, err := e.runReviewer(ctx, s.task, lifecycle.Status{State: model.TaskStateReview}, s.revert, head, required[0], br,
		e.intents.Forge(e.deps.Forge), prior{})
	if owner != nil {
		return errors.Join(err, s.leave(ctx, owner.Reason, false, res.run))
	}
	return err
}

// reviewLost reports whether the latest run of role on head that was not
// discarded has no review among reviews. Runs with an equal start time are
// ordered by attempt; when that does not decide, any run without a review
// counts.
func reviewLost(runs []model.Run, reviews []model.Review, role model.Role, head string) bool {
	runs = slices.DeleteFunc(slices.Clone(runs), func(r model.Run) bool {
		return r.Role != role || r.HeadSHA != head || r.Status == model.RunStatusDiscarded
	})
	return slices.ContainsFunc(runs, func(r model.Run) bool {
		later := slices.ContainsFunc(runs, func(o model.Run) bool {
			return o.StartedAt.After(r.StartedAt) || (o.StartedAt.Equal(r.StartedAt) && o.Attempt > r.Attempt)
		})
		return !later && !slices.ContainsFunc(reviews, func(rv model.Review) bool { return rv.RunID == r.ID })
	})
}

// briefTask is the task text of the reviewer brief of the revert: ids, SHAs
// and daemon text only. The reverted task's own text is left out, because the
// revert fails its acceptance on purpose.
func (s *revertStep) briefTask() model.Task {
	m, c := s.merged.MergeSHA, s.merged.ID
	return model.Task{
		Title: fmt.Sprintf("Revert of merge commit %s (change %s)", m, c),
		Spec: fmt.Sprintf("This change must be the exact revert of merge commit %s, whose checks were red on the integration branch %s "+
			"after one rerun. DDF compared the patch-ids of both and they match. The removal of the behaviour of change %s is intended.",
			m, s.e.settings.Project.IntegrationBranch, c),
		Acceptance: []string{
			fmt.Sprintf("The diff only undoes merge commit %s.", m),
			"No hard stop is touched.",
		},
	}
}

// position is the task as the merge gate judges it, at the position of the
// revert change (spec §6.6 condition 2). It is built only here, after
// driveRevert checked the real state and flags, and is never stored.
func (s *revertStep) position() model.Task {
	t := s.task
	t.State, t.Flags, t.Risk = model.TaskStateMerge, nil, model.RiskClassRevert
	return t
}

// merge evaluates the merge gate for the revert change and, when it allows it,
// merges the change pinned to the head of the decision and records the merge.
// The task does not move and its forge task stays open.
func (s *revertStep) merge(ctx context.Context) error {
	e := s.e
	t := s.position()
	in, _, err := e.gateInput(ctx, t, s.revert)
	if err != nil {
		return err
	}
	// An approval of hard-stop entries for a change of the task never approves
	// an entry of its revert.
	in.Approved = nil
	d := gate.EvaluateMerge(in, e.deps.Verifier)
	o, err := lifecycle.RouteRefusals(d, statusOf(t), nil)
	if err != nil {
		return fmt.Errorf("route merge refusals: %w", err)
	}
	// Only the names of the reasons: a refusal detail holds paths.
	names := refusalReasons(d)
	refused := func() { s.log("merge of the revert change refused", "refusals", names) }
	switch o.Action {
	case lifecycle.ActionMerge:
		// Handled below.
	case lifecycle.ActionBackoff:
		if in.Change.Open && slices.Contains(in.ReadErrors, readGitMemory) {
			return s.leave(ctx, "merge refused: git ran out of memory on the change", false, nil)
		}
		refused()
		return nil
	case lifecycle.ActionSync:
		refused()
		return s.sync(ctx)
	case lifecycle.ActionNotify:
		if !in.Change.Open {
			// Closed or merged since the step began: revertMerged decides.
			return nil
		}
		return s.leave(ctx, "merge refused: "+names, false, nil)
	case lifecycle.ActionNone:
		refused()
		switch {
		case o.Flag != "":
			return s.leave(ctx, "merge refused: "+names, o.SetHitStop, nil)
		case o.State == model.TaskStateReview:
			return s.leave(ctx, "merge refused: "+names, false, nil)
		case o.State == model.TaskStateCI, o.State == model.TaskStateMerge:
			// The checks are read again, or a pause, autonomy propose or
			// hit_stop leaves the merge to a human.
			return nil
		}
		return fmt.Errorf("route merge refusals: unexpected state %q", o.State)
	case lifecycle.ActionCreateChildren, lifecycle.ActionRerunReviewer, lifecycle.ActionAddReviewer, lifecycle.ActionLeave,
		lifecycle.ActionRetry, lifecycle.ActionSyncBatch, lifecycle.ActionDiscardSyncRun,
		lifecycle.ActionRerunCI, lifecycle.ActionOpenRevert, lifecycle.ActionPause:
		return fmt.Errorf("route merge refusals: unexpected action %q", o.Action)
	default:
		return fmt.Errorf("route merge refusals: unknown action %q", o.Action)
	}

	// The gate read the forge again: only the head and the patch this step
	// checked may be merged.
	if d.Head != s.revert.HeadSHA || in.PatchIDs[d.Head] != s.revert.PatchID {
		return s.leave(ctx, reasonHeadMoved, false, nil)
	}
	sha, err := e.intents.Forge(e.deps.Forge).Merge(ctx, t.Key, s.revert.ID, d.Head)
	if err != nil {
		return err
	}
	if sha == "" {
		return s.leave(ctx, "the forge returned no merge commit", false, nil)
	}
	if s.revert, err = e.recordMerge(ctx, s.revert, sha); err != nil {
		return err
	}
	s.log("revert change merged by DDF", "mergeSha", sha)
	return nil
}

// sync merges the moved base into the revert change when that is clean; the
// next tick starts at the checks of the new head. Any other result goes to the
// owner: a revert has no sync batch.
func (s *revertStep) sync(ctx context.Context) error {
	e := s.e
	bms, err := e.deps.Store.ListBaseMerges(ctx, s.task.Key, s.revert.ID)
	if err != nil {
		return err
	}
	if len(bms) >= e.settings.Limits.SyncBatches {
		return s.leave(ctx, fmt.Sprintf("bound exceeded: base syncs per revert change (%d)", e.settings.Limits.SyncBatches), false, nil)
	}
	syncs, err := s.syncs(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(syncs, tried) {
		return s.leave(ctx, "a base sync of this head was tried and the base is still ahead", false, nil)
	}
	r, err := e.syncChange(ctx, s.task.Key, s.revert)
	if err != nil {
		return err
	}
	return s.synced(ctx, r)
}

// synced routes the end r of a base sync of the revert change.
func (s *revertStep) synced(ctx context.Context, r baseSync) error {
	if r.owner != "" {
		return s.leave(ctx, r.owner, false, nil)
	}
	switch r.result {
	case lifecycle.SyncResultUpToDate, lifecycle.SyncResultMerged:
		return nil
	case lifecycle.SyncResultConflict:
		return s.leave(ctx, "merging the base conflicts", false, nil)
	case lifecycle.SyncResultWorkflowChanged, lifecycle.SyncResultForgeRefusedWorkflows:
		return s.leave(ctx, lifecycle.ReasonWorkflowFiles, false, nil)
	}
	return s.leave(ctx, "the base sync returned no new head", false, nil)
}
