package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// eventMergeCIRerun is the global event of the one automatic rerun of the
// integration CI on a DDF merge commit; its Commits name that commit. It is
// the persisted Rerun flag of lifecycle.RouteMergeCI.
const eventMergeCIRerun = "merge-ci-rerun"

// mergeCommit is one DDF merge commit the revert scan watches: the merged
// change of kind change of a task in done.
type mergeCommit struct {
	task   model.Task
	change model.Change
}

// revertScan applies the revert rule (spec §5.2 Revert,
// lifecycle.md#revert) to every DDF merge commit merged within
// lifecycle.RevertRedWindow before now, once per live tick. paused is the
// tick's pause read: while paused no check run starts, but an in-flight
// revert still converges. Commits DDF did not merge are never read, so a
// human merge is never attributed. Any error ends the tick, except a failed
// revert, which flags the task for the owner.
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
	reverts := map[model.TaskKey][]model.Change{}
	for _, t := range tasks {
		if t.State != model.TaskStateDone || slices.Contains(t.Flags, model.TaskFlagNeedsOwner) || held[t.Key] {
			continue
		}
		changes, err := e.deps.Store.ListChanges(ctx, t.Key)
		if err != nil {
			return fmt.Errorf("revert scan: %w", err)
		}
		for _, c := range changes {
			switch {
			case c.Kind == model.ChangeKindRevert:
				reverts[t.Key] = append(reverts[t.Key], c)
			case c.Kind == model.ChangeKindChange && c.MergeSHA != "" && c.MergedAt != nil &&
				now.Sub(*c.MergedAt) <= lifecycle.RevertRedWindow:
				commits = append(commits, mergeCommit{task: t, change: c})
			}
		}
	}
	slices.SortStableFunc(commits, func(a, b mergeCommit) int {
		return cmp.Or(a.change.MergedAt.Compare(*b.change.MergedAt), cmp.Compare(a.task.Key, b.task.Key))
	})
	ranChecks := false
	for _, mc := range commits {
		if rv, ok := revertOf(reverts[mc.task.Key], mc.change); ok {
			// The revert was already opened: resume at the reopen step,
			// without routing again, so it never counts as a prior revert.
			if err := e.resumeReverted(ctx, mc.task, mc.change.MergeSHA, rv.ID); err != nil {
				return fmt.Errorf("revert scan: %w", err)
			}
			continue
		}
		if !paused && !ranChecks && e.deps.Checks != nil {
			ranChecks = true
			if err := e.deps.Checks.RunChecks(ctx); err != nil {
				return fmt.Errorf("revert scan: %w", err)
			}
		}
		if err := e.routeMergeCommit(ctx, mc, now); err != nil {
			return fmt.Errorf("revert scan: merge commit %s: %w", mc.change.MergeSHA, err)
		}
	}
	return nil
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
// DDF-attributed red within 24 h). Green or pending takes no action.
func (e *Engine) routeMergeCommit(ctx context.Context, mc mergeCommit, now time.Time) error {
	forge := e.deps.Forge
	sha := mc.change.MergeSHA
	checks, err := forge.ReadChecks(ctx, sha)
	if err != nil {
		return err
	}
	required := e.settings.Profile.RequiredChecks
	if checksPass(required, sha, checks) || len(failedChecks(required, sha, checks)) == 0 {
		return nil
	}
	events, err := e.deps.Store.ListEvents(ctx, "")
	if err != nil {
		return err
	}
	rerun := slices.ContainsFunc(events, func(ev model.Event) bool {
		return ev.Type == eventMergeCIRerun && slices.Equal(ev.Commits, []string{sha})
	})
	target, err := e.deps.Store.FindChangeByMergeSHA(ctx, sha)
	if err != nil {
		return err
	}
	recent, err := e.deps.Store.ListChangesSince(ctx, model.ChangeKindRevert, now.Add(-lifecycle.RevertRedWindow))
	if err != nil {
		return err
	}
	d, err := lifecycle.RouteMergeCI(lifecycle.MergeCI{SHA: sha, Red: true, Rerun: rerun}, append([]model.Change{target}, recent...), now)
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
		if err := e.pauseRevertRed(ctx, sha, now); err != nil {
			return err
		}
	}
	for _, a := range d.Actions {
		switch a {
		case lifecycle.ActionRerunCI:
			if err := forge.RerunChecks(ctx, e.settings.Mode, sha); err != nil {
				return fmt.Errorf("rerun checks: %w", err)
			}
			if err := e.deps.Store.AppendEvent(ctx, model.Event{Type: eventMergeCIRerun, Commits: []string{sha}, At: now}); err != nil {
				return err
			}
			log.Info("merge commit red; checks rerun once")
		case lifecycle.ActionPause:
			// Applied above, before the revert.
		case lifecycle.ActionNotify:
			// No notify port is wired into the engine yet.
			log.Warn("owner notification: global pause revert-red", "changeId", d.ChangeID)
		case lifecycle.ActionOpenRevert:
			done, err := e.openRevert(ctx, mc.task, sha, now)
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

// pauseRevertRed stores reason revert-red for the red merge commit sha and
// appends a global pause-revert-red event when the reason was not set.
func (e *Engine) pauseRevertRed(ctx context.Context, sha string, now time.Time) error {
	detail := "second DDF-attributed red within 24 h: merge commit " + sha
	set, err := e.deps.Store.SetPauseReason(ctx, model.PauseReasonRevertRed, detail, now)
	if err != nil {
		return err
	}
	if set {
		if err := e.deps.Store.AppendEvent(ctx, model.Event{Type: eventPauseRevertRed, Commits: []string{sha}, At: now}); err != nil {
			return err
		}
	}
	e.deps.Logger.Warn("global pause set", "reason", string(model.PauseReasonRevertRed), "mergeSha", sha)
	return nil
}

// openRevert opens the revert change of merge commit sha of t through the
// revert intent, stores it as a change of kind revert and resumes at the
// reopen step. A failed revert flags t for the owner, stores no change and
// reports done false with no error, so the scan goes on.
func (e *Engine) openRevert(ctx context.Context, t model.Task, sha string, now time.Time) (done bool, err error) {
	info, err := e.intents.Forge(e.deps.Forge).Revert(ctx, t.Key, sha)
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
	tip, err := e.integrationTip(ctx)
	if err != nil {
		return false, err
	}
	pid, err := e.deps.Git.PatchID(ctx, e.settings.CloneDir, tip, info.HeadSHA)
	if err != nil {
		return false, fmt.Errorf("revert change patch-id: %w", err)
	}
	c := model.Change{
		Key: t.Key, ID: info.ID, Kind: model.ChangeKindRevert, Branch: info.Branch,
		BaseBranch: e.settings.Project.IntegrationBranch, HeadSHA: info.HeadSHA, Revision: 1, Open: true,
		PatchID: pid, CISince: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := e.deps.Store.CreateChange(ctx, c); err != nil {
		return false, fmt.Errorf("record revert change: %w", err)
	}
	e.deps.Logger.Warn("revert change opened", "key", string(t.Key), "mergeSha", sha, "changeId", info.ID)
	if err := e.resumeReverted(ctx, t, sha, info.ID); err != nil {
		return false, err
	}
	return true, nil
}

// resumeReverted reopens the forge task of t, whose merge commit sha is
// reverted by revertID, and then moves t from done to ready with needs-owner.
// The task stays in done until the forge task is reopened; a repeat reopens
// an open task and adds one comment.
func (e *Engine) resumeReverted(ctx context.Context, t model.Task, sha, revertID string) error {
	branch := e.settings.Project.IntegrationBranch
	src := model.TaskSource{Forge: t.Forge, Repository: t.Repository, SourceKind: t.SourceKind, SourceID: t.SourceID}
	comment := fmt.Sprintf("Reverted by DDF: merge commit %s is red on %s after one rerun. "+
		"Revert change %s waits for a human merge; this task needs the owner.", sha, branch, revertID)
	if err := e.intents.Forge(e.deps.Forge).ReopenTask(ctx, t.Key, src, comment); err != nil {
		return err
	}
	_, err := e.apply(ctx, t, lifecycle.Outcome{State: model.TaskStateReady, Flag: model.TaskFlagNeedsOwner,
		Reason: fmt.Sprintf("reverted: merge commit %s red after one rerun", sha)}, nil)
	return err
}
