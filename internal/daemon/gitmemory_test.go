package daemon_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
	"github.com/syllik/deep-dark-factory/internal/daemon"
)

// Arguments of the git calls that the tests let run out of memory.
const (
	callBinaryDiff = "diff --binary"
	callNumstat    = "diff-tree -r -z --numstat"
)

// memoryGit is a git that passes every call to the host git, except the one
// chosen with exhaust.
type memoryGit struct {
	runner *git.Runner
	call   string // file with the arguments of the failing call
}

func newMemoryGit(t *testing.T) *memoryGit {
	t.Helper()
	dir := t.TempDir()
	m := &memoryGit{call: filepath.Join(dir, "call")}
	script := "#!/bin/sh\nif [ -e '" + m.call + "' ]; then case \" $* \" in *\" $(cat '" + m.call + "') \"*)\n" +
		"echo 'fatal: Out of memory, malloc failed' >&2; exit 128;; esac; fi\nexec '" + engGitPath(t) + "' \"$@\"\n"
	p := filepath.Join(dir, "git")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var err error
	if m.runner, err = git.NewRunner(t.Context(), p, filepath.Join(dir, "state")); err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return m
}

// use makes the engine, not the Publisher and the forge, run this git.
func (m *memoryGit) use(_ *daemon.Settings, d *daemon.Deps) { d.Git = m.runner }

// exhaust lets every later git call with the arguments call run out of memory.
func (m *memoryGit) exhaust(t *testing.T, call string) {
	t.Helper()
	if err := os.WriteFile(m.call, []byte(call), 0o600); err != nil {
		t.Fatal(err)
	}
}

func wantNeedsOwner(t *testing.T, task model.Task, state model.TaskState) {
	t.Helper()
	if task.State != state || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) || task.HitStop {
		t.Errorf("task = %s %v hitStop %v, want %s with needs-owner", task.State, task.Flags, task.HitStop, state)
	}
}

func TestTick_MergeGitOutOfMemory(t *testing.T) {
	for _, call := range []string{callBinaryDiff, callNumstat} {
		t.Run(call, func(t *testing.T) {
			m, logs := newMemoryGit(t), &syncBuffer{}
			e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
				mergeIntegration(s, d)
				withLogs(logs)(s, d)
				m.use(s, d)
			})
			e.addInbox(t)
			e.scriptToMerge()
			before := mainTip(t, e)
			task := e.tickUntil(t, 15, model.TaskStateMerge)
			m.exhaust(t, call)
			for range 3 {
				mustTick(t, e.engine)
				wantNeedsOwner(t, getTask(t, e, task.Key), model.TaskStateMerge)
			}
			checkUnmerged(t, e, before)
			if n := strings.Count(logs.String(), "git ran out of memory on the change"); n != 1 {
				t.Errorf("logs name the reason %d times, want 1:\n%s", n, logs.String())
			}
		})
	}
}

func TestTick_PublishGitOutOfMemory(t *testing.T) {
	m, logs := newMemoryGit(t), &syncBuffer{}
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		withLogs(logs)(s, d)
		m.use(s, d)
	})
	e.addInbox(t)
	e.scriptHappyPath()
	m.exhaust(t, callBinaryDiff)
	if err := tickUntilErr(t, e, 8); !strings.Contains(err.Error(), git.ErrMemoryLimit.Error()) {
		t.Fatalf("tick err = %v, want %v", err, git.ErrMemoryLimit)
	}
	key := e.candidateKey(t)
	wantNeedsOwner(t, getTask(t, e, key), model.TaskStatePublishing)
	if !strings.Contains(logs.String(), `reason="publish failed"`) {
		t.Errorf("logs do not flag the task with reason \"publish failed\":\n%s", logs.String())
	}
	runs, writes := len(e.agent.Calls()), len(e.rec.eventStrings())
	for range 3 {
		mustTick(t, e.engine)
	}
	wantNeedsOwner(t, getTask(t, e, key), model.TaskStatePublishing)
	if n := len(e.agent.Calls()); n != runs {
		t.Errorf("agent runs after the failure = %d, want none", n-runs)
	}
	if got := e.rec.eventStrings(); len(got) != writes {
		t.Errorf("intent and write calls after the failure = %v, want none", got[writes:])
	}
}

func TestTick_RevertGitOutOfMemory(t *testing.T) {
	t.Run("exactness check", func(t *testing.T) {
		m := newMemoryGit(t)
		s := newRevertStepEnv(t, m.use)
		s.green()
		m.exhaust(t, callBinaryDiff)
		s.next(t)
		s.wantLeft(t, false)
		s.wantR1Runs(t, 0)
		s.wantMergeIntents(t, 0)
	})
	t.Run("merge gate", func(t *testing.T) {
		m := newMemoryGit(t)
		s := newRevertStepEnv(t, m.use)
		s.reviewed(t)
		m.exhaust(t, callNumstat)
		s.next(t)
		s.wantLeft(t, false)
		s.wantR1Runs(t, 1)
		s.wantMergeIntents(t, 0)
	})
}
