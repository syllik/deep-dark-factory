package daemon

import (
	"context"
	"fmt"
	"slices"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// answer is the step of a task flagged needs-owner. Only a task with an
// unanswered question reads the forge answers; every other needs-owner task
// is left alone. The first answer, in port order, by an allowed actor and
// strictly after the question was asked answers it; every other answer is
// logged and ignored.
//
// A merge-refusal question (one with a head) records the answer, its actor
// and the time, and needs-owner is cleared in the same transaction; the
// state stays. A publish-time question (no head, category path-policy or
// hard-stop) on a task in publishing is answered by answerPublishStop,
// which also moves the task back to running or fixing. Any other headless
// question, or a publish-time question on a task not in publishing, is left
// alone with no store write (fail closed). hold, failed and hit_stop stay.
func (e *Engine) answer(ctx context.Context, t model.Task) error {
	qs, err := e.deps.Store.ListQuestions(ctx, t.Key)
	if err != nil {
		return fmt.Errorf("answer: %w", err)
	}
	i := slices.IndexFunc(qs, func(q model.Question) bool { return q.AnsweredAt == nil })
	if i < 0 {
		return nil
	}
	q := qs[i]
	log := e.deps.Logger.With("key", string(t.Key), "questionId", q.ID)
	if q.HeadSHA == "" {
		if !isPublishStop(q) {
			log.Warn("headless question of an unknown category left alone", "category", q.Category)
			return nil
		}
		if t.State != model.TaskStatePublishing {
			log.Warn("publish-time question on a task not in publishing left alone", "state", string(t.State))
			return nil
		}
	}
	src := model.TaskSource{Forge: t.Forge, Repository: t.Repository, SourceKind: t.SourceKind, SourceID: t.SourceID}
	answers, err := e.deps.Forge.ReadAnswers(ctx, src)
	if err != nil {
		return fmt.Errorf("read answers: %w", err)
	}
	if q.HeadSHA == "" {
		return e.answerPublishStop(ctx, t, q, answers, log)
	}
	for _, a := range answers {
		if !e.answerAllowed(a, q, log) {
			continue
		}
		now := e.deps.Clock.Now()
		next := t
		next.Flags = lifecycle.ClearFlag(statusOf(t), model.TaskFlagNeedsOwner).Flags
		next.UpdatedAt = now
		q.Answer, q.AnswerActor, q.AnsweredAt = a.Body, a.Author.ID, &now
		if err := e.deps.Store.AnswerQuestion(ctx, next, q, model.Event{Key: t.Key, Type: eventFlag, At: now}); err != nil {
			return fmt.Errorf("answer: %w", err)
		}
		log.Info("owner answer accepted; needs-owner cleared", "answerId", a.ID, "author", a.Author.ID, "head", q.HeadSHA)
		return nil
	}
	return nil
}
