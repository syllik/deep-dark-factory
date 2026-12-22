package file

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

type fakeInfo struct {
	mode fs.FileMode
	sys  any
}

func (f fakeInfo) Name() string       { return "fake" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return f.sys }

func TestCheckInfo(t *testing.T) {
	const uid = 1000
	own := &syscall.Stat_t{Uid: uid}
	tests := []struct {
		name string
		mode fs.FileMode
		sys  any
		want fs.FileMode
		ok   bool
	}{
		{"file", 0o600, own, fileMode, true},
		{"directory", fs.ModeDir | 0o700, own, dirMode, true},
		{"file of another user", 0o600, &syscall.Stat_t{Uid: uid + 1}, fileMode, false},
		{"file of root", 0o600, &syscall.Stat_t{Uid: 0}, fileMode, false},
		{"directory of another user", fs.ModeDir | 0o700, &syscall.Stat_t{Uid: uid + 1}, dirMode, false},
		{"setuid", fs.ModeSetuid | 0o600, own, fileMode, false},
		{"setgid", fs.ModeSetgid | 0o600, own, fileMode, false},
		{"sticky", fs.ModeSticky | 0o600, own, fileMode, false},
		{"setgid directory", fs.ModeDir | fs.ModeSetgid | 0o700, own, dirMode, false},
		{"sticky directory", fs.ModeDir | fs.ModeSticky | 0o700, own, dirMode, false},
		{"directory as file", fs.ModeDir | 0o600, own, fileMode, false},
		{"file as directory", 0o700, own, dirMode, false},
		{"symlink", fs.ModeSymlink | 0o600, own, fileMode, false},
		{"FIFO", fs.ModeNamedPipe | 0o600, own, fileMode, false},
		{"socket", fs.ModeSocket | 0o600, own, fileMode, false},
		{"device", fs.ModeDevice | 0o600, own, fileMode, false},
		{"group bit", 0o640, own, fileMode, false},
		{"no Sys", 0o600, nil, fileMode, false},
		{"Sys by value", 0o600, syscall.Stat_t{Uid: uid}, fileMode, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkInfo(fakeInfo{tt.mode, tt.sys}, tt.want, uid)
			if tt.ok && err != nil {
				t.Errorf("checkInfo = %v, want nil", err)
			}
			if !tt.ok && !errors.Is(err, ErrUnsafe) {
				t.Errorf("checkInfo = %v, want ErrUnsafe", err)
			}
		})
	}
}

func TestRead_RefusesForeignOwner(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("test-secret-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(context.Background(), "token"); err != nil {
		t.Fatalf("Read as the owner: %v", err)
	}
	s.uid++
	got, err := s.Read(context.Background(), "token")
	if !errors.Is(err, ErrUnsafe) || !got.IsEmpty() {
		t.Errorf("Read = %v, %v, want an empty secret and ErrUnsafe", got, err)
	}
}
