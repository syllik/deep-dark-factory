package file_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/lock/file"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

const (
	envMode = "DDF_LOCK_TEST_MODE"
	envDir  = "DDF_LOCK_TEST_DIR"

	modeTry  = "try"
	modeHold = "hold"
	modeIdle = "idle"

	waitLimit = 30 * time.Second
)

// TestMain runs a helper mode instead of the tests when this binary was
// started by one of them.
func TestMain(m *testing.M) {
	mode := os.Getenv(envMode)
	if mode == "" {
		os.Exit(m.Run())
	}
	if err := runHelper(mode, os.Getenv(envDir)); err != nil {
		fmt.Println("error")
		fmt.Fprintln(os.Stderr, "lock test helper:", err)
		os.Exit(1)
	}
}

func runHelper(mode, dir string) error {
	switch mode {
	case modeTry:
		l, err := file.New(dir)
		if err != nil {
			return err
		}
		_, err = l.TryAcquire(context.Background())
		if errors.Is(err, ports.ErrLocked) {
			fmt.Println("locked")
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Println("acquired")
		return nil
	case modeHold:
		l, err := file.New(dir)
		if err != nil {
			return err
		}
		if _, err := l.TryAcquire(context.Background()); err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		child := exec.Command(exe)
		child.Env = []string{envMode + "=" + modeIdle}
		child.Stdin, child.Stdout = os.Stdin, os.Stdout
		if err := child.Start(); err != nil {
			return err
		}
		fmt.Println("held")
		_, err = io.Copy(io.Discard, os.Stdin)
		return err
	case modeIdle:
		fmt.Println("idle")
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			return err
		}
		fmt.Println("idle done")
		return nil
	}
	return fmt.Errorf("unknown mode %q", mode)
}

type helper struct {
	cmd   *exec.Cmd
	stdin *os.File
	out   *bufio.Reader
}

func startHelper(t *testing.T, mode, dir string) *helper {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Ends every process that waits on this pipe, also when the test fails.
	t.Cleanup(func() { _ = inW.Close() })
	defer inR.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outR.Close() })
	defer outW.Close()
	if err := outR.SetReadDeadline(time.Now().Add(waitLimit)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, exe)
	cmd.Env = []string{envMode + "=" + mode, envDir + "=" + dir}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return &helper{cmd: cmd, stdin: inW, out: bufio.NewReader(outR)}
}

func (h *helper) line(t *testing.T) string {
	t.Helper()
	s, err := h.out.ReadString('\n')
	if err != nil {
		t.Fatalf("read helper output: %v (got %q)", err, s)
	}
	return strings.TrimSuffix(s, "\n")
}

func tryInProcess(t *testing.T, dir string) string {
	t.Helper()
	h := startHelper(t, modeTry, dir)
	got := h.line(t)
	if err := h.cmd.Wait(); err != nil {
		t.Fatalf("try process: %v", err)
	}
	return got
}

func makeDir(t *testing.T, path string, mode os.FileMode) string {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func dataDir(t *testing.T) string {
	t.Helper()
	return makeDir(t, filepath.Join(t.TempDir(), "data"), 0o700)
}

func newLock(t *testing.T, dir string) *file.Lock {
	t.Helper()
	l, err := file.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func acquire(t *testing.T, l *file.Lock) func() error {
	t.Helper()
	release, err := l.TryAcquire(context.Background())
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	return release
}

func wantLocked(t *testing.T, l *file.Lock) {
	t.Helper()
	release, err := l.TryAcquire(context.Background())
	if !errors.Is(err, ports.ErrLocked) {
		t.Fatalf("TryAcquire error = %v, want ErrLocked", err)
	}
	if release != nil {
		t.Fatal("TryAcquire returned a release function with ErrLocked")
	}
}

func TestNew_RefusesPath(t *testing.T) {
	for name, dir := range map[string]string{
		"empty":          "",
		"relative":       "some/data",
		"dot":            ".",
		"trailing slash": "/some/data/",
		"dot dot":        "/some/other/../data",
		"double slash":   "/some//data",
	} {
		t.Run(name, func(t *testing.T) {
			l, err := file.New(dir)
			if err == nil || l != nil {
				t.Fatalf("New = %v, %v, want nil and an error", l, err)
			}
			if strings.Contains(err.Error(), "some") {
				t.Errorf("error has the path: %v", err)
			}
		})
	}
}

func TestTryAcquire_SecondProcessIsLocked(t *testing.T) {
	dir := dataDir(t)
	release := acquire(t, newLock(t, dir))
	if got := tryInProcess(t, dir); got != "locked" {
		t.Errorf("second process while held: %q, want locked", got)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := tryInProcess(t, dir); got != "acquired" {
		t.Errorf("second process after release: %q, want acquired", got)
	}
}

func TestTryAcquire_KilledHolderFreesLock(t *testing.T) {
	dir := dataDir(t)
	h := startHelper(t, modeHold, dir)
	seen := map[string]bool{h.line(t): true, h.line(t): true}
	if !seen["held"] || !seen["idle"] {
		t.Fatalf("holder printed %v, want held and idle", seen)
	}
	l := newLock(t, dir)
	wantLocked(t, l)

	if err := h.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := h.cmd.Wait(); err == nil {
		t.Fatal("the holder ended without an error, want killed")
	}
	release := acquire(t, l)

	// The child of the killed holder was alive all the time.
	if err := h.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if got := h.line(t); got != "idle done" {
		t.Errorf("child of the holder printed %q, want idle done", got)
	}
	if err := release(); err != nil {
		t.Errorf("release: %v", err)
	}
}

func TestTryAcquire_SameProcess(t *testing.T) {
	dir := dataDir(t)
	l := newLock(t, dir)
	release := acquire(t, l)
	wantLocked(t, l)
	wantLocked(t, newLock(t, dir))
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := acquire(t, newLock(t, dir))(); err != nil {
		t.Fatalf("release after a new acquire: %v", err)
	}
}

func TestTryAcquire_DroppedReleaseKeepsLock(t *testing.T) {
	dir := dataDir(t)
	acquire(t, newLock(t, dir))
	runtime.GC()
	runtime.GC()
	wantLocked(t, newLock(t, dir))
}

func TestRelease_Once(t *testing.T) {
	l := newLock(t, dataDir(t))
	first := acquire(t, l)
	if err := first(); err != nil {
		t.Fatalf("first release: %v", err)
	}
	second := acquire(t, l)
	if err := first(); !errors.Is(err, file.ErrReleased) {
		t.Errorf("repeated release = %v, want ErrReleased", err)
	}
	wantLocked(t, l)
	if err := second(); err != nil {
		t.Errorf("release of the second lock: %v", err)
	}
}

func TestTryAcquire_LeavesNoFile(t *testing.T) {
	dir := dataDir(t)
	wantEntries := func(want int) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != want {
			t.Fatalf("directory has %v, want %d entries", entries, want)
		}
	}
	l := newLock(t, dir)
	release := acquire(t, l)
	wantEntries(0)
	if err := release(); err != nil {
		t.Fatal(err)
	}
	wantEntries(0)

	for _, name := range []string{"ddfd.lock", "other"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	release = acquire(t, l)
	if err := release(); err != nil {
		t.Fatal(err)
	}
	wantEntries(2)
}

func TestTryAcquire_RefusesDir(t *testing.T) {
	withMode := func(mode os.FileMode) func(*testing.T, string) {
		return func(t *testing.T, path string) { makeDir(t, path, mode) }
	}
	tests := []struct {
		name  string
		setup func(t *testing.T, path string)
		want  error
	}{
		{"missing", func(*testing.T, string) {}, os.ErrNotExist},
		{"regular file", func(t *testing.T, path string) {
			if err := os.WriteFile(path, nil, 0o700); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"symlink to a good directory", func(t *testing.T, path string) {
			if err := os.Symlink(makeDir(t, path+"-target", 0o700), path); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"mode 0755", withMode(0o755), file.ErrUnsafeDir},
		{"mode 0750", withMode(0o750), file.ErrUnsafeDir},
		{"mode 0500", withMode(0o500), file.ErrUnsafeDir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "ddf-data")
			tt.setup(t, path)
			release, err := newLock(t, path).TryAcquire(context.Background())
			if err == nil || release != nil {
				t.Fatalf("TryAcquire error = %v, release set = %t, want an error only", err, release != nil)
			}
			if errors.Is(err, ports.ErrLocked) {
				t.Errorf("error is ErrLocked: %v", err)
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("error = %v, want %v", err, tt.want)
			}
			if s := err.Error(); strings.Contains(s, root) || strings.Contains(s, "ddf-data") {
				t.Errorf("error has the path: %v", err)
			}
			if tt.name == "missing" {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the missing directory was created: %v", err)
				}
			}
		})
	}
}

func TestTryAcquire_CancelledContext(t *testing.T) {
	l := newLock(t, dataDir(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release, err := l.TryAcquire(ctx)
	if !errors.Is(err, context.Canceled) || release != nil {
		t.Fatalf("TryAcquire error = %v, release set = %t, want context.Canceled only", err, release != nil)
	}
	if err := acquire(t, l)(); err != nil {
		t.Errorf("release: %v", err)
	}
}
