package daemon_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
)

// closedEnv is an engine on an empty forge-local, so every stored task is
// absent from the candidates, as a task whose forge task a human closed.
func closedEnv(t *testing.T, adjust func(*daemon.Settings, *daemon.Deps)) (*engEnv, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		withLogs(logs)(s, d)
		if adjust != nil {
			adjust(s, d)
		}
	})
	return e, logs
}

// closedTask stores a task for forge-local source id in state with flags,
// not listed by the forge.
func closedTask(t *testing.T, e *engEnv, id string, state model.TaskState, flags ...model.TaskFlag) model.Task {
	t.Helper()
	src := model.TaskSource{Forge: "local", Repository: engProject, SourceKind: "task", SourceID: id}
	key, err := model.NewTaskKey(src)
	if err != nil {
		t.Fatal(err)
	}
	now := e.clock.Now()
	task := model.Task{Key: key, Forge: src.Forge, Repository: src.Repository, SourceKind: src.SourceKind,
		SourceID: src.SourceID, Kind: model.TaskKindTask, State: state, Flags: flags, Priority: model.PriorityNormal,
		Title: "closed " + id, CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateTask(t.Context(), task, model.Event{Key: key, Type: "intake", At: now}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	return task
}

// storedTask returns the stored task and its event types.
func storedTask(t *testing.T, e *engEnv, key model.TaskKey) (model.Task, []string) {
	t.Helper()
	task, err := e.store.GetTask(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := e.store.ListEvents(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, ev := range evs {
		types = append(types, ev.Type)
	}
	return task, types
}

func TestTick_ClosedTaskLeavesConveyor(t *testing.T) {
	for _, state := range []model.TaskState{model.TaskStateMerge, model.TaskStateReview, model.TaskStateReady} {
		t.Run(string(state), func(t *testing.T) {
			e, logs := closedEnv(t, nil)
			task := closedTask(t, e, "7", state)
			for range 2 {
				if err := e.engine.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			got, types := storedTask(t, e, task.Key)
			if got.State != state || !slices.Equal(got.Flags, []model.TaskFlag{model.TaskFlagHold}) {
				t.Fatalf("task = %s %v, want %s [hold]", got.State, got.Flags, state)
			}
			if want := []string{"intake", "flag"}; !slices.Equal(types, want) {
				t.Errorf("events = %v, want %v", types, want)
			}
			if w := e.rec.eventStrings(); len(w) != 0 {
				t.Errorf("intent and write calls = %v, want none", w)
			}
			l := logs.String()
			if !strings.Contains(l, "task closed by a human; left the conveyor") || !strings.Contains(l, string(task.Key)) {
				t.Errorf("logs do not name the closed task:\n%s", l)
			}
		})
	}
}

func TestTick_ClosedTaskLeftAlone(t *testing.T) {
	cases := []struct {
		name  string
		state model.TaskState
		flags []model.TaskFlag
	}{
		{"done", model.TaskStateDone, nil},
		{"needs-owner", model.TaskStateMerge, []model.TaskFlag{model.TaskFlagNeedsOwner}},
		{"hold", model.TaskStateReview, []model.TaskFlag{model.TaskFlagHold}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, _ := closedEnv(t, nil)
			task := closedTask(t, e, "7", c.state, c.flags...)
			if err := e.engine.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, types := storedTask(t, e, task.Key)
			if got.State != c.state || !slices.Equal(got.Flags, c.flags) {
				t.Fatalf("task = %s %v, want %s %v unchanged", got.State, got.Flags, c.state, c.flags)
			}
			if !slices.Equal(types, []string{"intake"}) {
				t.Errorf("events = %v, want [intake]", types)
			}
		})
	}
}

func TestTick_ClosedTaskWithPendingIntentLeftAlone(t *testing.T) {
	e, _ := closedEnv(t, nil)
	task := closedTask(t, e, "7", model.TaskStateMerge)
	in := model.Intent{Key: task.Key, ID: "closed-intent", Operation: model.IntentOperationMerge,
		Status: model.IntentStatusPending, Marker: daemon.Marker(task.Key), HeadSHA: strings.Repeat("a", 40),
		CreatedAt: e.clock.Now()}
	if err := e.store.CreateIntent(t.Context(), in); err != nil {
		t.Fatalf("CreateIntent: %v", err)
	}
	if err := e.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, types := storedTask(t, e, task.Key)
	if got.State != model.TaskStateMerge || len(got.Flags) != 0 {
		t.Fatalf("task = %s %v, want merge without flags", got.State, got.Flags)
	}
	if !slices.Equal(types, []string{"intake"}) {
		t.Errorf("events = %v, want [intake]", types)
	}
}

func TestTick_ListedTaskStaysOnConveyor(t *testing.T) {
	e, logs := closedEnv(t, nil)
	e.addInbox(t)
	for range 2 {
		if err := e.engine.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	e.key = e.candidateKey(t)
	got, _ := storedTask(t, e, e.key)
	if got.State != model.TaskStatePlanning || len(got.Flags) != 0 {
		t.Fatalf("task = %s %v, want planning without flags", got.State, got.Flags)
	}
	if strings.Contains(logs.String(), "task closed by a human") {
		t.Errorf("a listed task left the conveyor:\n%s", logs.String())
	}
}

// listTasksFaultStore fails ListTasks.
type listTasksFaultStore struct{ daemon.Store }

var errListTasks = errors.New("list tasks fault")

func (listTasksFaultStore) ListTasks(context.Context) ([]model.Task, error) { return nil, errListTasks }

func TestTick_ClosedTaskListErrorFailsTick(t *testing.T) {
	e, _ := closedEnv(t, func(_ *daemon.Settings, d *daemon.Deps) {
		d.Store = listTasksFaultStore{Store: d.Store}
	})
	task := closedTask(t, e, "7", model.TaskStateMerge)
	if err := e.engine.Tick(t.Context()); !errors.Is(err, errListTasks) {
		t.Fatalf("tick error = %v, want %v", err, errListTasks)
	}
	got, _ := storedTask(t, e, task.Key)
	if len(got.Flags) != 0 {
		t.Errorf("flags = %v, want none", got.Flags)
	}
}
