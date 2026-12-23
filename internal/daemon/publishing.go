package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// reasonPublishingWithoutPatch is the needs-owner reason of a task left in
// publishing whose interrupted revision may have written to the forge.
const reasonPublishingWithoutPatch = "task in publishing without its patch"

// recoverPublishing decides the step of a task without flags left in
// publishing, which happens only after a restart: its patch was in memory
// and is never stored (#146). The interrupted revision's intents are the
// task's intents created at or after the start of its latest Executor run.
// When every one of them is dry-run or was proven not applied, the revision
// wrote nothing to the forge and the task returns to running (no current
// change yet) or fixing (a current change exists), so the Executor reruns
// within the run budget. Any other intent, or no Executor run at all,
// leaves the forge outcome unproven and the owner decides (#190). A change
// that the revision opened but the store does not hold is stored first
// (adoptOpened). Nothing is written to the forge.
func (e *Engine) recoverPublishing(ctx context.Context, t model.Task) error {
	owner := func() error {
		_, err := e.apply(ctx, t, *ownerOutcome(statusOf(t), reasonPublishingWithoutPatch), nil)
		return err
	}
	start, found, err := e.latestExecutorStart(ctx, t.Key)
	if err != nil {
		return err
	}
	if !found {
		return owner()
	}
	intents, err := e.deps.Store.ListIntents(ctx, t.Key)
	if err != nil {
		return fmt.Errorf("recover publishing: %w", err)
	}
	for i, in := range intents {
		if in.CreatedAt.Before(start) {
			continue
		}
		if !provenNotWritten(in) {
			if err := e.adoptOpened(ctx, t, intents[i:]); err != nil {
				return fmt.Errorf("recover publishing: %w", err)
			}
			return owner()
		}
	}
	_, hasChange, err := e.currentChange(ctx, t.Key)
	if err != nil {
		return fmt.Errorf("recover publishing: %w", err)
	}
	target := model.TaskStateRunning
	if hasChange {
		target = model.TaskStateFixing
	}
	if _, err := e.apply(ctx, t, lifecycle.Outcome{State: target}, nil); err != nil {
		return err
	}
	e.deps.Logger.Info("task left in publishing reruns: no forge write of its revision applied",
		"key", string(t.Key), "state", string(target))
	return nil
}

// adoptOpened stores the open change of a succeeded live open-change intent
// among intents when t has no current change. A head git cannot read is left
// to the owner.
func (e *Engine) adoptOpened(ctx context.Context, t model.Task, intents []model.Intent) error {
	i := slices.IndexFunc(intents, func(in model.Intent) bool {
		return in.Operation == model.IntentOperationOpenChange && in.Status == model.IntentStatusSucceeded && !in.DryRun
	})
	if i < 0 {
		return nil
	}
	in := intents[i]
	info, found, err := e.deps.Forge.FindChangeByTaskKey(ctx, t.Key)
	if err != nil || !found || !info.Open || info.ID != in.ObjectID || info.HeadSHA != in.HeadSHA {
		return err
	}
	if err := e.deps.Git.Fetch(ctx, e.settings.CloneDir); err != nil {
		return err
	}
	err = e.adoptChange(ctx, t, info)
	if errors.Is(err, errUnreadableCommit) {
		e.deps.Logger.Warn("opened change cannot be adopted", "key", string(t.Key), "changeId", info.ID, "err", err)
		return nil
	}
	return err
}

// latestExecutorStart returns the latest StartedAt of the Executor runs of
// key; found is false when the task has none.
func (e *Engine) latestExecutorStart(ctx context.Context, key model.TaskKey) (start time.Time, found bool, err error) {
	runs, err := e.deps.Store.ListRuns(ctx, key)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("recover publishing: %w", err)
	}
	for _, r := range runs {
		if r.Role != model.RoleExecutor {
			continue
		}
		if !found || r.StartedAt.After(start) {
			start, found = r.StartedAt, true
		}
	}
	return start, found, nil
}

// provenNotWritten reports whether intent in provably changed nothing on
// the forge or the remote: it is dry-run, or it failed with the error class
// reconcile records for a write proven not applied.
func provenNotWritten(in model.Intent) bool {
	if in.DryRun {
		return true
	}
	return in.Status == model.IntentStatusFailed && in.ErrorClass == string(errorClassNotApplied)
}
