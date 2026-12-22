package store_test

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/store"
)

// Entry IDs in ascending order.
var (
	idA = strings.Repeat("a", 64)
	idB = strings.Repeat("b", 64)
	idC = strings.Repeat("c", 64)
)

// coolRow is the expected row; a zero notified is NULL.
func coolRow(id string, until, notified time.Time) store.Cooling {
	c := store.Cooling{EntryID: id, Until: until.UTC()}
	if !notified.IsZero() {
		n := notified.UTC()
		c.NotifiedAt = &n
	}
	return c
}

func mustCool(t *testing.T, s *store.Store, until, at time.Time, ids ...string) {
	t.Helper()
	if err := s.SetCooling(t.Context(), ids, until, at); err != nil {
		t.Fatalf("SetCooling: %v", err)
	}
}

func mustMark(t *testing.T, s *store.Store, want bool, at time.Time, ids ...string) {
	t.Helper()
	got, err := s.MarkCoolingNotified(t.Context(), ids, at)
	if err != nil || got != want {
		t.Fatalf("MarkCoolingNotified = %v, %v; want %v", got, err, want)
	}
}

func wantCooling(t *testing.T, s *store.Store, want ...store.Cooling) {
	t.Helper()
	got, err := s.ListCooling(t.Context())
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ListCooling = %+v, %v; want %+v", got, err, want)
	}
}

func TestCooling_SetList(t *testing.T) {
	s, _ := newTestStore(t)
	if got, err := s.ListCooling(t.Context()); err != nil || got != nil {
		t.Fatalf("empty ListCooling = %#v, %v; want a nil slice", got, err)
	}
	days := t0.Add(6 * 24 * time.Hour)
	hour := t0.Add(time.Hour)
	mustCool(t, s, days, t0, idA)
	in := []string{idC, idB, idC} // unsorted, with a duplicate
	mustCool(t, s, hour, t0, in...)
	if !reflect.DeepEqual(in, []string{idC, idB, idC}) {
		t.Fatalf("SetCooling changed its input: %v", in)
	}
	// ordered by until, then entry_id; times are UTC
	wantCooling(t, s, coolRow(idB, hour, time.Time{}), coolRow(idC, hour, time.Time{}), coolRow(idA, days, time.Time{}))
}

func TestCooling_SetAtomic(t *testing.T) {
	s, path := newTestStore(t)
	rawExec(t, path, "CREATE TRIGGER refuse_b BEFORE INSERT ON cooling WHEN NEW.entry_id = '"+idB+"' BEGIN SELECT RAISE(ABORT, 'refused'); END")
	if err := s.SetCooling(t.Context(), []string{idA, idB}, t0.Add(time.Hour), t0); err == nil {
		t.Fatal("SetCooling succeeded")
	}
	wantCooling(t, s)
}

func TestCooling_SetExisting(t *testing.T) {
	var (
		none     time.Time
		until    = t0.Add(2 * time.Hour)
		notified = t0.Add(time.Minute)
		at       = t0.Add(time.Hour)
		after    = t0.Add(5 * time.Hour)
	)
	tests := []struct {
		name  string
		ids   []string
		until time.Time
		at    time.Time
		want  []store.Cooling
	}{
		{"later until extends and keeps notified_at", []string{idA}, t0.Add(3 * time.Hour), at,
			[]store.Cooling{coolRow(idA, t0.Add(3*time.Hour), notified)}},
		{"earlier until changes nothing", []string{idA}, t0.Add(90 * time.Minute), at,
			[]store.Cooling{coolRow(idA, until, notified)}},
		{"equal until changes nothing", []string{idA}, until, at,
			[]store.Cooling{coolRow(idA, until, notified)}},
		{"window that is over is replaced and notified_at cleared", []string{idA}, after, until,
			[]store.Cooling{coolRow(idA, after, none)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestStore(t)
			mustCool(t, s, until, t0, idA)
			mustMark(t, s, true, notified, idA)
			mustCool(t, s, tt.until, tt.at, tt.ids...)
			wantCooling(t, s, tt.want...)
		})
	}
	t.Run("one call with a mix of new, longer and shorter rows", func(t *testing.T) {
		s, _ := newTestStore(t)
		mustCool(t, s, until, t0, idA)
		mustCool(t, s, after, t0, idB)
		mustMark(t, s, true, notified, idA, idB)
		mid := t0.Add(3 * time.Hour)
		mustCool(t, s, mid, at, idA, idB, idC)
		wantCooling(t, s, coolRow(idA, mid, notified), coolRow(idC, mid, none), coolRow(idB, after, notified))
	})
}

func TestCooling_Expire(t *testing.T) {
	until, other := t0.Add(time.Hour), t0.Add(2*time.Hour)
	tests := []struct {
		name string
		now  time.Time
		want int
	}{
		{"before until", until.Add(-time.Millisecond), 0},
		{"at until", until, 2},
		{"after until", until.Add(time.Millisecond), 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestStore(t)
			mustCool(t, s, until, t0, idA, idB)
			mustCool(t, s, other, t0, idC)
			n, err := s.ExpireCooling(t.Context(), tt.now)
			if err != nil || n != tt.want {
				t.Fatalf("ExpireCooling = %d, %v; want %d", n, err, tt.want)
			}
			want := []store.Cooling{coolRow(idC, other, time.Time{})}
			if tt.want == 0 {
				want = append([]store.Cooling{coolRow(idA, until, time.Time{}), coolRow(idB, until, time.Time{})}, want...)
			}
			wantCooling(t, s, want...)
		})
	}
}

// spec §7.2: one notification per reset window.
func TestCooling_NotifiedOnce(t *testing.T) {
	var (
		until = t0.Add(time.Hour)
		first = t0.Add(time.Minute)
		again = t0.Add(2 * time.Minute)
	)
	// Every row starts with idA and idB cooling until until, not notified.
	tests := []struct {
		name string
		prep func(t *testing.T, s *store.Store)
		ids  []string
		at   time.Time
		want bool
		rows []store.Cooling
	}{
		{"first call", nil, []string{idA, idB}, first, true,
			[]store.Cooling{coolRow(idA, until, first), coolRow(idB, until, first)}},
		{"second call keeps the first time", func(t *testing.T, s *store.Store) {
			mustMark(t, s, true, first, idA, idB)
		}, []string{idA, idB}, again, false,
			[]store.Cooling{coolRow(idA, until, first), coolRow(idB, until, first)}},
		{"subset", func(t *testing.T, s *store.Store) {
			mustMark(t, s, true, first, idA, idB)
		}, []string{idB}, again, false,
			[]store.Cooling{coolRow(idA, until, first), coolRow(idB, until, first)}},
		{"set with one new entry", func(t *testing.T, s *store.Store) {
			mustMark(t, s, true, first, idA, idB)
			mustCool(t, s, until, first, idC)
		}, []string{idA, idB, idC}, again, true,
			[]store.Cooling{coolRow(idA, until, first), coolRow(idB, until, first), coolRow(idC, until, again)}},
		{"extended window", func(t *testing.T, s *store.Store) {
			mustMark(t, s, true, first, idA, idB)
			mustCool(t, s, until.Add(time.Hour), first, idA, idB)
		}, []string{idA, idB}, again, false,
			[]store.Cooling{coolRow(idA, until.Add(time.Hour), first), coolRow(idB, until.Add(time.Hour), first)}},
		{"new window after the reset", func(t *testing.T, s *store.Store) {
			mustMark(t, s, true, first, idA, idB)
			mustCool(t, s, until.Add(time.Hour), until, idA, idB)
		}, []string{idA, idB}, until.Add(time.Minute), true,
			[]store.Cooling{coolRow(idA, until.Add(time.Hour), until.Add(time.Minute)), coolRow(idB, until.Add(time.Hour), until.Add(time.Minute))}},
		{"unknown ID", nil, []string{idC}, first, false,
			[]store.Cooling{coolRow(idA, until, time.Time{}), coolRow(idB, until, time.Time{})}},
		{"window that is over", nil, []string{idA, idB}, until, false,
			[]store.Cooling{coolRow(idA, until, time.Time{}), coolRow(idB, until, time.Time{})}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestStore(t)
			mustCool(t, s, until, t0, idA, idB)
			if tt.prep != nil {
				tt.prep(t, s)
			}
			mustMark(t, s, tt.want, tt.at, tt.ids...)
			wantCooling(t, s, tt.rows...)
		})
	}
}

func TestCooling_SurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ddf.db")
	s, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	until, notified := t0.Add(time.Hour), t0.Add(time.Minute)
	mustCool(t, s, until, t0, idA)
	mustMark(t, s, true, notified, idA)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s, err = store.Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	wantCooling(t, s, coolRow(idA, until, notified))
	mustMark(t, s, false, t0.Add(2*time.Minute), idA)
	wantCooling(t, s, coolRow(idA, until, notified))
}

func TestCooling_Refused(t *testing.T) {
	s, _ := newTestStore(t)
	until := t0.Add(time.Hour)
	mustCool(t, s, until, t0, idA)
	good := []string{idA, idB}
	later := t0.Add(2 * time.Hour)
	var zero time.Time
	set := func(ids []string, until, at time.Time) func() error {
		return func() error { return s.SetCooling(t.Context(), ids, until, at) }
	}
	mark := func(ids []string, at time.Time) func() error {
		return func() error {
			_, err := s.MarkCoolingNotified(t.Context(), ids, at)
			return err
		}
	}
	tests := []struct {
		name string
		call func() error
	}{
		{"SetCooling: no IDs", set(nil, later, t0)},
		{"SetCooling: short ID next to a good one", set([]string{idA, "abc"}, later, t0)},
		{"SetCooling: uppercase ID next to a good one", set([]string{idA, strings.ToUpper(idB)}, later, t0)},
		{"SetCooling: non-hex inside an ID next to a good one", set([]string{idA, idB[:30] + "g" + idB[31:]}, later, t0)},
		{"SetCooling: zero until", set(good, zero, t0)},
		{"SetCooling: zero at", set(good, later, zero)},
		{"SetCooling: until equal to at", set(good, later, later)},
		{"SetCooling: until equal to at in milliseconds", set(good, later.Add(time.Microsecond), later)},
		{"SetCooling: until before at", set(good, t0, later)},
		{"MarkCoolingNotified: no IDs", mark(nil, t0)},
		{"MarkCoolingNotified: malformed ID next to a good one", mark([]string{idA, "abc"}, t0)},
		{"MarkCoolingNotified: zero time", mark(good, zero)},
		{"ExpireCooling: zero time", func() error {
			_, err := s.ExpireCooling(t.Context(), zero)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); err == nil {
				t.Fatal("call succeeded")
			}
			wantCooling(t, s, coolRow(idA, until, time.Time{}))
		})
	}
}

func TestCooling_DecodeFailsClosed(t *testing.T) {
	tests := []struct{ name, stmt string }{
		{"malformed entry_id", "UPDATE cooling SET entry_id = 'xyz' WHERE entry_id = '" + idB + "'"},
		{"non-positive until", "UPDATE cooling SET until = 0 WHERE entry_id = '" + idB + "'"},
		{"non-positive notified_at", "UPDATE cooling SET notified_at = 0 WHERE entry_id = '" + idB + "'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, path := newTestStore(t)
			mustCool(t, s, t0.Add(time.Hour), t0, idA, idB)
			rawExec(t, path, tt.stmt)
			got, err := s.ListCooling(t.Context())
			if !errors.Is(err, store.ErrDecode) {
				t.Fatalf("err = %v, want ErrDecode", err)
			}
			if got != nil {
				t.Fatalf("partial list %+v", got)
			}
		})
	}
}
