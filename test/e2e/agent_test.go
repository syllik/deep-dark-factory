package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// Scripted agent results; their shapes follow the role result schemas.
const (
	plannerReady = `{"schema":"ddf.planner.result/v1","verdict":"READY","spec":"Add hello.txt with a greeting.",` +
		`"acceptance":["hello.txt exists"],"riskProposal":"low","zones":["greetings"]}`
	reviewerApproveR1 = `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"APPROVE","findings":[],` +
		`"hardStopChecklist":[{"item":"secrets","status":"clear"}]}`
	reviewerApproveR2 = `{"schema":"ddf.reviewer.result/v1","role":"r2","verdict":"APPROVE","findings":[],` +
		`"hardStopChecklist":[{"item":"secrets","status":"clear"}]}`
)

// plannerDecompose is a DECOMPOSE result with n children "Child 1".."Child n".
func plannerDecompose(n int) []byte {
	var cs []string
	for i := 1; i <= n; i++ {
		cs = append(cs, fmt.Sprintf(`{"title":"Child %d","spec":"Do part %d."}`, i, i))
	}
	return []byte(`{"schema":"ddf.planner.result/v1","verdict":"DECOMPOSE","children":[` + strings.Join(cs, ",") + `]}`)
}

// executorWrite is a COMPLETE Executor step whose patch writes content to
// hello.txt.
func executorWrite(summary, content string) fakes.AgentStep {
	res := fmt.Sprintf(`{"schema":"ddf.executor.result/v1","verdict":"COMPLETE","summary":%q,`, summary) +
		`"verify":{"commands":["make verify"],"passed":true}}`
	return fakes.AgentStep{Result: []byte(res), Edits: []fakes.FileEdit{{Path: "hello.txt", Content: []byte(content)}}}
}

// reviewerFinding is an r1 REQUEST_CHANGES with one blocking P1 finding id,
// continuing priorID when it is not empty.
func reviewerFinding(id, priorID string) fakes.AgentStep {
	prior := ""
	if priorID != "" {
		prior = fmt.Sprintf(`,"priorId":%q`, priorID)
	}
	res := `{"schema":"ddf.reviewer.result/v1","role":"r1","verdict":"REQUEST_CHANGES",` +
		fmt.Sprintf(`"findings":[{"id":%q%s,"severity":"P1","category":"correctness","evidence":"greeting %s is wrong.",`, id, prior, id) +
		`"location":"hello.txt:1","fixHint":"say hello world"}],"hardStopChecklist":[{"item":"secrets","status":"clear"}]}`
	return fakes.AgentStep{Result: []byte(res)}
}

// scriptPlanAndRun queues a READY plan and a COMPLETE executor run that
// writes hello.txt.
func (e *env) scriptPlanAndRun() {
	e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
	e.agent.Script(model.RoleExecutor, executorWrite("Added hello.txt.", "hello\n"))
}

// script queues a READY plan, a COMPLETE executor run that writes
// hello.txt, and approvals from r1 and r2. A low-risk change needs only r1
// (spec §6.2); r2 is scripted too so the path holds for a standard class.
func (e *env) script() {
	e.scriptPlanAndRun()
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApproveR1)})
	e.agent.Script(model.RoleR2, fakes.AgentStep{Result: []byte(reviewerApproveR2)})
}

// callsOf returns the recorded agent calls of role in call order.
func (e *env) callsOf(role model.Role) []ports.AgentRunRequest {
	var out []ports.AgentRunRequest
	for _, c := range e.agent.Calls() {
		if c.Role == role {
			out = append(out, c)
		}
	}
	return out
}

// decodeBrief decodes a run brief into v.
func decodeBrief(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("decode brief %s: %v", b, err)
	}
}

// agentHook changes one run of a role on top of the scripted fake agent:
// Advance moves the fake clock forward before the run; Raw, when set, is
// returned as the result as is, without the fake agent (so no script step
// is used, no call is recorded and nothing is validated); Plant files are
// written by the run in addition to the scripted step's patch (Executor
// only; their paths must differ from the step's edits).
type agentHook struct {
	Advance time.Duration
	Raw     []byte
	Plant   []fakes.FileEdit
}

// hookAgent is the Agent port of the env: a ports.Agent over *fakes.Agent
// that applies the queued hooks of each role, one per run, in order.
type hookAgent struct {
	inner *fakes.Agent
	clock *fakes.Clock

	mu    sync.Mutex
	hooks map[model.Role][]agentHook
}

var _ ports.Agent = (*hookAgent)(nil)

func newHookAgent(inner *fakes.Agent, clock *fakes.Clock) *hookAgent {
	return &hookAgent{inner: inner, clock: clock, hooks: map[model.Role][]agentHook{}}
}

// on queues hooks for the next runs of role.
func (a *hookAgent) on(role model.Role, hooks ...agentHook) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hooks[role] = append(a.hooks[role], hooks...)
}

func (a *hookAgent) pop(role model.Role) (agentHook, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.hooks[role]
	if len(q) == 0 {
		return agentHook{}, false
	}
	a.hooks[role] = q[1:]
	return q[0], true
}

// Run implements ports.Agent.
func (a *hookAgent) Run(ctx context.Context, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
	h, ok := a.pop(r.Role)
	if !ok {
		return a.inner.Run(ctx, r)
	}
	if h.Advance > 0 {
		if err := a.clock.Advance(h.Advance); err != nil {
			return ports.AgentRunResult{}, &ports.AgentFailure{Class: ports.AgentFailureFatal, Err: err}
		}
	}
	if h.Raw != nil {
		return ports.AgentRunResult{Result: append([]byte(nil), h.Raw...)}, nil
	}
	res, err := a.inner.Run(ctx, r)
	if err != nil || len(h.Plant) == 0 {
		return res, err
	}
	p, err := fakes.BuildPatch(r.Workspace, h.Plant)
	if err != nil {
		return ports.AgentRunResult{}, &ports.AgentFailure{Class: ports.AgentFailureFatal, Err: fmt.Errorf("plant files: %w", err)}
	}
	res.Patch = append(res.Patch, p...)
	return res, nil
}
