package e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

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
