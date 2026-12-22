package daemon

import (
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

func TestWontFixReason_RedactsLoadedValues(t *testing.T) {
	const loaded = "test-secret-agent"
	token := "gh" + "p_" + strings.Repeat("Y8", 18)
	red := publisher.NewRedactor([]ports.Secret{ports.NewSecret([]byte(loaded))})
	got := wontFixReason("the key "+loaded+" and "+token+"\nare fixtures", red)
	if want := "the key [redacted] and [redacted] are fixtures"; got != want {
		t.Errorf("wontFixReason = %q, want %q", got, want)
	}
	if strings.Contains(got, loaded) || strings.Contains(got, token) {
		t.Errorf("wontFixReason = %q, want neither the loaded value nor the token", got)
	}
	// Without loaded values only the pattern table applies.
	if got := wontFixReason("the key "+loaded, publisher.NewRedactor(nil)); got != "the key "+loaded {
		t.Errorf("wontFixReason without loaded values = %q, want the text unchanged", got)
	}
}
