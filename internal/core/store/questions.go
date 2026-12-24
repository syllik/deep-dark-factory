package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/syllik/deep-dark-factory/internal/core/model"
)

const (
	tableQuestions = "questions"

	questionColumns   = "question_id, task_key, category, head_sha, asked_at, answered_at, answer_actor, payload"
	insertQuestionSQL = "INSERT INTO questions (" + questionColumns + ") VALUES (?, ?, ?, ?, ?, NULL, NULL, ?)"
	listQuestionsSQL  = "SELECT " + questionColumns + " FROM questions WHERE task_key = ? ORDER BY asked_at, question_id"
	getQuestionSQL    = "SELECT " + questionColumns + " FROM questions WHERE question_id = ? AND task_key = ?"
	openQuestionSQL   = "SELECT question_id FROM questions WHERE task_key = ? AND answered_at IS NULL LIMIT 1"
	answerQuestionSQL = "UPDATE questions SET answered_at = ?, answer_actor = ?, payload = ? " +
		"WHERE question_id = ? AND answered_at IS NULL"
)

// ErrQuestionOpen reports an ask on a task that already has an unanswered
// question; a task has at most one.
var ErrQuestionOpen = errors.New("store: task already has an unanswered question")

// ErrQuestionAnswered reports an answer to a question that is already
// answered.
var ErrQuestionAnswered = errors.New("store: question already answered")

// questionPayload is the ddf.question/v1 payload: the question fields that
// are not columns (spec §4.5 Tables).
type questionPayload struct {
	Schema     model.SchemaID        `json:"schema"`
	Text       string                `json:"text,omitempty"`
	Paths      []string              `json:"paths,omitempty"`
	Entries    []model.QuestionEntry `json:"entries,omitempty"`
	TextDigest string                `json:"textDigest,omitempty"`
	Answer     string                `json:"answer,omitempty"`
}

// ListQuestions returns the questions of task key ordered by asked_at, then
// question_id. Any undecodable row fails the whole read.
func (s *Store) ListQuestions(ctx context.Context, key model.TaskKey) (qs []model.Question, err error) {
	rows, err := s.db.QueryContext(ctx, listQuestionsSQL, string(key))
	if err != nil {
		return nil, fmt.Errorf("list questions %s: %w", key, err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil && err == nil {
			qs, err = nil, fmt.Errorf("close questions rows: %w", cerr)
		}
	}()
	for rows.Next() {
		q, err := scanQuestion(rows)
		if err != nil {
			return nil, fmt.Errorf("list questions %s: %w", key, err)
		}
		qs = append(qs, q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list questions %s: %w", key, err)
	}
	return qs, nil
}

// AskQuestion inserts the unanswered question q of task t and writes t with
// ev exactly as UpdateTask does, in one transaction. It refuses, writing
// nothing, an invalid q (bad or foreign key, empty id or category, zero
// AskedAt, an answer field set), a missing task (ErrNotFound) and a task
// that already has an unanswered question (ErrQuestionOpen).
//
// spec §4.5 SQL rules: each state change is one transaction with its event
func (s *Store) AskQuestion(ctx context.Context, t model.Task, q model.Question, ev model.Event) error {
	if err := checkTaskEvent(t, ev); err != nil {
		return fmt.Errorf("ask question: %w", err)
	}
	if err := checkQuestion(t, q); err != nil {
		return fmt.Errorf("ask question %s: %w", q.ID, err)
	}
	if q.Answer != "" || q.AnswerActor != "" || q.AnsweredAt != nil {
		return fmt.Errorf("ask question %s: answer fields set on an unanswered question", q.ID)
	}
	taskPayload, err := encodeTaskPayload(t)
	if err != nil {
		return fmt.Errorf("ask question %s: %w", q.ID, err)
	}
	payload, err := encodePayload(tableQuestions, questionPayload{
		Schema: model.SchemaIDQuestion, Text: q.Text, Paths: q.Paths, Entries: q.Entries, TextDigest: q.TextDigest,
	})
	if err != nil {
		return fmt.Errorf("ask question %s: %w", q.ID, err)
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var open string
		switch err := tx.QueryRowContext(ctx, openQuestionSQL, string(t.Key)).Scan(&open); {
		case err == nil:
			return fmt.Errorf("%w: %s", ErrQuestionOpen, open)
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if err := updateTaskTx(ctx, tx, t, ev, taskPayload); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, insertQuestionSQL, q.ID, string(q.Key), q.Category, nullText(q.HeadSHA),
			ms(q.AskedAt), payload); err != nil {
			return fmt.Errorf("insert question: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("ask question %s: %w", q.ID, err)
	}
	return nil
}

// AnswerQuestion records q.Answer by q.AnswerActor at q.AnsweredAt on the
// stored unanswered question q.ID of task t and writes t with ev exactly as
// UpdateTask does, in one transaction. The stored category, head, text,
// paths, entries and text digest are kept. It refuses, writing nothing, a missing
// question or task (ErrNotFound), an answered question (ErrQuestionAnswered)
// and a q without AnswerActor or AnsweredAt.
func (s *Store) AnswerQuestion(ctx context.Context, t model.Task, q model.Question, ev model.Event) error {
	if err := checkTaskEvent(t, ev); err != nil {
		return fmt.Errorf("answer question: %w", err)
	}
	if q.ID == "" {
		return errors.New("answer question: empty id")
	}
	if q.Key != t.Key {
		return fmt.Errorf("answer question %s: key %q, want task key %q", q.ID, q.Key, t.Key)
	}
	if q.AnswerActor == "" || q.AnsweredAt == nil {
		return fmt.Errorf("answer question %s: answer actor and answered at are required", q.ID)
	}
	taskPayload, err := encodeTaskPayload(t)
	if err != nil {
		return fmt.Errorf("answer question %s: %w", q.ID, err)
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		cur, err := scanQuestion(tx.QueryRowContext(ctx, getQuestionSQL, q.ID, string(q.Key)))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if cur.AnsweredAt != nil {
			return ErrQuestionAnswered
		}
		payload, err := encodePayload(tableQuestions, questionPayload{
			Schema: model.SchemaIDQuestion, Text: cur.Text, Paths: cur.Paths, Entries: cur.Entries,
			TextDigest: cur.TextDigest, Answer: q.Answer,
		})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, answerQuestionSQL, ms(*q.AnsweredAt), q.AnswerActor, payload, q.ID); err != nil {
			return fmt.Errorf("update question: %w", err)
		}
		return updateTaskTx(ctx, tx, t, ev, taskPayload)
	})
	if err != nil {
		return fmt.Errorf("answer question %s: %w", q.ID, err)
	}
	return nil
}

// checkQuestion validates question q of task t before a write.
func checkQuestion(t model.Task, q model.Question) error {
	if err := q.Validate(); err != nil {
		return err
	}
	switch {
	case q.Key != t.Key:
		return fmt.Errorf("key %q, want task key %q", q.Key, t.Key)
	case q.ID == "":
		return errors.New("empty id")
	case q.Category == "":
		return errors.New("empty category")
	case q.AskedAt.IsZero():
		return errors.New("zero asked at")
	}
	return nil
}

// scanQuestion decodes one questions row, failing closed on a bad key, an
// empty id or category, an answer actor without an answer time (or the
// reverse) and a bad payload.
func scanQuestion(row scanner) (model.Question, error) {
	var (
		q            model.Question
		key, payload string
		head, actor  sql.NullString
		asked        int64
		answered     sql.NullInt64
		err          error
	)
	if err := row.Scan(&q.ID, &key, &q.Category, &head, &asked, &answered, &actor, &payload); err != nil {
		return model.Question{}, err
	}
	if q.Key, err = parseCol(tableQuestions, "task_key", key, model.ParseTaskKey); err != nil {
		return model.Question{}, err
	}
	switch {
	case q.ID == "":
		return model.Question{}, decodeErr(tableQuestions, "question_id", errors.New("empty value"))
	case q.Category == "":
		return model.Question{}, decodeErr(tableQuestions, "category", errors.New("empty value"))
	case head.Valid && head.String == "":
		return model.Question{}, decodeErr(tableQuestions, "head_sha", errors.New("empty value"))
	case answered.Valid != actor.Valid || (actor.Valid && actor.String == ""):
		return model.Question{}, decodeErr(tableQuestions, "answer_actor", errors.New("answer actor and answered at must be set together"))
	}
	q.HeadSHA, q.AnswerActor = head.String, actor.String
	q.AskedAt, q.AnsweredAt = fromMS(asked), fromNullMS(answered)
	var p questionPayload
	if err := decodePayload(tableQuestions, payload, &p, &p.Schema, model.SchemaIDQuestion); err != nil {
		return model.Question{}, err
	}
	if p.Answer != "" && q.AnsweredAt == nil {
		return model.Question{}, decodeErr(tableQuestions, "payload", errors.New("answer on an unanswered question"))
	}
	q.Text, q.Paths, q.Entries, q.TextDigest, q.Answer = p.Text, p.Paths, p.Entries, p.TextDigest, p.Answer
	if err := validRecord(tableQuestions, q.Validate()); err != nil {
		return model.Question{}, err
	}
	return q, nil
}
