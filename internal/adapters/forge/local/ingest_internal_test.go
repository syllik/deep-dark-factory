package local

import (
	"os"
	"strings"
	"testing"
)

func TestSourceFileKind(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   taskKind
		reason string
	}{
		{"a.task.md", kindTask, ""},
		{"a.request.md", kindRequest, ""},
		{"a\nb.task.md", kindTask, ""},
		{"a\uFFFD.task.md", kindTask, ""},
		{`a\b.task.md`, "", ReasonBadName},
		{`a\b.request.md`, "", ReasonBadName},
		{"a/b.task.md", "", ReasonBadName},
		{".a.task.md", "", ReasonBadName},
		{"a\xff.task.md", "", ReasonBadName},
		{"a.md", "", ReasonUnknownSuffix},
		{`a\b.md`, "", ReasonUnknownSuffix},
		{".task.md", "", ReasonUnknownSuffix},
	} {
		kind, reason := sourceFileKind(tc.name)
		if kind != tc.kind || reason != tc.reason {
			t.Errorf("sourceFileKind(%q) = %q, %q; want %q, %q", tc.name, kind, reason, tc.kind, tc.reason)
		}
	}
}

func TestCreateRecord_RefusedUsesNoNumber(t *testing.T) {
	f := &Forge{root: t.TempDir()}
	_, err := f.createRecord(taskRecord{
		Kind:       string(kindTask),
		Title:      "T",
		State:      string(stateOpen),
		Labels:     []string{},
		CreatedBy:  string(actorLocalOperator),
		SourceFile: `a\b.task.md`,
		Digest:     strings.Repeat("0", 64),
		Comments:   []comment{},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid source file") {
		t.Errorf("err = %v, want an invalid source file", err)
	}
	entries, err := os.ReadDir(f.root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("storage directory not empty: %v", entries)
	}
}
