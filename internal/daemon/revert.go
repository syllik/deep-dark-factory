package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// eventMergeCIRerun is the global event of the one automatic rerun of the
// integration CI on a DDF merge commit; its Commits name that commit and its
// Checks the failed runs that were rerun. It is the persisted Rerun flag of
// lifecycle.RouteMergeCI.
const eventMergeCIRerun = "merge-ci-rerun"

// mergeCommitAction is what the revert scan does with one mergeCommit.
type mergeCommitAction int

const (
	// mergeCommitResume resumes a stored revert at the reopen step.
	mergeCommitResume mergeCommitAction = iota
	// mergeCommitRoute reads the checks and routes a red result.
	mergeCommitRoute
	// mergeCommitOrphan checks for a forge revert that was never recorded.
	mergeCommitOrphan
	// mergeCommitRevert routes the checks of the merge of a revert change.
	mergeCommitRevert
)

// eventRevertMergeRed is the global event of a merge commit of a revert change
// that was red after its rerun; its Commits name that commit. It is stored
// after the revert-red pause and its event, and ends the routing of the commit.
const eventRevertMergeRed = "revert-merge-red"

// mergeCommit is one DDF merge commit the revert scan visits: a merged
// change of kind change of a task in done, or a merged revert change
// (mergeCommitRevert), with what the scan does with it. revertID is the paired
// stored revert change of a resume.
type mergeCommit struct {
	task     model.Task
	change   model.Change
	action   mergeCommitAction
	revertID string
}

// revertScan applies the revert rule (spec §5.2 Revert,
// lifecycle.md#revert) to the DDF merge commits of tasks in done and of revert
// changes, once per live tick. It visits four sets:
//   - resume: the task's latest merged change of kind change has a stored
//     revert change created at or after its merge. The scan resumes at the
//     reopen step whatever the merge age, with no check read and no routing,
//     so it never counts as a prior revert.
//   - route: a merged change within lifecycle.RevertRedWindow before now with
//     no paired stored revert change. Its checks are read and a red result
//     is routed through lifecycle.RouteMergeCI, unless it is still the
//     result of the run that was rerun.
//   - orphan revert: a merged change outside the window with no paired stored
//     revert change, whose merge commit had the one rerun and whose task has
//     a succeeded live revert intent of that commit created at or after the
//     merge. The forge revert change was opened but never recorded, so the
//     task is flagged for the owner and stays in done; no forge write and no
//     check read happen.
//   - revert merge: a stored revert change merged within the window by DDF
//     itself (daemonMerged), whatever the state and flags of its task. A red
//     result is rerun once and then only pauses the daemon, once per commit:
//     nothing is written to the task and a revert is never reverted.
//
// paused is the tick's pause read: while paused no check run starts, but an
// in-flight revert still converges. Commits DDF did not merge are never read,
// so a human merge is never attributed, with the one exception in
// daemonMerged. Any error ends the tick, except a refused revert, which flags
// the task for the owner, a revert with an unknown outcome, which waits for
// reconcile, and inconsistent stored changes of a parked task: one that is not
// in done, has needs-owner or has a pending intent. Those are logged and
// skipped, so the merge of its revert is not watched until the rows are
// repaired.
func (e *Engine) revertScan(ctx context.Context, paused bool) error {
	if e.settings.Mode != ports.WriteModeLive {
		return nil
	}
	now := e.deps.Clock.Now()
	pending, err := e.deps.Store.PendingIntents(ctx)
	if err != nil {
		return fmt.Errorf("revert scan: %w", err)
	}
	held := map[model.TaskKey]bool{}
	for _, in := range pending {
		held[in.Key] = true
	}
	tasks, err := e.deps.Store.ListTasks(ctx)
	if err != nil {
		return fmt.Errorf("revert scan: %w", err)
	}
	var commits []mergeCommit
	for _, t := range tasks {
		parked := t.State != model.TaskStateDone || slices.Contains(t.Flags, model.TaskFlagNeedsOwner) || held[t.Key]
		tc, err := e.storedChanges(ctx, t.Key)
		if err != nil {
			if parked && errors.Is(err, errInconsistentChanges) {
				e.deps.Logger.Warn("revert scan skips a parked task", "key", string(t.Key), "err", err)
				continue
			}
			return fmt.Errorf("revert scan: %w", err)
		}
		for _, r := range tc.reverts {
			if r.MergeSHA == "" {
				continue
			}
			if r.MergedAt == nil {
				if parked {
					e.deps.Logger.Warn("revert scan skips a revert change with a merge sha without a merge time",
						"key", string(t.Key), "revertChangeId", r.ID)
					continue
				}
				return fmt.Errorf("revert scan: revert change %s has a merge sha without a merge time", r.ID)
			}
			if now.Sub(*r.MergedAt) > lifecycle.RevertRedWindow {
				continue
			}
			own, err := e.daemonMerged(ctx, r)
			if err != nil {
				return fmt.Errorf("revert scan: %w", err)
			}
			if own {
				commits = append(commits, mergeCommit{task: t, change: r, action: mergeCommitRevert})
			}
		}
		if parked {
			continue
		}
		for i, c := range tc.merged {
			rv, paired := revertOf(tc.reverts, c)
			switch {
			case paired && i == len(tc.merged)-1:
				commits = append(commits, mergeCommit{task: t, change: c, action: mergeCommitResume, revertID: rv.ID})
			case paired:
				// Only the latest merge resumes: an older merge and its revert
				// never reopen a task merged again since.
			case now.Sub(*c.MergedAt) <= lifecycle.RevertRedWindow:
				commits = append(commits, mergeCommit{task: t, change: c, action: mergeCommitRoute})
			default:
				commits = append(commits, mergeCommit{task: t, change: c, action: mergeCommitOrphan})
			}
		}
	}
	slices.SortStableFunc(commits, func(a, b mergeCommit) int {
		return cmp.Or(a.change.MergedAt.Compare(*b.change.MergedAt), cmp.Compare(a.task.Key, b.task.Key))
	})
	ranChecks := false
	var reruns map[string]bool
	flagged := map[model.TaskKey]bool{}
	for _, mc := range commits {
		switch mc.action {
		case mergeCommitResume:
			if err := e.resumeReverted(ctx, mc.task, mc.change.MergeSHA, mc.revertID); err != nil {
				return fmt.Errorf("revert scan: %w", err)
			}
		case mergeCommitRoute, mergeCommitRevert:
			if !paused && !ranChecks && e.deps.Checks != nil {
				ranChecks = true
				if err := e.deps.Checks.RunChecks(ctx); err != nil {
					return fmt.Errorf("revert scan: %w", err)
				}
			}
			if err := e.routeMergeCommit(ctx, mc, now); err != nil {
				return fmt.Errorf("revert scan: merge commit %s: %w", mc.change.MergeSHA, err)
			}
		case mergeCommitOrphan:
			if flagged[mc.task.Key] {
				continue
			}
			if reruns == nil {
				if reruns, err = e.mergeCIReruns(ctx); err != nil {
					return fmt.Errorf("revert scan: %w", err)
				}
			}
			if !reruns[mc.change.MergeSHA] {
				continue
			}
			done, err := e.flagOrphanRevert(ctx, mc)
			if err != nil {
				return fmt.Errorf("revert scan: merge commit %s: %w", mc.change.MergeSHA, err)
			}
			flagged[mc.task.Key] = done
		default:
			return fmt.Errorf("revert scan: unknown merge commit action %d", mc.action)
		}
	}
	return nil
}

// mergeCIReruns returns the merge commits named by a merge-ci-rerun global
// event.
func (e *Engine) mergeCIReruns(ctx context.Context) (map[string]bool, error) {
	events, err := e.deps.Store.ListEvents(ctx, "")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, ev := range events {
		if ev.Type == eventMergeCIRerun && len(ev.Commits) == 1 {
			out[ev.Commits[0]] = true
		}
	}
	return out, nil
}

// flagOrphanRevert flags the task of mc for the owner, keeping it in done,
// when a succeeded live revert intent of its merge commit was created at or
// after the merge: the forge revert change exists but was never recorded
// within the window. It reports whether the task was flagged.
func (e *Engine) flagOrphanRevert(ctx context.Context, mc mergeCommit) (bool, error) {
	sha := mc.change.MergeSHA
	in, found, err := e.succeededRevert(ctx, mc.task.Key, sha)
	if err != nil || !found || in.CreatedAt.Before(*mc.change.MergedAt) {
		return false, err
	}
	reason := fmt.Sprintf("revert change %s of merge commit %s opened on the forge but not recorded within the 24 h window",
		in.ObjectID, sha)
	e.deps.Logger.Warn("unrecorded revert change; task needs the owner", "key", string(mc.task.Key),
		"mergeSha", sha, "changeId", in.ObjectID)
	if _, err := e.apply(ctx, mc.task, *ownerOutcome(statusOf(mc.task), reason), nil); err != nil {
		return false, err
	}
	return true, nil
}

// succeededRevert returns the last succeeded live revert intent of merge commit
// sha of the task of key.
func (e *Engine) succeededRevert(ctx context.Context, key model.TaskKey, sha string) (model.Intent, bool, error) {
	intents, err := e.deps.Store.ListIntents(ctx, key)
	if err != nil {
		return model.Intent{}, false, err
	}
	for _, in := range slices.Backward(intents) {
		if in.Operation != model.IntentOperationRevert || in.Status != model.IntentStatusSucceeded || in.DryRun {
			continue
		}
		var args revertArgs
		if err := json.Unmarshal(in.Args, &args); err != nil {
			return model.Intent{}, false, fmt.Errorf("revert intent %s args: %w", in.ID, err)
		}
		if args.MergeSHA == sha {
			return in, true, nil
		}
	}
	return model.Intent{}, false, nil
}

// daemonMerged reports whether DDF itself merged change c: a succeeded live
// merge intent of its task has the merge SHA of c. A human merge of the same
// head while the merge intent was pending counts as DDF's own (reconcileMerge):
// no forge read says who merged, and the effect is at most one unneeded rerun
// and a revert-red pause.
func (e *Engine) daemonMerged(ctx context.Context, c model.Change) (bool, error) {
	intents, err := e.deps.Store.ListIntents(ctx, c.Key)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(intents, func(in model.Intent) bool {
		return in.Operation == model.IntentOperationMerge && in.Status == model.IntentStatusSucceeded && !in.DryRun && in.NewSHA == c.MergeSHA
	}), nil
}

// revertOf returns the stored revert change of the task created at or after
// the merge of c.
func revertOf(reverts []model.Change, c model.Change) (model.Change, bool) {
	for _, r := range reverts {
		if !r.CreatedAt.Before(*c.MergedAt) {
			return r, true
		}
	}
	return model.Change{}, false
}

// routeMergeCommit reads the required checks of one DDF merge commit and
// applies lifecycle.RouteMergeCI to a red result: the one rerun, or the
// revert (with the revert-red pause first when it is the second
// DDF-attributed red within 24 h). Red after the rerun on the merge of a
// revert change only pauses. The pause is set once per commit: a commit with a
// pause-revert-red event never pauses again, so a resume holds. Green, pending
// or a red of the run that was rerun takes no action.
func (e *Engine) routeMergeCommit(ctx context.Context, mc mergeCommit, now time.Time) error {
	forge := e.deps.Forge
	sha := mc.change.MergeSHA
	checks, err := forge.ReadChecks(ctx, sha)
	if err != nil {
		return err
	}
	red := failedRuns(e.settings.Profile.RequiredChecks, sha, checks)
	if len(red) == 0 {
		return nil
	}
	events, err := e.deps.Store.ListEvents(ctx, "")
	if err != nil {
		return err
	}
	for _, ev := range events {
		if ev.Type == eventMergeCIRerun && slices.Equal(ev.Commits, []string{sha}) {
			dropOld(red, ev.Checks)
		}
	}
	if len(red) == 0 {
		return nil
	}
	has := func(typ string) bool {
		return slices.ContainsFunc(events, func(ev model.Event) bool {
			return ev.Type == typ && slices.Equal(ev.Commits, []string{sha})
		})
	}
	if mc.action == mergeCommitRevert && has(eventRevertMergeRed) {
		return nil
	}
	target, err := e.deps.Store.FindChangeByMergeSHA(ctx, sha)
	if err != nil {
		return err
	}
	recent, err := e.deps.Store.ListChangesSince(ctx, model.ChangeKindRevert, now.Add(-lifecycle.RevertRedWindow))
	if err != nil {
		return err
	}
	d, err := lifecycle.RouteMergeCI(lifecycle.MergeCI{SHA: sha, Red: true, Rerun: has(eventMergeCIRerun)}, append([]model.Change{target}, recent...), now)
	if err != nil {
		return fmt.Errorf("route merge ci: %w", err)
	}
	log := e.deps.Logger.With("key", string(mc.task.Key), "mergeSha", sha)
	if len(d.Actions) == 0 {
		log.Info("red merge commit takes no action", "reason", d.Reason)
		return nil
	}
	if d.Key != "" && d.Key != mc.task.Key {
		return fmt.Errorf("route merge ci: decision for task %s, scanned task %s", d.Key, mc.task.Key)
	}
	// The revert-red pause is stored before the revert is opened, so any
	// later failure leaves the daemon paused (fail closed).
	if slices.Contains(d.Actions, lifecycle.ActionPause) {
		if !has(eventPauseRevertRed) {
			detail := "second DDF-attributed red within 24 h: merge commit " + sha
			if mc.action == mergeCommitRevert {
				detail = "red after one rerun on the merge commit " + sha + " of DDF revert change " + mc.change.ID
			}
			if err := e.pauseRevertRed(ctx, sha, detail, now); err != nil {
				return err
			}
		}
		if mc.action == mergeCommitRevert {
			// Also when the pause has its event: a crash can come between the two.
			if err := e.deps.Store.AppendEvent(ctx, model.Event{Type: eventRevertMergeRed, Commits: []string{sha}, At: now}); err != nil {
				return err
			}
		}
	}
	for _, a := range d.Actions {
		switch a {
		case lifecycle.ActionRerunCI:
			if err := forge.RerunChecks(ctx, e.settings.Mode, sha); err != nil {
				return fmt.Errorf("rerun checks: %w", err)
			}
			if err := e.deps.Store.AppendEvent(ctx, model.Event{Type: eventMergeCIRerun, Commits: []string{sha}, Checks: red, At: now}); err != nil {
				return err
			}
			log.Info("merge commit red; checks rerun once")
		case lifecycle.ActionPause:
			// Applied above, before the revert.
		case lifecycle.ActionNotify:
			// No notify port is wired into the engine yet.
			log.Warn("owner notification: global pause revert-red", "changeId", d.ChangeID)
		case lifecycle.ActionOpenRevert:
			if mc.action == mergeCommitRevert {
				return fmt.Errorf("route merge ci: a revert of revert change %s", mc.change.ID)
			}
			done, err := e.openRevert(ctx, mc.task, sha)
			if err != nil || !done {
				return err
			}
		case lifecycle.ActionNone, lifecycle.ActionBackoff, lifecycle.ActionSync, lifecycle.ActionCreateChildren,
			lifecycle.ActionRerunReviewer, lifecycle.ActionAddReviewer, lifecycle.ActionMerge, lifecycle.ActionLeave,
			lifecycle.ActionRetry, lifecycle.ActionSyncBatch, lifecycle.ActionDiscardSyncRun:
			// RouteMergeCI never returns these; fail closed.
			return fmt.Errorf("route merge ci: unexpected action %q", a)
		default:
			return fmt.Errorf("route merge ci: unknown action %q", a)
		}
	}
	return nil
}

// pauseRevertRed stores reason revert-red with detail for the red merge commit
// sha and then appends its global pause-revert-red event, also when the reason
// was already set: by another commit, or before a crash that lost the event. A
// crash in between leaves the daemon paused, and the next tick adds the event.
func (e *Engine) pauseRevertRed(ctx context.Context, sha, detail string, now time.Time) error {
	if _, err := e.deps.Store.SetPauseReason(ctx, model.PauseReasonRevertRed, detail, now); err != nil {
		return err
	}
	if err := e.deps.Store.AppendEvent(ctx, model.Event{Type: eventPauseRevertRed, Commits: []string{sha}, At: now}); err != nil {
		return err
	}
	e.deps.Logger.Warn("global pause set", "reason", string(model.PauseReasonRevertRed), "mergeSha", sha)
	return nil
}

// openRevert opens the revert change of merge commit sha of t through the
// revert intent, stores it as a change of kind revert and resumes at the
// reopen step. A revert change that is already open but not stored is adopted
// without a write (adoptRevert). When an earlier revert write succeeded, there
// is no second one: a change that is not its exact revert sends t to the owner,
// and one git cannot read is read again on the next tick, until
// flagOrphanRevert ends the wait. A refused revert flags t for the owner,
// stores no change and reports done false with no error, so the scan goes on;
// so does, without a flag, a revert whose intent stays pending: reconcile
// decides it.
func (e *Engine) openRevert(ctx context.Context, t model.Task, sha string) (done bool, err error) {
	v, err := e.adoptRevert(ctx, t.Key, sha)
	unread := errors.Is(err, errUnreadableCommit)
	if err != nil && !unread {
		return false, err
	}
	if unread {
		e.deps.Logger.Warn("open change of the task cannot be read", "key", string(t.Key), "mergeSha", sha, "err", err)
	}
	if !unread && v.status == model.IntentStatusSucceeded {
		if err := e.resumeReverted(ctx, t, sha, v.out.ObjectID); err != nil {
			return false, err
		}
		return true, nil
	}
	if in, found, err := e.succeededRevert(ctx, t.Key, sha); err != nil {
		return false, err
	} else if found && unread {
		return false, nil
	} else if found {
		reason := fmt.Sprintf("revert change %s of merge commit %s was opened but cannot be adopted", in.ObjectID, sha)
		_, err := e.apply(ctx, t, *ownerOutcome(statusOf(t), reason), nil)
		return false, err
	}
	info, err := e.intents.Forge(e.deps.Forge).Revert(ctx, t.Key, sha)
	if errors.Is(err, errIntentPending) {
		e.deps.Logger.Warn("the outcome of the revert is unknown or not recorded; its intent is reconciled later", "key", string(t.Key), "mergeSha", sha, "err", err)
		return false, nil
	}
	if err != nil {
		reason := fmt.Sprintf("revert of merge commit %s failed: %v", sha, err)
		e.deps.Logger.Warn("revert failed; task needs the owner", "key", string(t.Key), "mergeSha", sha, "err", err)
		if _, aerr := e.apply(ctx, t, *ownerOutcome(statusOf(t), reason), nil); aerr != nil {
			return false, errors.Join(err, aerr)
		}
		return false, nil
	}
	if info.ID == "" || info.Branch == "" || info.HeadSHA == "" {
		return false, fmt.Errorf("revert of %s: forge returned change %+v without id, branch or head", sha, info)
	}
	if err := e.deps.Git.Fetch(ctx, e.settings.CloneDir); err != nil {
		return false, err
	}
	pid, err := e.changePatchID(ctx, info.HeadSHA)
	if err != nil {
		return false, fmt.Errorf("revert change patch-id: %w", err)
	}
	if err := e.recordRevert(ctx, t.Key, info, pid); err != nil {
		return false, err
	}
	e.deps.Logger.Warn("revert change opened", "key", string(t.Key), "mergeSha", sha, "changeId", info.ID)
	if err := e.resumeReverted(ctx, t, sha, info.ID); err != nil {
		return false, err
	}
	return true, nil
}

// recordRevert stores info with patch-id pid as the open revert change of the
// task of key.
func (e *Engine) recordRevert(ctx context.Context, key model.TaskKey, info ports.ChangeInfo, pid string) error {
	now := e.deps.Clock.Now()
	c := model.Change{
		Key: key, ID: info.ID, Kind: model.ChangeKindRevert, Branch: info.Branch,
		BaseBranch: e.settings.Project.IntegrationBranch, HeadSHA: info.HeadSHA, Revision: 1, Open: true,
		PatchID: pid, CISince: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := e.deps.Store.CreateChange(ctx, c); err != nil {
		return fmt.Errorf("record revert change: %w", err)
	}
	return nil
}

// resumeReverted reopens the forge task of t, whose merge commit sha is
// reverted by revertID, and then moves t from done to ready with needs-owner.
// The task stays in done until the forge task is reopened; a repeat after a
// succeeded reopen with the same comment does not reopen again.
func (e *Engine) resumeReverted(ctx context.Context, t model.Task, sha, revertID string) error {
	branch := e.settings.Project.IntegrationBranch
	src := model.TaskSource{Forge: t.Forge, Repository: t.Repository, SourceKind: t.SourceKind, SourceID: t.SourceID}
	comment := fmt.Sprintf("Reverted by DDF: merge commit %s is red on %s after one rerun. "+
		"Revert change %s waits to be merged; after that, an owner answer on this task runs it again.", sha, branch, revertID)
	reopened, err := e.reopened(ctx, t.Key, taskCommentArgs{Source: src, Comment: comment})
	if err != nil {
		return err
	}
	if !reopened {
		if err := e.intents.Forge(e.deps.Forge).ReopenTask(ctx, t.Key, src, comment); err != nil {
			return err
		}
	}
	_, err = e.apply(ctx, t, lifecycle.Outcome{State: model.TaskStateReady, Flag: model.TaskFlagNeedsOwner,
		Reason: fmt.Sprintf("reverted: merge commit %s red after one rerun", sha)}, nil)
	return err
}

// reopened reports whether a succeeded live reopen-task intent of key has the
// arguments a.
func (e *Engine) reopened(ctx context.Context, key model.TaskKey, a taskCommentArgs) (bool, error) {
	intents, err := e.deps.Store.ListIntents(ctx, key)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(intents, func(in model.Intent) bool {
		var got taskCommentArgs
		return in.Operation == model.IntentOperationReopenTask && in.Status == model.IntentStatusSucceeded && !in.DryRun &&
			json.Unmarshal(in.Args, &got) == nil && got == a
	}), nil
}
