package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
)

// Event types of a DECOMPOSE.
const (
	eventDecompose     = "decompose"
	eventChildCreated  = "child-created"
	eventChildRepaired = "child-repaired"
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
// children in the same step. The plan holds only redacted, sanitized text:
// plan calls decompose only after every child text is cleaned, and sets
// needs-owner with nothing stored or written when a child is refused or the
// Planner run recorded no credential value.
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
// The stored plan holds only redacted, sanitized text (a refused child or a
// run without a recorded credential set needs-owner before anything was stored), so this
// step, restart and repair included, uses it as it is and needs no
// credential. Only the parent title is cleaned here (childBody).
//
// A task already stored at the child's key is handled in one of three ways:
// a child of this parent is kept unchanged; a task without a parent in
// inbox, planning or ready with no flags, no children plan and no hard stop
// (a child taken in at intake before it was stored) is repaired, with one
// UpdateTask, into the child this step would have stored; any other task
// records no key and sets the parent to needs-owner.
//
// Restart safety: the plan is stored before any forge write, a child that
// the forge already has under its marker is used without a write, and a stored
// child is kept or repaired; a pending create-task intent holds the parent
// until it is reconciled.
func (e *Engine) createChildren(ctx context.Context, it tickTask) error {
	parent := it.task
	writes := e.intents.Forge(e.deps.Forge)
	for i, c := range parent.Children {
		if c.Key != "" {
			continue
		}
		nt := ports.NewTask{Key: childMarkerKey(parent.Key, i+1), Title: c.Title, Body: childBody(c.Spec, parent.Title)}
		var src model.TaskSource
		var found bool
		var err error
		if e.settings.Mode == ports.WriteModeLive {
			// An earlier step may have created it without storing it.
			if src, found, err = e.deps.Forge.FindTaskByKey(ctx, nt.Key); err != nil {
				return fmt.Errorf("create child %d: %w", i+1, err)
			}
		}
		if !found {
			if src, err = writes.CreateTask(ctx, parent.Key, nt); err != nil {
				return fmt.Errorf("create child %d: %w", i+1, err)
			}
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
		got, err := e.deps.Store.GetTask(ctx, childKey)
		switch {
		case err == nil:
			switch {
			case got.ParentKey == parent.Key:
			case repairableChild(got):
				repaired := newChild(childKey, src, parent, c, nt.Body, now)
				repaired.CreatedAt = got.CreatedAt
				if err := e.deps.Store.UpdateTask(ctx, repaired,
					model.Event{Key: childKey, Type: eventChildRepaired, At: now}); err != nil {
					return fmt.Errorf("create child %d: %w", i+1, err)
				}
				e.deps.Logger.Info("stored child repaired", "key", string(parent.Key), "child", string(childKey))
			default:
				reason := fmt.Sprintf("stored task at child %d key %s is not a child of this parent", i+1, childKey)
				_, err := e.apply(ctx, parent, *ownerOutcome(statusOf(parent), reason), nil)
				return err
			}
		case errors.Is(err, store.ErrNotFound):
			child := newChild(childKey, src, parent, c, nt.Body, now)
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

// newChild is the child task createChildren stores for plan child c of
// parent at key from forge source src, created and updated at now. Its accepted
// text is what DDF sent to the forge: the plan title and body.
func newChild(key model.TaskKey, src model.TaskSource, parent model.Task, c model.ChildPlan, body string, now time.Time) model.Task {
	return model.Task{
		Key: key, Forge: src.Forge, Repository: src.Repository, SourceKind: src.SourceKind, SourceID: src.SourceID,
		Kind: model.TaskKindTask, ParentKey: parent.Key, State: model.TaskStateReady, Priority: parent.Priority,
		Title: c.Title, Body: body, Spec: c.Spec, CreatedAt: now, UpdatedAt: now,
	}
}

// repairableChild reports whether stored task t at a created child's key
// is one createChildren may repair into the child: no parent, in inbox,
// planning or ready, with no flags, no children plan and no hard stop.
func repairableChild(t model.Task) bool {
	repairable := []model.TaskState{model.TaskStateInbox, model.TaskStatePlanning, model.TaskStateReady}
	return slices.Contains(repairable, t.State) &&
		t.ParentKey == "" && len(t.Flags) == 0 && len(t.Children) == 0 && !t.HitStop
}
