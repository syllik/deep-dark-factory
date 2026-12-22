package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/config"
	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// maxAttempts is the first run plus the invalid-result retry (spec §5.3).
const maxAttempts = 2

// credentialSource reads the routed entry's credential from the secrets
// port on demand.
type credentialSource struct {
	secrets ports.Secrets
	name    string
}

// Credential implements ports.CredentialSource.
func (c credentialSource) Credential(ctx context.Context) (ports.Secret, error) {
	s, err := c.secrets.Read(ctx, c.name)
	if err != nil {
		return ports.Secret{}, fmt.Errorf("read credential %s: %w", c.name, err)
	}
	return s, nil
}

// agentCredentialName is the secrets-port name of the agent credential of
// provider: the value loaded into every run routed to provider.
func agentCredentialName(provider string) string {
	return "agent/" + provider
}

// runSpec is what one agent run works on. Planner and executor runs leave
// Revision nil and HeadSHA empty; Deep routes a reviewer to the deep tier
// when its role has no preferred entry. KeepOpen leaves the succeeded final
// attempt running in the store: the caller finishes it (a sync batch decides
// between succeeded and discarded only after its workflow check).
type runSpec struct {
	Role      model.Role
	Purpose   model.RunPurpose
	Brief     []byte
	Workspace fs.FS
	Revision  *int
	HeadSHA   string
	Deep      bool
	KeepOpen  bool
}

// Fixed error texts of failed runs. They never carry adapter error text.
const (
	runErrTimeout       = "run timeout"
	runErrInvalidResult = "invalid result"
	runErrValidation    = "result validation error"
	runErrAgentFailure  = "agent failure: "
)

// agentRun is one agent run as its caller uses it: the result, the stored run
// that produced it and the credential values that run received. loaded lives
// in memory only. Never pass an agentRun to a log or fmt call: fmt would
// print the bytes of a Secret in an unexported field.
type agentRun struct {
	res    ports.AgentRunResult
	run    model.Run
	loaded []ports.Secret
}

// runAgent runs rs.Role for t with at most one retry. Every attempt is
// checked against the run bounds (lifecycle.CheckStart) before it starts and
// is persisted as a run: created running, finished with its outcome. The run
// counts for the current change of t, or for the next one when it has none. The run
// timeout is judged from clock readings only: no wall-clock deadline is set
// on ctx, and lifecycle.CheckRunTimeout runs after Agent.Run returns. A
// non-nil owner is the outcome to apply to t instead of using ar.res
// (needs-owner); err means the run could not be decided. On success ar.run
// is the finished, succeeded run of ar.res (with rs.KeepOpen: the run as it
// would finish, still running in the store); with an owner outcome it is the
// last finished run, or the zero run when the bounds refused the start.
// ar.loaded holds the values of the attempt that produced ar.res only: every
// attempt has its own recordingSource.
func (e *Engine) runAgent(ctx context.Context, t model.Task, status lifecycle.Status, rs runSpec) (ar agentRun, owner *lifecycle.Outcome, err error) {
	limit, kind, err := e.roleLimit(rs.Role)
	if err != nil {
		return agentRun{}, nil, err
	}
	entry, adapter, err := e.routingEntry(rs.Role, rs.Deep)
	if err != nil {
		return agentRun{}, nil, err
	}
	inner := credentialSource{secrets: e.deps.Secrets, name: agentCredentialName(entry.Provider)}
	tc, err := e.storedChanges(ctx, t.Key)
	if err != nil {
		return agentRun{}, nil, fmt.Errorf("run %s: %w", rs.Role, err)
	}
	l := e.settings.Limits
	var last model.Run
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		runs, err := e.deps.Store.ListRuns(ctx, t.Key)
		if err != nil {
			return agentRun{}, nil, fmt.Errorf("run %s: %w", rs.Role, err)
		}
		next := model.Run{Key: t.Key, ID: e.deps.IDs.NewID(), Role: rs.Role, Purpose: rs.Purpose, Revision: rs.Revision, ChangeNumber: tc.number(),
			Attempt: attempt, HeadSHA: rs.HeadSHA, Status: model.RunStatusRunning, Provider: entry.Provider,
			Routing:   model.RoutingEntry{Adapter: adapter, Provider: entry.Provider, Model: entry.Model, Effort: entry.Effort},
			StartedAt: e.deps.Clock.Now()}
		log := e.deps.Logger.With("key", string(t.Key), "role", string(rs.Role), "runId", next.ID, "attempt", attempt)
		o, err := lifecycle.CheckStart(status, runs, next, l)
		if err != nil {
			return agentRun{}, nil, fmt.Errorf("run %s %s: %w", rs.Role, next.ID, err)
		}
		if o.Flag != "" {
			log.Warn("agent run refused by the run bounds", "reason", o.Reason)
			return agentRun{run: last}, &o, nil
		}
		if err := e.deps.Store.CreateRun(ctx, next); err != nil {
			return agentRun{}, nil, fmt.Errorf("run %s %s: %w", rs.Role, next.ID, err)
		}
		creds := &recordingSource{inner: inner}
		res, runErr := e.deps.Agent.Run(ctx, ports.AgentRunRequest{
			Role: rs.Role, Entry: entry, Brief: rs.Brief, Workspace: rs.Workspace,
			Limits:      ports.AgentLimits{Timeout: limit, MaxSubagentsPerRun: e.settings.Routing.Limits.MaxSubagentsPerRun},
			Credentials: creds, Key: t.Key, RunID: next.ID,
		})
		loaded := creds.loaded()
		d, err := e.decideRun(status, next, kind, res, runErr)
		if err != nil {
			return agentRun{}, nil, err
		}
		last = finishedRun(next, res, d, e.deps.Clock.Now())
		keep := rs.KeepOpen && d.err == nil && !d.retry && d.owner == nil
		if !keep {
			if err := e.deps.Store.FinishRun(ctx, last); err != nil {
				return agentRun{}, nil, fmt.Errorf("run %s %s: %w", rs.Role, next.ID, err)
			}
		}
		switch {
		case d.err != nil:
			return agentRun{}, nil, d.err
		case d.retry:
			log.Warn(d.logMsg+"; retrying", "limit", limit, "class", string(d.class), "detail", d.detail)
			continue
		case d.owner != nil:
			log.Warn(d.logMsg, "limit", limit, "reason", d.owner.Reason,
				"class", string(d.class), "detail", d.detail)
			return agentRun{res: res, run: last, loaded: loaded}, d.owner, nil
		}
		return agentRun{res: res, run: last, loaded: loaded}, nil, nil
	}
	return agentRun{run: last}, ownerOutcome(status, fmt.Sprintf("%s run: no valid result after %d attempts", rs.Role, maxAttempts)), nil
}

// runDecision is how one finished attempt ends: its stored failure (class
// and fixed error text, both empty on success) and its route.
type runDecision struct {
	class  model.FailureClass
	errMsg string
	retry  bool
	owner  *lifecycle.Outcome
	// err is an undecidable result; the run is still finished first.
	err    error
	logMsg string
	// detail is logged with logMsg. It is DDF-written text only, never text
	// of an agent or its adapter: empty for a timeout and an agent failure.
	detail string
}

// decideRun judges one returned attempt: the run timeout first, then an
// agent failure, then the result's validity.
func (e *Engine) decideRun(status lifecycle.Status, r model.Run, kind model.ResultKind, res ports.AgentRunResult, runErr error) (runDecision, error) {
	l := e.settings.Limits
	o, err := lifecycle.CheckRunTimeout(status, r, l, e.deps.Clock.Now())
	if err != nil {
		return runDecision{}, fmt.Errorf("run %s %s: %w", r.Role, r.ID, err)
	}
	if o.Action == lifecycle.ActionRetry || o.Flag != "" {
		d := runDecision{class: model.FailureClassFatal, errMsg: runErrTimeout, logMsg: "agent run timed out"}
		if o.Action == lifecycle.ActionRetry {
			d.retry = true
		} else {
			d.owner = &o
		}
		return d, nil
	}
	if runErr != nil {
		// Only the class is used: the error text may hold CLI output.
		class := ports.AgentFailureFatal
		var af *ports.AgentFailure
		if errors.As(runErr, &af) {
			class = af.Class
		}
		fc, perr := model.ParseFailureClass(string(class))
		if perr != nil {
			fc = model.FailureClassFatal
		}
		return runDecision{class: fc, errMsg: runErrAgentFailure + string(fc), logMsg: "agent run failed",
			owner: ownerOutcome(status, fmt.Sprintf("%s run failed: %s", r.Role, fc))}, nil
	}
	valErr := e.deps.Validator.Validate(kind, res.Result)
	if valErr == nil {
		return runDecision{}, nil
	}
	if !errors.Is(valErr, model.ErrInvalidResult) {
		return runDecision{class: model.FailureClassFatal, errMsg: runErrValidation,
			err: fmt.Errorf("run %s %s: %w", r.Role, r.ID, valErr)}, nil
	}
	o, err = lifecycle.CheckRetry(status, r, l)
	if err != nil {
		return runDecision{}, fmt.Errorf("run %s %s: %w", r.Role, r.ID, err)
	}
	d := runDecision{class: model.FailureClassFatal, errMsg: runErrInvalidResult, logMsg: "invalid agent result", detail: valErr.Error()}
	if o.Action == lifecycle.ActionRetry {
		d.retry = true
	} else {
		d.owner = &o
	}
	return d, nil
}

// decodeResult decodes the validated result data of kind into v. The JSON
// error is dropped: a result with a duplicate member passes the schema with
// its last value, while an enum decoder refuses the first one and quotes it.
func decodeResult(kind model.ResultKind, data []byte, v any) error {
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("decode %s result: %w", kind, model.ErrInvalidResult)
	}
	return nil
}

// finishedRun is r finished at now with the outcome d and the usage and
// digests of res.
func finishedRun(r model.Run, res ports.AgentRunResult, d runDecision, now time.Time) model.Run {
	r.FinishedAt = &now
	r.Status = model.RunStatusSucceeded
	if d.errMsg != "" {
		r.Status, r.FailureClass, r.Error = model.RunStatusFailed, d.class, d.errMsg
	}
	if u := res.Usage; u.InputTokens != 0 || u.OutputTokens != 0 {
		r.Usage = &model.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
	}
	r.ResultDigest, r.PatchDigest = digest(res.Result), digest(res.Patch)
	return r
}

// digest is the lowercase hex SHA-256 of b, or "" for empty b.
func digest(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ownerOutcome is the needs-owner outcome for a task staying in place.
func ownerOutcome(s lifecycle.Status, reason string) *lifecycle.Outcome {
	return &lifecycle.Outcome{State: s.State, Flag: model.TaskFlagNeedsOwner, Reason: reason}
}

// roleLimit returns the run timeout and the result kind of role.
func (e *Engine) roleLimit(role model.Role) (time.Duration, model.ResultKind, error) {
	l := e.settings.Limits
	switch role {
	case model.RolePlanner:
		return l.PlannerTimeout, model.ResultKindPlanner, nil
	case model.RoleExecutor:
		return l.ExecutorTimeout, model.ResultKindExecutor, nil
	case model.RoleR1, model.RoleR2:
		return l.ReviewerTimeout, model.ResultKindReviewer, nil
	}
	return 0, "", fmt.Errorf("run agent: unknown role %q", role)
}

// routingEntry returns the role's first preferred entry, else the first
// deep-tier entry when deep, else the first standard-tier entry (spec §7.2),
// with that entry's adapter.
func (e *Engine) routingEntry(role model.Role, deep bool) (ports.RoutingEntry, string, error) {
	r := e.settings.Routing
	var pref config.RolePreference
	switch role {
	case model.RolePlanner:
		pref = r.Roles.Planner
	case model.RoleExecutor:
		pref = r.Roles.Executor
	case model.RoleR1:
		pref = r.Roles.R1
	case model.RoleR2:
		pref = r.Roles.R2
	default:
		return ports.RoutingEntry{}, "", fmt.Errorf("routing entry: unknown role %q", role)
	}
	entries, tier := pref.Prefer, "preferred"
	if len(entries) == 0 {
		entries, tier = r.Tiers.Standard, "standard-tier"
		if deep {
			entries, tier = r.Tiers.Deep, "deep-tier"
		}
	}
	if len(entries) == 0 {
		return ports.RoutingEntry{}, "", fmt.Errorf("routing entry: no preferred or %s entry for role %s", tier, role)
	}
	en := entries[0]
	if en.Provider == "" {
		return ports.RoutingEntry{}, "", fmt.Errorf("routing entry: empty provider for role %s", role)
	}
	return ports.RoutingEntry{Provider: en.Provider, Model: en.Model, Effort: string(en.Effort)}, en.Adapter, nil
}
