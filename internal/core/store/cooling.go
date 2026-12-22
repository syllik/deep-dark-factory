package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	tableCooling = "cooling"

	// The stored window is open while its until is after the third
	// parameter (at). The new until is always after at, so max also
	// overwrites the until of a window that is over.
	upsertCoolingSQL = "INSERT INTO cooling (entry_id, until, notified_at) VALUES (?1, ?2, NULL) " +
		"ON CONFLICT (entry_id) DO UPDATE SET until = max(cooling.until, excluded.until), " +
		"notified_at = CASE WHEN cooling.until > ?3 THEN cooling.notified_at ELSE NULL END"
	listCoolingSQL   = "SELECT entry_id, until, notified_at FROM cooling ORDER BY until, entry_id"
	expireCoolingSQL = "DELETE FROM cooling WHERE until <= ?"
	notifyCoolingSQL = "UPDATE cooling SET notified_at = ?1 WHERE entry_id = ?2 AND until > ?1 AND notified_at IS NULL"
)

// Cooling is one routing entry that a rate limit covers: its ID, the reset
// time and when the owner was notified in this reset window (spec §7.2).
type Cooling struct {
	EntryID    string
	Until      time.Time
	NotifiedAt *time.Time
}

// SetCooling cools all given entries until until, in one transaction. The
// caller decides the set: a limit can cover one entry or every entry of a
// login. An entry whose stored window is still open at at keeps the later
// until and its notified_at; otherwise a new window starts, not notified.
// No IDs, a malformed ID, a time that is not after the Unix epoch, or an
// until not after at (in milliseconds) fails and writes nothing. No event is
// appended.
func (s *Store) SetCooling(ctx context.Context, entryIDs []string, until, at time.Time) error {
	ids, err := coolingIDs(entryIDs)
	if err != nil {
		return fmt.Errorf("set cooling: %w", err)
	}
	if err := errors.Join(checkCoolingTime("until", until), checkCoolingTime("at", at)); err != nil {
		return fmt.Errorf("set cooling: %w", err)
	}
	if ms(until) <= ms(at) {
		return fmt.Errorf("set cooling: until %s is not after %s", until.UTC(), at.UTC())
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, upsertCoolingSQL, id, ms(until), ms(at)); err != nil {
				return fmt.Errorf("entry %s: %w", id, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("set cooling: %w", err)
	}
	return nil
}

// ListCooling returns every stored row ordered by until, then entry_id; no
// rows is a nil slice. A row whose window is over may still be there. Any
// undecodable row fails the whole read with an error wrapping ErrDecode.
func (s *Store) ListCooling(ctx context.Context) (cooling []Cooling, err error) {
	rows, err := s.db.QueryContext(ctx, listCoolingSQL)
	if err != nil {
		return nil, fmt.Errorf("list cooling: %w", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil && err == nil {
			cooling, err = nil, fmt.Errorf("close cooling rows: %w", cerr)
		}
	}()
	for rows.Next() {
		c, err := scanCooling(rows)
		if err != nil {
			return nil, fmt.Errorf("list cooling: %w", err)
		}
		cooling = append(cooling, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list cooling: %w", err)
	}
	return cooling, nil
}

// ExpireCooling deletes the rows whose window is over at now (until <= now)
// and returns how many. No event is appended.
func (s *Store) ExpireCooling(ctx context.Context, now time.Time) (int, error) {
	if err := checkCoolingTime("now", now); err != nil {
		return 0, fmt.Errorf("expire cooling: %w", err)
	}
	var n int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, expireCoolingSQL, ms(now))
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("expire cooling: %w", err)
	}
	return int(n), nil
}

// MarkCoolingNotified sets notified_at to at on each given entry whose
// window is open at at and not notified yet, in one transaction. It returns
// true when it marked at least one, which means that a notification is due
// (once per reset window, spec §7.2). An entry that is not cooling is not an
// error and is not marked. No IDs, a malformed ID or a time that is not
// after the Unix epoch fails and writes nothing. No event is appended.
func (s *Store) MarkCoolingNotified(ctx context.Context, entryIDs []string, at time.Time) (bool, error) {
	ids, err := coolingIDs(entryIDs)
	if err != nil {
		return false, fmt.Errorf("mark cooling notified: %w", err)
	}
	if err := checkCoolingTime("at", at); err != nil {
		return false, fmt.Errorf("mark cooling notified: %w", err)
	}
	var marked int64
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			res, err := tx.ExecContext(ctx, notifyCoolingSQL, ms(at), id)
			if err != nil {
				return fmt.Errorf("entry %s: %w", id, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			marked += n
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("mark cooling notified: %w", err)
	}
	return marked > 0, nil
}

// coolingIDs validates entry IDs before a write and returns them sorted and
// without duplicates; the input is not changed.
func coolingIDs(entryIDs []string) ([]string, error) {
	if len(entryIDs) == 0 {
		return nil, errors.New("no entry IDs")
	}
	for _, id := range entryIDs {
		if err := checkEntryID(id); err != nil {
			return nil, err
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(entryIDs))), nil
}

// checkEntryID checks the form of a routing entry ID; its meaning belongs to
// the routing package.
func checkEntryID(id string) error {
	if len(id) != 64 || strings.ContainsFunc(id, notLowerHex) {
		return fmt.Errorf("entry ID %q is not 64 lowercase hex characters", id)
	}
	return nil
}

func notLowerHex(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') }

// checkCoolingTime refuses the zero time and any other time that scanCooling
// would refuse to read back.
func checkCoolingTime(name string, t time.Time) error {
	if ms(t) <= 0 {
		return fmt.Errorf("%s is zero or not after the Unix epoch", name)
	}
	return nil
}

// scanCooling decodes one cooling row, failing closed on a malformed ID or a
// time that is not positive.
func scanCooling(row scanner) (Cooling, error) {
	var (
		c        Cooling
		until    int64
		notified sql.NullInt64
	)
	if err := row.Scan(&c.EntryID, &until, &notified); err != nil {
		return Cooling{}, err
	}
	if err := checkEntryID(c.EntryID); err != nil {
		return Cooling{}, decodeErr(tableCooling, "entry_id", err)
	}
	if until <= 0 {
		return Cooling{}, decodeErr(tableCooling, "until", fmt.Errorf("value %d is not positive", until))
	}
	if notified.Valid && notified.Int64 <= 0 {
		return Cooling{}, decodeErr(tableCooling, "notified_at", fmt.Errorf("value %d is not positive", notified.Int64))
	}
	c.Until, c.NotifiedAt = fromMS(until), fromNullMS(notified)
	return c, nil
}
