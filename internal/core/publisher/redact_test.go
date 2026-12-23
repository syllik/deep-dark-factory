package publisher_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

// fakeTokens returns one obviously fake, pattern-shaped token per pattern
// name, built at run time so no source file matches a secret pattern.
func fakeTokens() []struct{ name, token, want string } {
	r := strings.Repeat
	return []struct{ name, token, want string }{
		{"private-key", "-----BEGIN " + "RSA PRIVATE KEY-----\nMIIfake\nfake\n-----END " + "RSA PRIVATE KEY-----", "[redacted]"},
		{"github-token", "gh" + "p_" + r("A1", 18), "[redacted]"},
		{"github-pat", "github" + "_pat_" + r("a", 22), "[redacted]"},
		{"aws-access-key-id", "AK" + "IA" + r("F", 16), "[redacted]"},
		{"slack-token", "xo" + "xb-" + r("1", 10), "[redacted]"},
		{"api-key-sk", "s" + "k-" + r("f", 20), "[redacted]"},
		{"telegram-bot-token", "12345678" + ":" + r("T", 35), "[redacted]"},
		{"google-api-key", "AI" + "za" + r("G", 35), "[redacted]"},
		{"jwt", "ey" + "J" + r("a", 7) + "." + r("b", 10) + "." + r("c", 10), "[redacted]"},
		{"url-credentials", "https://" + "fakeuser" + ":" + "fakepass" + "@host.example/x", "https://[redacted]@host.example/x"},
		{"url-credentials", "https://" + "fakeuser" + ":" + "fake@pass" + "@host.example/x", "https://[redacted]@host.example/x"},
		{"private-key", "-----BEGIN " + "PGP PRIVATE KEY BLOCK-----\n\nlQfake\n-----END " + "PGP PRIVATE KEY BLOCK-----", "[redacted]"},
	}
}

func secrets(values ...string) []ports.Secret {
	out := make([]ports.Secret, 0, len(values))
	for _, v := range values {
		out = append(out, ports.NewSecret([]byte(v)))
	}
	return out
}

func TestRedact_Patterns(t *testing.T) {
	r := publisher.NewRedactor(nil)
	for _, tc := range fakeTokens() {
		t.Run(tc.name, func(t *testing.T) {
			got := r.Redact("before " + tc.token + " after")
			if want := "before " + tc.want + " after"; got != want {
				t.Errorf("Redact = %q, want %q", got, want)
			}
			if again := r.Redact(got); again != got {
				t.Errorf("Redact not idempotent: %q", again)
			}
			if h := r.NewHits(nil, []byte(tc.token)); !slices.Equal(h.Patterns, []string{tc.name}) || h.Loaded {
				t.Errorf("NewHits = %+v, want only %s", h, tc.name)
			}
		})
	}
	t.Run("unterminated private key keeps no BEGIN line", func(t *testing.T) {
		got := r.Redact("-----BEGIN " + "PRIVATE KEY-----\nbody")
		if got != "[redacted]\nbody" {
			t.Errorf("Redact = %q", got)
		}
	})
}

func TestRedact_LoadedValues(t *testing.T) {
	cases := []struct {
		name   string
		loaded []string
		in     string
		want   string
	}{
		{"value inside a longer word", []string{"test-secret-alpha"}, "xxtest-secret-alphayy", "xx[redacted]yy"},
		{"prefix overlap leaves no fragment", []string{"test-secret-a", "test-secret-abc"}, "k=test-secret-abc;", "k=[redacted];"},
		{"inner overlap leaves no fragment", []string{"xab", "abc-secret"}, "k=xabc-secret;", "k=x[redacted];"},
		{"empty secret ignored", []string{""}, "abc", "abc"},
		{"trailing newline of the loaded value ignored", []string{"test-secret-alpha\n"}, "k=test-secret-alpha;", "k=[redacted];"},
		{"whitespace-only value ignored", []string{" \r\n"}, "a \r\nb", "a \r\nb"},
		{"value inside the marker stays idempotent", []string{"act"}, "act [redacted]", "[redacted] [redacted]"},
		{"values before patterns", []string{"test-secret-beta"}, "https://u" + ":test-secret-beta@h", "https://[redacted]@h"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := publisher.NewRedactor(secrets(tc.loaded...))
			got := r.Redact(tc.in)
			if got != tc.want {
				t.Errorf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if again := r.Redact(got); again != got {
				t.Errorf("Redact not idempotent: %q -> %q", got, again)
			}
		})
	}
}

func TestRedactor_PrintsNoValue(t *testing.T) {
	r := publisher.NewRedactor(secrets("test-secret-print"))
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if got := fmt.Sprintf(verb, r); strings.Contains(got, "test-secret") || got != "[redactor]" {
			t.Errorf("Sprintf(%s) = %q", verb, got)
		}
	}
}

func TestRedactor_NewHits(t *testing.T) {
	tok := fakeTokens()[1].token
	r := publisher.NewRedactor(secrets("test-secret-hit\n", "", "\n"))
	cases := []struct {
		name     string
		old, new string
		want     publisher.Hit
	}{
		{"loaded value only in new", "a", "a test-secret-hit", publisher.Hit{Loaded: true}},
		{"whitespace-only value ignored", "a", "a\n", publisher.Hit{}},
		{"loaded value in both", "test-secret-hit", "x test-secret-hit", publisher.Hit{}},
		{"pattern only in new", "a", "a " + tok, publisher.Hit{Patterns: []string{"github-token"}}},
		{"same token in old and new", tok, "b " + tok, publisher.Hit{}},
		{"binary content scanned", "\x00", "\x00\x01" + tok + "\x00test-secret-hit\xff", publisher.Hit{Loaded: true, Patterns: []string{"github-token"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := r.NewHits([]byte(tc.old), []byte(tc.new))
			if got.Loaded != tc.want.Loaded || !slices.Equal(got.Patterns, tc.want.Patterns) {
				t.Errorf("NewHits = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// fakeKeyHeader is the first line of a private key.
const fakeKeyHeader = "-----BEGIN " + "RSA PRIVATE KEY-----"

// fakeKeyLine is one full line of obviously fake key data.
func fakeKeyLine() string { return strings.Repeat("aB3dE5gH", 8) }

func TestRedact_UnterminatedKey(t *testing.T) {
	const h, text = fakeKeyHeader, "The build failed."
	line := fakeKeyLine()
	// key is header, two full lines and a short last line, joined by sep.
	key := func(sep string) string { return strings.Join([]string{h, line, line, "Zz9x"}, sep) }
	type row struct{ name, in, want string }
	var cases []row
	for _, s := range []struct{ name, sep string }{
		{"LF", "\n"},
		{"CRLF", "\r\n"},
		{"indentation", "\n    "},
		{"quote prefix", "\n> "},
		{"diff prefix", "\n+"},
		{"comment prefix", "\n// "},
		{"JSON-escaped newlines", `\n`},
		{"doubly escaped newlines", `\\n`},
		{"string concatenation", "\\n\" +\n\t\""},
		{"spaces for newlines", " "},
		{"no-break spaces", "\u00a0"},
	} {
		cases = append(cases, row{s.name, key(s.sep) + s.sep + text, "[redacted]" + s.sep + text})
	}
	cases = append(cases, []row{
		{"Proc-Type and DEK-Info", h + "\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,0A1B2C3D\n\n" + line + "\n" + line + "\nZz9x\n" + text, "[redacted]\n" + text},
		{"PGP block", "-----BEGIN " + "PGP PRIVATE KEY BLOCK-----\nVersion: Fake 1.0 (test)\nComment: made by a test\n\n" + line + "\n" + line + "\nZz9x\n" + text, "[redacted]\n" + text},
		{"armor lines with escaped newlines", h + `\nVersion: Fake 1.0\nProc-Type: 4,ENCRYPTED\n\n` + line + `\n` + text, `[redacted]\n` + text},
		{"armor lines without data", h + "\nComment: made by a test\n" + text, "[redacted]\n" + text},
		{"header after an armor name", h + "\nProc-Type: " + h + "\n" + line + "\n" + text, "[redacted][redacted]\n" + text},

		{"data cut inside a line", h + "\n" + line + "\n" + line[:30], "[redacted]"},
		{"data on the header line", h + line + "\n" + text, "[redacted]\n" + text},
		{"padding", h + "\n" + line[:22] + "==\n" + text, "[redacted]\n" + text},
		{"no short last line", h + "\n" + line + "\n" + text, "[redacted]\n" + text},
		{"one short token only", h + "\n" + line + "\nZz9x\nYy8w\n", "[redacted]\nYy8w\n"},
		{"16 characters", h + "\n" + line[:16] + "\n" + text, "[redacted]\n" + text},
		{"15 characters", h + "\n" + line[:15] + "\n" + text, "[redacted]\n" + line[:15] + "\n" + text},
		{"last line of 3 characters", h + "\n" + line + "\nZz9\n" + text, "[redacted]\nZz9\n" + text},
		{"dots after the data", h + "\n" + line + "\n" + line[:20] + "... and more", "[redacted]... and more"},
		{"ellipsis after the data", h + "\n" + line + "\u2026 and more", "[redacted]\u2026 and more"},
		{"cut END line without data", h + "\n-----END RSA PRIV", "[redacted]\n-----END RSA PRIV"},
		{"cut END line after data", h + "\n" + line + "\n-----END RSA PRIV", "[redacted]\n-----END RSA PRIV"},
		{"header in prose", "the line " + h + " starts a key", "the line [redacted] starts a key"},
		{"lower-case path", h + "\n/usr/share/doc/some/long/path\n", "[redacted]\n/usr/share/doc/some/long/path\n"},
		{"long word", h + "\ninternationalization is hard", "[redacted]\ninternationalization is hard"},

		{"two blocks with text between", key("\n") + "\n" + text + "\n" + key("\n") + "\n" + text, "[redacted]\n" + text + "\n[redacted]\n" + text},
		{"unterminated before a complete one", key("\n") + "\n" + text + "\n" + key("\n") + "\n-----END " + "RSA PRIVATE KEY-----\n" + text, "[redacted]\n" + text},
		{"complete before an unterminated one", key("\n") + "\n-----END " + "RSA PRIVATE KEY-----\n" + text + "\n" + key("\n") + "\n" + text, "[redacted]\n" + text + "\n[redacted]\n" + text},
	}...)
	tokens := append(fakeTokens(), struct{ name, token, want string }{"google-api-key with underscore",
		"AI" + "za" + strings.Repeat("G", 16) + "7_" + strings.Repeat("G", 17), "[redacted]"})
	for _, tok := range tokens {
		switch tok.name {
		case "jwt", "telegram-bot-token", "google-api-key with underscore", "url-credentials":
			cases = append(cases, row{tok.name + " after the data", h + "\n" + line + "\n" + tok.token + "\n" + text, "[redacted]\n" + tok.want + "\n" + text},
				row{tok.name + " after the header", h + " " + tok.token + " " + text, "[redacted] " + tok.want + " " + text})
		}
	}
	r := publisher.NewRedactor(nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := r.Redact(tc.in)
			if got != tc.want {
				t.Errorf("Redact(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
			if again := r.Redact(got); again != got {
				t.Errorf("Redact not idempotent: %q -> %q", got, again)
			}
		})
	}
}

func TestRedactor_NewHitsUnterminatedKey(t *testing.T) {
	const h = "x\n" + fakeKeyHeader + "\n"
	line := fakeKeyLine()
	changed := strings.Replace(line, "3", "4", 1)
	hit := []string{"private-key"}
	cases := []struct {
		name, old, new string
		want           []string
	}{
		{"data added", h, h + line + "\n", hit},
		{"line added", h + line + "\n", h + line + "\n" + line + "\n", hit},
		{"data changed", h + line + "\n", h + changed + "\n", hit},
		{"text changed", h + "The build failed.\n", h + "The build passed.\n", nil},
		{"text after the data changed", h + line + "\nThe build failed.\n", h + line + "\nThe build passed.\n", nil},
		{"same header and data", h + line + "\n", "new\n" + h + line + "\nmore\n", nil},
	}
	r := publisher.NewRedactor(nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.NewHits([]byte(tc.old), []byte(tc.new)); !slices.Equal(got.Patterns, tc.want) || got.Loaded {
				t.Errorf("NewHits = %+v, want %v", got, tc.want)
			}
		})
	}
}

// Code that is not linear in the text runs into the test timeout here.
func TestRedact_ManyHeadersWithoutEnd(t *testing.T) {
	const line = fakeKeyHeader + "\n"
	// many is about 1 MiB of unit, an even number of times.
	many := func(unit string) string { return strings.Repeat(unit, 1<<20/len(unit)&^1) }
	const gap = " \t\n\"'`,>|#*+/-" + `\n\r\t`
	for _, tc := range []struct{ name, in, want string }{
		{"headers", many(line), strings.Repeat("[redacted]\n", 1<<20/len(line)&^1)},
		{"proc-type and dashes", fakeKeyHeader + many("Proc-Type:-----"), "[redacted]-----"},
		{"dek-info and dashes", fakeKeyHeader + many("DEK-Info:a-----"), "[redacted]-----"},
		// Each second one is the value of the one before it.
		{"proc-type and space", fakeKeyHeader + many("Proc-Type: "), "[redacted] "},
		{"proc-type only", fakeKeyHeader + many("Proc-Type:"), "[redacted]"},
		{"version and escaped newline", fakeKeyHeader + many(`Version:x\n`), `[redacted]\n`},
		{"version and backslashes", fakeKeyHeader + "Version:" + many(`\`), "[redacted]"},
		{"backslashes", fakeKeyHeader + many(`\`), "[redacted]" + many(`\`)},
		{"gap", fakeKeyHeader + many(gap), "[redacted]" + many(gap)},
		{"token that is not random", fakeKeyHeader + many("a"), "[redacted]" + many("a")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := publisher.NewRedactor(nil)
			if got := r.Redact(tc.in); got != tc.want {
				t.Errorf("Redact returned %d bytes, want %d: %.80q", len(got), len(tc.want), got)
			}
			if h := r.NewHits(nil, []byte(tc.in)); !slices.Equal(h.Patterns, []string{"private-key"}) {
				t.Errorf("NewHits = %+v, want private-key", h)
			}
		})
	}
	in := []byte(many(line))
	if h := publisher.NewRedactor(nil).NewHits(in, in); len(h.Patterns) != 0 {
		t.Errorf("NewHits of unchanged content = %+v, want none", h)
	}
}

// TestSources_HoldNoSecretPattern keeps every test token built at run time.
func TestSources_HoldNoSecretPattern(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob sources: %v", err)
	}
	r := publisher.NewRedactor(nil)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if h := r.NewHits(nil, b); len(h.Patterns) > 0 {
			t.Errorf("%s matches secret patterns %v", f, h.Patterns)
		}
	}
}
