package daemon

import (
	"maps"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

func TestRedRunsAfterRerun(t *testing.T) {
	const head, other = "head", "other"
	red := func(name string, run uint64) ports.Check {
		return ports.Check{Name: name, HeadSHA: head, Completed: true, Run: run}
	}
	green := func(name string, run uint64) ports.Check {
		return ports.Check{Name: name, HeadSHA: head, Completed: true, Passed: true, Run: run}
	}
	otherHead := red("a", 9)
	otherHead.HeadSHA = other
	a := []string{"a"}
	type runs = map[string]uint64
	for _, tc := range []struct {
		name     string
		required []string
		checks   []ports.Check
		rerun    runs
		failed   runs // before dropOld
		counts   runs // after it
	}{
		{"equal run", a, []ports.Check{red("a", 3)}, runs{"a": 3}, runs{"a": 3}, nil},
		{"lower run", a, []ports.Check{red("a", 2)}, runs{"a": 3}, runs{"a": 2}, nil},
		{"higher run", a, []ports.Check{red("a", 4)}, runs{"a": 3}, runs{"a": 4}, runs{"a": 4}},
		{"run 0 before", a, []ports.Check{red("a", 1)}, runs{"a": 0}, runs{"a": 1}, runs{"a": 1}},
		{"run 0 after", a, []ports.Check{red("a", 0)}, runs{"a": 1}, runs{"a": 0}, nil},
		{"run 0 before and after", a, []ports.Check{red("a", 0)}, runs{"a": 0}, runs{"a": 0}, nil},
		{"name without a stored number", []string{"a", "b"}, []ports.Check{red("a", 1), red("b", 1)}, runs{"a": 1}, runs{"a": 1, "b": 1}, runs{"b": 1}},
		{"no rerun", a, []ports.Check{red("a", 1)}, nil, runs{"a": 1}, runs{"a": 1}},
		{"two failed of one name, one newer", a, []ports.Check{red("a", 5), red("a", 2)}, runs{"a": 3}, runs{"a": 5}, runs{"a": 5}},
		{"failed next to a newer passed one", a, []ports.Check{red("a", 2), green("a", 7)}, runs{"a": 2}, runs{"a": 2}, nil},
		{"another head", a, []ports.Check{red("a", 1), otherHead}, runs{"a": 1}, runs{"a": 1}, nil},
		{"only another head", a, []ports.Check{otherHead}, nil, nil, nil},
		{"not completed", a, []ports.Check{{Name: "a", HeadSHA: head, Run: 2}}, runs{"a": 1}, nil, nil},
		{"check that is not required", a, []ports.Check{green("a", 1), red("b", 1)}, nil, nil, nil},
		{"no required list", nil, []ports.Check{red("a", 1), red("b", 4), green("c", 1)}, runs{"a": 1, "b": 2}, runs{"a": 1, "b": 4}, runs{"b": 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := failedRuns(tc.required, head, tc.checks)
			if !maps.Equal(got, tc.failed) {
				t.Errorf("failedRuns = %v, want %v", got, tc.failed)
			}
			dropOld(got, tc.rerun)
			if !maps.Equal(got, tc.counts) {
				t.Errorf("after dropOld = %v, want %v", got, tc.counts)
			}
		})
	}
}
