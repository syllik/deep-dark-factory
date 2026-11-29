package daemon

import (
	"context"
	"fmt"
	"slices"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// answer is the step of a task flagged needs-owner. Only a task with an
// unanswered merge-refusal question (one with a head) reads the forge
// answers; every other needs-owner task is left alone. The first answer, in
// port order, by an allowed actor and strictly after the question was asked
// answers it: the question records the answer, its actor and the time, and
// needs-owner is cleared in the same transaction. hold, failed and hit_stop
// stay. Every other answer is logged and ignored.
func (e *Engine) answer(ctx context.Context, t model.Task) error {
	qs, err := e.deps.Store.ListQuestions(ctx, t.Key)
	if err != nil {
		return fmt.Errorf("answer: %w", err)
	}
	i := slices.IndexFunc(qs, func(q model.Question) bool { return q.AnsweredAt == nil && q.HeadSHA != "" })
	if i < 0 {
		return nil
	}
	q := qs[i]
	log := e.deps.Logger.With("key", string(t.Key), "questionId", q.ID)
	src := model.TaskSource{Forge: t.Forge, Repository: t.Repository, SourceKind: t.SourceKind, SourceID: t.SourceID}
	answers, err := e.deps.Forge.ReadAnswers(ctx, src)
	if err != nil {
		return fmt.Errorf("read answers: %w", err)
	}
	for _, a := range answers {
		if !slices.Contains(e.settings.AllowedActors, a.Author.ID) {
			log.Info("answer ignored: author not allowed", "answerId", a.ID, "author", a.Author.ID)
			continue
		}
		if !a.At.After(q.AskedAt) {
			log.Info("answer ignored: not after the question", "answerId", a.ID, "author", a.Author.ID,
				"answeredAt", a.At, "askedAt", q.AskedAt)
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
