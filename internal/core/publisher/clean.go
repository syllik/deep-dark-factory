package publisher

import (
	"strings"
	"unicode/utf8"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// settleRounds bounds the sanitize and redact rounds of fix.
const settleRounds = 4

// view is a normal form of agent text without any length cap; false when the
// text does not settle.
type view func(string) (string, bool)

// textView is Sanitize without its cap.
func textView(s string) (string, bool) {
	return sanitizeText(s, sanitizeRounds)
}

// lineView is textView on one line: every whitespace run becomes one space.
func lineView(s string) (string, bool) {
	out, ok := textView(s)
	return strings.Join(strings.Fields(out), " "), ok
}

// Settle cleans agent text for a multi-line field: the result holds no secret
// r knows and neither Sanitize's rules nor Redact change it again. It has no
// length cap. false, with empty text, means that the text does not settle or
// that sanitizing and redacting it in a different order gives another result,
// so it may hold a part of a secret (fail closed).
func (r Redactor) Settle(s string) (string, bool) {
	return r.settle(s, textView)
}

// SettleLine is Settle for a one-line field: every whitespace run becomes one
// space.
func (r Redactor) SettleLine(s string) (string, bool) {
	return r.settle(s, lineView)
}

// Clean is Settle capped like Sanitize; text that does not settle becomes
// Withheld. Without loaded values and pattern matches it equals Sanitize.
func (r Redactor) Clean(s string) string {
	text, ok := r.Settle(s)
	if !ok {
		return Withheld
	}
	return r.Redact(capBytes(text))
}

// CleanLine is SettleLine capped like SanitizeLine; text that does not settle
// becomes Withheld. Without loaded values and pattern matches it equals
// SanitizeLine.
func (r Redactor) CleanLine(s string) string {
	line, ok := r.SettleLine(s)
	if !ok {
		return Withheld
	}
	// The cap applies only to settled text, so it cannot cut a secret. It can
	// end a longer word where a pattern then matches, hence the last Redact.
	return r.Redact(capLine(line))
}

// settle cleans s in both orders. a is sanitized first, so it has no secret
// that appears only after sanitizing (a value split by a zero-width
// character). b is redacted first, so it has no secret that sanitizing alters
// (a value the rules rewrite in its context). Only text on which both orders
// agree is free of both kinds. In particular, a pattern that matches only the
// head of a split secret in the raw text leaves its tail in b but not in a.
// Anything else is refused (fail closed).
func (r Redactor) settle(s string, v view) (string, bool) {
	sanitized, ok := v(s)
	if !ok {
		return "", false
	}
	r = r.withForms(v)
	a, ok := r.fix(r.Redact(sanitized), v)
	if !ok {
		return "", false
	}
	b, ok := r.fix(r.Redact(s), v)
	if !ok || a != b {
		return "", false
	}
	return a, true
}

// withForms returns r with the view of each loaded value added, so a value
// the view changes (CRLF, a newline, an at sign, a comment marker) is also
// found in text that already has that form. A value whose view does not
// settle or is blank adds none.
func (r Redactor) withForms(v view) Redactor {
	all := make([]ports.Secret, 0, 2*len(r.values))
	all = append(all, r.values...)
	for _, s := range r.values {
		if form, ok := v(string(s.Bytes())); ok {
			all = append(all, ports.NewSecret([]byte(form)))
		}
	}
	return NewRedactor(all)
}

// fix repeats v and Redact until v no longer changes s. One pass is not
// enough: a redaction can make text the sanitizer changes again, such as
// [redacted]@host from a URL with credentials. false when settleRounds rounds
// are used up or v does not settle. s must be redacted already.
func (r Redactor) fix(s string, v view) (string, bool) {
	for range settleRounds {
		out, ok := v(s)
		if !ok {
			return "", false
		}
		if out == s {
			return s, true
		}
		s = r.Redact(out)
	}
	return "", false
}

// redactPath returns the path p for an outcome field. A path without a secret,
// raw and as DDF shows it, stays byte for byte, because approved hard-stop
// entries are compared with it; any other path is cleaned to one line.
func redactPath(r Redactor, p string) string {
	if r.Redact(p) != p {
		return r.CleanLine(p)
	}
	// lineView too: a caller that shows the path on one line collapses its
	// whitespace, which can complete a loaded value that holds a space.
	for _, v := range []view{textView, lineView} {
		if out, ok := v(p); !ok || r.Redact(out) != out {
			return r.CleanLine(p)
		}
	}
	return p
}

// redactAll applies redactPath to each path.
func redactAll(r Redactor, in []string) []string {
	out := make([]string, 0, len(in))
	for _, p := range in {
		out = append(out, redactPath(r, p))
	}
	return out
}

// capLine cuts a line to MaxLineRunes and trims the cut end.
func capLine(line string) string {
	if utf8.RuneCountInString(line) <= MaxLineRunes {
		return line
	}
	return strings.TrimSpace(string([]rune(line)[:MaxLineRunes]))
}
