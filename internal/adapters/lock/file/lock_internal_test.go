package file

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

func newTestLock(t *testing.T) *Lock {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func wantRefused(t *testing.T, l *Lock, want error) {
	t.Helper()
	release, err := l.TryAcquire(context.Background())
	if !errors.Is(err, want) || errors.Is(err, ports.ErrLocked) || release != nil {
		t.Fatalf("TryAcquire error = %v, release set = %t, want only %v", err, release != nil, want)
	}
}

func TestTryAcquire_RefusesForeignOwner(t *testing.T) {
	l := newTestLock(t)
	l.uid++
	wantRefused(t, l, ErrUnsafeDir)
}

func TestTryAcquire_RefusesNetworkFS(t *testing.T) {
	l := newTestLock(t)
	l.networkFS = func(*syscall.Statfs_t) bool { return true }
	wantRefused(t, l, ErrNetworkFS)
}
