package file

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

var (
	// ErrUnsafeDir is wrapped by TryAcquire when the data directory has
	// another owner or a mode other than 0700.
	ErrUnsafeDir = errors.New("unsafe data directory")

	// ErrNetworkFS is returned by TryAcquire when the data directory is on a
	// network file system.
	ErrNetworkFS = errors.New("data directory is on a network file system, where the instance lock may hold on one machine only")

	// ErrReleased is returned by a release function called again.
	ErrReleased = errors.New("instance lock already released")
)

var _ ports.Lock = (*Lock)(nil)

// Lock is the instance lock on one data directory. It is safe for concurrent
// use.
type Lock struct {
	dir       string
	uid       uint32
	networkFS func(*syscall.Statfs_t) bool
}

// New returns the lock of dataDir, an absolute and clean path. It does no I/O.
func New(dataDir string) (*Lock, error) {
	if !filepath.IsAbs(dataDir) || filepath.Clean(dataDir) != dataDir {
		return nil, errors.New("instance lock: the data directory must be an absolute, clean path")
	}
	return &Lock{dir: dataDir, uid: uint32(os.Geteuid()), networkFS: networkFS}, nil
}

// TryAcquire implements ports.Lock. Only a lock held by someone else gives
// ports.ErrLocked. The release function works once; later calls return
// ErrReleased.
func (l *Lock) TryAcquire(ctx context.Context) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The descriptor stays an int: an os.File is closed by the garbage
	// collector when the caller drops the release function, and the lock
	// would be lost silently.
	fd, err := openDir(l.dir)
	if err != nil {
		return nil, fmt.Errorf("open data directory: %w", err)
	}
	if err := l.lock(fd); err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	return releaser(fd), nil
}

// lock checks the directory held by fd and takes the lock on it.
func (l *Lock) lock(fd int) error {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat data directory: %w", err)
	}
	if st.Uid != l.uid {
		return fmt.Errorf("%w: it does not belong to the daemon user", ErrUnsafeDir)
	}
	if mode := uint32(st.Mode) & 0o7777; mode != 0o700 {
		return fmt.Errorf("%w: mode %04o, want 0700", ErrUnsafeDir, mode)
	}

	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(fd, &fs); err != nil {
		return fmt.Errorf("find the file system of the data directory: %w", err)
	}
	if l.networkFS(&fs) {
		return ErrNetworkFS
	}

	err := flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ports.ErrLocked
	}
	if err != nil {
		return fmt.Errorf("lock data directory: %w", err)
	}
	return nil
}

func releaser(fd int) func() error {
	var mu sync.Mutex
	released := false
	return func() error {
		mu.Lock()
		defer mu.Unlock()
		if released {
			// The number may belong to another file by now.
			return ErrReleased
		}
		released = true

		// The explicit unlock frees the lock even if a child that is just
		// being forked still holds a copy of the descriptor.
		var errs []error
		if err := flock(fd, syscall.LOCK_UN); err != nil {
			errs = append(errs, fmt.Errorf("unlock data directory: %w", err))
		}
		// Not repeated on EINTR: the descriptor may be closed already.
		if err := syscall.Close(fd); err != nil {
			errs = append(errs, fmt.Errorf("close data directory: %w", err))
		}
		return errors.Join(errs...)
	}
}

func openDir(dir string) (int, error) {
	for {
		fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}

func flock(fd, how int) error {
	for {
		if err := syscall.Flock(fd, how); err != syscall.EINTR {
			return err
		}
	}
}
