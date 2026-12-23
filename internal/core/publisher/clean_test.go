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

func TestClean_UnterminatedKey(t *testing.T) {
	r := publisher.NewRedactor(nil)
	line := fakeKeyLine()
	in := "log:\n" + fakeKeyHeader + "\n" + line + "\n" + line + "\nZz9x\nThe build failed."
	for _, tc := range []struct {
		name string
		f    func(string) string
		want string
	}{
		{"Clean", r.Clean, "log:\n[redacted]\nThe build failed."},
		{"CleanLine", r.CleanLine, "log: [redacted] The build failed."},
	} {
		if got := tc.f(in); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
		split := strings.Replace(in, line, splitAt(line, 20, zwsp), 1)
		if got := tc.f(split); got != publisher.Withheld {
			t.Errorf("%s of split data = %q, want %q", tc.name, got, publisher.Withheld)
		}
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

// TestClean_SplitBySeparator splits a value by each kind of character the
// sanitizer removes, at its ends and in its middle.
func TestClean_SplitBySeparator(t *testing.T) {
	s := skValue()
	for name, r := range map[string]publisher.Redactor{"loaded": publisher.NewRedactor(secrets(s)), "pattern only": publisher.NewRedactor(nil)} {
		for _, sep := range []rune{0x00AD, 0x034F, 0x061C, 0x180E, 0x200B, 0x200D, 0x200E, 0x200F, 0x202E, 0x2060, 0x2061, 0x2062, 0x2063,
			0x2064, 0x2066, 0xFEFF, 0xFE0F, 0xE0100, 0xE0041, 0x115F, 0x3164, 0xFFF9, 0x0007} {
			for _, i := range []int{1, 10, 40, len(s) - 1} {
				in := "a " + splitAt(s, i, string(sep)) + " b"
				for fn, f := range map[string]func(string) string{"Clean": r.Clean, "CleanLine": r.CleanLine} {
					if got := f(in); got != "a [redacted] b" && got != publisher.Withheld {
						t.Errorf("%s, %s split by %U at %d = %+q", name, fn, sep, i, got)
					}
				}
			}
		}
	}
}

// TestClean_SplitAndRewritten: the sanitizer joins the parts of a split value
// and in the same pass changes the value because of the text next to it, so
// only text with the hidden characters removed shows it.
func TestClean_SplitAndRewritten(t *testing.T) {
	for _, tc := range []struct{ name, loaded, in string }{
		{"at sign before a word", "Pw9!" + "@", "Pw" + zwsp + "9!" + "@host"},
		{"split before the at sign", "Pw!" + "@", "Pw!" + zwsp + "@host"},
		{"URL with credentials, nothing loaded", "", "https:" + zwsp + "//user:pw!" + "@host"},
		{"closing keyword at the end of the value", "Kz7-fix", "Kz" + zwsp + "7-fix #12"},
		{"loaded value holds a hidden character", "Kq" + zwsp + "7Zt!" + "@", "Kq7Z" + zwsp + "t!" + "@host"},
		{"loaded value holds CRLF", "Kq\r\n7Zt!" + "@", "Kq\n7Z" + zwsp + "t!" + "@host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := publisher.NewRedactor(secrets(tc.loaded))
			for name, f := range map[string]func(string) string{"Clean": r.Clean, "CleanLine": r.CleanLine} {
				if got := f(tc.in); got != publisher.Withheld {
					t.Errorf("%s = %q, want %q", name, got, publisher.Withheld)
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

func TestClean_PlainTextUnchanged(t *testing.T) {
	const in = "Summary:\n\n- run `go test ./...` twice\n- mail dev@mail.example\n\n\tcode := 1\n\nCaf\u00e9, re\u0301sume\u0301, \u4e2d\u6587.\n"
	if got := publisher.NewRedactor(secrets("Pw!" + "@Zq7xP2")).Clean(in); got != in {
		t.Errorf("Clean = %q, want %q", got, in)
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
