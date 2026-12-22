package daemon_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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

// childToken is a value of the fixed secret pattern table, built from parts.
const childToken = "gh" + "p_" + "Z7Z7Z7Z7Z7Z7" + "Z7Z7Z7Z7Z7Z7" + "Z7Z7Z7Z7Z7Z7"

// childText is one child of a DECOMPOSE result.
type childText struct {
	Title string `json:"title"`
	Spec  string `json:"spec"`
}

// decomposeResult is a DECOMPOSE result with children cs. Its own spec and
// its one agent default hold the loaded value.
func decomposeResult(t *testing.T, cs ...childText) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"schema": "ddf.planner.result/v1", "verdict": "DECOMPOSE", "children": cs,
		"spec":          "Split the work; key " + loadedValue + ".",
		"agentDefaults": []map[string]string{{"question": "Which key?", "choice": "Use " + loadedValue}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// dirtyChildren are two children whose texts hold the loaded value, a
// token-shaped value, a mention and a closing keyword; cleanChildren are the
// same children after redaction and sanitizing.
func dirtyChildren() []childText {
	return []childText{
		{"Fixes #12: ask @someone about " + loadedValue, "Fixes #12.\nAsk @someone.\nkey " + loadedValue + "\ntoken " + childToken},
		{"Rotate " + childToken, "Token " + childToken + " and key " + loadedValue + "; fixes #12 for @someone."},
	}
}

func cleanChildren() []childText {
	return []childText{
		{"#12: ask someone about [redacted]", "#12.\nAsk someone.\nkey [redacted]\ntoken [redacted]"},
		{"Rotate [redacted]", "Token [redacted] and key [redacted]; #12 for someone."},
	}
}

// wantCleanText checks that text holds neither secret, no mention and no
// closing keyword of dirtyChildren.
func wantCleanText(t *testing.T, what, text string) {
	t.Helper()
	for _, bad := range []string{loadedValue, childToken, "@someone", "Fixes #12", "fixes #12"} {
		if strings.Contains(text, bad) {
			t.Errorf("%s contains %q:\n%s", what, bad, text)
		}
	}
}

// wantCleanIntents checks that parentKey has create-task intents and that
// the args of each are clean.
func wantCleanIntents(t *testing.T, e *engEnv, parentKey model.TaskKey) {
	t.Helper()
	ins := createTaskIntents(t, e, parentKey)
	if len(ins) == 0 {
		t.Error("no create-task intent, want at least one")
	}
	for _, in := range ins {
		wantCleanText(t, "create-task intent args", string(in.Args))
		if !strings.Contains(string(in.Args), "[redacted]") || !strings.Contains(string(in.Args), "#12") {
			t.Errorf("create-task intent args = %s, want [redacted] and #12", in.Args)
		}
	}
}

// wantCleanChildren checks that the parent's plan, the stored child tasks
// and the forge records hold exactly cleanChildren, each child once, and
// that the create-task intents are clean. It returns the parent.
func wantCleanChildren(t *testing.T, e *engEnv, parentKey model.TaskKey) model.Task {
	t.Helper()
	want := cleanChildren()
	parent := getTask(t, e, parentKey)
	if parent.State != model.TaskStatePlanning || len(parent.Flags) != 0 || len(parent.Children) != len(want) {
		t.Fatalf("parent = %s %v children %+v, want planning with %d children", parent.State, parent.Flags, parent.Children, len(want))
	}
	cands, err := e.forge.ListCandidateTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := e.store.ListTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != len(want)+1 || len(tasks) != len(want)+1 {
		t.Errorf("forge tasks = %d, stored tasks = %d, want the parent + %d each", len(cands), len(tasks), len(want))
	}
	forge := map[model.TaskKey]ports.CandidateTask{}
	for _, c := range cands {
		key, err := model.NewTaskKey(c.Source)
		if err != nil {
			t.Fatal(err)
		}
		forge[key] = c
	}
	for i, c := range parent.Children {
		if c.Title != want[i].Title || c.Spec != want[i].Spec {
			t.Errorf("plan child %d = %q %q, want %+v", i+1, c.Title, c.Spec, want[i])
		}
		if c.Key == "" {
			t.Fatalf("child %d has no key", i+1)
		}
		child := getTask(t, e, c.Key)
		if child.ParentKey != parentKey || child.Title != want[i].Title || child.Spec != want[i].Spec {
			t.Errorf("stored child %d = parent %s %q %q, want %+v", i+1, child.ParentKey, child.Title, child.Spec, want[i])
		}
		f, ok := forge[c.Key]
		if !ok || f.Title != want[i].Title || !strings.Contains(f.Body, want[i].Spec) {
			t.Errorf("forge child %d = %q %q, want %+v", i+1, f.Title, f.Body, want[i])
		}
		wantCleanText(t, "forge child", f.Title+"\n"+f.Body)
	}
	wantCleanIntents(t, e, parentKey)
	return parent
}

// wantCleanStoreFiles scans the raw store files: neither secret, and
// [redacted] as the positive control.
func wantCleanStoreFiles(t *testing.T, e *engEnv) {
	t.Helper()
	raw, err := os.ReadFile(e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	wal, err := os.ReadFile(e.dbPath + "-wal")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	all := string(raw) + "\n" + string(wal)
	for _, bad := range []string{loadedValue, childToken} {
		if strings.Contains(all, bad) {
			t.Errorf("raw store files contain %q", bad)
		}
	}
	if !strings.Contains(all, "[redacted]") {
		t.Error("raw store files do not contain [redacted]")
	}
}

func TestTick_ChildTextCleaned(t *testing.T) {
	logs := &syncBuffer{}
	e := newEngEnv(t, ports.WriteModeLive, withLogs(logs))
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: decomposeResult(t, dirtyChildren()...)})
	tickEngine(t, e.engine, 3)
	parentKey := parentKeyOf(t, e)
	parent := wantCleanChildren(t, e, parentKey)
	if parent.Spec != "" || len(parent.AgentDefaults) != 0 {
		t.Errorf("parent spec %q defaults %+v, want neither stored", parent.Spec, parent.AgentDefaults)
	}
	wantCleanStoreFiles(t, e)

	brief := ""
	for range 6 {
		tickEngine(t, e.engine, 1)
		for _, c := range e.agent.Calls() {
			if c.Role == model.RoleExecutor && (c.Key == parent.Children[0].Key || c.Key == parent.Children[1].Key) {
				brief = string(c.Brief)
			}
		}
		if brief != "" {
			break
		}
	}
	if !strings.Contains(brief, "[redacted]") {
		t.Errorf("child Executor brief = %q, want a run with [redacted]", brief)
	}
	wantCleanText(t, "child Executor brief", brief)
	wantCleanStoreFiles(t, e)
	wantCleanText(t, "logs", logs.String())
}

func TestTick_ChildTextCleanedDryRun(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeDryRun, nil)
	e.addInbox(t)
	if _, err := e.forge.Ingest(t.Context(), ports.WriteModeLive); err != nil {
		t.Fatal(err)
	}
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: decomposeResult(t, dirtyChildren()...)})
	tickEngine(t, e.engine, 4)
	parentKey := e.candidateKey(t)
	var got []childText
	for _, c := range getTask(t, e, parentKey).Children {
		got = append(got, childText{c.Title, c.Spec})
	}
	if want := cleanChildren(); !slices.Equal(got, want) {
		t.Errorf("stored plan = %+v, want %+v", got, want)
	}
	wantCleanIntents(t, e, parentKey)
	wantCleanStoreFiles(t, e)
}

func TestTick_ChildBodyParentTitleSanitized(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, nil)
	p := filepath.Join(e.dataDir, "forge-local", engProject, "inbox", "0001-hello.task.md")
	if err := os.WriteFile(p, []byte("# Ask @octocat, fixes #12\n\nPlease add hello.txt.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(2)})
	tickEngine(t, e.engine, 3)
	parentKey := parentKeyOf(t, e)
	checkChildren(t, e, parentKey, 2)
	cands, err := e.forge.ListCandidateTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		key, err := model.NewTaskKey(c.Source)
		if err != nil {
			t.Fatal(err)
		}
		if key != parentKey && !strings.HasSuffix(strings.TrimSpace(c.Body), "\n\nParent: Ask octocat, #12") {
			t.Errorf("child body = %q, want it to end with the sanitized parent title", c.Body)
		}
	}
}

// wantRefusedPlan checks a refused DECOMPOSE after its Planner tick and
// after three more ticks: the parent in planning with exactly needs-owner and
// nothing of the result stored, no child intent, write or forge task, one
// Planner run, and logs with reason and without the loaded value.
func wantRefusedPlan(t *testing.T, e *engEnv, logs *syncBuffer, reason string) {
	t.Helper()
	tickEngine(t, e.engine, 3)
	for _, when := range []string{"after the plan tick", "after three more ticks"} {
		// candidateKey fails unless the parent is the only forge task.
		key := e.candidateKey(t)
		task := getTask(t, e, key)
		if task.State != model.TaskStatePlanning || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
			t.Errorf("%s: parent = %s %v, want planning with needs-owner only", when, task.State, task.Flags)
		}
		if len(task.Children) != 0 || task.Spec != "" || len(task.AgentDefaults) != 0 {
			t.Errorf("%s: parent children %+v spec %q defaults %+v, want nothing stored", when, task.Children, task.Spec, task.AgentDefaults)
		}
		if n := len(createTaskIntents(t, e, key)); n != 0 {
			t.Errorf("%s: create-task intents = %d, want 0", when, n)
		}
		if n := createTaskWrites(e); n != 0 {
			t.Errorf("%s: create-task writes = %d, want 0", when, n)
		}
		if n := plannerCalls(e); n != 1 {
			t.Errorf("%s: planner calls = %d, want 1", when, n)
		}
		if when == "after the plan tick" {
			tickEngine(t, e.engine, 3)
		}
	}
	if !strings.Contains(logs.String(), `reason="`+reason+`"`) {
		t.Errorf("logs do not hold the reason %q:\n%s", reason, logs.String())
	}
	wantNoLoaded(t, "logs", logs.String())
}

func TestTick_ChildTextNoCredentialRecorded(t *testing.T) {
	logs := &syncBuffer{}
	e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, nil, model.RolePlanner, neverAsks))
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: decomposeResult(t, dirtyChildren()...)})
	wantRefusedPlan(t, e, logs, "decompose: no credential recorded for the run")
}

func TestTick_ChildTextRotatedDuringRun(t *testing.T) {
	logs := &syncBuffer{}
	secrets := fakes.NewSecrets(nil)
	e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, secrets, model.RolePlanner, rotating(secrets)))
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: decomposeResult(t, dirtyChildren()...)})
	tickEngine(t, e.engine, 3)
	wantCleanChildren(t, e, parentKeyOf(t, e))
	wantCleanStoreFiles(t, e)
	wantCleanText(t, "logs", logs.String())
}

func TestTick_ChildTextUnusable(t *testing.T) {
	good := dirtyChildren()[0]
	for _, tc := range []struct {
		name   string
		bad    childText
		reason string
	}{
		{"empty title", childText{"[skip ci]", "Do part 2."}, "decompose: child 2 title empty after sanitizing"},
		{"long spec", childText{"Child 2", strings.Repeat("a", 16385)}, "decompose: child 2 spec too long after sanitizing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			e := newEngEnv(t, ports.WriteModeLive, withLogs(logs))
			e.addInbox(t)
			e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: decomposeResult(t, good, tc.bad)})
			wantRefusedPlan(t, e, logs, tc.reason)
			for _, text := range []string{good.Title, tc.bad.Title, tc.bad.Spec} {
				if strings.Contains(logs.String(), text) {
					t.Errorf("logs contain child text %.40q", text)
				}
			}
		})
	}
}

// Storing child 1 fails after the forge created it; the restarted engine
// cannot read any secret and still finishes from the stored, clean plan.
func TestTick_ChildTextCleanAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed bool
		events  []string
	}{
		{"daemon actor not allowed", false, []string{"intake"}},
		{"daemon actor allowed", true, []string{"intake", "child-repaired"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			fired := false
			actors := func(s *daemon.Settings) {
				if tc.allowed {
					s.AllowedActors = append(slices.Clone(s.AllowedActors), local.Daemon.ID)
				}
			}
			e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
				actors(s)
				withLogs(logs)(s, d)
				d.Store = failChildStore{Store: d.Store, mu: &sync.Mutex{}, fired: &fired}
			})
			// This step comes before the one restartAfterChildFailure scripts,
			// so the only Planner run returns the dirty children.
			e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: decomposeResult(t, dirtyChildren()...)})
			parentKey, childKey := restartAfterChildFailure(t, e, &fired)
			eng := e.newEngine(t, func(s *daemon.Settings, d *daemon.Deps) {
				if tc.allowed != slices.Contains(s.AllowedActors, local.Daemon.ID) {
					t.Fatalf("allowed actors = %v, want the daemon actor %v", s.AllowedActors, tc.allowed)
				}
				d.Secrets = &publishSecrets{inner: d.Secrets, allow: 0}
			})
			tickEngine(t, eng, 1)
			parent := wantCleanChildren(t, e, parentKey)
			if parent.Children[0].Key != childKey {
				t.Errorf("child 1 key = %s, want %s", parent.Children[0].Key, childKey)
			}
			events, err := e.store.ListEvents(t.Context(), childKey)
			if err != nil {
				t.Fatal(err)
			}
			var types []string
			for _, ev := range events {
				types = append(types, ev.Type)
			}
			if !slices.Equal(types, tc.events) {
				t.Errorf("child 1 event types = %v, want %v", types, tc.events)
			}
			if n := plannerCalls(e); n != 1 {
				t.Errorf("planner calls = %d, want 1", n)
			}
			wantCleanStoreFiles(t, e)
			wantCleanText(t, "logs", logs.String())
		})
	}
}
