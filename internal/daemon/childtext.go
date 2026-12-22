package daemon

import (
	"fmt"
	"strings"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

// Fixed refusal reasons of a child text. They never carry agent text.
const (
	refusedEmpty   = "empty after sanitizing"
	refusedTooLong = "too long after sanitizing"
	// refusedUnsettled also covers text with a secret that only one of the
	// two orders finds, sanitize first or redact first (publisher.Settle).
	refusedUnsettled = "does not settle after sanitizing"
)

// childSpec cleans s with red: no secret red knows is left and sanitizing
// does not change the text again (spec §8.4). refused is a fixed reason
// without any agent text, empty on success; text over the sanitizer's byte
// cap is refused, not cut.
func childSpec(red publisher.Redactor, s string) (text, refused string) {
	text, ok := red.Settle(s)
	return settled(text, ok)
}

// childLine is childSpec for a one-line title, cut at the line cap. The cap
// applies only to settled text, so it leaves no fragment of a secret.
func childLine(red publisher.Redactor, s string) (line, refused string) {
	text, ok := red.SettleLine(s)
	if text, refused = settled(text, ok); refused != "" {
		return "", refused
	}
	return red.CleanLine(text), ""
}

// settled returns the settled text or the reason it cannot be used.
func settled(text string, ok bool) (usable, refused string) {
	switch {
	case !ok:
		return "", refusedUnsettled
	case len(text) > publisher.MaxSanitizedBytes:
		return "", refusedTooLong
	case strings.TrimSpace(text) == "":
		return "", refusedEmpty
	}
	return text, ""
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
		spec, refused := childSpec(red, c.Spec)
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
