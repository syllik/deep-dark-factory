package faults

import (
	"context"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// forgeWrites returns the ports.Forge methods that write: those with a
// ports.WriteMode parameter.
func forgeWrites() []string {
	return []string{
		"CreateTask",
		"PublishChange",
		"UpdateChangeBody",
		"UpdateBranchFromBase",
		"RerunChecks",
		"PostReview",
		"Merge",
		"Revert",
		"CloseTask",
		"ReopenTask",
		"SetProjectionLabels",
	}
}

// forge is the wrapped forge port.
type forge struct {
	in    *Injector
	inner ports.Forge
}

var _ ports.Forge = (*forge)(nil)

// Forge returns inner with the fault of in.
func (in *Injector) Forge(inner ports.Forge) ports.Forge {
	return &forge{in: in, inner: inner}
}

func (f *forge) ListCandidateTasks(ctx context.Context) ([]ports.CandidateTask, error) {
	return f.inner.ListCandidateTasks(ctx)
}

func (f *forge) ReadIntakeActor(ctx context.Context, source model.TaskSource) (ports.Identity, error) {
	return f.inner.ReadIntakeActor(ctx, source)
}

func (f *forge) FindChangeByTaskKey(ctx context.Context, key model.TaskKey) (change ports.ChangeInfo, found bool, err error) {
	return f.inner.FindChangeByTaskKey(ctx, key)
}

func (f *forge) ReadChecks(ctx context.Context, headSHA string) ([]ports.Check, error) {
	return f.inner.ReadChecks(ctx, headSHA)
}

func (f *forge) ReadAnswers(ctx context.Context, source model.TaskSource) ([]ports.Answer, error) {
	return f.inner.ReadAnswers(ctx, source)
}

func (f *forge) ReadTaskState(ctx context.Context, source model.TaskSource) (ports.SourceState, error) {
	return f.inner.ReadTaskState(ctx, source)
}

func (f *forge) FindTaskByKey(ctx context.Context, key model.TaskKey) (source model.TaskSource, found bool, err error) {
	return f.inner.FindTaskByKey(ctx, key)
}

func (f *forge) CreateTask(ctx context.Context, mode ports.WriteMode, t ports.NewTask) (model.TaskSource, error) {
	return liveResult(f.in, write{PortForge, "CreateTask"}, mode, func() (model.TaskSource, error) {
		return f.inner.CreateTask(ctx, mode, t)
	})
}

func (f *forge) PublishChange(ctx context.Context, mode ports.WriteMode, r ports.PublishRequest) (ports.ChangeInfo, error) {
	return liveResult(f.in, write{PortForge, "PublishChange"}, mode, func() (ports.ChangeInfo, error) {
		return f.inner.PublishChange(ctx, mode, r)
	})
}

func (f *forge) UpdateChangeBody(ctx context.Context, mode ports.WriteMode, changeID, body string) error {
	return liveOnly(f.in, write{PortForge, "UpdateChangeBody"}, mode, func() error {
		return f.inner.UpdateChangeBody(ctx, mode, changeID, body)
	})
}

func (f *forge) UpdateBranchFromBase(ctx context.Context, mode ports.WriteMode, changeID string) (string, error) {
	return liveResult(f.in, write{PortForge, "UpdateBranchFromBase"}, mode, func() (string, error) {
		return f.inner.UpdateBranchFromBase(ctx, mode, changeID)
	})
}

func (f *forge) RerunChecks(ctx context.Context, mode ports.WriteMode, headSHA string) error {
	return liveOnly(f.in, write{PortForge, "RerunChecks"}, mode, func() error {
		return f.inner.RerunChecks(ctx, mode, headSHA)
	})
}

func (f *forge) PostReview(ctx context.Context, mode ports.WriteMode, r ports.ReviewPost) error {
	return liveOnly(f.in, write{PortForge, "PostReview"}, mode, func() error {
		return f.inner.PostReview(ctx, mode, r)
	})
}

func (f *forge) Merge(ctx context.Context, mode ports.WriteMode, changeID, headSHA string) (string, error) {
	return liveResult(f.in, write{PortForge, "Merge"}, mode, func() (string, error) {
		return f.inner.Merge(ctx, mode, changeID, headSHA)
	})
}

func (f *forge) Revert(ctx context.Context, mode ports.WriteMode, key model.TaskKey, mergeSHA string) (ports.ChangeInfo, error) {
	return liveResult(f.in, write{PortForge, "Revert"}, mode, func() (ports.ChangeInfo, error) {
		return f.inner.Revert(ctx, mode, key, mergeSHA)
	})
}

func (f *forge) CloseTask(ctx context.Context, mode ports.WriteMode, source model.TaskSource, comment string) error {
	return liveOnly(f.in, write{PortForge, "CloseTask"}, mode, func() error {
		return f.inner.CloseTask(ctx, mode, source, comment)
	})
}

func (f *forge) ReopenTask(ctx context.Context, mode ports.WriteMode, source model.TaskSource, comment string) error {
	return liveOnly(f.in, write{PortForge, "ReopenTask"}, mode, func() error {
		return f.inner.ReopenTask(ctx, mode, source, comment)
	})
}

func (f *forge) SetProjectionLabels(ctx context.Context, mode ports.WriteMode, source model.TaskSource, labels []string) error {
	return liveOnly(f.in, write{PortForge, "SetProjectionLabels"}, mode, func() error {
		return f.inner.SetProjectionLabels(ctx, mode, source, labels)
	})
}
