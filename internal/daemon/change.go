package daemon

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// changeBranchPrefix names the change branches until change.branch pattern
// expansion exists: ddf/task-<first 12 hex of the key> for change 1 of a
// task and the same name with the suffix -<n> for change n >= 2.
const changeBranchPrefix = "ddf/task-"

// changeBranch is the branch of change number n of key.
func changeBranch(key model.TaskKey, n int) (string, error) {
	if len(key) < 12 {
		return "", fmt.Errorf("task key %q too short", key)
	}
	if n < 1 {
		return "", fmt.Errorf("change number %d", n)
	}
	branch := changeBranchPrefix + string(key)[:12]
	if n > 1 {
		branch += "-" + strconv.Itoa(n)
	}
	return branch, nil
}

// taskChanges are the stored changes of one task: current is the change of
// kind change that is not merged (nil when there is none), merged the merged
// changes of kind change and reverts the changes of kind revert, both in
// ListChanges order.
type taskChanges struct {
	current *model.Change
	merged  []model.Change
	reverts []model.Change
}

// splitChanges splits the stored changes of one task. Two unmerged changes of
// kind change, a merge without its time and an unknown kind are errors (fail
// closed).
func splitChanges(changes []model.Change) (taskChanges, error) {
	var tc taskChanges
	for i := range changes {
		c := changes[i]
		switch c.Kind {
		case model.ChangeKindRevert:
			tc.reverts = append(tc.reverts, c)
		case model.ChangeKindChange:
			switch {
			case c.MergeSHA != "" && c.MergedAt == nil:
				return taskChanges{}, fmt.Errorf("change %s has a merge sha without a merge time", c.ID)
			case c.MergeSHA != "":
				tc.merged = append(tc.merged, c)
			case tc.current != nil:
				return taskChanges{}, fmt.Errorf("changes %s and %s are both unmerged", tc.current.ID, c.ID)
			default:
				tc.current = &c
			}
		default:
			return taskChanges{}, fmt.Errorf("change %s has unknown kind %q", c.ID, c.Kind)
		}
	}
	return tc, nil
}

// number is the number of the current change, or of the next one when there
// is none. It depends on stored merges only, so a restart between an owner
// answer and the next merge does not change it.
func (tc taskChanges) number() int { return 1 + len(tc.merged) }

// latest returns the current change, else the last merged one.
func (tc taskChanges) latest() (model.Change, bool) {
	switch {
	case tc.current != nil:
		return *tc.current, true
	case len(tc.merged) > 0:
		return tc.merged[len(tc.merged)-1], true
	}
	return model.Change{}, false
}

// pendingRevert returns the last merged change and its paired stored revert
// change when the task has no current change: the task waits to run again
// after that revert.
func (tc taskChanges) pendingRevert() (merged, revert model.Change, found bool) {
	if tc.current != nil || len(tc.merged) == 0 {
		return model.Change{}, model.Change{}, false
	}
	merged = tc.merged[len(tc.merged)-1]
	revert, found = revertOf(tc.reverts, merged)
	return merged, revert, found
}

// errInconsistentChanges marks stored changes of a task that were read but
// contradict each other (splitChanges); a store read error never wraps it.
var errInconsistentChanges = errors.New("inconsistent stored changes")

// storedChanges reads and splits the stored changes of key.
func (e *Engine) storedChanges(ctx context.Context, key model.TaskKey) (taskChanges, error) {
	changes, err := e.deps.Store.ListChanges(ctx, key)
	if err != nil {
		return taskChanges{}, fmt.Errorf("stored changes: %w", err)
	}
	tc, err := splitChanges(changes)
	if err != nil {
		return taskChanges{}, fmt.Errorf("stored changes of %s: %w: %w", key, errInconsistentChanges, err)
	}
	return tc, nil
}

// currentChange returns the stored change of key that is not merged; a
// merged change is never returned.
func (e *Engine) currentChange(ctx context.Context, key model.TaskKey) (model.Change, bool, error) {
	tc, err := e.storedChanges(ctx, key)
	if err != nil || tc.current == nil {
		return model.Change{}, false, err
	}
	return *tc.current, true, nil
}

// latestChange returns the current change of key, else its last merged one.
func (e *Engine) latestChange(ctx context.Context, key model.TaskKey) (model.Change, bool, error) {
	tc, err := e.storedChanges(ctx, key)
	if err != nil {
		return model.Change{}, false, err
	}
	c, found := tc.latest()
	return c, found, nil
}

// forgeChange reads stored change c of key from the forge. The forge knows
// one task key for all changes of a task, so another change than c is logged
// and reported as not found.
func (e *Engine) forgeChange(ctx context.Context, key model.TaskKey, c model.Change) (ports.ChangeInfo, bool, error) {
	info, found, err := e.deps.Forge.FindChangeByTaskKey(ctx, key)
	if err != nil || !found {
		return ports.ChangeInfo{}, false, err
	}
	if info.ID != c.ID {
		e.deps.Logger.Warn("the forge returned another change of the task", "key", string(key), "changeId", c.ID, "forgeChangeId", info.ID)
		return ports.ChangeInfo{}, false, nil
	}
	return info, true, nil
}

// changeMissing ends the step of t whose stored change c the forge does not
// return. A forge may answer from a stale replica right after a write, so the
// task goes to the owner only once the CI wait of the head is over.
func (e *Engine) changeMissing(ctx context.Context, t model.Task, c model.Change) error {
	over, err := e.ciWaitOver(c)
	if err != nil {
		return err
	}
	if !over {
		e.deps.Logger.Info("stored change not found on the forge; waiting", "key", string(t.Key), "state", string(t.State), "changeId", c.ID)
		return nil
	}
	_, err = e.apply(ctx, t, *ownerOutcome(statusOf(t), "stored change not found on the forge"), nil)
	return err
}

// ciWaitOver reports whether the CI wait of the head of c is over, whatever
// the state of its task; a change without a wait start has none left.
func (e *Engine) ciWaitOver(c model.Change) (bool, error) {
	if c.CISince == nil {
		return true, nil
	}
	o, err := lifecycle.CheckCIWait(lifecycle.Status{State: model.TaskStateCI}, c, e.settings.Limits, e.deps.Clock.Now())
	if err != nil {
		return false, fmt.Errorf("check ci wait: %w", err)
	}
	return o.Flag != "", nil
}
