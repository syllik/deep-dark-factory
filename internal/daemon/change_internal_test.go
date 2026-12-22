package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// testChange is a change of kind with id; a non-empty merge is its merge SHA.
func testChange(kind model.ChangeKind, id, merge string) model.Change {
	c := model.Change{ID: id, Kind: kind, Open: merge == "", MergeSHA: merge}
	if merge != "" {
		at := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
		c.MergedAt = &at
	}
	return c
}

func TestSplitChanges_CurrentNumberAndLatest(t *testing.T) {
	first := testChange(model.ChangeKindChange, "c1", "m1")
	undo := testChange(model.ChangeKindRevert, "r1", "")
	undone := testChange(model.ChangeKindRevert, "r1", "m2")
	second := testChange(model.ChangeKindChange, "c2", "")
	secondMerged := testChange(model.ChangeKindChange, "c2", "m3")
	for _, tc := range []struct {
		name            string
		changes         []model.Change
		current, latest string
		number, reverts int
	}{
		{"no change", nil, "", "", 1, 0},
		{"first change open", []model.Change{testChange(model.ChangeKindChange, "c1", "")}, "c1", "c1", 1, 0},
		{"first change merged", []model.Change{first}, "", "c1", 2, 0},
		{"an open revert is not a current change", []model.Change{first, undo}, "", "c1", 2, 1},
		{"a merged revert does not count", []model.Change{first, undone}, "", "c1", 2, 1},
		{"second change open", []model.Change{first, undone, second}, "c2", "c2", 2, 1},
		{"second change merged", []model.Change{first, undone, secondMerged}, "", "c2", 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			split, err := splitChanges(tc.changes)
			if err != nil {
				t.Fatal(err)
			}
			current := ""
			if split.current != nil {
				current = split.current.ID
			}
			latest, found := split.latest()
			if current != tc.current || latest.ID != tc.latest || found != (tc.latest != "") ||
				split.number() != tc.number || len(split.reverts) != tc.reverts {
				t.Errorf("current %q latest %q number %d reverts %d, want %q %q %d %d", current, latest.ID,
					split.number(), len(split.reverts), tc.current, tc.latest, tc.number, tc.reverts)
			}
		})
	}
}

func TestSplitChanges_FailsClosed(t *testing.T) {
	noTime := testChange(model.ChangeKindChange, "c1", "m1")
	noTime.MergedAt = nil
	for _, tc := range []struct {
		name    string
		changes []model.Change
	}{
		{"two unmerged changes", []model.Change{testChange(model.ChangeKindChange, "c1", ""), testChange(model.ChangeKindChange, "c2", "")}},
		{"unknown kind", []model.Change{testChange("other", "c1", "")}},
		{"merged without a time", []model.Change{noTime}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := splitChanges(tc.changes); err == nil {
				t.Errorf("split = %+v, want an error", got)
			}
		})
	}
}

func TestChangeBranch(t *testing.T) {
	key := model.TaskKey(strings.Repeat("0123456789abcdef", 4))
	for n, want := range map[int]string{1: "ddf/task-0123456789ab", 2: "ddf/task-0123456789ab-2", 3: "ddf/task-0123456789ab-3"} {
		if got, err := changeBranch(key, n); err != nil || got != want {
			t.Errorf("branch %d = %q, %v; want %q", n, got, err, want)
		}
	}
	if got, err := changeBranch("short", 1); err == nil {
		t.Errorf("branch of a short key = %q, want an error", got)
	}
	if got, err := changeBranch(key, 0); err == nil {
		t.Errorf("branch 0 = %q, want an error", got)
	}
}
