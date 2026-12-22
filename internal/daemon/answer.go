package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
)

// answer is the step of a task flagged needs-owner. Only a task with an
// unanswered question reads the forge answers. The first answer, in port
// order, by an allowed actor and strictly after the question was asked
// answers it; every other answer is logged and ignored.
//
// A merge-refusal question (one with a head) records the answer, its actor
// and the time, and needs-owner is cleared in the same transaction; the
// state stays. A publish-time question (no head, category path-policy or
// hard-stop) on a task in publishing is answered by answerPublishStop,
// which also moves the task back to running or fixing. A reverted question (no
// head, category reverted) on a task in ready is answered like a merge-refusal
// question, but its answers are read only once the revert change is merged
// (revertMerged): the task then runs again on its next change. Any other
// headless question, or one on a task in another state, is left alone with no
// store write (fail closed). hold, failed and hit_stop stay.
//
// Without an unanswered question the step only asks the reverted question of
// a task that waits for its revert (askReverted).
func (e *Engine) answer(ctx context.Context, t model.Task) error {
	qs, err := e.deps.Store.ListQuestions(ctx, t.Key)
	if err != nil {
		return fmt.Errorf("answer: %w", err)
	}
	i := slices.IndexFunc(qs, func(q model.Question) bool { return q.AnsweredAt == nil })
	if i < 0 {
		return e.askReverted(ctx, t, qs)
	}
	q := qs[i]
	log := e.deps.Logger.With("key", string(t.Key), "questionId", q.ID)
	if q.HeadSHA == "" {
		switch {
		case isReverted(q):
			if t.State != model.TaskStateReady {
				log.Warn("reverted question on a task not in ready left alone", "state", string(t.State))
				return nil
			}
			if merged, err := e.revertMerged(ctx, t, q, log); err != nil || !merged {
				return err
			}
		case !isPublishStop(q):
			log.Warn("headless question of an unknown category left alone", "category", q.Category)
			return nil
		case t.State != model.TaskStatePublishing:
			log.Warn("publish-time question on a task not in publishing left alone", "state", string(t.State))
			return nil
		}
	}
	src := model.TaskSource{Forge: t.Forge, Repository: t.Repository, SourceKind: t.SourceKind, SourceID: t.SourceID}
	answers, err := e.deps.Forge.ReadAnswers(ctx, src)
	if err != nil {
		return fmt.Errorf("read answers: %w", err)
	}
	if isPublishStop(q) {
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
		log.Info("owner answer accepted; needs-owner cleared", "answerId", a.ID, "author", a.Author.ID,
			"category", q.Category, "head", q.HeadSHA)
		return nil
	}
	return nil
}

// categoryReverted is the category of the question asked about a reverted
// task: an accepted answer runs the task again on a new change.
const categoryReverted = "reverted"

// isReverted reports whether q asks about a reverted task.
func isReverted(q model.Question) bool {
	return q.HeadSHA == "" && q.Category == categoryReverted
}

// askReverted stores the reverted question of t when t is in ready, has no
// current change and its last merged change has a paired stored revert; any
// other task is left alone. The question is asked as of the creation of the
// revert change: the owner learns of the revert from the reopen comment, so
// an answer given before the question was stored counts. That time also
// identifies the question, so it is asked once per revert. It holds no head,
// path or entry and so approves nothing.
func (e *Engine) askReverted(ctx context.Context, t model.Task, qs []model.Question) error {
	if t.State != model.TaskStateReady {
		return nil
	}
	tc, err := e.storedChanges(ctx, t.Key)
	if err != nil {
		return fmt.Errorf("ask reverted: %w", err)
	}
	merged, revert, found := tc.pendingRevert()
	if !found || slices.ContainsFunc(qs, func(q model.Question) bool { return isReverted(q) && q.AskedAt.Equal(revert.CreatedAt) }) {
		return nil
	}
	now := e.deps.Clock.Now()
	next := t
	next.UpdatedAt = now
	q := model.Question{
		Key: t.Key, ID: e.deps.IDs.NewID(), Category: categoryReverted, AskedAt: revert.CreatedAt,
		Text: fmt.Sprintf("Merge commit %s of change %s was red on %s after one rerun; revert change %s undoes it. "+
			"Once the revert change is merged, an accepted answer runs this task again on a new change and is passed "+
			"to the Executor. It approves no path and no hard stop. Closing the task stops it.",
			merged.MergeSHA, merged.ID, e.settings.Project.IntegrationBranch, revert.ID),
	}
	if err := e.deps.Store.AskQuestion(ctx, next, q, model.Event{Key: t.Key, Type: eventFlag, At: now}); err != nil {
		return fmt.Errorf("ask reverted: %w", err)
	}
	e.deps.Logger.Info("owner asked about a reverted task", "key", string(t.Key), "questionId", q.ID,
		"mergeSha", merged.MergeSHA, "revertChangeId", revert.ID)
	return nil
}

// revertMerged reports whether the revert change that question q of t asks
// about is merged. A stored merge SHA is enough. Otherwise a revert still
// open on the forge is not merged. The forge port cannot tell a merged change
// from a closed one (#226), so for any other the integration branch is the
// proof (revertCommit), and a merge found there is stored on the revert
// change. Without that proof the task stays flagged.
func (e *Engine) revertMerged(ctx context.Context, t model.Task, q model.Question, log *slog.Logger) (bool, error) {
	tc, err := e.storedChanges(ctx, t.Key)
	if err != nil {
		return false, fmt.Errorf("revert merged: %w", err)
	}
	merged, revert, found := tc.pendingRevert()
	if !found || !revert.CreatedAt.Equal(q.AskedAt) {
		log.Warn("reverted question without its revert change left alone")
		return false, nil
	}
	if revert.MergeSHA != "" {
		return true, nil
	}
	log = log.With("revertChangeId", revert.ID)
	info, found, err := e.forgeChange(ctx, t.Key, revert)
	if err != nil {
		return false, fmt.Errorf("revert merged: %w", err)
	}
	if found && info.Open {
		log.Info("reverted task waits for the merge of its revert change")
		return false, nil
	}
	sha, found, err := e.revertCommit(ctx, merged.MergeSHA, revert.PatchID)
	if err != nil {
		return false, fmt.Errorf("revert merged: %w", err)
	}
	if !found {
		log.Warn("revert change is not open and its merge is not on the integration branch; the task stays with the owner")
		return false, nil
	}
	now := e.deps.Clock.Now()
	revert.Open, revert.MergeSHA, revert.MergedAt, revert.UpdatedAt = false, sha, &now, now
	if err := e.deps.Store.UpdateChange(ctx, revert); err != nil {
		return false, fmt.Errorf("record revert merge: %w", err)
	}
	log.Info("revert change merged", "mergeSha", sha)
	return true, nil
}

// revertCommit returns the oldest commit on the first-parent history of the
// fetched integration branch after mergeSHA that has patch-id patchID against
// its first parent. The merge commit of a stored change and a commit without
// a change of its own are skipped.
func (e *Engine) revertCommit(ctx context.Context, mergeSHA, patchID string) (sha string, found bool, err error) {
	clone := e.settings.CloneDir
	if err := e.deps.Git.Fetch(ctx, clone); err != nil {
		return "", false, err
	}
	tip, err := e.integrationTip(ctx)
	if err != nil {
		return "", false, err
	}
	// A rewritten branch without the merge proves nothing about its revert.
	if contains, err := e.isAncestor(ctx, mergeSHA, tip); err != nil || !contains {
		return "", false, err
	}
	out, err := e.deps.Git.Run(ctx, clone, nil, "rev-list", "--first-parent", "--reverse", mergeSHA+".."+tip)
	if err != nil {
		return "", false, fmt.Errorf("commits after merge %s: %w", mergeSHA, err)
	}
	for _, c := range strings.Fields(string(out)) {
		_, err := e.deps.Store.FindChangeByMergeSHA(ctx, c)
		if err == nil {
			continue
		}
		if !errors.Is(err, store.ErrNotFound) {
			return "", false, err
		}
		parent, err := e.deps.Git.Run(ctx, clone, nil, "rev-parse", "--verify", c+"^1")
		if err != nil {
			return "", false, fmt.Errorf("parent of %s: %w", c, err)
		}
		pid, err := e.deps.Git.PatchID(ctx, clone, strings.TrimSpace(string(parent)), c)
		if errors.Is(err, git.ErrEmptyChange) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		if pid == patchID {
			return c, true, nil
		}
	}
	return "", false, nil
}
