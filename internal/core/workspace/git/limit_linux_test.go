package git

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestRunLimited_StopsGitAtTheLimit(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRunner(t.Context(), gitPath, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	in := make([]byte, 64<<20)
	if _, err := r.Run(t.Context(), t.TempDir(), in, "hash-object", "--stdin"); err != nil {
		t.Errorf("Run = %v, want success", err)
	}
	_, err = r.RunLimited(t.Context(), t.TempDir(), 32<<20, in, "hash-object", "--stdin")
	var ce *CommandError
	if !errors.Is(err, ErrMemoryLimit) || !errors.As(err, &ce) {
		t.Errorf("RunLimited = %v (%+v), want ErrMemoryLimit and a CommandError", err, ce)
	}
}

func TestRunLimited_LimitPrecedesStdin(t *testing.T) {
	p := filepath.Join(t.TempDir(), "git")
	script := "#!/bin/sh\ncase \"$*\" in *' version') echo 'git version 2.56.0'; exit 0;; esac\n" +
		"read -r line\necho \"$line\"\nulimit -S -d\nulimit -H -d\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := NewRunner(t.Context(), p, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	out, err := r.RunLimited(t.Context(), t.TempDir(), 96<<20, []byte("patch\n"), "apply")
	if err != nil || string(out) != "patch\n98304\n98304\n" {
		t.Errorf("RunLimited = %q, %v; want the limit of 98304 KiB, soft and hard", out, err)
	}
}

func TestPatchID_LimitsMemory(t *testing.T) {
	dir, sha := t.TempDir(), strings.Repeat("a", 40)
	p := filepath.Join(dir, "git")
	// The end of stdin comes only after the limit is set.
	record := func(name string) string { return "cat >/dev/null; ulimit -H -d >'" + filepath.Join(dir, name) + "'; " }
	script := "#!/bin/sh\ncase \"$*\" in\n*' version') echo 'git version 2.56.0';;\n*' merge-base '*) echo " + sha +
		";;\n*' diff --binary '*) " + record("diff") + "echo diff;;\n*' patch-id '*) " + record("patch-id") + "echo " + sha + " " + sha + ";;\nesac\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := NewRunner(t.Context(), p, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if id, err := r.PatchID(t.Context(), t.TempDir(), sha, strings.Repeat("b", 40)); err != nil || id != sha {
		t.Fatalf("PatchID = %q, %v; want %s", id, err, sha)
	}
	for _, name := range []string{"diff", "patch-id"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != "524288\n" {
			t.Errorf("hard limit of %s = %q, %v; want 524288 KiB", name, got, err)
		}
	}
}

func TestRunLimited_LimitNotSet(t *testing.T) {
	// cat ends only when its stdin does, so a clean exit would show that it
	// was not killed.
	cmd := exec.CommandContext(t.Context(), "/bin/cat")
	var out strings.Builder
	cmd.Stdin, cmd.Stdout = strings.NewReader("patch\n"), &out
	err := runLimited(cmd, func(int) error { return syscall.EPERM })
	var exitErr *exec.ExitError
	if !errors.Is(err, syscall.EPERM) || errors.As(err, &exitErr) {
		t.Errorf("runLimited = %v, want a plain error wrapping EPERM", err)
	}
	if cmd.ProcessState == nil || cmd.ProcessState.Success() || out.Len() != 0 {
		t.Errorf("process state %v, output %q; want killed, waited for, no output", cmd.ProcessState, out.String())
	}
	if err := limitMemory(-1, 1<<20); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("limitMemory of no process = %v, want ESRCH", err)
	}
}
