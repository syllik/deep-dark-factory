package faults

import (
	"context"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/daemon"
)

// The two store methods that write an intent; only they take a Fault.Op.
const (
	createIntent  = "CreateIntent"
	resolveIntent = "ResolveIntent"
)

// storeWrites returns the daemon.Store methods that write: those whose name
// does not start with Get, List, Find, Next or Pending.
func storeWrites() []string {
	return []string{
		createIntent,
		resolveIntent,
		"CreateTask",
		"UpdateTask",
		"CreateRun",
		"FinishRun",
		"CreateChange",
		"UpdateChange",
		"CreateReview",
		"SetWontFixReasons",
		"CreateBaseMerge",
		"RecordFlake",
		"AppendEvent",
		"SetPauseReason",
		"ClearPauseReasons",
		"AskQuestion",
		"AnswerQuestion",
	}
}

// storeWrapper is the wrapped store; the plain name belongs to the imported
// package.
type storeWrapper struct {
	in    *Injector
	inner daemon.Store
}

var _ daemon.Store = (*storeWrapper)(nil)

// Store returns inner with the fault of in.
func (in *Injector) Store(inner daemon.Store) daemon.Store {
	return &storeWrapper{in: in, inner: inner}
}

func (s *storeWrapper) CreateIntent(ctx context.Context, in model.Intent) error {
	s.in.noteIntent(in.ID, in.Operation)
	return only(s.in, write{PortStore, createIntent}, in.Operation, func() error {
		return s.inner.CreateIntent(ctx, in)
	})
}

func (s *storeWrapper) ResolveIntent(ctx context.Context, id string, status model.IntentStatus, out store.IntentOutcome, at time.Time) error {
	return only(s.in, write{PortStore, resolveIntent}, s.in.intentOp(id), func() error {
		return s.inner.ResolveIntent(ctx, id, status, out, at)
	})
}

func (s *storeWrapper) CreateTask(ctx context.Context, t model.Task, ev model.Event) error {
	return only(s.in, write{PortStore, "CreateTask"}, "", func() error {
		return s.inner.CreateTask(ctx, t, ev)
	})
}

func (s *storeWrapper) UpdateTask(ctx context.Context, t model.Task, ev model.Event) error {
	return only(s.in, write{PortStore, "UpdateTask"}, "", func() error {
		return s.inner.UpdateTask(ctx, t, ev)
	})
}

func (s *storeWrapper) GetTask(ctx context.Context, key model.TaskKey) (model.Task, error) {
	return s.inner.GetTask(ctx, key)
}

func (s *storeWrapper) CreateRun(ctx context.Context, r model.Run) error {
	return only(s.in, write{PortStore, "CreateRun"}, "", func() error {
		return s.inner.CreateRun(ctx, r)
	})
}

func (s *storeWrapper) FinishRun(ctx context.Context, r model.Run) error {
	return only(s.in, write{PortStore, "FinishRun"}, "", func() error {
		return s.inner.FinishRun(ctx, r)
	})
}

func (s *storeWrapper) GetRun(ctx context.Context, id string) (model.Run, error) {
	return s.inner.GetRun(ctx, id)
}

func (s *storeWrapper) ListRuns(ctx context.Context, key model.TaskKey) ([]model.Run, error) {
	return s.inner.ListRuns(ctx, key)
}

func (s *storeWrapper) CreateChange(ctx context.Context, c model.Change) error {
	return only(s.in, write{PortStore, "CreateChange"}, "", func() error {
		return s.inner.CreateChange(ctx, c)
	})
}

func (s *storeWrapper) UpdateChange(ctx context.Context, c model.Change) error {
	return only(s.in, write{PortStore, "UpdateChange"}, "", func() error {
		return s.inner.UpdateChange(ctx, c)
	})
}

func (s *storeWrapper) ListChanges(ctx context.Context, key model.TaskKey) ([]model.Change, error) {
	return s.inner.ListChanges(ctx, key)
}

func (s *storeWrapper) NextReviewRound(ctx context.Context, key model.TaskKey, changeID string, role model.Role) (int, error) {
	return s.inner.NextReviewRound(ctx, key, changeID, role)
}

func (s *storeWrapper) CreateReview(ctx context.Context, r model.Review, findings []model.Finding) error {
	return only(s.in, write{PortStore, "CreateReview"}, "", func() error {
		return s.inner.CreateReview(ctx, r, findings)
	})
}

func (s *storeWrapper) ListReviews(ctx context.Context, key model.TaskKey, changeID string) ([]model.Review, error) {
	return s.inner.ListReviews(ctx, key, changeID)
}

func (s *storeWrapper) ListFindings(ctx context.Context, reviewID string) ([]model.Finding, error) {
	return s.inner.ListFindings(ctx, reviewID)
}

func (s *storeWrapper) SetWontFixReasons(ctx context.Context, key model.TaskKey, reviewID string, reasons map[string]string) error {
	return only(s.in, write{PortStore, "SetWontFixReasons"}, "", func() error {
		return s.inner.SetWontFixReasons(ctx, key, reviewID, reasons)
	})
}

func (s *storeWrapper) CreateBaseMerge(ctx context.Context, bm store.BaseMerge) error {
	return only(s.in, write{PortStore, "CreateBaseMerge"}, "", func() error {
		return s.inner.CreateBaseMerge(ctx, bm)
	})
}

func (s *storeWrapper) ListBaseMerges(ctx context.Context, key model.TaskKey, changeID string) ([]store.BaseMerge, error) {
	return s.inner.ListBaseMerges(ctx, key, changeID)
}

func (s *storeWrapper) PendingIntents(ctx context.Context) ([]model.Intent, error) {
	return s.inner.PendingIntents(ctx)
}

func (s *storeWrapper) ListIntents(ctx context.Context, key model.TaskKey) ([]model.Intent, error) {
	return s.inner.ListIntents(ctx, key)
}

func (s *storeWrapper) RecordFlake(ctx context.Context, f store.Flake) error {
	return only(s.in, write{PortStore, "RecordFlake"}, "", func() error {
		return s.inner.RecordFlake(ctx, f)
	})
}

func (s *storeWrapper) ListFlakes(ctx context.Context, key model.TaskKey) ([]store.Flake, error) {
	return s.inner.ListFlakes(ctx, key)
}

func (s *storeWrapper) AppendEvent(ctx context.Context, ev model.Event) error {
	return only(s.in, write{PortStore, "AppendEvent"}, "", func() error {
		return s.inner.AppendEvent(ctx, ev)
	})
}

func (s *storeWrapper) ListTasks(ctx context.Context) ([]model.Task, error) {
	return s.inner.ListTasks(ctx)
}

func (s *storeWrapper) ListEvents(ctx context.Context, key model.TaskKey) ([]model.Event, error) {
	return s.inner.ListEvents(ctx, key)
}

func (s *storeWrapper) ListChangesSince(ctx context.Context, kind model.ChangeKind, since time.Time) ([]model.Change, error) {
	return s.inner.ListChangesSince(ctx, kind, since)
}

func (s *storeWrapper) FindChangeByMergeSHA(ctx context.Context, mergeSHA string) (model.Change, error) {
	return s.inner.FindChangeByMergeSHA(ctx, mergeSHA)
}

func (s *storeWrapper) SetPauseReason(ctx context.Context, reason model.PauseReason, detail string, at time.Time) (bool, error) {
	return result(s.in, write{PortStore, "SetPauseReason"}, "", func() (bool, error) {
		return s.inner.SetPauseReason(ctx, reason, detail, at)
	})
}

func (s *storeWrapper) ListPauseReasons(ctx context.Context) ([]store.PauseReason, error) {
	return s.inner.ListPauseReasons(ctx)
}

func (s *storeWrapper) ClearPauseReasons(ctx context.Context, reasons ...model.PauseReason) ([]model.PauseReason, error) {
	return result(s.in, write{PortStore, "ClearPauseReasons"}, "", func() ([]model.PauseReason, error) {
		return s.inner.ClearPauseReasons(ctx, reasons...)
	})
}

func (s *storeWrapper) ListQuestions(ctx context.Context, key model.TaskKey) ([]model.Question, error) {
	return s.inner.ListQuestions(ctx, key)
}

func (s *storeWrapper) AskQuestion(ctx context.Context, t model.Task, q model.Question, ev model.Event) error {
	return only(s.in, write{PortStore, "AskQuestion"}, "", func() error {
		return s.inner.AskQuestion(ctx, t, q, ev)
	})
}

func (s *storeWrapper) AnswerQuestion(ctx context.Context, t model.Task, q model.Question, ev model.Event) error {
	return only(s.in, write{PortStore, "AnswerQuestion"}, "", func() error {
		return s.inner.AnswerQuestion(ctx, t, q, ev)
	})
}
