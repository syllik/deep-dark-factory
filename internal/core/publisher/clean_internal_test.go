package publisher

import (
	"reflect"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

func TestFix_RoundsUsedUp(t *testing.T) {
	grow := func(s string) (string, bool) { return s + "x", true }
	if got, ok := NewRedactor(nil).fix("a", grow); ok || got != "" {
		t.Errorf("fix = %q, %v; want no text and false", got, ok)
	}
}

// atValue and atEnd are obviously fake loaded values. The sanitizer drops the
// at sign of atValue always, and that of atEnd only before a letter or digit.
const (
	atValue = "Pw!" + "@Zq7xP2"
	atEnd   = "Pw9!" + "@"
)

func loadedRedactor(values ...string) Redactor {
	var all []ports.Secret
	for _, v := range values {
		all = append(all, ports.NewSecret([]byte(v)))
	}
	return NewRedactor(all)
}

func TestRedactPath(t *testing.T) {
	const exact = "deploy/@org/a  `b`\u200b\u200e\ufe0f.yaml"
	r := loadedRedactor(atValue, atEnd)
	for _, tc := range []struct{ name, in, want string }{
		{"split by a zero-width space before the at sign", "deploy/Pw!\u200b@Zq7xP2.yaml", "deploy/[redacted].yaml"},
		{"split by a direction mark before the at sign", "deploy/Pw!\u200e@Zq7xP2.yaml", "deploy/[redacted].yaml"},
		{"split and rewritten because of the next letter", "deploy/Pw\u200b9!" + "@host.yaml", Withheld},
		{"no secret: byte for byte", exact, exact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactPath(r, tc.in); got != tc.want {
				t.Errorf("redactPath(%+q) = %+q, want %+q", tc.in, got, tc.want)
			}
		})
	}
}

func TestNameHits(t *testing.T) {
	const (
		split    = "src/Pw!\u200b@Zq7xP2.txt"
		splitEnd = "src/Pw\u200b9!" + "@host.txt"
		stripped = "src/Pw!Zq7xP2.txt"
	)
	token := "src/gh" + "p_" + strings.Repeat("X7", 9) + "\u200b" + strings.Repeat("X7", 9) + ".txt"
	for _, tc := range []struct {
		name     string
		c        policy.ChangedPath
		loaded   bool
		patterns []string
	}{
		{"added with the split value", policy.ChangedPath{Status: policy.ChangeStatusAdded, Path: split}, true, nil},
		{"added with a split value that is rewritten in its context", policy.ChangedPath{Status: policy.ChangeStatusAdded, Path: splitEnd}, true, nil},
		{"rename from a harmless name", policy.ChangedPath{Status: policy.ChangeStatusRenamed, OldPath: "src/a.txt", Path: split}, true, nil},
		{"rename from the value without its at sign", policy.ChangedPath{Status: policy.ChangeStatusRenamed, OldPath: stripped, Path: split}, true, nil},
		{"added with a split token", policy.ChangedPath{Status: policy.ChangeStatusAdded, Path: token}, false, []string{"github-token"}},
		{"rename that keeps the split value", policy.ChangedPath{Status: policy.ChangeStatusRenamed, OldPath: "old/" + split, Path: split}, false, nil},
		{"modified", policy.ChangedPath{Status: policy.ChangeStatusModified, Path: split}, false, nil},
		{"deleted", policy.ChangedPath{Status: policy.ChangeStatusDeleted, Path: split}, false, nil},
		{"added with hidden characters only", policy.ChangedPath{Status: policy.ChangeStatusAdded, Path: "src/a\u200bb\u200e\ufe0f.txt"}, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loaded := false
			var patterns []string
			for _, h := range nameHits(loadedRedactor(atValue, atEnd), tc.c) {
				loaded = loaded || h.Loaded
				if len(h.Patterns) > 0 {
					patterns = h.Patterns
				}
			}
			if loaded != tc.loaded || !reflect.DeepEqual(patterns, tc.patterns) {
				t.Errorf("loaded %v patterns %q, want %v and %q", loaded, patterns, tc.loaded, tc.patterns)
			}
		})
	}
}
