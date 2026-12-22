package daemon

import (
	"context"
	"fmt"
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
// leaves the forge outcome unproven and the owner decides (#190). The
// decision reads the store only: no forge read or write, no git command.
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
	for _, in := range intents {
		if in.CreatedAt.Before(start) {
			continue
		}
		if !provenNotWritten(in) {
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
// recovery records for a write proven not applied.
func provenNotWritten(in model.Intent) bool {
	if in.DryRun {
		return true
	}
	return in.Status == model.IntentStatusFailed && in.ErrorClass == string(errorClassNotApplied)
}
