package daemon

import (
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

func TestAgentNotes(t *testing.T) {
	const loaded = "Alpha9\nBeta8\tGamma7  Delta6"
	long := strings.Repeat("long reason ", 20) + "end"
	red := loadedRedactor(loaded)
	for _, tc := range []struct {
		name string
		list []wontFix
		want string
	}{
		{"no wontFix", nil, "Summary."},
		{"loaded value with whitespace", []wontFix{{FindingID: "x-" + loaded, Reason: "the key " + loaded + "\nis a fixture"}},
			"Summary.\n\nWon't fix:\n- x-[redacted]: the key [redacted] is a fixture\n"},
		{"long reason is not cut", []wontFix{{FindingID: "f1", Reason: long}}, "Summary.\n\nWon't fix:\n- f1: " + long + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := agentNotes(red, "Summary.", tc.list); got != tc.want {
				t.Errorf("agentNotes = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAgentNotes_SplitValueWithheld(t *testing.T) {
	got := agentNotes(loadedRedactor(skValue()), "Summary.", []wontFix{{FindingID: splitSK(), Reason: "ok"}, {FindingID: "f2", Reason: splitSK()}})
	want := "Summary.\n\nWon't fix:\n- " + publisher.Withheld + ": ok\n- f2: " + publisher.Withheld + "\n"
	if got != want {
		t.Errorf("agentNotes = %q, want %q", got, want)
	}
}

// The Publisher cleans the notes, so the summary stays raw here.
func TestAgentNotes_SummaryStaysRaw(t *testing.T) {
	const summary = "First line\n  second  line"
	if got := agentNotes(publisher.NewRedactor(nil), summary, nil); got != summary {
		t.Errorf("agentNotes = %q, want %q", got, summary)
	}
}
