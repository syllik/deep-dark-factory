package publisher_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

// zwsp is the zero-width space, which Sanitize removes.
const zwsp = "\u200b"

// keyBody is the body of splitKey.
const keyBody = "MIIfakeQ7rT2vB9"

// skValue is an obviously fake loaded value that also has the shape of the
// api-key-sk pattern, with a recognisable tail.
func skValue() string { return "s" + "k-" + strings.Repeat("Qz7Xw9", 9) + "TailMark42" }

// splitAt puts sep into s after n bytes.
func splitAt(s string, n int, sep string) string { return s[:n] + sep + s[n:] }

// splitKey is a private key with a zero-width space inside its END line.
func splitKey() string {
	return "-----BEGIN " + "RSA PRIVATE KEY-----\n" + keyBody + "\n-----END RSA PRI" + zwsp + "VATE KEY-----"
}

func TestClean_Withheld(t *testing.T) {
	s := skValue()
	r := publisher.NewRedactor(secrets(s))
	for _, tc := range []struct{ name, in string }{
		{"split pattern-shaped value", "use " + splitAt(s, 40, zwsp) + " now"},
		{"split value next to the unsplit one", s + " and " + splitAt(s, 40, zwsp)},
		{"value split by a CI-skip directive", splitAt(s, 40, "[skip ci]")},
		{"private key split in its END line", "key " + splitKey() + " end"},
		{"never settles", strings.Repeat("[skip", 10) + strings.Repeat(" ci]", 10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, f := range map[string]func(string) string{"Clean": r.Clean, "CleanLine": r.CleanLine} {
				got := f(tc.in)
				if got != publisher.Withheld {
					t.Errorf("%s = %q, want %q", name, got, publisher.Withheld)
				}
				if again := f(got); again != got {
					t.Errorf("%s not idempotent: %q", name, again)
				}
			}
			for name, f := range map[string]func(string) (string, bool){"Settle": r.Settle, "SettleLine": r.SettleLine} {
				if got, ok := f(tc.in); ok || got != "" {
					t.Errorf("%s = %q, %v; want no text and false", name, got, ok)
				}
			}
		})
	}
}

// TestClean_SplitAnywhere splits a value at every byte: no position leaves a
// part of it.
func TestClean_SplitAnywhere(t *testing.T) {
	s := skValue()
	for name, r := range map[string]publisher.Redactor{"loaded": publisher.NewRedactor(secrets(s)), "pattern only": publisher.NewRedactor(nil)} {
		for i := 1; i < len(s); i++ {
			in := "a " + splitAt(s, i, zwsp) + " b"
			for fn, f := range map[string]func(string) string{"Clean": r.Clean, "CleanLine": r.CleanLine} {
				if got := f(in); got != "a [redacted] b" && got != publisher.Withheld {
					t.Errorf("%s, %s split at %d = %q", name, fn, i, got)
				}
			}
		}
	}
}

func TestClean_LoadedValues(t *testing.T) {
	for _, tc := range []struct{ name, loaded, in string }{
		{"split value without a pattern shape", "test-secret-agent", "test-" + zwsp + "secret-agent"},
		{"newline", "Alpha9\nBeta8", "Alpha9\nBeta8"},
		{"tab", "Alpha9\tBeta8", "Alpha9\tBeta8"},
		{"double space", "Alpha9  Beta8", "Alpha9  Beta8"},
		{"CRLF", "Alpha9\r\nBeta8", "Alpha9\r\nBeta8"},
		{"CRLF value, LF text", "Alpha9\r\nBeta8", "Alpha9\nBeta8"},
		{"trailing newline in the loaded value only", "test-secret-agent\n", "test-secret-agent"},
		{"at sign", "Pw!" + "@Zq7xP2", "Pw!" + "@Zq7xP2"},
		{"comment marker", "Kv--" + ">Mj4yR8", "Kv--" + ">Mj4yR8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := publisher.NewRedactor(secrets(tc.loaded))
			for name, f := range map[string]func(string) string{"Clean": r.Clean, "CleanLine": r.CleanLine} {
				got := f("a " + tc.in + " b")
				if got != "a [redacted] b" {
					t.Errorf("%s = %q, want %q", name, got, "a [redacted] b")
				}
				if again := f(got); again != got {
					t.Errorf("%s not idempotent: %q", name, again)
				}
			}
		})
	}
	t.Run("a value the sanitizer empties hides no other text", func(t *testing.T) {
		if got := publisher.NewRedactor(secrets("[skip ci]", zwsp)).Clean("plain"); got != "plain" {
			t.Errorf("Clean = %q, want %q", got, "plain")
		}
	})
}

func TestCleanLine_NoFragment(t *testing.T) {
	const plain = "LnJ6pYd2HsK4"
	spaced := splitAt(skValue(), 40, " ")
	pad := strings.Repeat("t", publisher.MaxLineRunes-6)
	for _, tc := range []struct{ name, loaded, in string }{
		{"inner space written twice", spaced, "x " + strings.Replace(spaced, " ", "  ", 1)},
		{"value across the cap", plain, pad + plain},
		{"split value across the cap", plain, pad + splitAt(plain, 4, zwsp)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := publisher.NewRedactor(secrets(tc.loaded))
			got := r.CleanLine(tc.in)
			if f := leaks(got, []string{tc.loaded}); f != "" {
				t.Errorf("CleanLine = %q leaks %q", got, f)
			}
			// Shorter than any window of leaks, but still a part of the value.
			if strings.Contains(got, plain[:2]) {
				t.Errorf("CleanLine = %q holds the head of the value", got)
			}
			if n := utf8.RuneCountInString(got); n > publisher.MaxLineRunes {
				t.Errorf("line has %d runes", n)
			}
			if again := r.CleanLine(got); again != got {
				t.Errorf("not idempotent: %q", again)
			}
		})
	}
	t.Run("cut ends a word where a pattern matches", func(t *testing.T) {
		id := "AK" + "IA" + strings.Repeat("F", 16)
		r := publisher.NewRedactor(nil)
		got := r.CleanLine(strings.Repeat("t", publisher.MaxLineRunes-len(id)-1) + " " + id + "FFFF")
		if strings.Contains(got, id) || !strings.HasSuffix(got, " [redacted]") {
			t.Errorf("CleanLine = %q, want the cut token redacted", got)
		}
	})
}

func TestClean_ByteCap(t *testing.T) {
	const plain = "CtQ9wXb3VmZ7"
	r := publisher.NewRedactor(secrets(plain))
	for name, v := range map[string]string{"plain": plain, "split": splitAt(plain, 4, zwsp)} {
		got := r.Clean(strings.Repeat("a", publisher.MaxSanitizedBytes-6) + v)
		if strings.Contains(got, plain[:2]) || !strings.HasSuffix(got, "[redac\n[truncated]") {
			t.Errorf("%s: Clean ends %q, want a cut marker and no fragment", name, got[len(got)-40:])
		}
		if again := r.Clean(got); again != got {
			t.Errorf("%s: Clean not idempotent", name)
		}
	}
	long := strings.Repeat("a", publisher.MaxSanitizedBytes+1)
	if got, ok := r.Settle(long); !ok || got != long {
		t.Errorf("Settle capped the text: %d bytes, %v", len(got), ok)
	}
	if got, ok := r.SettleLine(long); !ok || got != long {
		t.Errorf("SettleLine capped the text: %d bytes, %v", len(got), ok)
	}
}

func TestClean_EqualsSanitizeWithoutSecrets(t *testing.T) {
	r := publisher.NewRedactor(nil)
	for _, tc := range sanitizeCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, line := r.Clean(tc.in), r.CleanLine(tc.in)
			if want := publisher.Sanitize(tc.in); got != want {
				t.Errorf("Clean = %q, want %q", got, want)
			}
			if want := publisher.SanitizeLine(tc.in); line != want {
				t.Errorf("CleanLine = %q, want %q", line, want)
			}
			if again := r.Clean(got); again != got {
				t.Errorf("Clean not idempotent: %q -> %q", got, again)
			}
			if again := r.CleanLine(line); again != line {
				t.Errorf("CleanLine not idempotent: %q -> %q", line, again)
			}
		})
	}
}
