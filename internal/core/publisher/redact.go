package publisher

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

const (
	redactedMark = "[redacted]"
	redactorMark = "[redactor]"
)

// secretPattern is one entry of the redaction pattern table (spec §8.4).
type secretPattern struct {
	name string
	re   *regexp.Regexp
	// repl is the replacement template; it keeps the non-secret parts of the
	// match.
	repl string
}

// privateKeyName names the pattern of privateKeyBlocks, which comes before the
// table of secretPatterns.
const privateKeyName = "private-key"

// secretPatterns returns the fixed pattern table without the private keys. It
// is built per call so the package holds no mutable state.
func secretPatterns() []secretPattern {
	p := func(name, expr string) secretPattern {
		return secretPattern{name: name, re: regexp.MustCompile(expr), repl: redactedMark}
	}
	url := p("url-credentials", `\b([A-Za-z][A-Za-z0-9+.-]*://)[^\s/@:]+:[^\s/]*@`)
	url.repl = "${1}" + redactedMark + "@"
	return []secretPattern{
		p("github-token", `\bgh[pousr]_[A-Za-z0-9]{36,}\b`),
		p("github-pat", `\bgithub_pat_[A-Za-z0-9_]{22,}\b`),
		p("aws-access-key-id", `\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		p("slack-token", `\bxox[abposr]-[A-Za-z0-9-]{10,}`),
		p("api-key-sk", `\bsk-[A-Za-z0-9_-]{20,}`),
		p("telegram-bot-token", `\b[0-9]{8,10}:[A-Za-z0-9_-]{35}`),
		p("google-api-key", `\bAIza[0-9A-Za-z_-]{35}`),
		p("jwt", `\beyJ[A-Za-z0-9_-]{7,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
		url,
	}
}

// privateKeyBlocks returns the byte ranges of the private keys in text, in
// order. A key runs from its header to the first END line behind it. Without
// one it is the header, then armor lines, then key data, each if present. The
// data is read as tokens and not as lines, so it is the same when the newlines
// have become spaces. The time is linear in text.
//
// Known limits without an END line: fewer than 16 characters of data stay, and
// so does a last line of 1 to 3 characters or one that looks like a word; one
// ordinary short token with a digit behind the data is lost, and so is an
// identifier of 16 or more characters with a digit or an inner capital directly
// behind the header. Data behind line numbers, in lines shorter than 16
// characters or without its header is not found. In one-line text a Version:,
// Comment:, Hash:, Charset: or MessageID: line runs to the end of the text, so
// CleanLine withholds a field with one behind a cut key as a whole. An armor
// value that ends inside another secret, for example at a backslash in the
// password of a URL, leaves the rest of that secret.
func privateKeyBlocks(text []byte) [][2]int {
	header := regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	end := regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	var out [][2]int
	mayEnd := true // false once a search has found no END line
	for pos := 0; ; {
		h := header.FindIndex(text[pos:])
		if h == nil {
			return out
		}
		start, stop := pos+h[0], pos+h[1]
		var m []int
		if mayEnd {
			m = end.FindIndex(text[stop:])
			mayEnd = m != nil
		}
		if m != nil {
			stop += m[1]
		} else {
			stop = skipKeyData(text, skipArmor(text, stop))
		}
		out = append(out, [2]int{start, stop})
		pos = stop
	}
}

// skipArmor returns the end of the armor lines at pos, each after a gap.
func skipArmor(text []byte, pos int) int {
	for {
		p := skipGap(text, pos)
		if n := prefixLen(text[p:], "Proc-Type:", "DEK-Info:"); n > 0 {
			p += n
			p += len(text[p:]) - len(bytes.TrimLeftFunc(text[p:], unicode.IsSpace))
			// Dashes can start the next header, which must stay whole. To read
			// behind the stop would make the time quadratic.
			for p < len(text) && !bytes.HasPrefix(text[p:], []byte("-----")) {
				r, size := utf8.DecodeRune(text[p:])
				if r == '\\' || unicode.IsSpace(r) {
					break
				}
				p += size
			}
			pos = p
			continue
		}
		n := prefixLen(text[p:], "Version:", "Comment:", "Hash:", "Charset:", "MessageID:")
		if n == 0 {
			return pos
		}
		for p += n; p < len(text) && text[p] != '\n' && text[p] != '\r'; p++ {
			if n, escape := backslashes(text[p:], "nr"); escape {
				break
			} else if n > 0 {
				p += n - 1
			}
		}
		pos = p
	}
}

// skipKeyData returns the end of the key data at pos: base-64 tokens, each
// after a gap, the first and all but the last of at least 16 characters.
func skipKeyData(text []byte, pos int) int {
	const full, short = 16, 4
	for first := true; ; first = false {
		p := skipGap(text, pos)
		n := keyToken(text[p:])
		if n < short || (first && n < full) {
			return pos
		}
		pos = p + n
		if n < full {
			return pos
		}
	}
}

// skipGap returns the end of what may stand between two parts of a key at pos:
// whitespace, escaped newlines and tabs, quotes and quoting, diff or comment
// prefixes.
func skipGap(text []byte, pos int) int {
	for pos < len(text) {
		n, escape := backslashes(text[pos:], "nrt\r\n")
		if escape {
			pos += n + 1
			continue
		}
		r, size := utf8.DecodeRune(text[pos:])
		if !unicode.IsSpace(r) && !strings.ContainsRune("\"'`,>|#*+/-", r) {
			break
		}
		pos += size
	}
	return pos
}

// keyToken returns the length of the base-64 token at the start of b, or 0
// when it does not look random or does not end at a delimiter. The delimiter
// keeps the first part of a JWT, a bot token or a URL with credentials for its
// own pattern.
func keyToken(b []byte) int {
	n, random := 0, false
	for ; n < len(b); n++ {
		c := b[n]
		digit, upper := '0' <= c && c <= '9', 'A' <= c && c <= 'Z'
		if !digit && !upper && (c < 'a' || c > 'z') && c != '+' && c != '/' {
			break
		}
		random = random || digit || (upper && n > 0 && 'a' <= b[n-1] && b[n-1] <= 'z')
	}
	for i := 0; i < 2 && n < len(b) && b[n] == '='; i++ {
		n++
		random = true
	}
	if !random || !endsToken(b[n:]) {
		return 0
	}
	return n
}

// endsToken reports whether a key-data token may end before rest.
func endsToken(rest []byte) bool {
	r, size := utf8.DecodeRune(rest)
	switch {
	case size == 0, unicode.IsSpace(r), strings.ContainsRune("\\\"'`,;<>|)]}*\u2026", r):
		return true
	case strings.ContainsRune(".:!?", r):
		next, size := utf8.DecodeRune(rest[size:])
		return size == 0 || next == '.' || unicode.IsSpace(next)
	}
	return bytes.HasPrefix(rest, []byte("-----"))
}

// backslashes returns the number of backslashes at the start of b and whether
// one of chars follows them, which makes them an escape.
func backslashes(b []byte, chars string) (n int, escape bool) {
	for n < len(b) && b[n] == '\\' {
		n++
	}
	return n, n > 0 && n < len(b) && strings.IndexByte(chars, b[n]) >= 0
}

// prefixLen returns the length of the prefix that b starts with, or 0.
func prefixLen(b []byte, prefixes ...string) int {
	for _, p := range prefixes {
		if bytes.HasPrefix(b, []byte(p)) {
			return len(p)
		}
	}
	return 0
}

// redactKeys replaces every private key of s with [redacted].
func redactKeys(s string) string {
	var out strings.Builder
	pos := 0
	for _, b := range privateKeyBlocks([]byte(s)) {
		out.WriteString(s[pos:b[0]])
		out.WriteString(redactedMark)
		pos = b[1]
	}
	out.WriteString(s[pos:])
	return out.String()
}

// Redactor removes secrets from text: the exact values loaded into a run's
// container and the matches of the pattern table (spec §8.4). It prints as
// [redactor], never as a value.
type Redactor struct {
	values []ports.Secret
}

// NewRedactor returns a Redactor for the loaded secrets. Each value is held
// without leading and trailing whitespace, so the trailing newline of a
// credential file never hides a match; a value that is then empty is skipped.
func NewRedactor(loaded []ports.Secret) Redactor {
	var values []ports.Secret
	for _, s := range loaded {
		if v := bytes.TrimSpace(s.Bytes()); len(v) > 0 {
			values = append(values, ports.NewSecret(v))
		}
	}
	return Redactor{values: values}
}

// String returns the fixed marker [redactor].
func (r Redactor) String() string { return redactorMark }

// GoString returns the fixed marker [redactor].
func (r Redactor) GoString() string { return redactorMark }

// Format writes the fixed marker [redactor] for every verb and flag.
func (r Redactor) Format(f fmt.State, _ rune) {
	// A write error cannot be reported from Format.
	_, _ = io.WriteString(f, redactorMark)
}

// loaded returns the loaded values, longest first, so a value that overlaps
// another leaves no fragment.
func (r Redactor) loaded() []string {
	out := make([]string, 0, len(r.values))
	for _, s := range r.values {
		out = append(out, string(s.Bytes()))
	}
	slices.SortStableFunc(out, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b))
	})
	return out
}

// Redact replaces every occurrence of a loaded value, then every pattern
// match, with [redacted]; url-credentials keeps the scheme and host. Values
// are replaced one at a time, longest first, and only between existing
// [redacted] markers, so overlapping values leave no fragment and Redact is
// idempotent.
func (r Redactor) Redact(s string) string {
	for _, v := range r.loaded() {
		parts := strings.Split(s, redactedMark)
		for i, p := range parts {
			parts[i] = strings.ReplaceAll(p, v, redactedMark)
		}
		s = strings.Join(parts, redactedMark)
	}
	s = redactKeys(s)
	for _, p := range secretPatterns() {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// Hit reports which secrets a new blob adds compared with an old one. It never
// carries the matched text.
type Hit struct {
	// Loaded is true when some loaded value occurs in new and not in old.
	Loaded bool
	// Patterns lists, sorted and unique, the names of patterns with a match in
	// new that does not occur in old.
	Patterns []string
}

// NewHits compares old and new contents, which may be binary.
func (r Redactor) NewHits(old, new []byte) Hit {
	var h Hit
	for _, v := range r.loaded() {
		if bytes.Contains(new, []byte(v)) && !bytes.Contains(old, []byte(v)) {
			h.Loaded = true
			break
		}
	}
	for _, b := range privateKeyBlocks(new) {
		if !bytes.Contains(old, new[b[0]:b[1]]) {
			h.Patterns = append(h.Patterns, privateKeyName)
			break
		}
	}
	for _, p := range secretPatterns() {
		for _, m := range p.re.FindAll(new, -1) {
			if !bytes.Contains(old, m) {
				h.Patterns = append(h.Patterns, p.name)
				break
			}
		}
	}
	slices.Sort(h.Patterns)
	h.Patterns = slices.Compact(h.Patterns)
	return h
}
