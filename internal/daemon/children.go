package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
)

// Event types of a DECOMPOSE.
const (
	eventDecompose    = "decompose"
	eventChildCreated = "child-created"
)

// childMarkerKey is the key in the create-task marker of the 1-based index
// child of parent: the SHA-256 hex digest of "ddf-child:<parent>:<index>",
// so a repeated create finds the same forge object (agent default, #175).
func childMarkerKey(parent model.TaskKey, index int) model.TaskKey {
	sum := sha256.Sum256([]byte("ddf-child:" + string(parent) + ":" + strconv.Itoa(index)))
	return model.TaskKey(hex.EncodeToString(sum[:]))
}

// decompose stores the Planner's children plan on parent t with one
// UpdateTask and a decompose event (t stays in planning), then creates the
// children in the same step.
func (e *Engine) decompose(ctx context.Context, it tickTask, run *runInfo) error {
	t := it.task
	now := e.deps.Clock.Now()
	t.UpdatedAt = now
	ev := model.Event{Key: t.Key, Type: eventDecompose, At: now}
	if run != nil {
		ev.Role = run.role
		ev.Model = run.usage.ModelID
		ev.Usage = &model.Usage{InputTokens: run.usage.InputTokens, OutputTokens: run.usage.OutputTokens}
	}
	if err := e.deps.Store.UpdateTask(ctx, t, ev); err != nil {
		return fmt.Errorf("decompose: %w", err)
	}
	it.task = t
	return e.createChildren(ctx, it)
}

// createChildren creates, in order, every child of the stored plan of the
// parent without a key: a create-task intent on the forge under the child
// marker key, then the child task in ready unless already stored, then the
// child's key on the parent. A plan whose children all have keys writes
// nothing. In dry-run no forge task is created and nothing is stored.
//
// Restart safety: the plan is stored before any forge write, the forge
// returns the existing object for the same marker, and a stored child is
// kept; a pending create-task intent holds the parent for recovery.
func (e *Engine) createChildren(ctx context.Context, it tickTask) error {
	parent := it.task
	writes := e.intents.Forge(e.deps.Forge)
	for i, c := range parent.Children {
		if c.Key != "" {
			continue
		}
		src, err := writes.CreateTask(ctx, parent.Key, ports.NewTask{
			Key: childMarkerKey(parent.Key, i+1), Title: c.Title, Body: c.Spec + "\n\nParent: " + parent.Title,
		})
		if err != nil {
			return fmt.Errorf("create child %d: %w", i+1, err)
		}
		if src.SourceID == "" {
			e.deps.Logger.Info("child not created: no forge write", "key", string(parent.Key), "child", i+1,
				"mode", string(e.settings.Mode))
			return nil
		}
		childKey, err := model.NewTaskKey(src)
		if err != nil {
			return fmt.Errorf("create child %d: %w", i+1, err)
		}
		now := e.deps.Clock.Now()
		_, err = e.deps.Store.GetTask(ctx, childKey)
		switch {
		case err == nil:
		case errors.Is(err, store.ErrNotFound):
			child := model.Task{
				Key: childKey, Forge: src.Forge, Repository: src.Repository, SourceKind: src.SourceKind, SourceID: src.SourceID,
				Kind: model.TaskKindTask, ParentKey: parent.Key, State: model.TaskStateReady, Priority: parent.Priority,
				Title: c.Title, Spec: c.Spec, CreatedAt: now, UpdatedAt: now,
			}
			if err := e.deps.Store.CreateTask(ctx, child, model.Event{Key: childKey, Type: eventIntake, At: now}); err != nil {
				return fmt.Errorf("create child %d: %w", i+1, err)
			}
		default:
			return fmt.Errorf("create child %d: %w", i+1, err)
		}
		next := parent
		next.Children = append([]model.ChildPlan(nil), parent.Children...)
		next.Children[i].Key = childKey
		next.UpdatedAt = now
		if err := e.deps.Store.UpdateTask(ctx, next, model.Event{Key: parent.Key, Type: eventChildCreated, At: now}); err != nil {
			return fmt.Errorf("create child %d: %w", i+1, err)
		}
		parent = next
		e.deps.Logger.Info("child task created", "key", string(parent.Key), "child", string(childKey), "sourceId", src.SourceID)
	}
	return nil
}
