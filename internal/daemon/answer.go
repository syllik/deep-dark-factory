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
	"github.com/syllik/deep-dark-factory/internal/core/ports"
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
// (revertMerged): the task then runs again on its next change. held means that
// the task has a pending intent: then a reverted question stays open, so the
// task keeps its visible flag until the intent is reconciled. A task-text
// question (no head, category task-text) is answered the same way in any state
// and also waits for a pending intent: the task goes on with the accepted text.
// Any other headless question, or one on a task in another state, is left alone
// with no store write (fail closed). hold, failed and hit_stop stay.
//
// Without an unanswered question the step only asks the reverted question of
// a task that waits for its revert (askReverted).
func (e *Engine) answer(ctx context.Context, t model.Task, held bool) error {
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
			if held {
				log.Info("reverted question waits for a pending intent")
				return nil
			}
		case isTaskText(q):
			if held {
				log.Info("task-text question waits for a pending intent")
				return nil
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
// open on the forge is not merged. For any other the merge the forge reports
// is the proof (forgeMerge), else the integration branch is (revertCommit),
// which also covers a revert that a human landed with plain Git and then
// closed. The proven merge is stored on the revert change. Without a proof, or
// while a commit the search needs is unreadable, the task stays flagged.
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
	sha, found, err := e.forgeMerge(ctx, revert, info)
	if errors.Is(err, errUnreadableCommit) {
		log.Warn("the merge the forge reports for the revert change cannot be read; searching the integration branch", "err", err)
		err = nil
	}
	if err == nil && !found {
		sha, found, err = e.revertCommit(ctx, merged, revert)
	}
	if errors.Is(err, errUnreadableCommit) {
		log.Warn("the merge of the revert change cannot be searched; the task stays with the owner", "err", err)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("revert merged: %w", err)
	}
	if !found {
		log.Warn("revert change is not open and its merge is not on the integration branch; the task stays with the owner")
		return false, nil
	}
	if _, err := e.recordMerge(ctx, revert, sha); err != nil {
		return false, fmt.Errorf("revert merged: %w", err)
	}
	log.Info("revert change merged", "mergeSha", sha)
	return true, nil
}

// errUnreadableCommit is wrapped when git cannot read a commit that a decision
// about one revert needs. Its caller leaves only that task as it is.
var errUnreadableCommit = errors.New("commit unreadable")

// unreadable wraps the git error err on what as errUnreadableCommit. A
// canceled ctx is returned as such, so it still ends the tick.
func unreadable(ctx context.Context, what string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%s: %w", what, ctxErr)
	}
	return fmt.Errorf("%s: %w: %w", what, errUnreadableCommit, err)
}

// forgeMerge returns the merge commit that the forge reports in info for the
// stored change: ok only when info is that change at its stored head, merged,
// and its merge commit is on the fetched integration branch. A git error on
// that commit wraps errUnreadableCommit.
func (e *Engine) forgeMerge(ctx context.Context, stored model.Change, info ports.ChangeInfo) (sha string, ok bool, err error) {
	if !info.Merged || info.ID != stored.ID || info.HeadSHA != stored.HeadSHA {
		return "", false, nil
	}
	if err := e.deps.Git.Fetch(ctx, e.settings.CloneDir); err != nil {
		return "", false, err
	}
	tip, err := e.integrationTip(ctx)
	if err != nil {
		return "", false, err
	}
	contains, err := e.isAncestor(ctx, info.MergeSHA, tip)
	if err != nil {
		return "", false, unreadable(ctx, "merge reported by the forge", err)
	}
	if !contains {
		return "", false, nil
	}
	return info.MergeSHA, true, nil
}

// revertCommit returns the oldest commit on the first-parent history of the
// fetched integration branch after the base of the stored head of revert that
// has the patch-id of revert against its first parent. The merge commit of a
// stored change and a commit without a change of its own are skipped, and so
// is every commit an earlier search of this engine checked without a match
// (Engine.revertSearched). A history that no longer contains the reverted
// merge proves nothing. A git error on the range or on one commit wraps
// errUnreadableCommit.
func (e *Engine) revertCommit(ctx context.Context, merged, revert model.Change) (sha string, found bool, err error) {
	clone := e.settings.CloneDir
	if err := e.deps.Git.Fetch(ctx, clone); err != nil {
		return "", false, err
	}
	tip, err := e.integrationTip(ctx)
	if err != nil {
		return "", false, err
	}
	if contains, err := e.isAncestor(ctx, merged.MergeSHA, tip); err != nil {
		return "", false, unreadable(ctx, "reverted merge", err)
	} else if !contains {
		return "", false, nil
	}
	// The first parent of a base merge is the earlier revert head.
	from, err := e.firstParent(ctx, revert.HeadSHA)
	if err != nil {
		return "", false, unreadable(ctx, "revert head", err)
	}
	if last, ok := e.revertSearched[revert.ID]; ok {
		// A rewritten branch, even one whose old commits git has dropped, costs
		// a full search.
		if contains, err := e.isAncestor(ctx, last, tip); err == nil && contains {
			from = last
		}
	}
	out, err := e.deps.Git.Run(ctx, clone, nil, "rev-list", "--first-parent", "--reverse", from+".."+tip)
	if err != nil {
		return "", false, unreadable(ctx, "commits after "+from, err)
	}
	for _, c := range strings.Fields(string(out)) {
		match, err := e.revertsAs(ctx, c, revert.PatchID)
		if err != nil {
			return "", false, err
		}
		if match {
			delete(e.revertSearched, revert.ID)
			return c, true, nil
		}
		e.revertSearched[revert.ID] = c
	}
	return "", false, nil
}

// revertsAs reports whether commit c, which is not the merge commit of a
// stored change, has patch-id patchID against its first parent.
func (e *Engine) revertsAs(ctx context.Context, c, patchID string) (bool, error) {
	_, err := e.deps.Store.FindChangeByMergeSHA(ctx, c)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	parent, err := e.firstParent(ctx, c)
	if err != nil {
		return false, unreadable(ctx, "integration commit "+c, err)
	}
	pid, err := e.deps.Git.PatchID(ctx, e.settings.CloneDir, parent, c)
	if errors.Is(err, git.ErrEmptyChange) {
		return false, nil
	}
	if err != nil {
		return false, unreadable(ctx, "integration commit "+c, err)
	}
	return pid == patchID, nil
}

// firstParent returns the first parent of commit c in the clean clone.
func (e *Engine) firstParent(ctx context.Context, c string) (string, error) {
	out, err := e.deps.Git.Run(ctx, e.settings.CloneDir, nil, "rev-parse", "--verify", c+"^1")
	if err != nil {
		return "", fmt.Errorf("first parent of %s: %w", c, err)
	}
	return strings.TrimSpace(string(out)), nil
}
