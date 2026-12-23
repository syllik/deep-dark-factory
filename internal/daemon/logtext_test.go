package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// These tests check that no text an agent or its adapter wrote reaches the
// daemon log or an error of Tick uncleaned (#224).

// rawAgentResult is a run that receives its credential and returns result as
// it is, with no error: the wrapped fake agent would validate it.
func rawAgentResult(result string) agentRun {
	return func(ctx context.Context, _ ports.Agent, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
		if _, err := r.Credentials.Credential(ctx); err != nil {
			return ports.AgentRunResult{}, err
		}
		return ports.AgentRunResult{Result: []byte(result)}, nil
	}
}

// failedRun is a run that receives its credential and fails with err.
func failedRun(err error) agentRun {
	return func(ctx context.Context, _ ports.Agent, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
		if _, cerr := r.Credentials.Credential(ctx); cerr != nil {
			return ports.AgentRunResult{}, cerr
		}
		return ports.AgentRunResult{}, err
	}
}

// wantNoSecrets checks that text holds neither secret value.
func wantNoSecrets(t *testing.T, what, text string) {
	t.Helper()
	wantNoLoaded(t, what, text)
	if strings.Contains(text, childToken) {
		t.Errorf("%s contains the token-shaped value:\n%s", what, text)
	}
}

// logLines returns the log lines that hold every part.
func logLines(logs *syncBuffer, parts ...string) []string {
	var out []string
	for l := range strings.SplitSeq(logs.String(), "\n") {
		if l != "" && !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(l, p) }) {
			out = append(out, l)
		}
	}
	return out
}

// tickToOwner ticks until the task has needs-owner and returns it.
func tickToOwner(t *testing.T, e *engEnv, n int) model.Task {
	t.Helper()
	return (&stopEnv{engEnv: e}).tickUntilFlagged(t, n)
}

// roleRunErrors returns the stored errors of the runs of role.
func roleRunErrors(t *testing.T, e *engEnv, key model.TaskKey, role model.Role) []string {
	t.Helper()
	runs, err := e.store.ListRuns(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range runs {
		if r.Role == role {
			out = append(out, r.Error)
		}
	}
	return out
}

func TestTick_InvalidResultTextNotLogged(t *testing.T) {
	both := loadedValue + " " + childToken
	finding := `{"id":"` + both + `","severity":"P3","category":"docs","evidence":"e"}`
	for _, tc := range []struct {
		name, result, detail string
		role                 model.Role
	}{
		{"property name", `{"schema":"ddf.planner.result/v1","verdict":"ASK","question":"q","` + both + `":1}`,
			"schema rule #/additionalProperties", model.RolePlanner},
		{"enum value", `{"schema":"ddf.planner.result/v1","verdict":"` + both + `"}`,
			"schema rule #/properties/verdict/enum", model.RolePlanner},
		{"duplicate finding id", `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"APPROVE","findings":[` + finding + `,` + finding + `]}`,
			"findings[1]: duplicate id", model.RoleR1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, nil, tc.role, rawAgentResult(tc.result)))
			e.addInbox(t)
			if tc.role != model.RolePlanner {
				e.scriptHappyPath()
			}
			task := tickToOwner(t, e, 10)
			for _, msg := range []string{`msg="invalid agent result; retrying"`, `msg="invalid agent result"`} {
				if l := logLines(logs, msg, tc.detail, "class=fatal"); len(l) != 1 {
					t.Errorf("lines with %s, class=fatal and %q = %q, want one", msg, tc.detail, l)
				}
			}
			wantNoSecrets(t, "logs", logs.String())
			if got := roleRunErrors(t, e, task.Key, tc.role); !slices.Equal(got, []string{"invalid result", "invalid result"}) {
				t.Errorf("stored run errors = %q, want two times invalid result", got)
			}
		})
	}
}

func TestTick_InvalidResultEscapedValueNotLogged(t *testing.T) {
	// Go quoting changes this value, so a Redactor would not find it in a
	// schema error; no part of it may be logged at all.
	const head, tail = "quoted-head-part", "distinctive-tail-part"
	value := head + `"` + `\` + tail
	res, err := json.Marshal(map[string]any{"schema": "ddf.planner.result/v1", "verdict": "ASK", "question": "q", value: 1})
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	secrets := fakes.NewSecrets(map[string]string{credentialName: value})
	e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, secrets, model.RolePlanner, rawAgentResult(string(res))))
	e.addInbox(t)
	tickToOwner(t, e, 5)
	if l := logLines(logs, "invalid agent result", "#/additionalProperties"); len(l) != 2 {
		t.Errorf("invalid result lines = %q, want two", l)
	}
	for _, part := range []string{head, tail} {
		if strings.Contains(logs.String(), part) {
			t.Errorf("logs contain %q of the loaded value:\n%s", part, logs.String())
		}
	}
}

func TestTick_AgentFailureTextNotLogged(t *testing.T) {
	text := errors.New("cli stderr: key " + loadedValue + " token " + childToken)
	cases := map[string]struct {
		err   error
		class string
	}{"plain error": {text, "fatal"}}
	for _, c := range []ports.AgentFailureClass{ports.AgentFailureCredential, ports.AgentFailureRateLimited,
		ports.AgentFailureRetryable, ports.AgentFailureFatal} {
		cases[string(c)] = struct {
			err   error
			class string
		}{&ports.AgentFailure{Class: c, Err: text}, string(c)}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			logs := &syncBuffer{}
			e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, nil, model.RolePlanner, failedRun(tc.err)))
			e.addInbox(t)
			task := tickToOwner(t, e, 5)
			if l := logLines(logs, `msg="agent run failed"`, "class="+tc.class); len(l) != 1 {
				t.Errorf("agent run failed lines with class=%s = %q, want one", tc.class, l)
			}
			wantNoSecrets(t, "logs", logs.String())
			if got := roleRunErrors(t, e, task.Key, model.RolePlanner); !slices.Equal(got, []string{"agent failure: " + tc.class}) {
				t.Errorf("stored run errors = %q, want agent failure: %s", got, tc.class)
			}
		})
	}
}

// plannerSays is a Planner result with verdict and text as its question or
// reason.
func plannerSays(t *testing.T, verdict model.PlannerVerdict, text string) []byte {
	t.Helper()
	field := "question"
	if verdict == model.PlannerVerdictReject {
		field = "reason"
	}
	b, err := json.Marshal(map[string]string{"schema": "ddf.planner.result/v1", "verdict": string(verdict), field: text})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTick_PlannerTextCleanedInLog(t *testing.T) {
	asks := func(ctx context.Context, inner ports.Agent, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
		return inner.Run(ctx, r)
	}
	// splitLoaded ends in a closing keyword: the sanitizer joins its split
	// copy and rewrites it in the same pass, so the text does not settle.
	const splitLoaded = "test-Kz7-fix"
	for _, tc := range []struct {
		name, loaded, text, want string
		run                      agentRun
	}{
		{"both values", loadedValue, "Use " + loadedValue + " or " + childToken + "?", "Use [redacted] or [redacted]?", asks},
		{"harmless", loadedValue, "Which file?", "Which file?", asks},
		{"split and joined", loadedValue, "Use test-sec[skip ci]ret-agent?", "Use [redacted]?", asks},
		{"does not settle", splitLoaded, "Use test-K\u200bz7-fix #12?", publisher.Withheld, asks},
		{"no credential recorded", loadedValue, "Use " + loadedValue + "?", publisher.Withheld, neverAsks},
		{"only hidden characters", loadedValue, "\u200b\u2060", publisher.Withheld, asks},
	} {
		for _, verdict := range []model.PlannerVerdict{model.PlannerVerdictAsk, model.PlannerVerdictReject} {
			t.Run(string(verdict)+" "+tc.name, func(t *testing.T) {
				logs := &syncBuffer{}
				secrets := fakes.NewSecrets(map[string]string{credentialName: tc.loaded})
				e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, secrets, model.RolePlanner, tc.run))
				e.addInbox(t)
				e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerSays(t, verdict, tc.text)})
				task := tickToOwner(t, e, 5)
				if task.State != model.TaskStatePlanning || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
					t.Errorf("task = %s %v, want planning with needs-owner", task.State, task.Flags)
				}
				if l := logLines(logs, `msg="task flagged"`, fmt.Sprintf("reason=%q", tc.want)); len(l) != 1 {
					t.Errorf("logs have no task flagged line with reason %q:\n%s", tc.want, logs.String())
				}
				wantNoSecrets(t, "logs", logs.String())
				if qs := questionsOf(t, e, task.Key); len(qs) != 0 {
					t.Errorf("questions = %+v, want none", qs)
				}
				if task.Spec != "" || len(task.AgentDefaults) != 0 || len(task.Children) != 0 {
					t.Errorf("task = %+v, want no stored Planner text", task)
				}
			})
		}
	}
}

func TestTick_FindingIDsNotLogged(t *testing.T) {
	t.Run("loop guard", func(t *testing.T) {
		logs := &syncBuffer{}
		e := newEngEnv(t, ports.WriteModeLive, withLogs(logs))
		e.addInbox(t)
		e.scriptHappyPath()
		first := "f1-" + loadedValue
		e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding(first, ""))},
			fakes.AgentStep{Result: []byte(reviewerFinding("f2-"+loadedValue, first))})
		e.agent.Script(model.RoleExecutor, executorFix("hello world\n"))
		task := tickToOwner(t, e, 20)
		if task.State != model.TaskStateReview {
			t.Errorf("task = %s %v, want review", task.State, task.Flags)
		}
		if l := logLines(logs, "task flagged", "fix loop: r1 findings[0] continues a blocking prior finding"); len(l) != 1 {
			t.Errorf("logs do not name the loop:\n%s", logs.String())
		}
		wantNoLoaded(t, "logs", logs.String())
	})
	t.Run("priorId on a first review", func(t *testing.T) {
		logs := &syncBuffer{}
		e := newEngEnv(t, ports.WriteModeLive, withLogs(logs))
		e.addInbox(t)
		e.scriptHappyPath()
		e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerFinding("f1", "f0-"+loadedValue))})
		tickToOwner(t, e, 12)
		if l := logLines(logs, "task flagged", "review results: ", "r1: findings[0]: priorId without a prior review"); len(l) != 1 {
			t.Errorf("logs do not name the finding position:\n%s", logs.String())
		}
		wantNoLoaded(t, "logs", logs.String())
	})
}

func TestTick_DuplicateMemberIsInvalidResult(t *testing.T) {
	twice := func(result string) string {
		return strings.Replace(result, `"verdict":`, `"verdict":"`+loadedValue+`","verdict":`, 1)
	}
	for _, tc := range []struct {
		role   model.Role
		result string
		state  model.TaskState
	}{
		{model.RolePlanner, plannerReady, model.TaskStatePlanning},
		{model.RoleExecutor, executorComplete, model.TaskStateRunning},
		{model.RoleR1, reviewerApprove, model.TaskStateReview},
	} {
		t.Run(string(tc.role), func(t *testing.T) {
			logs := &syncBuffer{}
			e := newEngEnv(t, ports.WriteModeLive, withAgentRun(logs, nil, tc.role, rawAgentResult(twice(tc.result))))
			e.addInbox(t)
			e.scriptHappyPath()
			task := tickToOwner(t, e, 10)
			if task.State != tc.state || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
				t.Errorf("task = %s %v, want %s with needs-owner", task.State, task.Flags, tc.state)
			}
			if got := roleRunErrors(t, e, task.Key, tc.role); !slices.Equal(got, []string{"invalid result", "invalid result"}) {
				t.Errorf("stored run errors = %q, want two times invalid result", got)
			}
			for _, msg := range []string{`msg="invalid agent result; retrying"`, `msg="invalid agent result"`} {
				if l := logLines(logs, msg, "duplicate member"); len(l) != 1 {
					t.Errorf("lines with %s and duplicate member = %q, want one", msg, l)
				}
			}
			wantNoLoaded(t, "logs", logs.String())
		})
	}
}
