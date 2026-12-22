package clock_test

import (
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/system/clock"
)

func TestNow(t *testing.T) {
	before := time.Now().Round(0)
	got := clock.Clock{}.Now()
	after := time.Now().Round(0)
	if got.Before(before) || got.After(after) {
		t.Errorf("Now = %v, want a time from %v to %v", got, before, after)
	}
	if got.Location() != time.UTC {
		t.Errorf("Now is in %v, want UTC", got.Location())
	}
	if strings.Contains(got.String(), "m=") {
		t.Errorf("Now = %v has a monotonic reading", got)
	}
}
