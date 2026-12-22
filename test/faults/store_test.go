package faults_test

import (
	"context"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/store"
)

// storeStub is a recording daemon.Store.
type storeStub struct{ rec *recorder }

func (s *storeStub) CreateIntent(ctx context.Context, in model.Intent) error {
	return s.rec.call("CreateIntent", ctx, in)
}

func (s *storeStub) ResolveIntent(ctx context.Context, id string, status model.IntentStatus, out store.IntentOutcome, at time.Time) error {
	return s.rec.call("ResolveIntent", ctx, id, status, out, at)
}

func (s *storeStub) CreateTask(ctx context.Context, t model.Task, ev model.Event) error {
	return s.rec.call("CreateTask", ctx, t, ev)
}

func (s *storeStub) UpdateTask(ctx context.Context, t model.Task, ev model.Event) error {
	return s.rec.call("UpdateTask", ctx, t, ev)
}

func (s *storeStub) GetTask(ctx context.Context, key model.TaskKey) (model.Task, error) {
	return filled[model.Task](), s.rec.call("GetTask", ctx, key)
}

func (s *storeStub) CreateRun(ctx context.Context, r model.Run) error {
	return s.rec.call("CreateRun", ctx, r)
}

func (s *storeStub) FinishRun(ctx context.Context, r model.Run) error {
	return s.rec.call("FinishRun", ctx, r)
}

func (s *storeStub) GetRun(ctx context.Context, id string) (model.Run, error) {
	return filled[model.Run](), s.rec.call("GetRun", ctx, id)
}

func (s *storeStub) ListRuns(ctx context.Context, key model.TaskKey) ([]model.Run, error) {
	return filled[[]model.Run](), s.rec.call("ListRuns", ctx, key)
}

func (s *storeStub) CreateChange(ctx context.Context, c model.Change) error {
	return s.rec.call("CreateChange", ctx, c)
}

func (s *storeStub) UpdateChange(ctx context.Context, c model.Change) error {
	return s.rec.call("UpdateChange", ctx, c)
}

func (s *storeStub) ListChanges(ctx context.Context, key model.TaskKey) ([]model.Change, error) {
	return filled[[]model.Change](), s.rec.call("ListChanges", ctx, key)
}

func (s *storeStub) NextReviewRound(ctx context.Context, key model.TaskKey, changeID string, role model.Role) (int, error) {
	return filled[int](), s.rec.call("NextReviewRound", ctx, key, changeID, role)
}

func (s *storeStub) CreateReview(ctx context.Context, r model.Review, findings []model.Finding) error {
	return s.rec.call("CreateReview", ctx, r, findings)
}

func (s *storeStub) ListReviews(ctx context.Context, key model.TaskKey, changeID string) ([]model.Review, error) {
	return filled[[]model.Review](), s.rec.call("ListReviews", ctx, key, changeID)
}

func (s *storeStub) ListFindings(ctx context.Context, reviewID string) ([]model.Finding, error) {
	return filled[[]model.Finding](), s.rec.call("ListFindings", ctx, reviewID)
}

func (s *storeStub) SetWontFixReasons(ctx context.Context, key model.TaskKey, reviewID string, reasons map[string]string) error {
	return s.rec.call("SetWontFixReasons", ctx, key, reviewID, reasons)
}

func (s *storeStub) CreateBaseMerge(ctx context.Context, bm store.BaseMerge) error {
	return s.rec.call("CreateBaseMerge", ctx, bm)
}

func (s *storeStub) ListBaseMerges(ctx context.Context, key model.TaskKey, changeID string) ([]store.BaseMerge, error) {
	return filled[[]store.BaseMerge](), s.rec.call("ListBaseMerges", ctx, key, changeID)
}

func (s *storeStub) PendingIntents(ctx context.Context) ([]model.Intent, error) {
	return filled[[]model.Intent](), s.rec.call("PendingIntents", ctx)
}

func (s *storeStub) ListIntents(ctx context.Context, key model.TaskKey) ([]model.Intent, error) {
	return filled[[]model.Intent](), s.rec.call("ListIntents", ctx, key)
}

func (s *storeStub) RecordFlake(ctx context.Context, f store.Flake) error {
	return s.rec.call("RecordFlake", ctx, f)
}

func (s *storeStub) ListFlakes(ctx context.Context, key model.TaskKey) ([]store.Flake, error) {
	return filled[[]store.Flake](), s.rec.call("ListFlakes", ctx, key)
}

func (s *storeStub) AppendEvent(ctx context.Context, ev model.Event) error {
	return s.rec.call("AppendEvent", ctx, ev)
}

func (s *storeStub) ListTasks(ctx context.Context) ([]model.Task, error) {
	return filled[[]model.Task](), s.rec.call("ListTasks", ctx)
}

func (s *storeStub) ListEvents(ctx context.Context, key model.TaskKey) ([]model.Event, error) {
	return filled[[]model.Event](), s.rec.call("ListEvents", ctx, key)
}

func (s *storeStub) ListChangesSince(ctx context.Context, kind model.ChangeKind, since time.Time) ([]model.Change, error) {
	return filled[[]model.Change](), s.rec.call("ListChangesSince", ctx, kind, since)
}

func (s *storeStub) FindChangeByMergeSHA(ctx context.Context, mergeSHA string) (model.Change, error) {
	return filled[model.Change](), s.rec.call("FindChangeByMergeSHA", ctx, mergeSHA)
}

func (s *storeStub) SetPauseReason(ctx context.Context, reason model.PauseReason, detail string, at time.Time) (bool, error) {
	return filled[bool](), s.rec.call("SetPauseReason", ctx, reason, detail, at)
}

func (s *storeStub) ListPauseReasons(ctx context.Context) ([]store.PauseReason, error) {
	return filled[[]store.PauseReason](), s.rec.call("ListPauseReasons", ctx)
}

func (s *storeStub) ClearPauseReasons(ctx context.Context, reasons ...model.PauseReason) ([]model.PauseReason, error) {
	return filled[[]model.PauseReason](), s.rec.call("ClearPauseReasons", ctx, reasons)
}

func (s *storeStub) ListQuestions(ctx context.Context, key model.TaskKey) ([]model.Question, error) {
	return filled[[]model.Question](), s.rec.call("ListQuestions", ctx, key)
}

func (s *storeStub) AskQuestion(ctx context.Context, t model.Task, q model.Question, ev model.Event) error {
	return s.rec.call("AskQuestion", ctx, t, q, ev)
}

func (s *storeStub) AnswerQuestion(ctx context.Context, t model.Task, q model.Question, ev model.Event) error {
	return s.rec.call("AnswerQuestion", ctx, t, q, ev)
}
