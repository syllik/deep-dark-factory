package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

// Categories of a publish-time question: the Publisher's stop kinds that
// the owner can answer (spec §6.4, §6.5). A secrets stop records no
// question.
const (
	categoryPublishPathPolicy = string(publisher.StopPathPolicy)
	categoryPublishHardStop   = string(publisher.StopHardStop)
)

// isPublishStop reports whether q was asked at publish time: it has no
// head (nothing was published) and a publish-time category.
func isPublishStop(q model.Question) bool {
	return q.HeadSHA == "" && (q.Category == categoryPublishPathPolicy || q.Category == categoryPublishHardStop)
}

// askPublishStop writes the path-policy or hard-stop outcome r of a revision
// of t, which is in publishing, as one headless question stored with the
// needs-owner flag, hit_stop and a flag event in one transaction. The task
// keeps its state. The question text is daemon-written from the redacted
// outcome fields only. It returns the stored task.
func (e *Engine) askPublishStop(ctx context.Context, t model.Task, r publisher.NeedsOwner) (model.Task, error) {
	st, err := lifecycle.SetFlag(statusOf(t), model.TaskFlagNeedsOwner)
	if err != nil {
		return t, fmt.Errorf("ask publish stop: %w", err)
	}
	now := e.deps.Clock.Now()
	next := t
	next.Flags, next.HitStop, next.UpdatedAt = st.Flags, true, now
	var entries []model.QuestionEntry
	for _, en := range r.HardStops {
		entries = append(entries, model.QuestionEntry{Path: en.Path, Deleted: en.Deleted, Mode: string(en.Mode), BlobID: en.BlobID})
	}
	q := model.Question{
		Key: t.Key, ID: e.deps.IDs.NewID(), Category: string(r.Stop), Text: publishStopText(r),
		Paths: slices.Clone(r.Paths), Entries: entries, AskedAt: now,
	}
	if err := e.deps.Store.AskQuestion(ctx, next, q, model.Event{Key: t.Key, Type: eventFlag, At: now}); err != nil {
		return t, fmt.Errorf("ask publish stop: %w", err)
	}
	e.deps.Logger.Warn("task flagged", "key", string(t.Key), "flag", string(model.TaskFlagNeedsOwner), "reason", string(r.Stop),
		"questionId", q.ID)
	return next, nil
}

// quotePaths quotes each path as one line and joins them with ", ".
func quotePaths(paths []string) string {
	q := make([]string, 0, len(paths))
	for _, p := range paths {
		q = append(q, strconv.Quote(publisher.SanitizeLine(p)))
	}
	return strings.Join(q, ", ")
}

// publishStopText is the question text of the publish-time stop r, built
// from its redacted fields only. It states what an accepted answer does.
func publishStopText(r publisher.NeedsOwner) string {
	if r.Stop == publisher.StopHardStop {
		entries := make([]string, 0, len(r.HardStops))
		for _, en := range r.HardStops {
			p := strconv.Quote(publisher.SanitizeLine(en.Path))
			if en.Deleted {
				entries = append(entries, p+" (deleted)")
				continue
			}
			entries = append(entries, fmt.Sprintf("%s (mode %s, blob %s)", p,
				publisher.SanitizeLine(string(en.Mode)), publisher.SanitizeLine(en.BlobID)))
		}
		return fmt.Sprintf("Hard stop at publish: the revision changes %s. Nothing was published. "+
			"Any accepted answer approves exactly these entries and reruns the Executor with the answer; "+
			"the change then continues at propose and waits for a human merge. Closing the task refuses.",
			strings.Join(entries, ", "))
	}
	return fmt.Sprintf("Path policy at publish: the revision changes forbidden paths [%s] and symlinks [%s]. "+
		"Nothing was published. The answer is passed to the Executor rerun but never authorizes forbidden paths "+
		"or symlinks: a revision that still touches one is refused again. Forbidden paths change only in a "+
		"human-merged change. Closing the task stops it.", quotePaths(r.Forbidden), quotePaths(r.Symlinks))
}

// answerPublishStop answers the publish-time question q of t, which is in
// publishing, with the first answer in port order by an allowed actor and
// strictly after q was asked. In one transaction it records the answer,
// clears needs-owner and moves the task to running, or to fixing when it
// has a current change (as recoverPublishing does, #190). hit_stop, hold and
// failed stay. Every other answer is logged and ignored.
func (e *Engine) answerPublishStop(ctx context.Context, t model.Task, q model.Question, answers []ports.Answer, log *slog.Logger) error {
	for _, a := range answers {
		if !e.answerAllowed(a, q, log) {
			continue
		}
		_, hasChange, err := e.currentChange(ctx, t.Key)
		if err != nil {
			return fmt.Errorf("answer: %w", err)
		}
		target := model.TaskStateRunning
		if hasChange {
			target = model.TaskStateFixing
		}
		now := e.deps.Clock.Now()
		next := t
		next.State = target
		next.Flags = lifecycle.ClearFlag(statusOf(t), model.TaskFlagNeedsOwner).Flags
		next.UpdatedAt = now
		q.Answer, q.AnswerActor, q.AnsweredAt = a.Body, a.Author.ID, &now
		if err := e.deps.Store.AnswerQuestion(ctx, next, q, model.Event{Key: t.Key, Type: eventTransition, At: now}); err != nil {
			return fmt.Errorf("answer: %w", err)
		}
		log.Info("owner answer accepted; needs-owner cleared and the revision reruns", "answerId", a.ID,
			"author", a.Author.ID, "category", q.Category, "state", string(target))
		return nil
	}
	return nil
}

// answerAllowed reports whether answer a may answer q: its author is
// allowed and it is strictly after q was asked. A refused answer is logged.
func (e *Engine) answerAllowed(a ports.Answer, q model.Question, log *slog.Logger) bool {
	if !slices.Contains(e.settings.AllowedActors, a.Author.ID) {
		log.Info("answer ignored: author not allowed", "answerId", a.ID, "author", a.Author.ID)
		return false
	}
	if !a.At.After(q.AskedAt) {
		log.Info("answer ignored: not after the question", "answerId", a.ID, "author", a.Author.ID,
			"answeredAt", a.At, "askedAt", q.AskedAt)
		return false
	}
	return true
}

// ownerAnswer is one answered owner question in an Executor brief.
type ownerAnswer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// ownerAnswersOf returns the answered publish-time and reverted questions of
// qs in asked order (the store's order).
func ownerAnswersOf(qs []model.Question) []ownerAnswer {
	var out []ownerAnswer
	for _, q := range qs {
		if q.AnsweredAt != nil && (isPublishStop(q) || isReverted(q)) {
			out = append(out, ownerAnswer{Question: q.Text, Answer: q.Answer})
		}
	}
	return out
}

// ownerAnswers reads the answered publish-time and reverted questions of key
// for an Executor brief.
func (e *Engine) ownerAnswers(ctx context.Context, key model.TaskKey) ([]ownerAnswer, error) {
	qs, err := e.deps.Store.ListQuestions(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("owner answers: %w", err)
	}
	return ownerAnswersOf(qs), nil
}

// executorBrief is the brief of an initial Executor batch: the task brief
// plus the answered owner questions of ownerAnswersOf, omitted when none.
func executorBrief(it tickTask, answers []ownerAnswer) ([]byte, error) {
	b, err := json.Marshal(struct {
		Title        string        `json:"title"`
		Body         string        `json:"body"`
		Spec         string        `json:"spec"`
		Acceptance   []string      `json:"acceptance"`
		OwnerAnswers []ownerAnswer `json:"ownerAnswers,omitempty"`
	}{it.task.Title, it.cand.Body, it.task.Spec, it.task.Acceptance, answers})
	if err != nil {
		return nil, fmt.Errorf("encode executor brief: %w", err)
	}
	return b, nil
}
