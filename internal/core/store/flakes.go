package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
)

const (
	tableFlakes = "flakes"

	flakeColumns   = "test_id, task_key, change_id, head_sha, seen_at"
	upsertFlakeSQL = "INSERT INTO flakes (" + flakeColumns + ") VALUES (?, ?, ?, ?, ?) " +
		"ON CONFLICT (test_id, task_key, change_id) DO UPDATE SET head_sha = excluded.head_sha, seen_at = excluded.seen_at"
	listFlakesSQL = "SELECT " + flakeColumns + " FROM flakes WHERE task_key = ? ORDER BY seen_at, test_id"
	taskExistsSQL = "SELECT 1 FROM tasks WHERE task_key = ?"
)

// Flake is a required check TestID of change ChangeID of task Key that went
// red and then passed on its one automatic rerun at head HeadSHA, last seen
// at SeenAt (spec §5.2 CI).
type Flake struct {
	TestID   string
	Key      model.TaskKey
	ChangeID string
	HeadSHA  string
	SeenAt   time.Time
}

// RecordFlake inserts f, or updates the head SHA and seen time of the
// stored flake with the same test, task and change, in one transaction. An
// invalid f (bad key, an empty text field, a zero SeenAt) is refused and a
// missing task is ErrNotFound; nothing is written then. No event is
// appended.
func (s *Store) RecordFlake(ctx context.Context, f Flake) error {
	if err := checkFlake(f); err != nil {
		return fmt.Errorf("record flake %s: %w", f.TestID, err)
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, taskExistsSQL, string(f.Key)).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task %s: %w", f.Key, ErrNotFound)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, upsertFlakeSQL, f.TestID, string(f.Key), f.ChangeID, f.HeadSHA, ms(f.SeenAt))
		return err
	})
	if err != nil {
		return fmt.Errorf("record flake %s: %w", f.TestID, err)
	}
	return nil
}

// ListFlakes returns the flakes of task key ordered by seen_at, then
// test_id. Any undecodable row fails the whole read.
func (s *Store) ListFlakes(ctx context.Context, key model.TaskKey) (flakes []Flake, err error) {
	rows, err := s.db.QueryContext(ctx, listFlakesSQL, string(key))
	if err != nil {
		return nil, fmt.Errorf("list flakes %s: %w", key, err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil && err == nil {
			flakes, err = nil, fmt.Errorf("close flakes rows: %w", cerr)
		}
	}()
	for rows.Next() {
		f, err := scanFlake(rows)
		if err != nil {
			return nil, fmt.Errorf("list flakes %s: %w", key, err)
		}
		flakes = append(flakes, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list flakes %s: %w", key, err)
	}
	return flakes, nil
}

// checkFlake validates a flake before a write.
func checkFlake(f Flake) error {
	if _, err := model.ParseTaskKey(string(f.Key)); err != nil {
		return err
	}
	for _, fd := range flakeFields(f) {
		if fd.v == "" {
			return fmt.Errorf("empty %s", fd.name)
		}
	}
	if f.SeenAt.IsZero() {
		return errors.New("zero seen_at")
	}
	return nil
}

// flakeFields lists the required text fields of f by column name.
func flakeFields(f Flake) []struct{ name, v string } {
	return []struct{ name, v string }{
		{"test_id", f.TestID}, {"change_id", f.ChangeID}, {"head_sha", f.HeadSHA},
	}
}

// scanFlake decodes one flakes row, failing closed on a bad key or an empty
// text column.
func scanFlake(row scanner) (Flake, error) {
	var (
		f    Flake
		key  string
		seen int64
		err  error
	)
	if err := row.Scan(&f.TestID, &key, &f.ChangeID, &f.HeadSHA, &seen); err != nil {
		return Flake{}, err
	}
	if f.Key, err = parseCol(tableFlakes, "task_key", key, model.ParseTaskKey); err != nil {
		return Flake{}, err
	}
	for _, fd := range flakeFields(f) {
		if fd.v == "" {
			return Flake{}, decodeErr(tableFlakes, fd.name, errors.New("empty value"))
		}
	}
	f.SeenAt = fromMS(seen)
	return f, nil
}
