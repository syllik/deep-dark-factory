package daemon_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/daemon"
)

// noPendingStore hides every pending intent from PendingIntents, so the
// tick steps a task whose intent is still pending; the recovery decision
// itself must refuse such a task.
type noPendingStore struct{ daemon.Store }

func (noPendingStore) PendingIntents(context.Context) ([]model.Intent, error) { return nil, nil }

// pubEnv is an engine with one intake task, left in publishing as a
// restart leaves it, and the engine's logs.
type pubEnv struct {
	*engEnv
	logs *syncBuffer
	task model.Task
	seq  int
}

// newPubEnv takes one task in and stores it in publishing; hidePending
// wraps the store in noPendingStore.
func newPubEnv(t *testing.T, hidePending bool) *pubEnv {
	t.Helper()
	logs := &syncBuffer{}
	e := newEngEnv(t, ports.WriteModeLive, func(s *daemon.Settings, d *daemon.Deps) {
		withLogs(logs)(s, d)
		if hidePending {
			d.Store = noPendingStore{Store: d.Store}
		}
	})
	e.addInbox(t)
	if err := e.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.key = e.candidateKey(t)
	task, err := e.store.GetTask(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	task.State = model.TaskStatePublishing
	if err := e.store.UpdateTask(t.Context(), task, model.Event{Key: task.Key, Type: "transition", At: e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	return &pubEnv{engEnv: e, logs: logs, task: task}
}

func (p *pubEnv) advance(t *testing.T) {
	t.Helper()
	if err := p.clock.Advance(time.Minute); err != nil {
		t.Fatal(err)
	}
}

// executorRun stores a finished Executor run of the task started now.
func (p *pubEnv) executorRun(t *testing.T, purpose model.RunPurpose) {
	t.Helper()
	p.seq++
	run := model.Run{Key: p.task.Key, ID: fmt.Sprintf("pub-run-%d", p.seq), Role: model.RoleExecutor, Purpose: purpose,
		Attempt: 1, Status: model.RunStatusRunning, Provider: engProvider,
		Routing: model.RoutingEntry{Adapter: "fake", Provider: engProvider, Model: "fake-model"}, StartedAt: p.clock.Now()}
	if err := p.store.CreateRun(t.Context(), run); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	now := p.clock.Now()
	run.Status, run.FinishedAt = model.RunStatusSucceeded, &now
	if err := p.store.FinishRun(t.Context(), run); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
}

// intent stores an intent of the task created now; a status other than
// pending is resolved with errorClass.
func (p *pubEnv) intent(t *testing.T, id string, op model.IntentOperation, dryRun bool, status model.IntentStatus, errorClass string) {
	t.Helper()
	in := model.Intent{Key: p.task.Key, ID: id, Operation: op, Status: model.IntentStatusPending, DryRun: dryRun,
		Marker: daemon.Marker(p.task.Key), HeadSHA: strings.Repeat("a", 40), CreatedAt: p.clock.Now()}
	if err := p.store.CreateIntent(t.Context(), in); err != nil {
		t.Fatalf("CreateIntent: %v", err)
	}
	if status == model.IntentStatusPending {
		return
	}
	if err := p.store.ResolveIntent(t.Context(), id, status, store.IntentOutcome{ErrorClass: errorClass}, p.clock.Now()); err != nil {
		t.Fatalf("ResolveIntent: %v", err)
	}
}

// change stores a change of kind change for the task.
func (p *pubEnv) change(t *testing.T) {
	t.Helper()
	now := p.clock.Now()
	c := model.Change{Key: p.task.Key, ID: "change-1", Kind: model.ChangeKindChange, Branch: "ddf/" + string(p.task.Key)[:12],
		BaseBranch: engBranch, HeadSHA: strings.Repeat("b", 40), Revision: 1, Open: true, PatchID: strings.Repeat("c", 40),
		CreatedAt: now, UpdatedAt: now}
	if err := p.store.CreateChange(t.Context(), c); err != nil {
		t.Fatalf("CreateChange: %v", err)
	}
}

// mergeChange stores the merge of the task's change and its revert.
func (p *pubEnv) mergeChange(t *testing.T) {
	t.Helper()
	c := storedChange(t, p.engEnv, p.task.Key)
	now := p.clock.Now()
	c.Open, c.MergeSHA, c.MergedAt, c.UpdatedAt = false, strings.Repeat("d", 40), &now, now
	if err := p.store.UpdateChange(t.Context(), c); err != nil {
		t.Fatalf("UpdateChange: %v", err)
	}
	c.ID, c.Kind, c.Branch, c.MergeSHA, c.CreatedAt = "revert-1", model.ChangeKindRevert, "revert/1", strings.Repeat("e", 40), now
	if err := p.store.CreateChange(t.Context(), c); err != nil {
		t.Fatalf("CreateChange: %v", err)
	}
}

// wantRerun ticks once and checks that the task moved to state without a
// flag, with an Info log and no intent or forge write.
func (p *pubEnv) wantRerun(t *testing.T, state model.TaskState) {
	t.Helper()
	task := tickOnce(t, p.engEnv)
	if task.State != state || len(task.Flags) != 0 || task.HitStop {
		t.Fatalf("task = %s %v hitStop %v, want %s without flags", task.State, task.Flags, task.HitStop, state)
	}
	if !strings.Contains(p.logs.String(), "state="+string(state)) || !strings.Contains(p.logs.String(), string(task.Key)) {
		t.Errorf("logs do not name the key and the target state:\n%s", p.logs.String())
	}
	if got := p.rec.eventStrings(); len(got) != 0 {
		t.Errorf("intent and write calls = %v, want none", got)
	}
	evs, err := p.store.ListEvents(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if last := evs[len(evs)-1]; last.Type != "transition" {
		t.Errorf("last event = %s, want transition", last.Type)
	}
}

// wantPublishingOwner ticks once and checks the needs-owner outcome.
func (p *pubEnv) wantPublishingOwner(t *testing.T) {
	t.Helper()
	task := tickOnce(t, p.engEnv)
	if task.State != model.TaskStatePublishing || !slices.Equal(task.Flags, []model.TaskFlag{model.TaskFlagNeedsOwner}) {
		t.Fatalf("task = %s %v, want publishing with needs-owner", task.State, task.Flags)
	}
	if !strings.Contains(p.logs.String(), "task in publishing without its patch") {
		t.Errorf("logs do not give the publishing reason:\n%s", p.logs.String())
	}
	if got := p.rec.eventStrings(); len(got) != 0 {
		t.Errorf("intent and write calls = %v, want none", got)
	}
}

func TestTick_PublishingRerunsWithEmptyWindow(t *testing.T) {
	p := newPubEnv(t, false)
	p.executorRun(t, model.RunPurposeInitial)
	p.wantRerun(t, model.TaskStateRunning)
}

func TestTick_PublishingRerunsAfterNotAppliedIntent(t *testing.T) {
	p := newPubEnv(t, false)
	p.executorRun(t, model.RunPurposeInitial)
	p.intent(t, "push-1", model.IntentOperationPush, false, model.IntentStatusFailed, "not-applied")
	p.wantRerun(t, model.TaskStateRunning)
}

func TestTick_PublishingRerunsAfterDryRunIntent(t *testing.T) {
	p := newPubEnv(t, false)
	p.executorRun(t, model.RunPurposeInitial)
	p.intent(t, "push-1", model.IntentOperationPush, true, model.IntentStatusSucceeded, "")
	p.intent(t, "open-1", model.IntentOperationOpenChange, true, model.IntentStatusSucceeded, "")
	p.wantRerun(t, model.TaskStateRunning)
}

func TestTick_PublishingWithChangeMovesToFixing(t *testing.T) {
	p := newPubEnv(t, false)
	p.change(t)
	p.advance(t)
	p.executorRun(t, model.RunPurposeCorrection)
	p.intent(t, "push-2", model.IntentOperationPush, false, model.IntentStatusFailed, "not-applied")
	p.wantRerun(t, model.TaskStateFixing)
}

func TestTick_PublishingAfterMergedChangeReruns(t *testing.T) {
	p := newPubEnv(t, false)
	p.change(t)
	p.mergeChange(t)
	p.advance(t)
	p.executorRun(t, model.RunPurposeInitial)
	p.intent(t, "push-2", model.IntentOperationPush, false, model.IntentStatusFailed, "not-applied")
	p.wantRerun(t, model.TaskStateRunning)
}

func TestTick_PublishingSucceededIntentNeedsOwner(t *testing.T) {
	p := newPubEnv(t, false)
	p.executorRun(t, model.RunPurposeInitial)
	p.intent(t, "push-1", model.IntentOperationPush, false, model.IntentStatusSucceeded, "")
	p.wantPublishingOwner(t)
}

func TestTick_PublishingPendingIntentNeedsOwner(t *testing.T) {
	p := newPubEnv(t, true)
	p.executorRun(t, model.RunPurposeInitial)
	p.intent(t, "push-1", model.IntentOperationPush, false, model.IntentStatusPending, "")
	p.wantPublishingOwner(t)
}

func TestTick_PublishingFailedIntentOtherClassNeedsOwner(t *testing.T) {
	p := newPubEnv(t, false)
	p.executorRun(t, model.RunPurposeInitial)
	p.intent(t, "push-1", model.IntentOperationPush, false, model.IntentStatusFailed, "error")
	p.wantPublishingOwner(t)
}

func TestTick_PublishingWithoutExecutorRunNeedsOwner(t *testing.T) {
	p := newPubEnv(t, false)
	p.wantPublishingOwner(t)
}

func TestTick_PublishingIgnoresIntentsBeforeLatestExecutorRun(t *testing.T) {
	p := newPubEnv(t, false)
	p.executorRun(t, model.RunPurposeInitial)
	// A write of an earlier revision, before the latest Executor run.
	p.intent(t, "push-1", model.IntentOperationPush, false, model.IntentStatusSucceeded, "")
	p.advance(t)
	p.executorRun(t, model.RunPurposeInitial)
	p.wantRerun(t, model.TaskStateRunning)
}
