package e2e

import (
	"fmt"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// storedTaskCount counts the tasks in the observer store.
func (e *env) storedTaskCount(t *testing.T) int {
	t.Helper()
	tasks, err := e.obs.ListTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return len(tasks)
}

// TestE2E_DecomposeWithinMaxAutoChildrenCreatesChildren: a Planner
// DECOMPOSE into two children, at the project's maxAutoChildren of 2,
// creates both children as daemon-made forge-local task records carrying a
// task-key marker and stores them ready under the parent; later ticks
// create no further child. The children have no scripted runs, so the test
// stops asserting on them once they are created.
func TestE2E_DecomposeWithinMaxAutoChildrenCreatesChildren(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(2)})

	parent := e.tickUntilTask(t, "two created children", func(task model.Task) bool {
		return len(task.Children) == 2 && task.Children[0].Key != "" && task.Children[1].Key != ""
	})
	if parent.State != model.TaskStatePlanning || len(parent.Flags) != 0 {
		t.Errorf("parent = %s %v, want planning without flags", parent.State, parent.Flags)
	}
	for i, c := range parent.Children {
		n := i + 2 // the inbox task is forge-local task 1
		want := forgeTaskKey(t, n)
		if c.Key != want {
			t.Errorf("parent child %d key = %s, want forge-local task %d's %s", i+1, c.Key, n, want)
		}
		child, found := e.taskOf(t, want)
		if !found {
			t.Fatalf("child %d (forge-local task %d) not in the store", i+1, n)
		}
		if child.State != model.TaskStateReady || child.ParentKey != e.key ||
			child.Title != fmt.Sprintf("Child %d", i+1) || child.Spec != fmt.Sprintf("Do part %d.", i+1) {
			t.Errorf("child %d = %s parent %s title %q spec %q, want ready under %s with the plan's title and spec",
				i+1, child.State, child.ParentKey, child.Title, child.Spec, e.key)
		}
		rec, found := e.forgeTaskFile(t, n)
		if !found {
			t.Fatalf("forge-local tasks/%d.json missing", n)
		}
		if rec.CreatedBy != "ddf-daemon" || !strings.HasPrefix(rec.Marker, "ddf:task-key=") ||
			rec.Kind != "task" || rec.State != "open" || rec.Title != fmt.Sprintf("Child %d", i+1) {
			t.Errorf("tasks/%d.json = %+v, want an open daemon-made task with a task-key marker", n, rec)
		}
	}

	for range 3 {
		e.tick(t)
	}
	if n := e.forgeTaskCount(t); n != 3 {
		t.Errorf("forge-local task records = %d, want parent + 2", n)
	}
	if n := e.storedTaskCount(t); n != 3 {
		t.Errorf("stored tasks = %d, want parent + 2", n)
	}
	if p, _ := e.task(t); len(p.Children) != 2 {
		t.Errorf("parent children = %+v, want 2", p.Children)
	}
}

// TestE2E_DecomposeAboveMaxAutoChildrenNeedsOwner: a DECOMPOSE into three
// children exceeds maxAutoChildren 2, so the parent needs its owner and no
// child is created on the forge or in the store.
func TestE2E_DecomposeAboveMaxAutoChildrenNeedsOwner(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(3)})

	parent := e.tickUntilNeedsOwner(t)
	if parent.State != model.TaskStatePlanning || len(parent.Children) != 0 {
		t.Errorf("parent = %s children %+v, want planning without children", parent.State, parent.Children)
	}
	if !strings.Contains(e.logs.String(), "exceeds maxAutoChildren 2") {
		t.Errorf("logs do not name the bound:\n%s", e.logs.String())
	}
	for range 2 {
		e.tick(t)
	}
	if _, found := e.forgeTaskFile(t, 2); found {
		t.Error("forge-local tasks/2.json exists, want no child")
	}
	if n := e.forgeTaskCount(t); n != 1 {
		t.Errorf("forge-local task records = %d, want the parent only", n)
	}
	if n := e.storedTaskCount(t); n != 1 {
		t.Errorf("stored tasks = %d, want the parent only", n)
	}
}
