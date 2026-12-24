package file

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// MaxSize is the largest size of a secret file in bytes, line ending included.
const MaxSize = 64 * 1024

const (
	maxNameLen = 64

	dirMode  = fs.ModeDir | 0o700
	fileMode = fs.FileMode(0o600)
)

var (
	// ErrInvalidName is returned for a name that is not allowed. The error
	// does not show the name: it may be a value pasted into the wrong place.
	ErrInvalidName = errors.New("invalid secret name: want 1 to 64 characters a-z, 0-9, dot, underscore or hyphen, starting with a letter or digit")
	// ErrNotFound is returned when the directory has no file of that name.
	ErrNotFound = errors.New("secret not found")
	// ErrUnsafe is returned for a wrong type, mode or owner.
	ErrUnsafe = errors.New("unsafe file attributes")
	// ErrEmpty is returned for a secret that is empty or only white space.
	// The Redactor skips such a value.
	ErrEmpty = errors.New("secret is empty")
	// ErrTooLarge is returned for a file of more than MaxSize bytes.
	ErrTooLarge = errors.New("secret file is too large")
)

var (
	_ ports.Secrets     = (*Secrets)(nil)
	_ ports.SecretFiles = (*Secrets)(nil)
)

// Secrets reads secrets from one directory. It is safe for concurrent use.
type Secrets struct {
	dir string
	uid uint32
}

// New returns a reader of the secrets in dir, an absolute clean path. It does
// no I/O: every Read checks the directory again.
func New(dir string) (*Secrets, error) {
	if !filepath.IsAbs(dir) || dir != filepath.Clean(dir) {
		return nil, errors.New("secrets directory: the path is not absolute and clean")
	}
	return &Secrets{dir: dir, uid: uint32(os.Geteuid())}, nil
}

// Read returns the secret name without one trailing LF or CRLF.
func (s *Secrets) Read(ctx context.Context, name string) (ports.Secret, error) {
	var b []byte
	err := s.with(ctx, name, func(f *os.File) (err error) {
		b, err = readValue(f)
		return err
	})
	if err != nil {
		return ports.Secret{}, err
	}
	return ports.NewSecret(b), nil
}

// File checks the file of the secret name like Read, but its size instead of
// its content, and returns its absolute path.
func (s *Secrets) File(ctx context.Context, name string) (string, error) {
	if err := s.with(ctx, name, checkSize); err != nil {
		return "", err
	}
	return filepath.Join(s.dir, name), nil
}

// with calls use with the open, checked file of the secret name.
func (s *Secrets) with(ctx context.Context, name string, use func(*os.File) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validName(name) {
		return ErrInvalidName
	}
	root, err := s.openDir()
	if err != nil {
		return fmt.Errorf("secrets directory: %w", err)
	}
	// Close errors are of no use here: both descriptors are read only.
	defer func() { _ = root.Close() }()
	f, err := s.openFile(root, name)
	if err != nil {
		return fmt.Errorf("secret %q: %w", name, err)
	}
	defer func() { _ = f.Close() }()
	if err := use(f); err != nil {
		return fmt.Errorf("secret %q: %w", name, err)
	}
	return nil
}

func validName(name string) bool {
	if name == "" || len(name) > maxNameLen {
		return false
	}
	for i := range len(name) {
		c := name[i]
		switch {
		case 'a' <= c && c <= 'z', '0' <= c && c <= '9':
		case i > 0 && (c == '.' || c == '_' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// openDir opens the directory and checks the one really held: OpenRoot
// follows a symlink.
func (s *Secrets) openDir() (*os.Root, error) {
	before, err := os.Lstat(s.dir)
	if err != nil {
		return nil, withoutPath(err)
	}
	if err := checkInfo(before, dirMode, s.uid); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, withoutPath(err)
	}
	if err := s.checkDir(root, before); err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

func (s *Secrets) checkDir(root *os.Root, before fs.FileInfo) error {
	held, err := root.Stat(".")
	if err != nil {
		return withoutPath(err)
	}
	if err := checkInfo(held, dirMode, s.uid); err != nil {
		return err
	}
	if !os.SameFile(before, held) {
		return errors.New("the directory changed while it was opened")
	}
	return nil
}

// openFile opens name relative to root. The Lstat only gives an early clear
// refusal; the check on the open descriptor decides.
func (s *Secrets) openFile(root *os.Root, name string) (*os.File, error) {
	before, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, withoutPath(err)
	}
	if err := checkInfo(before, fileMode, s.uid); err != nil {
		return nil, err
	}
	// O_NONBLOCK: a FIFO swapped in must not hang the daemon.
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, withoutPath(err)
	}
	if err := s.checkFile(f, before); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (s *Secrets) checkFile(f *os.File, before fs.FileInfo) error {
	held, err := f.Stat()
	if err != nil {
		return withoutPath(err)
	}
	if err := checkInfo(held, fileMode, s.uid); err != nil {
		return err
	}
	// os.Root follows a symlink that stays inside the root.
	if !os.SameFile(before, held) {
		return errors.New("the file changed while it was opened")
	}
	return nil
}

func readValue(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxSize+1))
	if err != nil {
		return nil, withoutPath(err)
	}
	if len(b) > MaxSize {
		return nil, errTooLarge()
	}
	if rest, ok := bytes.CutSuffix(b, []byte("\n")); ok {
		b = bytes.TrimSuffix(rest, []byte("\r"))
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, ErrEmpty
	}
	return b, nil
}

func checkSize(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return withoutPath(err)
	}
	switch size := info.Size(); {
	case size == 0:
		return ErrEmpty
	case size > MaxSize:
		return errTooLarge()
	}
	return nil
}

func errTooLarge() error {
	return fmt.Errorf("%w: the limit is %d bytes", ErrTooLarge, MaxSize)
}

// checkInfo requires exactly the type and mode want, without setuid, setgid
// or sticky, and the owner uid.
func checkInfo(info fs.FileInfo, want fs.FileMode, uid uint32) error {
	mode := info.Mode()
	if mode.Type() != want.Type() {
		return fmt.Errorf("%w: type is %v, want %v", ErrUnsafe, mode.Type(), want.Type())
	}
	if mode != want {
		return fmt.Errorf("%w: mode is %v, want %v", ErrUnsafe, mode, want)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: the owner is unknown", ErrUnsafe)
	}
	if st.Uid != uid {
		return fmt.Errorf("%w: the owner is not the user of this process", ErrUnsafe)
	}
	return nil
}

// withoutPath returns the cause of a *fs.PathError, whose text has the path.
func withoutPath(err error) error {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return pe.Err
	}
	return err
}
