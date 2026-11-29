package e2e

import (
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// TestE2E_IntakeToMergeAtMergeIntegration: an inbox task on forge-local
// goes from intake through planning, execution, publishing, CI and review
// to a merge into the integration branch and a closed forge task, with the
// project and the operator both at autonomy merge-integration.
func TestE2E_IntakeToMergeAtMergeIntegration(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.script()

	task := e.tickUntil(t, model.TaskStateDone)
	if len(task.Flags) != 0 || task.HitStop {
		t.Errorf("task flags %v hitStop %v, want none", task.Flags, task.HitStop)
	}

	tip := e.integrationTip(t)
	if tip == e.seed {
		t.Fatalf("integration tip is still the seed %s, want a merge", e.seed)
	}
	if got := runGit(t, e.git, e.bare, "show", tip+":hello.txt"); got != "hello" {
		t.Errorf("hello.txt on the integration tip = %q, want %q", got, "hello")
	}
	if parent := runGit(t, e.git, e.bare, "rev-parse", tip+"^1"); parent != e.seed {
		t.Errorf("integration tip first parent = %s, want seed %s", parent, e.seed)
	}
	changes, err := e.obs.ListChanges(t.Context(), e.key)
	if err != nil || len(changes) != 1 {
		t.Fatalf("stored changes = %v, %v; want one", changes, err)
	}
	if c := changes[0]; c.MergeSHA != tip || c.Open {
		t.Errorf("stored change merge sha %q open %v, want merged at %s", c.MergeSHA, c.Open, tip)
	}

	f := e.reopenForge(t)
	if cands, err := f.ListCandidateTasks(t.Context()); err != nil || len(cands) != 0 {
		t.Errorf("forge candidates = %v, %v; want none (task closed)", cands, err)
	}
	if info, found, err := f.FindChangeByTaskKey(t.Context(), e.key); err != nil || !found || info.Open {
		t.Errorf("forge change = %+v found %v err %v, want found and closed", info, found, err)
	}
}

// TestE2E_ProposeStopsAtReadyChange: at autonomy propose the same task runs
// to a reviewed, ready change and stops in merge: the forge change stays
// open and the integration branch is not touched.
func TestE2E_ProposeStopsAtReadyChange(t *testing.T) {
	e := newEnv(t, "propose", "merge-integration")
	e.addInbox(t)
	e.script()

	e.tickUntil(t, model.TaskStateMerge)
	for range 2 {
		e.tick(t)
	}
	task, found := e.task(t)
	if !found {
		t.Fatal("task not in the store")
	}
	if task.State != model.TaskStateMerge || len(task.Flags) != 0 || task.HitStop {
		t.Errorf("task = %s %v hitStop %v, want merge without flags", task.State, task.Flags, task.HitStop)
	}
	if tip := e.integrationTip(t); tip != e.seed {
		t.Errorf("integration tip = %s, want the seed %s unchanged", tip, e.seed)
	}

	f := e.reopenForge(t)
	info, found, err := f.FindChangeByTaskKey(t.Context(), e.key)
	if err != nil || !found || !info.Open {
		t.Errorf("forge change = %+v found %v err %v, want open", info, found, err)
	}
	if cands, err := f.ListCandidateTasks(t.Context()); err != nil || len(cands) != 1 {
		t.Errorf("forge candidates = %v, %v; want the one open task", cands, err)
	}
}
