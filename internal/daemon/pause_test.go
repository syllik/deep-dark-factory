package daemon_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

func TestEngine_PauseSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	e := newEngEnv(t, ports.WriteModeLive, nil) // propose: the task stops in merge
	e.addInbox(t)
	e.scriptToMerge()
	inMerge := e.tickUntil(t, 15, model.TaskStateMerge)

	// A second forge task, stored in ready.
	addInboxFile(t, e, "0002-world.task.md", "# Add world\n\nPlease add world.txt.\n")
	if _, err := e.forge.Ingest(ctx, ports.WriteModeLive); err != nil {
		t.Fatal(err)
	}
	cands, err := e.forge.ListCandidateTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ready model.Task
	for _, c := range cands {
		key, err := model.NewTaskKey(c.Source)
		if err != nil {
			t.Fatal(err)
		}
		if key == inMerge.Key {
			continue
		}
		now := e.clock.Now()
		ready = model.Task{Key: key, Forge: c.Source.Forge, Repository: c.Source.Repository, SourceKind: c.Source.SourceKind,
			SourceID: c.Source.SourceID, Kind: model.TaskKindTask, State: model.TaskStateReady, Priority: model.PriorityNormal,
			Title: c.Title, Body: c.Body, CreatedAt: now, UpdatedAt: now}
		if err := e.store.CreateTask(ctx, ready, model.Event{Key: key, Type: "intake", At: now}); err != nil {
			t.Fatal(err)
		}
	}
	if ready.Key == "" {
		t.Fatal("second task not listed")
	}

	for range 2 {
		if err := e.engine.Pause(ctx, "owner pause in test"); err != nil {
			t.Fatalf("Pause: %v", err)
		}
	}
	if p := pauseSet(t, e); !slices.Equal(p, []model.PauseReason{model.PauseReasonOwner}) {
		t.Errorf("pause set = %v, want [owner]", p)
	}
	if evs := globalEvents(t, e, "pause-owner"); len(evs) != 1 {
		t.Errorf("pause-owner events = %d, want 1", len(evs))
	}

	e.reopenStore(t)
	logs := &syncBuffer{}
	eng := e.newEngine(t, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		d.Lock = fakes.NewLock()
		withLogs(logs)(s, d)
	})
	recoverOK(t, eng)
	if !strings.Contains(logs.String(), "engine starts paused") {
		t.Error("Recover did not log a paused start")
	}
	addInboxFile(t, e, "0003-more.task.md", "# More\n\nPlease add more.\n")
	calls, states := len(e.rec.eventStrings()), len(e.rec.states)
	for range 2 {
		mustTick(t, eng)
	}
	if got := e.rec.eventStrings(); len(got) != calls {
		t.Errorf("paused tick calls = %v, want none", got[calls:])
	}
	if len(e.rec.states) != states {
		t.Errorf("paused ticks changed task states: %v", e.rec.states[states:])
	}
	if n := countCreates(e, model.IntentOperationMerge); n != 0 {
		t.Errorf("merge intents = %d, want 0", n)
	}
	if got := getTask(t, e, inMerge.Key); got.State != model.TaskStateMerge {
		t.Errorf("task in merge is %s", got.State)
	}
	if got := getTask(t, e, ready.Key); got.State != model.TaskStateReady {
		t.Errorf("ready task is %s, want ready (not admitted)", got.State)
	}
	if tasks, err := e.store.ListTasks(ctx); err != nil || len(tasks) != 2 {
		t.Errorf("tasks = %d, %v; want 2 (no intake while paused)", len(tasks), err)
	}
}

func TestEngine_ResumeClearsEveryReason(t *testing.T) {
	ctx := t.Context()
	e := newEngEnv(t, ports.WriteModeLive, nil)
	if err := e.engine.Pause(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SetPauseReason(ctx, model.PauseReasonRevertRed, "test", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.addInbox(t)
	mustTick(t, e.engine)
	if tasks, err := e.store.ListTasks(ctx); err != nil || len(tasks) != 0 {
		t.Fatalf("tasks while paused = %d, %v; want 0", len(tasks), err)
	}

	got, err := e.engine.Resume(ctx)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if !slices.Equal(got, []model.PauseReason{model.PauseReasonOwner, model.PauseReasonRevertRed}) {
		t.Errorf("Resume = %v, want [owner revert-red]", got)
	}
	if p := pauseSet(t, e); len(p) != 0 {
		t.Errorf("pause set = %v, want empty", p)
	}
	if evs := globalEvents(t, e, "resume"); len(evs) != 1 {
		t.Errorf("resume events = %d, want 1", len(evs))
	}
	mustTick(t, e.engine)
	if tasks, err := e.store.ListTasks(ctx); err != nil || len(tasks) != 1 {
		t.Errorf("tasks after resume = %d, %v; want 1", len(tasks), err)
	}

	all, err := e.store.ListEvents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := e.engine.Resume(ctx); err != nil || got != nil {
		t.Errorf("Resume on an empty set = %v, %v; want nil, nil", got, err)
	}
	if after, err := e.store.ListEvents(ctx, ""); err != nil || len(after) != len(all) {
		t.Errorf("global events = %d, %v; want %d", len(after), err, len(all))
	}
}

// gatePauseStore returns the stored pause set to the first `from` pause
// reads after arm and [owner] (or err when set) to the later ones.
type gatePauseStore struct {
	daemon.Store
	mu    sync.Mutex
	calls int
	from  int
	err   error
}

func (s *gatePauseStore) arm(from int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls, s.from, s.err = 0, from, err
}

func (s *gatePauseStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *gatePauseStore) ListPauseReasons(ctx context.Context) ([]store.PauseReason, error) {
	s.mu.Lock()
	s.calls++
	late := s.from > 0 && s.calls > s.from
	err := s.err
	s.mu.Unlock()
	if !late {
		return s.Store.ListPauseReasons(ctx)
	}
	if err != nil {
		return nil, err
	}
	return []store.PauseReason{{Reason: model.PauseReasonOwner}}, nil
}

func TestTick_MergeGateReadsPauseAtGateTime(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"pause set mid-tick", nil},
		{"pause read error", errors.New("injected pause read fault")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gs *gatePauseStore
			e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
				mergeIntegration(s, d)
				gs = &gatePauseStore{Store: d.Store}
				d.Store = gs
			})
			e.addInbox(t)
			e.scriptToMerge()
			task := e.tickUntil(t, 15, model.TaskStateMerge)

			// The tick reads the pause twice; the third read is the gate's.
			gs.arm(2, tc.err)
			mustTick(t, e.engine)
			if n := gs.count(); n != 3 {
				t.Errorf("pause reads = %d, want 3", n)
			}
			if n := countCreates(e, model.IntentOperationMerge); n != 0 {
				t.Errorf("merge intents = %d, want 0", n)
			}
			if got := getTask(t, e, task.Key); got.State != model.TaskStateMerge || len(got.Flags) != 0 {
				t.Errorf("task = %s %v, want merge without flags", got.State, got.Flags)
			}

			// Control: with the pause gone the same task merges.
			gs.arm(0, nil)
			mustTick(t, e.engine)
			if n := countCreates(e, model.IntentOperationMerge); n != 1 {
				t.Errorf("merge intents after the pause = %d, want 1", n)
			}
		})
	}
}
