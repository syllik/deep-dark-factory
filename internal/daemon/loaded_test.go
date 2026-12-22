package daemon_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// loadedValue is the value engEnv loads under agent/<engProvider>. It
// matches no fixed secret pattern, so every refusal or redaction of it comes
// from the loaded values the daemon passes to the Publisher (#200).
const loadedValue = "test-secret-agent"

// wantNoLoaded checks that text does not contain the loaded value.
func wantNoLoaded(t *testing.T, what, text string) {
	t.Helper()
	if strings.Contains(text, loadedValue) {
		t.Errorf("%s contains the loaded value:\n%s", what, text)
	}
}

// loadedStop checks the secrets stop of a revision refused for the loaded
// value: publishing with needs-owner and hit_stop, reason=secrets, no
// question, no change and no intent or forge write.
func loadedStop(t *testing.T, s *stopEnv, task model.Task) {
	t.Helper()
	if task.State != model.TaskStatePublishing || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) || !task.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want publishing with needs-owner and hit_stop", task.State, task.Flags, task.HitStop)
	}
	if !strings.Contains(s.logs.String(), "reason=secrets") {
		t.Errorf("logs do not flag the task with reason=secrets:\n%s", s.logs.String())
	}
	if qs := questionsOf(t, s.engEnv, task.Key); len(qs) != 0 {
		t.Errorf("questions = %+v, want none", qs)
	}
	wantNoChange(t, s.engEnv, task.Key)
	if got := s.rec.eventStrings(); len(got) != 0 {
		t.Errorf("intent and write calls = %v, want none", got)
	}
	wantNoLoaded(t, "logs", s.logs.String())
}

func TestTick_LoadedValueInPatchContentStops(t *testing.T) {
	s := newStopEnv(t, nil)
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{"hello.txt", "key = " + loadedValue + "\n"}))
	loadedStop(t, s, s.tickUntilFlagged(t, 8))
}

func TestTick_LoadedValueInPathStops(t *testing.T) {
	s := newStopEnv(t, nil)
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{"notes/" + loadedValue + ".txt", "hello\n"}))
	loadedStop(t, s, s.tickUntilFlagged(t, 8))
}

func TestTick_LoadedValueInSummaryRedacted(t *testing.T) {
	logs := &syncBuffer{}
	e := newEngEnv(t, ports.WriteModeLive, withLogs(logs))
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	res := `{"schema":"ddf.executor.result/v1","verdict":"COMPLETE","summary":"Added hello.txt with ` + loadedValue + `.",` +
		`"verify":{"commands":["make verify"],"passed":true}}`
	e.agent.Script(model.RoleExecutor, fakes.AgentStep{Result: []byte(res),
		Edits: []fakes.FileEdit{{Path: "hello.txt", Content: []byte("hello\n")}}})
	task := e.tickUntil(t, 8, model.TaskStateCI)
	info, found, err := e.forge.FindChangeByTaskKey(t.Context(), task.Key)
	if err != nil || !found {
		t.Fatalf("forge change found=%v err=%v, want one", found, err)
	}
	if !strings.Contains(info.Body, "Added hello.txt with [redacted].") {
		t.Errorf("change body = %q, want the summary with [redacted]", info.Body)
	}
	wantNoLoaded(t, "change body", info.Body)
	// The squash message carries only DDF-written text, never the Executor
	// summary (publisher.SquashMessage), so only the value's absence holds.
	msg := engGit(t, e.git, e.bare, "log", "-1", "--format=%B", info.HeadSHA)
	wantNoLoaded(t, "pushed commit message", msg)
	wantNoLoaded(t, "logs", logs.String())
}

func TestTick_LoadedValueInSyncSummaryRedacted(t *testing.T) {
	// A sync batch publishes with the provider of its open run (sync.go): an
	// empty provider would fail the publish, a missing Loaded would leak.
	e, _, logs := syncEnv(t)
	e.addInbox(t)
	e.scriptToMerge()
	res := `{"schema":"ddf.executor.result/v1","verdict":"COMPLETE","summary":"Resolved the conflict with ` + loadedValue + `.",` +
		`"verify":{"commands":["make verify"],"passed":true}}`
	e.agent.Script(model.RoleExecutor, fakes.AgentStep{Result: []byte(res),
		Edits: []fakes.FileEdit{{Path: "hello.txt", Content: []byte("hello merged\n")}}})
	task := e.tickUntil(t, 15, model.TaskStateMerge)
	old := storedChange(t, e, task.Key)
	pushBase(t, e, map[string]string{"hello.txt": "base hello\n"})

	if task = tickOnce(t, e); task.State != model.TaskStateFixing || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want fixing after the conflict", task.State, task.Flags)
	}
	if task = tickOnce(t, e); task.State != model.TaskStateCI || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v, want ci after the sync batch", task.State, task.Flags)
	}
	if runs := executorRuns(t, e, task.Key, model.RunPurposeSync); len(runs) != 1 {
		t.Fatalf("sync runs = %+v, want one", runs)
	}
	if c := storedChange(t, e, task.Key); c.Revision != old.Revision+1 {
		t.Fatalf("stored change = %+v, want revision %d", c, old.Revision+1)
	}
	info, found, err := e.forge.FindChangeByTaskKey(t.Context(), task.Key)
	if err != nil || !found {
		t.Fatalf("forge change found=%v err=%v, want one", found, err)
	}
	if !strings.Contains(info.Body, "Resolved the conflict with [redacted].") {
		t.Errorf("change body = %q, want the sync summary with [redacted]", info.Body)
	}
	wantNoLoaded(t, "change body", info.Body)
	wantNoLoaded(t, "logs", logs.String())
}

func TestTick_LoadedValueInWontFixRedacted(t *testing.T) {
	logs := &syncBuffer{}
	e := newEngEnv(t, ports.WriteModeLive, withLogs(logs))
	e.addInbox(t)
	e.scriptHappyPath()
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding("f1", ""))})
	// The reason holds the loaded value and a pattern-table token; the
	// unmatched id holds the loaded value.
	token := "gh" + "p_" + strings.Repeat("Y8", 18)
	e.agent.Script(model.RoleExecutor, executorFix("hello world\n",
		"f1", "the key "+loadedValue+" and "+token+" are fixtures",
		"x-"+loadedValue, "no such finding"))
	task := e.tickUntil(t, 12, model.TaskStateFixing)
	rev1 := storedChange(t, e, task.Key)

	task = e.tickUntil(t, 1, model.TaskStateCI)
	f := storedFinding(t, e, task, rev1, "f1")
	if f.WontFixReason != "the key [redacted] and [redacted] are fixtures" {
		t.Errorf("stored f1 wontFixReason = %q, want both values [redacted]", f.WontFixReason)
	}
	info, found, err := e.forge.FindChangeByTaskKey(t.Context(), task.Key)
	if err != nil || !found {
		t.Fatalf("forge change found=%v err=%v, want one", found, err)
	}
	if !strings.Contains(info.Body, "[redacted]") {
		t.Errorf("change body = %q, want [redacted]", info.Body)
	}
	wantNoLoaded(t, "change body", info.Body)
	if !strings.Contains(logs.String(), "wontFix ids name no blocking finding") {
		t.Errorf("logs do not report the unmatched id:\n%s", logs.String())
	}
	wantNoLoaded(t, "logs", logs.String())
}

// publishSecrets wraps the fake Secrets: once allow reads of
// agent/<engProvider> are answered (allow < 0: no limit), every later read
// of that name fails, or with empty set returns an empty value.
type publishSecrets struct {
	inner ports.Secrets
	mu    sync.Mutex
	reads int
	allow int
	empty bool
}

func (s *publishSecrets) Read(ctx context.Context, name string) (ports.Secret, error) {
	s.mu.Lock()
	over := false
	if name == "agent/"+engProvider {
		s.reads++
		over = s.allow >= 0 && s.reads > s.allow
	}
	empty := s.empty
	s.mu.Unlock()
	switch {
	case over && empty:
		return ports.NewSecret(nil), nil
	case over:
		return ports.Secret{}, errors.New("test secrets: unavailable")
	}
	return s.inner.Read(ctx, name)
}

// allowMore answers n more reads from now on.
func (s *publishSecrets) allowMore(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allow = s.reads + n
}

// withPublishSecrets wraps the deps' Secrets in ps.
func withPublishSecrets(ps *publishSecrets, logs *syncBuffer) func(*daemon.Settings, *daemon.Deps) {
	return func(st *daemon.Settings, d *daemon.Deps) {
		ps.inner = d.Secrets
		d.Secrets = ps
		withLogs(logs)(st, d)
	}
}

// tickUntilErr ticks at most n times until a tick fails and returns its
// error.
func tickUntilErr(t *testing.T, e *engEnv, n int) error {
	t.Helper()
	for range n {
		if err := e.engine.Tick(t.Context()); err != nil {
			return err
		}
	}
	t.Fatalf("no tick failed in %d ticks", n)
	return nil
}

func TestTick_LoadedSecretsUnreadableAtPublish(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			logs := &syncBuffer{}
			// allow is the number of credential reads before publish: one
			// by the Planner run and one by the Executor run (the fake agent
			// reads once per run). The publish-time read is the third. Change
			// it if the number of runs or reads per run changes.
			ps := &publishSecrets{allow: 2, empty: empty}
			e := newEngEnv(t, ports.WriteModeLive, withPublishSecrets(ps, logs))
			e.addInbox(t)
			e.scriptHappyPath()
			err := tickUntilErr(t, e, 8)
			if !strings.Contains(err.Error(), "publish: read loaded secrets") {
				t.Fatalf("tick err = %v, want the loaded secrets error", err)
			}
			wantNoLoaded(t, "tick error", err.Error())
			task := getTask(t, e, e.candidateKey(t))
			if task.State != model.TaskStatePublishing || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
				t.Errorf("task = %s %v, want publishing with needs-owner", task.State, task.Flags)
			}
			if !strings.Contains(logs.String(), `reason="publish failed"`) {
				t.Errorf("logs do not flag the task with reason \"publish failed\":\n%s", logs.String())
			}
			wantNoChange(t, e, task.Key)
			if got := e.rec.eventStrings(); len(got) != 0 {
				t.Errorf("intent and write calls = %v, want none", got)
			}
			wantNoLoaded(t, "logs", logs.String())
		})
	}
}

func TestTick_LoadedSecretsUnreadableAtCorrectionPublish(t *testing.T) {
	logs := &syncBuffer{}
	ps := &publishSecrets{allow: -1}
	e := newEngEnv(t, ports.WriteModeLive, withPublishSecrets(ps, logs))
	e.addInbox(t)
	e.scriptHappyPath()
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding("f1", ""))})
	e.agent.Script(model.RoleExecutor, executorFix("hello world\n", "f1", "the greeting text is final"))
	task := e.tickUntil(t, 12, model.TaskStateFixing)
	rev1 := storedChange(t, e, task.Key)
	events := len(e.rec.eventStrings())

	// The correction run reads the credential; its publish-time read fails.
	ps.allowMore(1)
	err := e.engine.Tick(t.Context())
	if err == nil || !strings.Contains(err.Error(), "publish: read loaded secrets") {
		t.Fatalf("tick err = %v, want the loaded secrets error", err)
	}
	task = getTask(t, e, task.Key)
	if task.State != model.TaskStatePublishing || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
		t.Errorf("task = %s %v, want publishing with needs-owner", task.State, task.Flags)
	}
	if !strings.Contains(logs.String(), `reason="publish failed"`) {
		t.Errorf("logs do not flag the task with reason \"publish failed\":\n%s", logs.String())
	}
	if f := storedFinding(t, e, task, rev1, "f1"); f.WontFixReason != "" {
		t.Errorf("stored f1 = %+v, want no wontFix reason", f)
	}
	if got := storedChange(t, e, task.Key); got.Revision != rev1.Revision || got.HeadSHA != rev1.HeadSHA {
		t.Errorf("stored change = %+v, want unchanged %+v", got, rev1)
	}
	if got := e.rec.eventStrings(); len(got) != events {
		t.Errorf("intent and write calls after the correction = %v, want none", got[events:])
	}
	wantNoLoaded(t, "logs", logs.String())
}
