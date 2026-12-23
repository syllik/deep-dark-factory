package daemon

import (
	"context"
	"fmt"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// leaveClosed takes every stored task on the conveyor whose key is not in
// listed, this tick's candidate keys, and whose forge task reads as closed or
// missing off the conveyor as a task closed by a human
// (lifecycle.md#merge-refusals): flag hold, state unchanged, one UpdateTask
// with its flag event and no forge write, so the open change is left for the
// human. The list may be filtered or partial, so absence alone proves nothing:
// a task that reads as open stays as it is and gets no step in this tick. A
// task in done, a flagged task and a task with a pending intent (in held) are
// left alone without a read. Tasks are visited in ListTasks order; any error
// ends the pass.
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
		src := model.TaskSource{Forge: t.Forge, Repository: t.Repository, SourceKind: t.SourceKind, SourceID: t.SourceID}
		state, err := e.deps.Forge.ReadTaskState(ctx, src)
		if err != nil {
			return fmt.Errorf("leave closed task %s: %w", t.Key, err)
		}
		switch state {
		case ports.SourceStateOpen:
			e.deps.Logger.Warn("open task is not among the candidates; no step in this tick", "key", string(t.Key))
			continue
		case ports.SourceStateClosed, ports.SourceStateMissing:
		default:
			return fmt.Errorf("leave closed task %s: unknown source state %q", t.Key, state)
		}
		o, err := lifecycle.RouteTaskClosed(statusOf(t))
		if err != nil {
			return fmt.Errorf("leave closed task %s: %w", t.Key, err)
		}
		if _, err := e.apply(ctx, t, o, nil); err != nil {
			return fmt.Errorf("leave closed task %s: %w", t.Key, err)
		}
		e.deps.Logger.Warn("task closed by a human; left the conveyor", "key", string(t.Key), "sourceState", string(state))
	}
	return nil
}
