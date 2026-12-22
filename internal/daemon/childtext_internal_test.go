package daemon

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

// zwsp is the zero-width space, which Sanitize removes.
const zwsp = "\u200b"

// loadedRedactor is the Redactor of a run that loaded value.
func loadedRedactor(value string) publisher.Redactor {
	return publisher.NewRedactor([]ports.Secret{ports.NewSecret([]byte(value))})
}

// childSpec is the cleaning childPlans applies to a spec.
func childSpec(red publisher.Redactor, s string) (text, refused string) {
	return settleText(red, s, publisher.Sanitize)
}

func TestChildText_Cleaned(t *testing.T) {
	const secret = "test-secret-agent"
	token := "gh" + "p_" + strings.Repeat("Z7", 18)
	split := "test-" + zwsp + "secret-agent"
	url := "https:" + zwsp + "//user:pass@host.example/x"
	fields := map[string]func(publisher.Redactor, string) (string, string){"title": childLine, "spec": childSpec}
	for _, tc := range []struct {
		name, field, loaded, in, want string
	}{
		{"loaded value", "title", secret, "Use " + secret + " now", "Use [redacted] now"},
		{"loaded value", "spec", secret, "Use " + secret + "\nnow", "Use [redacted]\nnow"},
		{"token", "title", secret, "Use " + token + " now", "Use [redacted] now"},
		{"token", "spec", secret, "Use " + token + "\nnow", "Use [redacted]\nnow"},
		{"mention and closing keyword", "title", secret, "Fixes #12 for @someone", "#12 for someone"},
		{"mention and closing keyword", "spec", secret, "Closes: #12\nAsk @someone.", "#12\nAsk someone."},
		{"split loaded value", "title", secret, split, "[redacted]"},
		{"split loaded value", "spec", secret, split, "[redacted]"},
		{"loaded value with two spaces", "title", "alpha  beta", "key alpha  beta", "key [redacted]"},
		{"split URL credentials", "title", secret, url, "https://[redacted]host.example/x"},
		{"split URL credentials", "spec", secret, url, "https://[redacted]host.example/x"},
		{"longest spec", "spec", secret, strings.Repeat("a", 16384), strings.Repeat("a", 16384)},
		{"long title is cut", "title", secret, strings.Repeat("a", 121), strings.Repeat("a", 120)},
	} {
		t.Run(tc.field+" "+tc.name, func(t *testing.T) {
			clean, red := fields[tc.field], loadedRedactor(tc.loaded)
			got, refused := clean(red, tc.in)
			if refused != "" || got != tc.want {
				t.Fatalf("cleaned = %.200q refused %q, want %.200q", got, refused, tc.want)
			}
			if again, refused := clean(red, got); refused != "" || again != got {
				t.Errorf("cleaned again = %.200q refused %q, want it unchanged", again, refused)
			}
		})
	}
}

func TestChildLine_SplitSecretAcrossCap(t *testing.T) {
	red := loadedRedactor("test-secret-agent")
	got, refused := childLine(red, strings.Repeat("a", 110)+" test-"+zwsp+"secret-agent")
	if refused != "" {
		t.Fatalf("refused = %q, want a line", refused)
	}
	if n := utf8.RuneCountInString(got); n > publisher.MaxLineRunes {
		t.Errorf("line has %d runes, want at most %d", n, publisher.MaxLineRunes)
	}
	if strings.Contains(got, "test-") {
		t.Errorf("line = %q, want no fragment of the loaded value", got)
	}
	if again, refused := childLine(red, got); refused != "" || again != got {
		t.Errorf("cleaned again = %q refused %q, want it unchanged", again, refused)
	}
}

func TestChildText_Refused(t *testing.T) {
	red := loadedRedactor("test-secret-agent")
	for _, tc := range []struct{ name, in, want string }{
		{"CI skip only", "[skip ci]", "empty after sanitizing"},
		{"zero-width only", zwsp, "empty after sanitizing"},
		{"over the byte cap", strings.Repeat("a", 16385), "too long after sanitizing"},
		{"nested CI skips", strings.Repeat("[skip", 10) + strings.Repeat(" ci]", 10), "does not settle after sanitizing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, refused := childLine(red, tc.in); got != "" || refused != tc.want {
				t.Errorf("title = %.40q refused %q, want refused %q", got, refused, tc.want)
			}
			if got, refused := childSpec(red, tc.in); got != "" || refused != tc.want {
				t.Errorf("spec = %.40q refused %q, want refused %q", got, refused, tc.want)
			}
		})
	}
}

func TestSettleText_RoundsUsedUp(t *testing.T) {
	grow := func(s string) string { return s + "x" }
	if got, refused := settleText(publisher.NewRedactor(nil), "a", grow); got != "" || refused != refusedUnsettled {
		t.Errorf("settleText = %q refused %q, want refused %q", got, refused, refusedUnsettled)
	}
}

func TestChildPlans_AllOrNothing(t *testing.T) {
	red := loadedRedactor("test-secret-agent")
	good := model.ChildPlan{Title: "Good title", Spec: "Good spec."}
	long := strings.Repeat("a", 16385)
	for _, tc := range []struct {
		name string
		bad  model.ChildPlan
		want string
	}{
		{"title", model.ChildPlan{Title: "[skip ci]", Spec: "Bad child."}, "decompose: child 2 title empty after sanitizing"},
		{"spec", model.ChildPlan{Title: "Bad child", Spec: long}, "decompose: child 2 spec too long after sanitizing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The exact reason also proves that it holds none of the text.
			plans, refused := childPlans(red, []model.ChildPlan{good, tc.bad})
			if plans != nil || refused != tc.want {
				t.Errorf("childPlans = %+v refused %.200q, want no plans and %q", plans, refused, tc.want)
			}
		})
	}
	plans, refused := childPlans(red, []model.ChildPlan{good, good})
	if refused != "" || len(plans) != 2 || plans[0] != good || plans[1] != good {
		t.Errorf("childPlans = %+v refused %q, want both children unchanged", plans, refused)
	}
}

func TestChildBody(t *testing.T) {
	for _, tc := range []struct{ name, title, want string }{
		{"normal title", "Add hello", "Do it.\n\nParent: Add hello"},
		{"mention and closing keyword", "Ask @octocat, fixes #12", "Do it.\n\nParent: Ask octocat, #12"},
		{"unusable title", "[skip ci]", "Do it."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := childBody("Do it.", tc.title); got != tc.want {
				t.Errorf("childBody = %q, want %q", got, tc.want)
			}
		})
	}
}
