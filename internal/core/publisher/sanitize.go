package publisher

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxSanitizedBytes caps Sanitize's output before the truncation line.
	MaxSanitizedBytes = 16384
	// MaxLineRunes caps SanitizeLine's output.
	MaxLineRunes = 120
	// Withheld replaces agent text that does not reach a fixed point.
	Withheld = "[agent text withheld]"

	sanitizeRounds = 8
	truncatedLine  = "\n[truncated]"
)

// sanitizeRules holds the compiled patterns of Sanitize rules b and c. ws
// includes \p{Z} so that collapsing whitespace in SanitizeLine cannot join a
// keyword the rules did not already see.
type sanitizeRules struct {
	closing *regexp.Regexp
	ciSkip  *regexp.Regexp
}

func newSanitizeRules() sanitizeRules {
	const ws = `[\s\p{Z}]`
	ref := `(?P<ref>#[0-9]+|[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+#[0-9]+|(?i:GH)-[0-9]+|(?i:https?)://[^\s\p{Z}]*/(?:issues|pull)/[0-9]+)`
	return sanitizeRules{
		closing: regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\b` + ws + `*:?` + ws + `*` + ref),
		ciSkip: regexp.MustCompile(`(?i)\[` + ws + `*(?:skip[\s\p{Z}_-]*ci|ci[\s\p{Z}_-]*skip|no[\s\p{Z}_-]*ci|skip[\s\p{Z}_-]*actions|actions[\s\p{Z}_-]*skip|skip[\s\p{Z}_-]*checks)` + ws + `*\]` +
			`|skip-checks` + ws + `*:` + ws + `*true|\*\*\*NO_CI\*\*\*`),
	}
}

// Sanitize makes agent-written text safe for the change's sanitized section:
// it removes control and hidden characters (hiddenRune), closing keywords
// before a task reference (the reference stays), CI-skip directives and the
// '@' of mentions, and escapes HTML comment markers. The rules repeat until the
// text stops changing; text that does not settle within the round limit becomes
// Withheld (fail closed). The result is capped at MaxSanitizedBytes.
func Sanitize(s string) string {
	return sanitize(s, sanitizeRounds)
}

func sanitize(s string, rounds int) string {
	out, ok := sanitizeText(s, rounds)
	if !ok {
		return Withheld
	}
	return capBytes(out)
}

// sanitizeText returns the uncapped fixed point of the rules on s, or false
// when s does not settle within rounds.
func sanitizeText(s string, rounds int) (string, bool) {
	rules := newSanitizeRules()
	for range rounds {
		next := rules.once(s)
		if next == s {
			return s, true
		}
		s = next
	}
	return "", false
}

func (r sanitizeRules) once(s string) string {
	s = dropHidden(s)
	s = r.closing.ReplaceAllString(s, "${ref}")
	s = r.ciSkip.ReplaceAllString(s, "")
	s = stripMentions(s)
	return strings.NewReplacer("<!--", "&lt;!--", "-->", "--&gt;").Replace(s)
}

// dropHidden makes s valid UTF-8 with LF line ends and removes control
// characters, except LF and tab, and hidden characters. It is idempotent.
func dropHidden(s string) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s)
	return strings.Map(func(c rune) rune {
		if (unicode.IsControl(c) && c != '\n' && c != '\t') || hiddenRune(c) {
			return -1
		}
		return c
	}, s)
}

// hiddenRune reports characters that can split or hide a keyword or a secret:
// format characters, other default-ignorable characters and variation
// selectors, as the Unicode tables class them.
//
// Accepted damage: only DDF's copy of agent text changes, never file content
// or raw paths. An emoji style selector (U+FE0F) is lost, so the symbol may
// show in text style; emoji joined by ZWJ fall apart; subdivision flags built
// from tag characters become a plain black flag. Soft hyphens are lost.
// Right-to-left text loses its direction marks, so mixed text may display in
// another order, and Persian and Indic text loses ZWNJ and ZWJ. Ideographic
// and Mongolian variants show the base form. The few visible format characters
// (Arabic number signs U+0600 to U+0605, U+06DD, U+070F and similar, Egyptian
// hieroglyph controls) are dropped too. There are no exceptions: each one would
// be a separator that can hide a split.
//
// Outside the rule on purpose: whitespace, including no-break and thin spaces
// and the line and paragraph separators U+2028 and U+2029, because it separates
// words and lines and removing it would join them (SanitizeLine turns it into
// one space); and a few blank symbols that Unicode does not class as ignorable:
// U+2800 (blank Braille cell), U+1D159 (null notehead) and U+16FE4 (Khitan
// filler). A value split by one of these is not found.
func hiddenRune(c rune) bool {
	return unicode.In(c, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// stripMentions drops the '@' of a mention: an '@' followed by an ASCII letter
// or digit, at the start or after a rune that cannot precede a mention. An
// '@' inside an e-mail address stays. A backtick gives no exemption: it may
// close a code span right before the '@' (fail closed).
func stripMentions(s string) string {
	var b strings.Builder
	prev := rune(-1)
	for i, c := range s {
		if c == '@' && i+1 < len(s) && isASCIIAlnum(s[i+1]) && mentionMayFollow(prev) {
			prev = c
			continue
		}
		b.WriteRune(c)
		prev = c
	}
	return b.String()
}

func mentionMayFollow(prev rune) bool {
	if prev < 0 {
		return true
	}
	return prev >= utf8.RuneSelf || !isASCIIAlnum(byte(prev)) && !strings.ContainsRune("_.-/@", prev)
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// capBytes cuts s to MaxSanitizedBytes at a rune boundary and appends the
// truncation line; text already capped this way is returned unchanged, so
// Sanitize stays idempotent.
func capBytes(s string) string {
	if len(s) <= MaxSanitizedBytes {
		return s
	}
	if strings.HasSuffix(s, truncatedLine) && len(s)-len(truncatedLine) <= MaxSanitizedBytes {
		return s
	}
	cut := MaxSanitizedBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncatedLine
}

// SanitizeLine sanitizes s for a single line (titles, path names): Sanitize,
// then every whitespace run becomes one space, trimmed, capped at
// MaxLineRunes.
func SanitizeLine(s string) string {
	return capLine(strings.Join(strings.Fields(Sanitize(s)), " "))
}
