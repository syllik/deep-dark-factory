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

// joinedView only removes control and hidden characters (dropHidden), which
// joins a value they split. It always settles.
func joinedView(s string) (string, bool) {
	return dropHidden(s), true
}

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
// that the three orders of sanitizing and redacting it do not give the same
// result, so it may hold a part of a secret (fail closed). For the limit of
// this check see settle.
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

// settle cleans s in three orders and accepts it only when all three settle and
// agree (fail closed):
//   - a, sanitize first: finds a value split by something the rules remove, such
//     as a CI-skip directive;
//   - b, redact first: finds a secret the rules alter, or one whose pattern
//     stops matching when a hidden character before it is removed;
//   - c, join first (dropHidden, then Redact): finds a secret split by a control
//     or hidden character that the rules would, while joining it, also rewrite
//     because of the text next to it, such as a final at sign before a letter.
//
// The accepted text is the output of all three orders, so an occurrence that
// Redact finds whole in the raw text, in the joined text or in the sanitized
// text is not in it. Nothing more is claimed. An occurrence that is whole at
// none of these points stays uncovered:
//   - one split by something other than a control or hidden character (a CI-skip
//     directive, a closing keyword, whitespace) that the rules also rewrite
//     because of the text next to it, for example the value Pw9!@ in
//     Pw[skip ci]9!@host;
//   - a pattern-shaped token that is not a loaded value, is split, and is glued
//     to a preceding word character by the join;
//   - a secret split by whitespace or by another character outside hiddenRune,
//     or encoded or visibly altered.
func (r Redactor) settle(s string, v view) (string, bool) {
	sanitized, ok := v(s)
	if !ok {
		return "", false
	}
	// fix needs text redacted with all forms, so all three use this redactor.
	r = r.withForms(v)
	a, ok := r.fix(r.Redact(sanitized), v)
	if !ok {
		return "", false
	}
	for _, in := range []string{s, dropHidden(s)} {
		if out, ok := r.fix(r.Redact(in), v); !ok || out != a {
			return "", false
		}
	}
	return a, true
}

// withForms returns r with two forms of each loaded value added: the value
// without control and hidden characters, and its view. So a value that
// dropHidden or the view changes (CRLF, a hidden character, a newline, an at
// sign, a comment marker) is also found in text that already has that form. A
// value whose view does not settle adds no view, and a blank form adds nothing.
func (r Redactor) withForms(v view) Redactor {
	all := make([]ports.Secret, 0, 3*len(r.values))
	all = append(all, r.values...)
	for _, s := range r.values {
		value := string(s.Bytes())
		all = append(all, ports.NewSecret([]byte(dropHidden(value))))
		if form, ok := v(value); ok {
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
// raw and in every view, stays byte for byte, hidden characters included,
// because approved hard-stop entries are compared with it; any other path is
// cleaned to one line. The views are only searched, never returned.
func redactPath(r Redactor, p string) string {
	if r.Redact(p) != p {
		return r.CleanLine(p)
	}
	// lineView too: a caller that shows the path on one line collapses its
	// whitespace, which can complete a loaded value that holds a space.
	for _, v := range []view{joinedView, textView, lineView} {
		if out, ok := v(p); !ok || r.withForms(v).Redact(out) != out {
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
