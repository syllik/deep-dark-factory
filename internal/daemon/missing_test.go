package daemon_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
)

const reasonNotOnForge = "stored change not found on the forge"

// missingForge answers every change read by mode: "gone" is not found,
// "other" another change of the task and "error" a failed read.
type missingForge struct {
	ports.Forge
	mu   sync.Mutex
	mode string
}

func (f *missingForge) set(mode string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mode = mode
}

func (f *missingForge) FindChangeByTaskKey(ctx context.Context, key model.TaskKey) (ports.ChangeInfo, bool, error) {
	info, found, err := f.Forge.FindChangeByTaskKey(ctx, key)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.mode {
	case "gone":
		return ports.ChangeInfo{}, false, nil
	case "other":
		info.ID = "other-change"
	case "error":
		return ports.ChangeInfo{}, false, errors.New("injected change read fault")
	}
	return info, found, err
}

// missingEnv is an engine that may merge, with its task in state.
type missingEnv struct {
	*engEnv
	mf    *missingForge
	cs    *changesStore
	logs  *syncBuffer
	state model.TaskState
}

func newMissingEnv(t *testing.T, state model.TaskState) *missingEnv {
	t.Helper()
	m := &missingEnv{logs: &syncBuffer{}, state: state}
	m.engEnv = newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		mergeIntegration(s, d)
		withLogs(m.logs)(s, d)
		if state == model.TaskStateFixing {
			d.Forge = newFailChecksForge(d.Forge, 1)
		}
		m.mf = &missingForge{Forge: d.Forge}
		d.Forge = m.mf
		m.cs = &changesStore{Store: d.Store}
		d.Store = m.cs
	})
	m.addInbox(t)
	m.scriptToMerge()
	m.tickUntil(t, 15, state)
	return m
}

func (m *missingEnv) atCIWait(t *testing.T) {
	t.Helper()
	m.clock.Set(storedChange(t, m.engEnv, m.key).CISince.Add(m.settings.Limits.CIWait))
}

// wantUntouched ticks and checks that the task got no flag, no event and no
// intent or write.
func (m *missingEnv) wantUntouched(t *testing.T) {
	t.Helper()
	events, writes := eventCount(t, m.engEnv, m.key), len(m.rec.eventStrings())
	if task := tickOnce(t, m.engEnv); task.State != m.state || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want %s without flags; logs:\n%s", task.State, task.Flags, m.state, m.logs.String())
	}
	if n := eventCount(t, m.engEnv, m.key); n != events {
		t.Errorf("events = %d, want %d", n, events)
	}
	if got := m.rec.eventStrings(); len(got) != writes {
		t.Errorf("intent and write calls = %v, want none", got[writes:])
	}
}

// wantFlagged ticks and checks that the task is flagged once, for reason, and
// that later ticks add nothing.
func (m *missingEnv) wantFlagged(t *testing.T, reason string) {
	t.Helper()
	events, writes := eventCount(t, m.engEnv, m.key), len(m.rec.eventStrings())
	for range 3 {
		wantOwner(t, tickOnce(t, m.engEnv), m.state)
		if n := eventCount(t, m.engEnv, m.key); n != events+1 {
			t.Errorf("events = %d, want %d", n, events+1)
		}
	}
	if got := m.rec.eventStrings(); len(got) != writes {
		t.Errorf("intent and write calls = %v, want none", got[writes:])
	}
	logs := m.logs.String()
	if n := strings.Count(logs, "task flagged"); n != 1 || !strings.Contains(logs, `reason="`+reason+`"`) {
		t.Errorf("flag lines = %d, want one with reason %q; logs:\n%s", n, reason, logs)
	}
}

func TestTick_ChangeMissingOnForge(t *testing.T) {
	for _, state := range []model.TaskState{model.TaskStateCI, model.TaskStateReview, model.TaskStateFixing, model.TaskStateMerge} {
		for _, mode := range []string{"gone", "other"} {
			t.Run(string(state)+" "+mode, func(t *testing.T) {
				t.Parallel()
				m := newMissingEnv(t, state)
				m.mf.set(mode)
				m.wantUntouched(t)
				m.atCIWait(t)
				m.wantUntouched(t)
				if err := m.clock.Advance(1); err != nil {
					t.Fatal(err)
				}
				m.wantFlagged(t, reasonNotOnForge)
			})
		}
		t.Run(string(state)+" read error", func(t *testing.T) {
			t.Parallel()
			m := newMissingEnv(t, state)
			m.atCIWait(t)
			if err := m.clock.Advance(1); err != nil {
				t.Fatal(err)
			}
			m.mf.set("error")
			// The merge gate refuses a failed read; the other steps end the tick.
			if err := m.engine.Tick(t.Context()); (err == nil) != (state == model.TaskStateMerge) {
				t.Errorf("tick error = %v", err)
			}
			if task := getTask(t, m.engEnv, m.key); task.State != state || len(task.Flags) != 0 {
				t.Errorf("task = %s %v, want %s without flags", task.State, task.Flags, state)
			}
		})
	}
	t.Run("no ci wait start", func(t *testing.T) {
		m := newMissingEnv(t, model.TaskStateReview)
		c := storedChange(t, m.engEnv, m.key)
		c.CISince = nil
		if err := m.store.UpdateChange(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		m.mf.set("gone")
		m.wantFlagged(t, reasonNotOnForge)
	})
}

func TestTick_ChangeFoundAgain(t *testing.T) {
	m := newMissingEnv(t, model.TaskStateCI)
	for _, state := range []model.TaskState{model.TaskStateCI, model.TaskStateReview, model.TaskStateMerge} {
		if m.state != state {
			m.state = state
			m.tickUntil(t, 3, state)
		}
		m.mf.set("gone")
		m.wantUntouched(t)
		m.mf.set("")
	}
	m.tickUntil(t, 2, model.TaskStateDone)
	if strings.Contains(m.logs.String(), "task flagged") {
		t.Errorf("the task was flagged:\n%s", m.logs.String())
	}
}

func TestTick_ChangeMissingInStore(t *testing.T) {
	for _, state := range []model.TaskState{model.TaskStateCI, model.TaskStateReview, model.TaskStateFixing, model.TaskStateMerge} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			m := newMissingEnv(t, state)
			m.cs.key = m.key
			m.cs.change = func([]model.Change) ([]model.Change, error) { return nil, nil }
			m.wantFlagged(t, "task in "+string(state)+" has no stored change")
		})
	}
}
