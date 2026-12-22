package daemon

import (
	"fmt"
	"strings"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

// childTextRounds bounds the sanitize and redact rounds of settleText.
const childTextRounds = 4

// Fixed refusal reasons of settleText. They never carry agent text.
const (
	refusedEmpty     = "empty after sanitizing"
	refusedTooLong   = "too long after sanitizing"
	refusedUnsettled = "does not settle after sanitizing"
)

// settleText redacts s with red, then sanitizes and redacts it until neither
// changes it (spec §8.4). One pass is not enough: a redaction can make text
// the sanitizer changes again, such as [redacted]@host from a URL with
// credentials. refused is a fixed reason without any agent text, empty on
// success; text the sanitizer would cut is refused, not cut.
func settleText(red publisher.Redactor, s string, sanitize func(string) string) (text, refused string) {
	s = red.Redact(s)
	for range childTextRounds {
		out := sanitize(s)
		switch {
		case out == publisher.Withheld:
			return "", refusedUnsettled
		case len(out) > publisher.MaxSanitizedBytes:
			// Only text Sanitize cut is longer than its cap.
			return "", refusedTooLong
		case out == s && strings.TrimSpace(s) == "":
			return "", refusedEmpty
		case out == s:
			return s, ""
		}
		s = red.Redact(out)
	}
	return "", refusedUnsettled
}

// childLine is settleText for a one-line title. The line cap applies only to
// text that is already settled: on raw text it could join a secret split by
// a zero-width character and cut it in one step, leaving a fragment that no
// redaction matches.
func childLine(red publisher.Redactor, s string) (line, refused string) {
	text, refused := settleText(red, s, publisher.Sanitize)
	if refused != "" {
		return "", refused
	}
	return settleText(red, strings.Join(strings.Fields(text), " "), publisher.SanitizeLine)
}

// childPlans returns the redacted, sanitized plan of the raw Planner
// children, all or nothing: the first unusable title or spec returns no plan
// and a reason with the child's 1-based index and the field, never its text.
func childPlans(red publisher.Redactor, raw []model.ChildPlan) (plans []model.ChildPlan, refused string) {
	for i, c := range raw {
		title, refused := childLine(red, c.Title)
		if refused != "" {
			return nil, fmt.Sprintf("decompose: child %d title %s", i+1, refused)
		}
		spec, refused := settleText(red, c.Spec, publisher.Sanitize)
		if refused != "" {
			return nil, fmt.Sprintf("decompose: child %d spec %s", i+1, refused)
		}
		plans = append(plans, model.ChildPlan{Title: title, Spec: spec})
	}
	return plans, ""
}

// childBody is the forge body of a child: its stored spec and a line with
// the parent's title, which is human text and so is cleaned here without the
// loaded values. It runs again on every tick until the child has a key, so it
// never fails: an unusable title leaves the line out.
func childBody(spec, parentTitle string) string {
	line, refused := childLine(publisher.NewRedactor(nil), parentTitle)
	if refused != "" {
		return spec
	}
	return spec + "\n\nParent: " + line
}
