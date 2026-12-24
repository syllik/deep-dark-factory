package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// categoryTaskText is the category of the question asked when the title or body
// on the forge differs from the text accepted at intake.
const categoryTaskText = "task-text"

// isTaskText reports whether q asks about a changed task text.
func isTaskText(q model.Question) bool {
	return q.HeadSHA == "" && q.Category == categoryTaskText
}

// taskTextDigest is the SHA-256 hex digest of the JSON array [title, body].
func taskTextDigest(title, body string) (string, error) {
	b, err := json.Marshal([2]string{title, body})
	if err != nil {
		return "", fmt.Errorf("task text digest: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// taskTextQuestion is the text of the question about a changed text. It holds
// no part of the accepted or the new text, so nothing an editor wrote reaches
// the owner channel through it.
func taskTextQuestion(changed, digest string) string {
	return fmt.Sprintf("The %s of this task changed on the forge after intake (SHA-256 of the new text: %s). "+
		"DDF works only from the text it accepted at intake; the new text reaches no agent. "+
		"Any accepted answer continues the task with the accepted text and is not passed to an agent. "+
		"The new text is never taken for this task: to use it, close this task and create a new one. "+
		"Closing the task stops it.", changed, digest)
}

// askTextChange compares the forge text of it with the accepted text. A text
// that differs in any byte and has no answered question yet stores one question
// with needs-owner; asked then tells the caller to end the step. The state and
// hit_stop stay.
func (e *Engine) askTextChange(ctx context.Context, it tickTask) (asked bool, err error) {
	t, cand := it.task, it.cand
	var changed string
	switch title, body := cand.Title != t.Title, cand.Body != t.Body; {
	case title && body:
		changed = "title and body"
	case title:
		changed = "title"
	case body:
		changed = "body"
	default:
		return false, nil
	}
	digest, err := taskTextDigest(cand.Title, cand.Body)
	if err != nil {
		return false, err
	}
	qs, err := e.deps.Store.ListQuestions(ctx, t.Key)
	if err != nil {
		return false, fmt.Errorf("ask text change: %w", err)
	}
	if slices.ContainsFunc(qs, func(q model.Question) bool {
		return isTaskText(q) && q.AnsweredAt != nil && q.TextDigest == digest
	}) {
		return false, nil
	}
	st, err := lifecycle.SetFlag(statusOf(t), model.TaskFlagNeedsOwner)
	if err != nil {
		return false, fmt.Errorf("ask text change: %w", err)
	}
	now := e.deps.Clock.Now()
	next := t
	next.Flags, next.UpdatedAt = st.Flags, now
	q := model.Question{
		Key: t.Key, ID: e.deps.IDs.NewID(), Category: categoryTaskText, Text: taskTextQuestion(changed, digest),
		TextDigest: digest, AskedAt: now,
	}
	if err := e.deps.Store.AskQuestion(ctx, next, q, model.Event{Key: t.Key, Type: eventFlag, At: now}); err != nil {
		return false, fmt.Errorf("ask text change: %w", err)
	}
	e.deps.Logger.Warn("task flagged", "key", string(t.Key), "flag", string(model.TaskFlagNeedsOwner),
		"reason", categoryTaskText, "changed", changed, "textDigest", digest, "questionId", q.ID)
	return true, nil
}
