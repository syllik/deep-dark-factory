package e2e

import (
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// The TestHelpers_* tests check the shared helpers themselves against a
// real env, so the end-to-end tests can rely on them.

// TestHelpers_EnvOptions: withProject and withProjects change the config the
// daemon opens with.
func TestHelpers_EnvOptions(t *testing.T) {
	t.Run("project", func(t *testing.T) {
		e := newEnv(t, "merge-integration", "merge-integration",
			withProject("maxAutoChildren: 2", "maxAutoChildren: 3"))
		e.addInbox(t)
		e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(3)})
		e.tickUntilTask(t, "three children", func(task model.Task) bool {
			return len(task.Children) == 3 && task.Children[2].Key != ""
		})
		if n := e.forgeTaskCount(t); n != 4 {
			t.Errorf("forge-local task records = %d, want parent + 3", n)
		}
	})
	t.Run("projects", func(t *testing.T) {
		e := newEnv(t, "merge-integration", "merge-integration",
			withProjects("maxRunsPerTask: 12", "maxRunsPerTask: 1"))
		e.addInbox(t)
		e.script()
		e.tickUntilNeedsOwner(t)
		if n := len(e.executorRuns(t, model.RunPurposeInitial)); n != 0 {
			t.Errorf("executor runs = %d, want none past maxRunsPerTask 1", n)
		}
	})
}

// TestHelpers_ReopenKeepsTask: a daemon closed and reopened on the same
// directories keeps its stored task and carries it on to the merge.
func TestHelpers_ReopenKeepsTask(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	before := e.tickUntil(t, model.TaskStateCI)
	e.reopen(t)
	if task, found := e.task(t); !found || task.State != before.State {
		t.Fatalf("task after reopen = %+v found %v, want %s", task, found, before.State)
	}
	e.tickUntil(t, model.TaskStateDone)
	if tip := e.integrationTip(t); tip == e.seed {
		t.Errorf("integration tip is still the seed, want a merge")
	}
}

// TestHelpers_ForgeRecordsAndPushes: the record editors change what a
// reopened forge-local reads, and pushCommit moves the remote branches.
func TestHelpers_ForgeRecordsAndPushes(t *testing.T) {
	e := newEnv(t, "propose", "merge-integration")
	e.addInbox(t)
	e.script()
	e.tickUntil(t, model.TaskStateMerge)
	c := e.change(t)

	e.editChange(t, c.ID, func(m map[string]any) { m["draft"] = true })
	e.editForgeTask(t, 1, func(m map[string]any) { m["title"] = "Edited title" })
	e.editCheckAttempt(t, c.HeadSHA, 1, func(m map[string]any) { m["status"] = "failed" })
	at := e.clock.Now()
	e.writeAnswer(t, 1, "answer-1", "Go ahead.", at)

	f := e.reopenForge(t)
	ctx := t.Context()
	if info, found, err := f.FindChangeByTaskKey(ctx, e.key); err != nil || !found || !info.Draft {
		t.Errorf("forge change = %+v found %v err %v, want draft", info, found, err)
	}
	cands, err := f.ListCandidateTasks(ctx)
	if err != nil || len(cands) != 1 || cands[0].Title != "Edited title" {
		t.Fatalf("candidates = %+v, %v; want the edited title", cands, err)
	}
	if cs, err := f.ReadChecks(ctx, c.HeadSHA); err != nil || len(cs) != 1 || !cs[0].Completed || cs[0].Passed {
		t.Errorf("checks = %+v, %v; want completed and failed", cs, err)
	}
	as, err := f.ReadAnswers(ctx, cands[0].Source)
	if err != nil || len(as) != 1 || as[0].ID != "answer-1" || as[0].Body != "Go ahead." ||
		as[0].Author.ID != "local-operator" || !as[0].At.Equal(at) {
		t.Errorf("answers = %+v, %v; want the operator's answer-1", as, err)
	}

	if head := e.pushCommit(t, c.Branch, "human.txt", "change\n"); runGit(t, e.git, e.bare, "rev-parse", "refs/heads/"+c.Branch) != head {
		t.Errorf("change branch %s tip is not the pushed %s", c.Branch, head)
	}
	main := e.pushCommit(t, branch, "base.txt", "base 2\n")
	if tip := e.integrationTip(t); tip != main {
		t.Errorf("integration tip = %s, want the pushed %s", tip, main)
	}
	if got := runGit(t, e.git, e.bare, "show", main+":base.txt"); got != "base 2" {
		t.Errorf("base.txt = %q", got)
	}
}

// TestHelpers_AgentHooks: the hook agent returns raw invalid results, moves
// the clock during a run and plants files in an Executor patch.
func TestHelpers_AgentHooks(t *testing.T) {
	t.Run("raw invalid result", func(t *testing.T) {
		e := newEnv(t, "merge-integration", "merge-integration")
		e.addInbox(t)
		e.hooks.on(model.RolePlanner, agentHook{Raw: []byte(`{"verdict":"READY"}`)}, agentHook{Raw: []byte(`not json`)})
		e.tickUntilNeedsOwner(t)
		runs, err := e.obs.ListRuns(t.Context(), e.key)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 2 || runs[0].Role != model.RolePlanner || runs[1].Attempt != 2 {
			t.Errorf("runs = %+v, want the planner run and its retry", runs)
		}
		if n := len(e.callsOf(model.RolePlanner)); n != 0 {
			t.Errorf("fake agent planner calls = %d, want 0", n)
		}
	})
	t.Run("advance and plant", func(t *testing.T) {
		e := newEnv(t, "propose", "merge-integration")
		e.addInbox(t)
		e.script()
		e.hooks.on(model.RolePlanner, agentHook{Advance: time.Minute})
		e.hooks.on(model.RoleExecutor, agentHook{Plant: []fakes.FileEdit{{Path: "planted.txt", Content: []byte("planted\n")}}})
		e.tickUntil(t, model.TaskStateMerge)
		runs, err := e.obs.ListRuns(t.Context(), e.key)
		if err != nil {
			t.Fatal(err)
		}
		if r := runs[0]; r.Role != model.RolePlanner || r.FinishedAt == nil || r.FinishedAt.Sub(r.StartedAt) < time.Minute {
			t.Errorf("planner run = %+v, want it to last at least a minute", r)
		}
		head := e.change(t).HeadSHA
		if got := runGit(t, e.git, e.bare, "show", head+":planted.txt"); got != "planted" {
			t.Errorf("planted.txt on the change head = %q", got)
		}
		if got := runGit(t, e.git, e.bare, "show", head+":hello.txt"); got != "hello" {
			t.Errorf("hello.txt on the change head = %q", got)
		}
	})
}

// TestHelpers_ClockTrapRunsHook: the clock trap runs its hook once, on the
// chosen Now call, and that call already reads the time the hook set.
func TestHelpers_ClockTrapRunsHook(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()
	start := e.clock.Now()
	fired := 0
	e.trap.trap(1, func() {
		fired++
		if err := e.clock.Advance(time.Hour); err != nil {
			t.Error(err)
		}
	})
	e.tick(t)
	e.tick(t)
	if fired != 1 {
		t.Errorf("hook fired %d times, want once", fired)
	}
	task, found := e.task(t)
	if !found {
		t.Fatal("task not in the store")
	}
	if want := start.Add(time.Hour); task.CreatedAt.Before(want) {
		t.Errorf("task created at %s, want at or after the trapped %s", task.CreatedAt, want)
	}
}
