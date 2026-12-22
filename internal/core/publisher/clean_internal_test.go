package publisher

import "testing"

func TestFix_RoundsUsedUp(t *testing.T) {
	grow := func(s string) (string, bool) { return s + "x", true }
	if got, ok := NewRedactor(nil).fix("a", grow); ok || got != "" {
		t.Errorf("fix = %q, %v; want no text and false", got, ok)
	}
}
