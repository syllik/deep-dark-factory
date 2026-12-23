package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
)

// Event types recovery journals.
const (
	eventTeardown           = "teardown"
	eventTeardownUnverified = "teardown-unverified"
)

// resourceKindContainer is the sandbox resource kind of a run cell's
// container; only containers are killed.
const resourceKindContainer = "container"

// Recover runs engine recovery on start (spec §9, plan OD-9): it takes the
// instance lock, tears down or stops the sandbox resources left behind,
// discards orphaned runs and reconciles the pending intents as every tick does
// (reconcile). It returns the lock's release function. A nil Lock or Sandbox
// is an error. Any store, sandbox or forge read error ends Recover with an
// error and releases the lock (fail closed). Recovery never repeats a write:
// it only reads the forge and the clean clone, and resolves, holds or keeps
// each pending intent.
func (e *Engine) Recover(ctx context.Context) (release func() error, err error) {
	if e.deps.Lock == nil {
		return nil, errors.New("recover: nil instance lock")
	}
	if e.deps.Sandbox == nil {
		return nil, errors.New("recover: nil sandbox")
	}
	rel, err := e.deps.Lock.TryAcquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("recover: acquire instance lock: %w", err)
	}
	if rel == nil {
		return nil, errors.New("recover: instance lock returned a nil release")
	}
	if err := e.recover(ctx); err != nil {
		err = fmt.Errorf("recover: %w", err)
		if rerr := rel(); rerr != nil {
			err = errors.Join(err, fmt.Errorf("recover: release instance lock: %w", rerr))
		}
		return nil, err
	}
	e.recovered.Store(true)
	return rel, nil
}

// recover reads the persisted global pause set, then runs the recovery
// steps in order. A paused start is logged; recovery itself runs as usual,
// since it only reads the forge, stops sandbox resources and resolves or
// holds intents.
func (e *Engine) recover(ctx context.Context) error {
	pause, err := e.readPause(ctx)
	if err != nil {
		return err
	}
	if len(pause) > 0 {
		e.deps.Logger.Warn("engine starts paused", "reasons", fmt.Sprint(pauseStrings(pause)))
	}
	if err := e.recoverResources(ctx); err != nil {
		return err
	}
	pending, err := e.deps.Store.PendingIntents(ctx)
	if err != nil {
		return err
	}
	cands, err := e.deps.Forge.ListCandidateTasks(ctx)
	if err != nil {
		return fmt.Errorf("list candidate tasks: %w", err)
	}
	if err := e.discardOrphanRuns(ctx, pending, cands); err != nil {
		return err
	}
	return e.reconcile(ctx)
}

// recoverResources lists every sandbox resource, groups it by task key and
// tears down the resources of unknown and done tasks; for any other task it
// kills the containers and discards their still running runs.
func (e *Engine) recoverResources(ctx context.Context) error {
	res, err := e.deps.Sandbox.ListResources(ctx, ports.ResourceFilter{})
	if err != nil {
		return fmt.Errorf("list sandbox resources: %w", err)
	}
	byKey := map[model.TaskKey][]ports.Resource{}
	for _, r := range res {
		if r.Key == "" {
			return fmt.Errorf("sandbox resource %s has no task key label", r.ID)
		}
		byKey[r.Key] = append(byKey[r.Key], r)
	}
	for _, key := range slices.Sorted(maps.Keys(byKey)) {
		t, err := e.deps.Store.GetTask(ctx, key)
		known := true
		switch {
		case errors.Is(err, store.ErrNotFound):
			known = false
		case err != nil:
			return err
		}
		if !known || t.State == model.TaskStateDone {
			if err := e.teardown(ctx, key, t, known); err != nil {
				return err
			}
			continue
		}
		if err := e.stopRuns(ctx, t, byKey[key]); err != nil {
			return err
		}
	}
	return nil
}

// teardown destroys every resource of key. A verified teardown of a known
// task records TeardownAt; an unverified one is logged and, for a known
// task, journaled as a teardown-unverified event, and recovery goes on.
func (e *Engine) teardown(ctx context.Context, key model.TaskKey, t model.Task, known bool) error {
	log := e.deps.Logger.With("key", string(key), "known", known)
	if err := e.deps.Sandbox.DestroyByTaskKey(ctx, key); err != nil {
		log.Warn("teardown unverified", "err", err)
		if !known {
			return nil
		}
		// AppendEvent takes global events only; the key is in the log line.
		if err := e.deps.Store.AppendEvent(ctx, model.Event{Type: eventTeardownUnverified, At: e.deps.Clock.Now()}); err != nil {
			return err
		}
		return nil
	}
	if !known {
		log.Info("resources of an unknown task torn down")
		return nil
	}
	now := e.deps.Clock.Now()
	t.TeardownAt, t.UpdatedAt = &now, now
	if err := e.deps.Store.UpdateTask(ctx, t, model.Event{Key: t.Key, Type: eventTeardown, At: now}); err != nil {
		return err
	}
	log.Info("resources of a done task torn down")
	return nil
}

// stopRuns kills every container of t in res and discards each labelled
// run that is still running. A run ID the store does not know is a
// Publisher gate cell or a forge-local check cell: it is killed only.
func (e *Engine) stopRuns(ctx context.Context, t model.Task, res []ports.Resource) error {
	runIDs := map[string]bool{}
	for _, r := range res {
		if r.Kind == resourceKindContainer {
			if err := e.deps.Sandbox.Kill(ctx, r.ID); err != nil {
				return fmt.Errorf("kill %s of task %s: %w", r.ID, t.Key, err)
			}
		}
		if r.RunID != "" {
			runIDs[r.RunID] = true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(runIDs)) {
		run, err := e.deps.Store.GetRun(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if run.Key != t.Key {
			return fmt.Errorf("run %s labelled for task %s belongs to task %s", id, t.Key, run.Key)
		}
		if run.Status != model.RunStatusRunning {
			continue
		}
		if err := e.discardRun(ctx, run); err != nil {
			return err
		}
	}
	return nil
}

// discardRun finishes a running run as discarded now (spec §4.5: an
// interrupted run is discarded).
func (e *Engine) discardRun(ctx context.Context, run model.Run) error {
	now := e.deps.Clock.Now()
	run.Status, run.FinishedAt = model.RunStatusDiscarded, &now
	if err := e.deps.Store.FinishRun(ctx, run); err != nil {
		return err
	}
	e.deps.Logger.Info("interrupted run discarded", "key", string(run.Key), "runId", run.ID, "role", string(run.Role))
	return nil
}

// discardOrphanRuns discards every still running run of each stored task
// whose key comes from a pending intent or a forge candidate. The normal
// tick retries the work within the run budget.
func (e *Engine) discardOrphanRuns(ctx context.Context, pending []model.Intent, cands []ports.CandidateTask) error {
	keys := map[model.TaskKey]bool{}
	for _, in := range pending {
		keys[in.Key] = true
	}
	for _, c := range cands {
		key, err := model.NewTaskKey(c.Source)
		if err != nil {
			return err
		}
		keys[key] = true
	}
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		if _, err := e.deps.Store.GetTask(ctx, key); errors.Is(err, store.ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		runs, err := e.deps.Store.ListRuns(ctx, key)
		if err != nil {
			return err
		}
		for _, r := range runs {
			if r.Status != model.RunStatusRunning {
				continue
			}
			if err := e.discardRun(ctx, r); err != nil {
				return err
			}
		}
	}
	return nil
}
