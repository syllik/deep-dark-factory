package daemon

import (
	"context"
	"fmt"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// leaveClosed takes every stored task on the conveyor whose key is not in
// listed, this tick's candidate keys, off the conveyor as a task closed by a
// human (lifecycle.md#merge-refusals): flag hold, state unchanged, one
// UpdateTask with its flag event and no forge write, so the open change is
// left for the human. A task in done, a flagged task and a task with a
// pending intent (in held) are left alone. Tasks are visited in ListTasks
// order; any error ends the pass.
func (e *Engine) leaveClosed(ctx context.Context, listed map[model.TaskKey]bool, held map[model.TaskKey]string) error {
	tasks, err := e.deps.Store.ListTasks(ctx)
	if err != nil {
		return fmt.Errorf("leave closed tasks: %w", err)
	}
	for _, t := range tasks {
		if listed[t.Key] || t.State == model.TaskStateDone || len(t.Flags) > 0 {
			continue
		}
		if _, ok := held[t.Key]; ok {
			continue
		}
		o, err := lifecycle.RouteTaskClosed(statusOf(t))
		if err != nil {
			return fmt.Errorf("leave closed task %s: %w", t.Key, err)
		}
		if _, err := e.apply(ctx, t, o, nil); err != nil {
			return fmt.Errorf("leave closed task %s: %w", t.Key, err)
		}
		e.deps.Logger.Warn("task closed by a human; left the conveyor", "key", string(t.Key))
	}
	return nil
}
