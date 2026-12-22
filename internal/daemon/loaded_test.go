package daemon_test

import (
	"context"
	"encoding/json"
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
	// A sync batch publishes with the values recorded in its open run
	// (sync.go): none would fail the publish, a missing Loaded would leak.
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

// agentRun is a run of the wrapped agent inner for the request r.
type agentRun func(ctx context.Context, inner ports.Agent, r ports.AgentRunRequest) (ports.AgentRunResult, error)

// roleAgent sends every run of role through run and all other runs straight
// to the wrapped agent.
type roleAgent struct {
	ports.Agent
	role model.Role
	run  agentRun
}

func (a roleAgent) Run(ctx context.Context, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
	if r.Role != a.role {
		return a.Agent.Run(ctx, r)
	}
	return a.run(ctx, a.Agent, r)
}

// withAgentRun sends the runs of role through run and, when secrets is not
// nil, makes it the deps' Secrets.
func withAgentRun(logs *syncBuffer, secrets *fakes.Secrets, role model.Role, run agentRun) func(*daemon.Settings, *daemon.Deps) {
	return func(st *daemon.Settings, d *daemon.Deps) {
		d.Agent = roleAgent{Agent: d.Agent, role: role, run: run}
		if secrets != nil {
			d.Secrets = secrets
		}
		withLogs(logs)(st, d)
	}
}

// credentialName is the Secrets port name of the engEnv agent credential.
const credentialName = "agent/" + engProvider

// rotatedValue replaces loadedValue in the rotation tests.
const rotatedValue = "other-rotated-value"

// rotating is a run that receives loadedValue; the secret is rotated to
// rotatedValue before the run returns.
func rotating(secrets *fakes.Secrets) agentRun {
	return func(ctx context.Context, inner ports.Agent, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
		secrets.Set(credentialName, loadedValue)
		defer secrets.Set(credentialName, rotatedValue)
		return inner.Run(ctx, r)
	}
}

// neverAsks is a run that never asks the engine's credential source.
func neverAsks(ctx context.Context, inner ports.Agent, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
	r.Credentials = fakes.NewCredential(loadedValue)
	return inner.Run(ctx, r)
}

// executorSummary is a COMPLETE Executor step that adds hello.txt and
// reports summary.
func executorSummary(t *testing.T, summary string) fakes.AgentStep {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"schema": "ddf.executor.result/v1", "verdict": "COMPLETE", "summary": summary,
		"verify": map[string]any{"commands": []string{"make verify"}, "passed": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return fakes.AgentStep{Result: b, Edits: []fakes.FileEdit{{Path: "hello.txt", Content: []byte("hello\n")}}}
}

// changeBody returns the body of the forge change of task.
func changeBody(t *testing.T, e *engEnv, task model.Task) string {
	t.Helper()
	info, found, err := e.forge.FindChangeByTaskKey(t.Context(), task.Key)
	if err != nil || !found {
		t.Fatalf("forge change found=%v err=%v, want one", found, err)
	}
	return info.Body
}

func TestTick_RotatedDuringRunRedacted(t *testing.T) {
	logs := &syncBuffer{}
	secrets := fakes.NewSecrets(nil)
	secrets.Set(credentialName, loadedValue)
	e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, secrets, model.RoleExecutor, rotating(secrets)))
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	e.agent.Script(model.RoleExecutor, executorSummary(t, "Added hello.txt with "+loadedValue+"."),
		executorFix("hello world\n", "f1", "the key "+loadedValue+" is a fixture"))
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding("f1", ""))})
	task := e.tickUntil(t, 8, model.TaskStateCI)
	body := changeBody(t, e, task)
	if !strings.Contains(body, "Added hello.txt with [redacted].") {
		t.Errorf("change body = %q, want the summary with [redacted]", body)
	}
	wantNoLoaded(t, "change body", body)

	e.tickUntil(t, 6, model.TaskStateFixing)
	rev1 := storedChange(t, e, task.Key)
	task = e.tickUntil(t, 1, model.TaskStateCI)
	if f := storedFinding(t, e, task, rev1, "f1"); f.WontFixReason != "the key [redacted] is a fixture" {
		t.Errorf("stored f1 wontFixReason = %q, want the value [redacted]", f.WontFixReason)
	}
	body = changeBody(t, e, task)
	if !strings.Contains(body, "the key [redacted] is a fixture") {
		t.Errorf("change body = %q, want the wontFix reason with [redacted]", body)
	}
	wantNoLoaded(t, "change body", body)
	wantNoLoaded(t, "logs", logs.String())
}

func TestTick_RotatedDuringRunPatchStops(t *testing.T) {
	secrets := fakes.NewSecrets(nil)
	secrets.Set(credentialName, loadedValue)
	s := newStopEnv(t, withAgentRun(&syncBuffer{}, secrets, model.RoleExecutor, rotating(secrets)))
	s.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	s.agent.Script(model.RoleExecutor, executorWrites(stopEdit{"hello.txt", "key = " + loadedValue + "\n"}))
	loadedStop(t, s, s.tickUntilFlagged(t, 8))
}

func TestTick_TwoCredentialsInOneRunRedacted(t *testing.T) {
	logs := &syncBuffer{}
	secrets := fakes.NewSecrets(nil)
	secrets.Set(credentialName, loadedValue)
	// The agent asks once here and, after a rotation, once in the fake.
	run := func(ctx context.Context, inner ports.Agent, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
		if _, err := r.Credentials.Credential(ctx); err != nil {
			return ports.AgentRunResult{}, err
		}
		secrets.Set(credentialName, rotatedValue)
		return inner.Run(ctx, r)
	}
	e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, secrets, model.RoleExecutor, run))
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	e.agent.Script(model.RoleExecutor, executorSummary(t, "First "+loadedValue+", then "+rotatedValue+"."))
	body := changeBody(t, e, e.tickUntil(t, 8, model.TaskStateCI))
	if !strings.Contains(body, "First [redacted], then [redacted].") {
		t.Errorf("change body = %q, want both values [redacted]", body)
	}
	for _, v := range []string{loadedValue, rotatedValue} {
		if strings.Contains(body, v) || strings.Contains(logs.String(), v) {
			t.Errorf("change body or logs contain %q", v)
		}
	}
}

func TestTick_SecretsGoneAfterRunPublishes(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			logs := &syncBuffer{}
			// The fake agent reads the credential once per run: the Planner
			// and the Executor run use up allow, every later read fails.
			ps := &publishSecrets{allow: 2, empty: empty}
			e := newEngEnv(t, ports.WriteModeLive, withPublishSecrets(ps, logs))
			e.addInbox(t)
			e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
			e.agent.Script(model.RoleExecutor, executorSummary(t, "Added hello.txt with "+loadedValue+"."))
			body := changeBody(t, e, e.tickUntil(t, 8, model.TaskStateCI))
			if !strings.Contains(body, "Added hello.txt with [redacted].") {
				t.Errorf("change body = %q, want the summary with [redacted]", body)
			}
			wantNoLoaded(t, "change body", body)
			wantNoLoaded(t, "logs", logs.String())
		})
	}
}

// errNothingRecorded is the text of a publish without a recorded value.
const errNothingRecorded = "publish: no credential value was recorded for the run"

func TestTick_NoRecordedValueAtPublish(t *testing.T) {
	// recordsThenInvalid asks for the credential and returns an invalid
	// result with a nil error, which is retried; the retry never asks.
	recordsThenInvalid := func() agentRun {
		attempts := 0
		return func(ctx context.Context, inner ports.Agent, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
			if attempts++; attempts > 1 {
				return neverAsks(ctx, inner, r)
			}
			if _, err := r.Credentials.Credential(ctx); err != nil {
				return ports.AgentRunResult{}, err
			}
			return ports.AgentRunResult{Result: []byte(`{}`)}, nil
		}
	}
	for _, tc := range []struct {
		name string
		run  agentRun
		runs int
	}{
		{"the Executor never asks", neverAsks, 1},
		{"only the invalid first attempt asks", recordsThenInvalid(), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, nil, model.RoleExecutor, tc.run))
			e.addInbox(t)
			e.scriptHappyPath()
			err := tickUntilErr(t, e, 8)
			if !strings.Contains(err.Error(), errNothingRecorded) {
				t.Fatalf("tick err = %v, want %q", err, errNothingRecorded)
			}
			wantNoLoaded(t, "tick error", err.Error())
			task := getTask(t, e, e.candidateKey(t))
			if task.State != model.TaskStatePublishing || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
				t.Errorf("task = %s %v, want publishing with needs-owner", task.State, task.Flags)
			}
			if runs := executorRuns(t, e, task.Key, model.RunPurposeInitial); len(runs) != tc.runs {
				t.Errorf("executor runs = %+v, want %d", runs, tc.runs)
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

func TestTick_NoRecordedValueAtCorrectionPublish(t *testing.T) {
	logs := &syncBuffer{}
	// The first Executor run is recorded; the correction never asks.
	runs := 0
	run := func(ctx context.Context, inner ports.Agent, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
		if runs++; runs > 1 {
			return neverAsks(ctx, inner, r)
		}
		return inner.Run(ctx, r)
	}
	e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, nil, model.RoleExecutor, run))
	e.addInbox(t)
	e.scriptHappyPath()
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding("f1", ""))})
	e.agent.Script(model.RoleExecutor, executorFix("hello world\n", "f1", "the greeting text is final"))
	task := e.tickUntil(t, 12, model.TaskStateFixing)
	rev1 := storedChange(t, e, task.Key)
	events := len(e.rec.eventStrings())

	err := e.engine.Tick(t.Context())
	if err == nil || !strings.Contains(err.Error(), errNothingRecorded) {
		t.Fatalf("tick err = %v, want %q", err, errNothingRecorded)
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

func TestTick_LoadedValueWithNewlineInWontFixRedacted(t *testing.T) {
	const loaded = "Alpha9\nBeta8"
	logs := &syncBuffer{}
	e := newEngEnv(t, ports.WriteModeLive, func(st *daemon.Settings, d *daemon.Deps) {
		d.Secrets = fakes.NewSecrets(map[string]string{credentialName: loaded})
		withLogs(logs)(st, d)
	})
	e.addInbox(t)
	e.scriptHappyPath()
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding("f1", ""))})
	e.agent.Script(model.RoleExecutor, executorFix("hello world\n", "f1", "the key "+loaded+" is a fixture"))
	task := e.tickUntil(t, 12, model.TaskStateFixing)
	rev1 := storedChange(t, e, task.Key)
	task = e.tickUntil(t, 1, model.TaskStateCI)

	const want = "the key [redacted] is a fixture"
	reason, body := storedFinding(t, e, task, rev1, "f1").WontFixReason, changeBody(t, e, task)
	if reason != want {
		t.Errorf("stored f1 wontFixReason = %q, want %q", reason, want)
	}
	if !strings.Contains(body, "- f1: "+want) {
		t.Errorf("change body = %q, want the reason %q", body, want)
	}
	for _, part := range []string{"Alpha9", "Beta8"} {
		if strings.Contains(reason+body+logs.String(), part) {
			t.Errorf("reason, change body or logs contain %q", part)
		}
	}
}

func TestTick_SplitLoadedValueInSummaryWithheld(t *testing.T) {
	const tail = "TailMark42"
	loaded := "s" + "k-" + strings.Repeat("Qz7Xw9", 9) + tail
	logs := &syncBuffer{}
	e := newEngEnv(t, ports.WriteModeLive, func(st *daemon.Settings, d *daemon.Deps) {
		d.Secrets = fakes.NewSecrets(map[string]string{credentialName: loaded})
		withLogs(logs)(st, d)
	})
	e.addInbox(t)
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	e.agent.Script(model.RoleExecutor, executorSummary(t, "Used "+loaded[:40]+"\u200b"+loaded[40:]+" here."))
	body := changeBody(t, e, e.tickUntil(t, 8, model.TaskStateCI))
	if !strings.Contains(body, "[agent text withheld]") {
		t.Errorf("change body = %q, want the summary withheld", body)
	}
	if strings.Contains(body, tail) || strings.Contains(logs.String(), tail) {
		t.Errorf("change body or logs contain the tail of the loaded value:\n%s", body)
	}
}
