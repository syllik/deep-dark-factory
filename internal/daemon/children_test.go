package daemon_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/adapters/forge/local"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// plannerDecompose is a DECOMPOSE result with n children c1..cn.
func plannerDecompose(n int) []byte {
	var cs []string
	for i := 1; i <= n; i++ {
		cs = append(cs, fmt.Sprintf(`{"title":"Child %d","spec":"Do part %d."}`, i, i))
	}
	return []byte(`{"schema":"ddf.planner.result/v1","verdict":"DECOMPOSE","children":[` + strings.Join(cs, ",") + `]}`)
}

// failChildStore fails the first CreateTask of a child task once, after
// the forge created the child, as a daemon that crashed before storing it.
type failChildStore struct {
	daemon.Store
	mu    *sync.Mutex
	fired *bool
}

func (s failChildStore) CreateTask(ctx context.Context, t model.Task, ev model.Event) error {
	s.mu.Lock()
	fire := t.ParentKey != "" && !*s.fired
	if fire {
		*s.fired = true
	}
	s.mu.Unlock()
	if fire {
		return errors.New("injected child store failure")
	}
	return s.Store.CreateTask(ctx, t, ev)
}

// tickEngine ticks eng n times and fails the test on any tick error.
func tickEngine(t *testing.T, eng *daemon.Engine, n int) {
	t.Helper()
	for i := range n {
		if err := eng.Tick(t.Context()); err != nil {
			t.Fatalf("tick %d: %v", i+1, err)
		}
	}
}

// parentKeyOf returns the key of the inbox candidate (the one forge-local
// numbers first).
func parentKeyOf(t *testing.T, e *engEnv) model.TaskKey {
	t.Helper()
	cands, err := e.forge.ListCandidateTasks(t.Context())
	if err != nil || len(cands) == 0 {
		t.Fatalf("candidates = %v, %v", cands, err)
	}
	key, err := model.NewTaskKey(cands[0].Source)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// createTaskIntents returns the create-task intents of key.
func createTaskIntents(t *testing.T, e *engEnv, key model.TaskKey) []model.Intent {
	t.Helper()
	ins, err := e.store.ListIntents(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Intent
	for _, in := range ins {
		if in.Operation == model.IntentOperationCreateTask {
			out = append(out, in)
		}
	}
	return out
}

// plannerCalls counts the Planner runs of the fake agent.
func plannerCalls(e *engEnv) int {
	n := 0
	for _, c := range e.agent.Calls() {
		if c.Role == model.RolePlanner {
			n++
		}
	}
	return n
}

// createTaskWrites counts the create-task forge writes.
func createTaskWrites(e *engEnv) int {
	n := 0
	for _, s := range e.rec.eventStrings() {
		if strings.HasPrefix(s, "write create-task") {
			n++
		}
	}
	return n
}

// checkChildren checks that parent is in planning without flags with n
// created children stored in ready under it, and that the forge lists the
// parent and the n children only.
func checkChildren(t *testing.T, e *engEnv, parentKey model.TaskKey, n int) model.Task {
	t.Helper()
	parent, err := e.store.GetTask(t.Context(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	if parent.State != model.TaskStatePlanning || len(parent.Flags) != 0 {
		t.Errorf("parent = %s %v, want planning without flags", parent.State, parent.Flags)
	}
	if len(parent.Children) != n {
		t.Fatalf("parent children = %+v, want %d", parent.Children, n)
	}
	cands, err := e.forge.ListCandidateTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != n+1 {
		t.Errorf("forge candidates = %d, want parent + %d", len(cands), n)
	}
	for i, c := range parent.Children {
		if c.Key == "" {
			t.Fatalf("child %d has no key", i+1)
		}
		child, err := e.store.GetTask(t.Context(), c.Key)
		if err != nil {
			t.Fatalf("child %d: %v", i+1, err)
		}
		if child.ParentKey != parentKey || child.Kind != model.TaskKindTask || child.Priority != parent.Priority ||
			child.Title != fmt.Sprintf("Child %d", i+1) || child.Spec != fmt.Sprintf("Do part %d.", i+1) {
			t.Errorf("child %d = %+v, want a task of the parent with the plan's title and spec", i+1, child)
		}
		if title, body := textOf(t, e, c.Key); child.Title != title || child.Body != body ||
			!strings.HasPrefix(body, child.Spec+"\n\nParent: ") {
			t.Errorf("child %d text = %q %q, want the text on the forge %q %q", i+1, child.Title, child.Body, title, body)
		}
	}
	tasks, err := e.store.ListTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != n+1 {
		t.Errorf("stored tasks = %d, want parent + %d", len(tasks), n)
	}
	return parent
}

// Children run no scripted Executor step: their runs end needs-owner,
// which leaves the parent's assertions untouched.
func TestTick_DecomposeCreatesChildren(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, nil)
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(2),
		Usage: ports.AgentUsage{ModelID: "fake-model", InputTokens: 7, OutputTokens: 3}})
	tickEngine(t, e.engine, 3)
	parentKey := parentKeyOf(t, e)
	parent := checkChildren(t, e, parentKey, 2)
	for _, c := range parent.Children {
		child, err := e.store.GetTask(t.Context(), c.Key)
		if err != nil {
			t.Fatal(err)
		}
		if child.State != model.TaskStateReady {
			t.Errorf("child state = %s, want ready", child.State)
		}
	}
	if len(e.rec.outside) != 0 {
		t.Errorf("writes outside an intent: %v", e.rec.outside)
	}
	ins := createTaskIntents(t, e, parentKey)
	if len(ins) != 2 {
		t.Fatalf("create-task intents = %d, want 2", len(ins))
	}
	for _, in := range ins {
		if in.Status != model.IntentStatusSucceeded || in.DryRun {
			t.Errorf("intent %s = %s dryRun=%v, want succeeded live", in.ID, in.Status, in.DryRun)
		}
	}
	events, err := e.store.ListEvents(t.Context(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, ev := range events {
		types = append(types, ev.Type)
	}
	if want := []string{"intake", "transition", "decompose", "child-created", "child-created"}; !slices.Equal(types, want) {
		t.Errorf("parent event types = %v, want %v", types, want)
	}
	if ev := events[2]; ev.Role != model.RolePlanner || ev.Model != "fake-model" || ev.Usage == nil || ev.Usage.InputTokens != 7 {
		t.Errorf("decompose event = %+v, want the planner run", ev)
	}

	// Idle: the parent creates nothing more and is never planned again.
	intents, writes := len(ins), createTaskWrites(e)
	tickEngine(t, e.engine, 3)
	if n := len(createTaskIntents(t, e, parentKey)); n != intents {
		t.Errorf("create-task intents after idle ticks = %d, want %d", n, intents)
	}
	if n := createTaskWrites(e); n != writes {
		t.Errorf("create-task writes after idle ticks = %d, want %d", n, writes)
	}
	if n := plannerCalls(e); n != 1 {
		t.Errorf("planner calls = %d, want 1", n)
	}
	for _, c := range e.agent.Calls() {
		if c.Key == parentKey && c.Role != model.RolePlanner {
			t.Errorf("agent run %s for the parent", c.Role)
		}
	}
	checkChildren(t, e, parentKey, 2)
}

func TestTick_DecomposeOverMaxNeedsOwner(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, nil)
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(4)})
	tickEngine(t, e.engine, 3)
	parentKey := e.candidateKey(t)
	parent, err := e.store.GetTask(t.Context(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(parent.Flags, model.TaskFlagNeedsOwner) || len(parent.Children) != 0 {
		t.Errorf("parent = %v children %+v, want needs-owner without a plan", parent.Flags, parent.Children)
	}
	if n := len(createTaskIntents(t, e, parentKey)); n != 0 {
		t.Errorf("create-task intents = %d, want 0", n)
	}
}

// probe 7: the forge created child 1 but storing it failed; a restarted
// engine finds the same forge object and finishes without duplicates.
func TestTick_DecomposeRestartNoDuplicates(t *testing.T) {
	fired := false
	e := newEngEnv(t, ports.WriteModeLive, func(_ *daemon.Settings, d *daemon.Deps) {
		d.Store = failChildStore{Store: d.Store, mu: &sync.Mutex{}, fired: &fired}
	})
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(2)})
	tickEngine(t, e.engine, 2)
	if err := e.engine.Tick(t.Context()); err == nil || !fired {
		t.Fatalf("tick 3 err = %v fired=%v, want the injected failure", err, fired)
	}
	parentKey := parentKeyOf(t, e)
	e.reopenStore(t)
	eng := e.newEngine(t, nil)
	tickEngine(t, eng, 3)
	checkChildren(t, e, parentKey, 2)
	if n := plannerCalls(e); n != 1 {
		t.Errorf("planner calls = %d, want 1", n)
	}
	if n := len(createTaskIntents(t, e, parentKey)); n != 2 {
		t.Errorf("create-task intents = %d, want 2 (child 1 is found by its marker)", n)
	}
}

// restartAfterChildFailure runs a DECOMPOSE of 2 children whose child 1
// store write fails after the forge created it, reopens the store and
// returns the parent key and the key of child 1 on the forge.
func restartAfterChildFailure(t *testing.T, e *engEnv, fired *bool) (parentKey, childKey model.TaskKey) {
	t.Helper()
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(2)})
	tickEngine(t, e.engine, 2)
	if err := e.engine.Tick(t.Context()); err == nil || !*fired {
		t.Fatalf("tick 3 err = %v fired=%v, want the injected failure", err, *fired)
	}
	parentKey = parentKeyOf(t, e)
	cands, err := e.forge.ListCandidateTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		key, err := model.NewTaskKey(c.Source)
		if err != nil {
			t.Fatal(err)
		}
		if key != parentKey {
			if childKey != "" {
				t.Fatalf("forge candidates = %+v, want the parent and child 1", cands)
			}
			childKey = key
		}
	}
	if childKey == "" {
		t.Fatalf("forge candidates = %+v, want child 1", cands)
	}
	e.reopenStore(t)
	return parentKey, childKey
}

// The forge created child 1 but storing it failed; a restarted engine that
// allows the daemon actor takes child 1 in at intake, then repairs it into
// the parent's child.
func TestTick_DecomposeRestartChildTakenIn(t *testing.T) {
	fired := false
	allowDaemon := func(s *daemon.Settings, _ *daemon.Deps) {
		s.AllowedActors = append(append([]string(nil), s.AllowedActors...), local.Daemon.ID)
	}
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		allowDaemon(s, d)
		d.Store = failChildStore{Store: d.Store, mu: &sync.Mutex{}, fired: &fired}
	})
	parentKey, childKey := restartAfterChildFailure(t, e, &fired)
	eng := e.newEngine(t, allowDaemon)
	tickEngine(t, eng, 1)
	events, err := e.store.ListEvents(t.Context(), childKey)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, ev := range events {
		types = append(types, ev.Type)
	}
	if want := []string{"intake", "child-repaired"}; !slices.Equal(types, want) {
		t.Errorf("child 1 event types = %v, want %v", types, want)
	}
	parent := checkChildren(t, e, parentKey, 2)
	if parent.Children[0].Key != childKey {
		t.Errorf("child 1 key = %s, want %s", parent.Children[0].Key, childKey)
	}
	for i, c := range parent.Children {
		child, err := e.store.GetTask(t.Context(), c.Key)
		if err != nil {
			t.Fatal(err)
		}
		if child.State != model.TaskStateReady {
			t.Errorf("child %d state = %s, want ready", i+1, child.State)
		}
	}
	if n := plannerCalls(e); n != 1 {
		t.Errorf("planner calls = %d, want 1", n)
	}
}

// failGetStore fails the 2nd GetTask of key once.
type failGetStore struct {
	daemon.Store
	key model.TaskKey
	mu  *sync.Mutex
	n   *int
}

func (s failGetStore) GetTask(ctx context.Context, key model.TaskKey) (model.Task, error) {
	s.mu.Lock()
	fire := false
	if key == s.key {
		*s.n++
		fire = *s.n == 2
	}
	s.mu.Unlock()
	if fire {
		return model.Task{}, errors.New("injected child read failure")
	}
	return s.Store.GetTask(ctx, key)
}

// Child 1 is taken in at intake but the parent's step fails in the same
// tick; in the next tick the parent repairs child 1 before child 1's own
// step, which must act on the repaired child, not the inbox snapshot.
func TestTick_DecomposeRepairedChildStepsFresh(t *testing.T) {
	fired := false
	allowDaemon := func(s *daemon.Settings, _ *daemon.Deps) {
		s.AllowedActors = append(append([]string(nil), s.AllowedActors...), local.Daemon.ID)
	}
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		allowDaemon(s, d)
		d.Store = failChildStore{Store: d.Store, mu: &sync.Mutex{}, fired: &fired}
	})
	parentKey, childKey := restartAfterChildFailure(t, e, &fired)
	calls := 0
	eng := e.newEngine(t, func(s *daemon.Settings, d *daemon.Deps) {
		allowDaemon(s, d)
		d.Store = failGetStore{Store: d.Store, key: childKey, mu: &sync.Mutex{}, n: &calls}
	})
	if err := eng.Tick(t.Context()); err == nil || calls < 2 {
		t.Fatalf("tick 1 err = %v calls=%d, want the injected read failure", err, calls)
	}
	tickEngine(t, eng, 1)
	child, err := e.store.GetTask(t.Context(), childKey)
	if err != nil {
		t.Fatal(err)
	}
	if child.State != model.TaskStateReady || child.ParentKey != parentKey ||
		child.Title != "Child 1" || child.Spec != "Do part 1." {
		t.Errorf("child 1 = %s parent=%s title=%q spec=%q, want ready under %s with the plan's title and spec",
			child.State, child.ParentKey, child.Title, child.Spec, parentKey)
	}
	events, err := e.store.ListEvents(t.Context(), childKey)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, ev := range events {
		types = append(types, ev.Type)
	}
	repaired := slices.Index(types, "child-repaired")
	if !slices.Contains(types, "intake") || repaired < 0 || slices.Contains(types[repaired:], "transition") {
		t.Errorf("child 1 event types = %v, want intake, child-repaired and no transition after it", types)
	}
	tickEngine(t, eng, 1)
	checkChildren(t, e, parentKey, 2)
	if n := plannerCalls(e); n != 1 {
		t.Errorf("planner calls = %d, want 1", n)
	}
}

// A task stored at child 1's key that belongs to another parent is not
// repaired: the parent records no key and goes to needs-owner.
func TestTick_DecomposeStoredChildNotOursNeedsOwner(t *testing.T) {
	fired := false
	e := newEngEnv(t, ports.WriteModeLive, func(_ *daemon.Settings, d *daemon.Deps) {
		d.Store = failChildStore{Store: d.Store, mu: &sync.Mutex{}, fired: &fired}
	})
	parentKey, childKey := restartAfterChildFailure(t, e, &fired)
	stored, err := e.store.GetTask(t.Context(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	now := e.clock.Now()
	otherSrc := model.TaskSource{Forge: stored.Forge, Repository: stored.Repository, SourceKind: stored.SourceKind, SourceID: "999"}
	otherKey, err := model.NewTaskKey(otherSrc)
	if err != nil {
		t.Fatal(err)
	}
	other := model.Task{
		Key: otherKey, Forge: otherSrc.Forge, Repository: otherSrc.Repository, SourceKind: otherSrc.SourceKind,
		SourceID: otherSrc.SourceID, Kind: model.TaskKindTask, State: model.TaskStateInbox, Priority: model.PriorityNormal,
		Title: "other", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.store.CreateTask(t.Context(), other, model.Event{Key: otherKey, Type: "intake", At: now}); err != nil {
		t.Fatal(err)
	}
	cands, err := e.forge.ListCandidateTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var src model.TaskSource
	for _, c := range cands {
		if key, _ := model.NewTaskKey(c.Source); key == childKey {
			src = c.Source
		}
	}
	stored = model.Task{
		Key: childKey, Forge: src.Forge, Repository: src.Repository, SourceKind: src.SourceKind, SourceID: src.SourceID,
		Kind: model.TaskKindTask, ParentKey: otherKey, State: model.TaskStateInbox, Priority: model.PriorityNormal,
		Title: "x", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.store.CreateTask(t.Context(), stored, model.Event{Key: childKey, Type: "intake", At: now}); err != nil {
		t.Fatal(err)
	}
	eng := e.newEngine(t, nil)
	tickEngine(t, eng, 1)
	parent, err := e.store.GetTask(t.Context(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(parent.Flags, model.TaskFlagNeedsOwner) {
		t.Errorf("parent flags = %v, want needs-owner", parent.Flags)
	}
	if len(parent.Children) != 2 || parent.Children[0].Key != "" {
		t.Errorf("parent children = %+v, want child 1 without a key", parent.Children)
	}
	got, err := e.store.GetTask(t.Context(), childKey)
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentKey != otherKey || got.Title != "x" {
		t.Errorf("stored task at child 1 key = %+v, want its parent and title kept", got)
	}
}

func TestTick_DecomposeDryRun(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeDryRun, nil)
	e.addInbox(t)
	if _, err := e.forge.Ingest(t.Context(), ports.WriteModeLive); err != nil {
		t.Fatal(err)
	}
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(2)})
	tickEngine(t, e.engine, 4)
	parentKey := e.candidateKey(t)
	parent, err := e.store.GetTask(t.Context(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	if parent.State != model.TaskStatePlanning || len(parent.Flags) != 0 || len(parent.Children) != 2 {
		t.Fatalf("parent = %s %v children %+v, want planning with the stored plan", parent.State, parent.Flags, parent.Children)
	}
	for _, c := range parent.Children {
		if c.Key != "" {
			t.Errorf("child %q has key %s, want none in dry-run", c.Title, c.Key)
		}
	}
	tasks, err := e.store.ListTasks(t.Context())
	if err != nil || len(tasks) != 1 {
		t.Errorf("stored tasks = %d, %v; want the parent only", len(tasks), err)
	}
	if n := plannerCalls(e); n != 1 {
		t.Errorf("planner calls = %d, want 1", n)
	}
	for _, in := range createTaskIntents(t, e, parentKey) {
		if !in.DryRun {
			t.Errorf("create-task intent %s is live", in.ID)
		}
	}
}
