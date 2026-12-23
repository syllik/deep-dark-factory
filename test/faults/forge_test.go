package faults_test

import (
	"context"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// forgeStub is a recording ports.Forge.
type forgeStub struct{ rec *recorder }

func (s *forgeStub) ListCandidateTasks(ctx context.Context) ([]ports.CandidateTask, error) {
	return filled[[]ports.CandidateTask](), s.rec.call("ListCandidateTasks", ctx)
}

func (s *forgeStub) ReadIntakeActor(ctx context.Context, source model.TaskSource) (ports.Identity, error) {
	return filled[ports.Identity](), s.rec.call("ReadIntakeActor", ctx, source)
}

func (s *forgeStub) FindChangeByTaskKey(ctx context.Context, key model.TaskKey) (change ports.ChangeInfo, found bool, err error) {
	err = s.rec.call("FindChangeByTaskKey", ctx, key)
	return filled[ports.ChangeInfo](), true, err
}

func (s *forgeStub) ReadChecks(ctx context.Context, headSHA string) ([]ports.Check, error) {
	return filled[[]ports.Check](), s.rec.call("ReadChecks", ctx, headSHA)
}

func (s *forgeStub) ReadAnswers(ctx context.Context, source model.TaskSource) ([]ports.Answer, error) {
	return filled[[]ports.Answer](), s.rec.call("ReadAnswers", ctx, source)
}

func (s *forgeStub) ReadTaskState(ctx context.Context, source model.TaskSource) (ports.SourceState, error) {
	return filled[ports.SourceState](), s.rec.call("ReadTaskState", ctx, source)
}

func (s *forgeStub) FindTaskByKey(ctx context.Context, key model.TaskKey) (source model.TaskSource, found bool, err error) {
	err = s.rec.call("FindTaskByKey", ctx, key)
	return filled[model.TaskSource](), true, err
}

func (s *forgeStub) CreateTask(ctx context.Context, mode ports.WriteMode, t ports.NewTask) (model.TaskSource, error) {
	return filled[model.TaskSource](), s.rec.call("CreateTask", ctx, mode, t)
}

func (s *forgeStub) PublishChange(ctx context.Context, mode ports.WriteMode, r ports.PublishRequest) (ports.ChangeInfo, error) {
	return filled[ports.ChangeInfo](), s.rec.call("PublishChange", ctx, mode, r)
}

func (s *forgeStub) UpdateChangeBody(ctx context.Context, mode ports.WriteMode, changeID, body string) error {
	return s.rec.call("UpdateChangeBody", ctx, mode, changeID, body)
}

func (s *forgeStub) UpdateBranchFromBase(ctx context.Context, mode ports.WriteMode, changeID string) (string, error) {
	return filled[string](), s.rec.call("UpdateBranchFromBase", ctx, mode, changeID)
}

func (s *forgeStub) RerunChecks(ctx context.Context, mode ports.WriteMode, headSHA string) error {
	return s.rec.call("RerunChecks", ctx, mode, headSHA)
}

func (s *forgeStub) PostReview(ctx context.Context, mode ports.WriteMode, r ports.ReviewPost) error {
	return s.rec.call("PostReview", ctx, mode, r)
}

func (s *forgeStub) Merge(ctx context.Context, mode ports.WriteMode, changeID, headSHA string) (string, error) {
	return filled[string](), s.rec.call("Merge", ctx, mode, changeID, headSHA)
}

func (s *forgeStub) Revert(ctx context.Context, mode ports.WriteMode, key model.TaskKey, mergeSHA string) (ports.ChangeInfo, error) {
	return filled[ports.ChangeInfo](), s.rec.call("Revert", ctx, mode, key, mergeSHA)
}

func (s *forgeStub) CloseTask(ctx context.Context, mode ports.WriteMode, source model.TaskSource, comment string) error {
	return s.rec.call("CloseTask", ctx, mode, source, comment)
}

func (s *forgeStub) ReopenTask(ctx context.Context, mode ports.WriteMode, source model.TaskSource, comment string) error {
	return s.rec.call("ReopenTask", ctx, mode, source, comment)
}

func (s *forgeStub) SetProjectionLabels(ctx context.Context, mode ports.WriteMode, source model.TaskSource, labels []string) error {
	return s.rec.call("SetProjectionLabels", ctx, mode, source, labels)
}
