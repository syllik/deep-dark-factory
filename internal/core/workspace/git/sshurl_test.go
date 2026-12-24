package git_test

import (
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
)

func TestParseSSHURL_Accepts(t *testing.T) {
	for raw, want := range map[string]git.SSHURL{
		"ssh://git@example.invalid/srv/r.git":      {User: "git", Host: "example.invalid", Path: "/srv/r.git"},
		"ssh://git@example.invalid:22/r":           {User: "git", Host: "example.invalid", Port: 22, Path: "/r"},
		"ssh://git@192.0.2.1:65535/r":              {User: "git", Host: "192.0.2.1", Port: 65535, Path: "/r"},
		"ssh://_u.a-b_1@H-1.Example/a_b/c+d-e/f.g": {User: "_u.a-b_1", Host: "H-1.Example", Path: "/a_b/c+d-e/f.g"},
		"ssh://0@h/...":                            {User: "0", Host: "h", Path: "/..."},
	} {
		got, err := git.ParseSSHURL(raw)
		if err != nil || got != want {
			t.Errorf("ParseSSHURL(%q) = %+v, %v; want %+v", raw, got, err, want)
		}
	}
}

func TestParseSSHURL_Refuses(t *testing.T) {
	for _, tc := range []struct{ name, raw, part string }{
		{"empty", "", "scheme"},
		{"upper-case scheme", "SSH://u@h/r", "scheme"},
		{"scp form", "u@h:r", "scheme"},
		{"git+ssh", "git+ssh://u@h/r", "scheme"},
		{"one slash", "ssh:/u@h/r", "scheme"},
		{"no user", "ssh://h/r", "user"},
		{"empty user", "ssh://@h/r", "user"},
		{"option as host without a user", "ssh://-oProxyCommand=x/r", "user"},
		{"user with a leading hyphen", "ssh://-x@h/r", "user"},
		{"user with a leading dot", "ssh://.x@h/r", "user"},
		{"password", "ssh://u:test-secret-p@h/r", "user"},
		{"percent-encoded user", "ssh://%2Dx@h/r", "user"},
		{"empty host", "ssh://u@/r", "host"},
		{"host with a leading hyphen", "ssh://u@-h/r", "host"},
		{"host with a trailing hyphen", "ssh://u@h-/r", "host"},
		{"host with a trailing dot", "ssh://u@h./r", "host"},
		{"percent-encoded hyphen", "ssh://u@%2Dh/r", "host"},
		{"two user signs", "ssh://u@v@h/r", "host"},
		{"host with an underscore", "ssh://u@h_a/r", "host"},
		{"IPv6 literal", "ssh://u@[::1]/r", "host"},
		{"port 0", "ssh://u@h:0/r", "port"},
		{"empty port", "ssh://u@h:/r", "port"},
		{"port above the range", "ssh://u@h:65536/r", "port"},
		{"huge port", "ssh://u@h:99999999999999999999/r", "port"},
		{"port with a leading zero", "ssh://u@h:022/r", "port"},
		{"signed port", "ssh://u@h:+22/r", "port"},
		{"port that is no number", "ssh://u@h:ssh/r", "port"},
		{"no path", "ssh://u@h", "path"},
		{"root path", "ssh://u@h/", "path"},
		{"empty segment", "ssh://u@h/a//r", "path"},
		{"leading empty segment", "ssh://u@h//r", "path"},
		{"trailing slash", "ssh://u@h/r/", "path"},
		{"home of a user", "ssh://u@h/~u/r", "path"},
		{"dot segment", "ssh://u@h/./r", "path"},
		{"dot-dot segment", "ssh://u@h/a/../r", "path"},
		{"segment with a leading hyphen", "ssh://u@h/-r", "path"},
		{"query", "ssh://u@h/r?x", "path"},
		{"fragment", "ssh://u@h/r#x", "path"},
		{"percent-encoded path", "ssh://u@h/%72", "path"},
		{"quote", "ssh://u@h/r'x", "path"},
		{"space", "ssh://u@h/r x", "path"},
		{"line feed", "ssh://u@h/r\n", "path"},
		{"NUL", "ssh://u@h/r\x00", "path"},
		{"non-ASCII", "ssh://u@h/\u00e4", "path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := git.ParseSSHURL(tc.raw)
			if err == nil || got != (git.SSHURL{}) {
				t.Fatalf("ParseSSHURL = %+v, %v; want an error", got, err)
			}
			if !strings.Contains(err.Error(), tc.part) {
				t.Errorf("error %q does not name the %s", err, tc.part)
			}
			if tc.raw != "" && strings.Contains(err.Error(), tc.raw) || strings.Contains(err.Error(), "test-secret") {
				t.Errorf("error %q shows the URL", err)
			}
		})
	}
}
