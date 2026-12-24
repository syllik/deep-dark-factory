package file_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/adapters/secrets/file"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

const (
	secretName = "provider-token"
	value      = "test-secret-value"
)

// makeDir creates path with exactly mode; the cleanup makes it removable.
func makeDir(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	chmod(t, path, mode)
	t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
}

func chmod(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, content string, mode fs.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	chmod(t, path, mode)
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// secretsDir returns a new empty 0700 directory.
func secretsDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "secrets")
	makeDir(t, dir, 0o700)
	return dir
}

func newSecrets(t *testing.T, dir string) *file.Secrets {
	t.Helper()
	s, err := file.New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func read(t *testing.T, dir, name string) (ports.Secret, error) {
	t.Helper()
	return newSecrets(t, dir).Read(context.Background(), name)
}

func wantValue(t *testing.T, s ports.Secret, err error, want string) {
	t.Helper()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !bytes.Equal(s.Bytes(), []byte(want)) {
		t.Fatalf("Read returned %d bytes that differ from the wanted %d", len(s.Bytes()), len(want))
	}
}

// wantRefusal asserts an error wrapping target (nil accepts any), an empty
// secret, and a text without the dummy value and without dir.
func wantRefusal(t *testing.T, s ports.Secret, err, target error, dir string) {
	t.Helper()
	if err == nil {
		t.Fatal("Read succeeded, want an error")
	}
	if target != nil && !errors.Is(err, target) {
		t.Errorf("error = %v, want %v", err, target)
	}
	if !s.IsEmpty() {
		t.Error("the secret returned with the error is not empty")
	}
	for _, text := range []string{fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err)} {
		if strings.Contains(text, value) {
			t.Error("the error text holds the value")
		}
		if strings.Contains(text, dir) {
			t.Errorf("the error text holds the directory path: %s", text)
		}
	}
}

func TestNew_RefusesPath(t *testing.T) {
	for _, dir := range []string{"", ".", "secrets", "./secrets", "/var/../secrets", "/var/secrets/", "/var//secrets"} {
		if s, err := file.New(dir); err == nil || s != nil {
			t.Errorf("New(%q) = %v, %v, want nil and an error", dir, s, err)
		}
	}
}

func TestRead_ReturnsValue(t *testing.T) {
	full := strings.Repeat("a", file.MaxSize)
	tests := []struct{ name, content, want string }{
		{"no line ending", value, value},
		{"LF", value + "\n", value},
		{"CRLF", value + "\r\n", value},
		{"two LF keep one", value + "\n\n", value + "\n"},
		{"two CRLF keep one", value + "\r\n\r\n", value + "\r\n"},
		{"lone CR kept", value + "\r", value + "\r"},
		{"outer spaces kept", " " + value + " \n", " " + value + " "},
		{"inner line breaks kept", "test-secret-begin\nAAAA\nBBBB\ntest-secret-end\n", "test-secret-begin\nAAAA\nBBBB\ntest-secret-end"},
		{"exactly MaxSize", full, full},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := secretsDir(t)
			writeFile(t, filepath.Join(dir, secretName), tt.content, 0o600)
			s, err := read(t, dir, secretName)
			wantValue(t, s, err, tt.want)
		})
	}
}

func TestRead_AcceptsName(t *testing.T) {
	dir := secretsDir(t)
	for _, name := range []string{"a", "0", "a.b_c-d", "9..", strings.Repeat("a", 64)} {
		writeFile(t, filepath.Join(dir, name), value, 0o600)
		s, err := read(t, dir, name)
		wantValue(t, s, err, value)
	}
}

func TestRead_RefusesName(t *testing.T) {
	dir := secretsDir(t)
	writeFile(t, filepath.Join(dir, "x"), value, 0o600)
	names := []string{
		"", ".", "..", ".hidden", "_name", "-name", "agent/x", "../x", "./x", "x/", filepath.Join(dir, "x"),
		`agent\x`, "nam\x00e", "name\n", "na\tme", "name\x7f", "na me", " leading", "n\u00e4me", "nam\xffe",
		"Token", "tokeN", strings.Repeat("a", 65), "Test-secret-pasted",
	}
	for _, name := range names {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			s, err := read(t, dir, name)
			wantRefusal(t, s, err, file.ErrInvalidName, dir)
			if err == nil || len(name) < 3 {
				return
			}
			quoted := strings.Trim(fmt.Sprintf("%q", name), `"`)
			if text := err.Error(); strings.Contains(text, name) || strings.Contains(text, quoted) {
				t.Errorf("the error text echoes the name: %s", text)
			}
		})
	}
}

func TestRead_RefusesFileMode(t *testing.T) {
	for _, mode := range []fs.FileMode{0o000, 0o400, 0o640, 0o604, 0o644, 0o700} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			dir := secretsDir(t)
			writeFile(t, filepath.Join(dir, secretName), value, mode)
			s, err := read(t, dir, secretName)
			wantRefusal(t, s, err, file.ErrUnsafe, dir)
		})
	}
}

func TestRead_RefusesDirMode(t *testing.T) {
	for _, mode := range []fs.FileMode{0o500, 0o750, 0o755, 0o770} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			dir := secretsDir(t)
			writeFile(t, filepath.Join(dir, secretName), value, 0o600)
			chmod(t, dir, mode)
			s, err := read(t, dir, secretName)
			wantRefusal(t, s, err, file.ErrUnsafe, dir)
		})
	}
}

func TestRead_RefusesFileType(t *testing.T) {
	tests := []struct {
		name string
		make func(t *testing.T, dir, path string)
	}{
		{"symlink inside", func(t *testing.T, dir, path string) {
			writeFile(t, filepath.Join(dir, "good"), value, 0o600)
			symlink(t, "good", path)
		}},
		{"symlink outside", func(t *testing.T, dir, path string) {
			good := filepath.Join(filepath.Dir(dir), "good")
			writeFile(t, good, value, 0o600)
			symlink(t, good, path)
		}},
		{"dangling symlink", func(t *testing.T, _, path string) { symlink(t, "missing", path) }},
		{"subdirectory", func(t *testing.T, _, path string) { makeDir(t, path, 0o700) }},
		{"FIFO", func(t *testing.T, _, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			chmod(t, path, 0o600)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := secretsDir(t)
			tt.make(t, dir, filepath.Join(dir, secretName))
			s, err := read(t, dir, secretName)
			wantRefusal(t, s, err, file.ErrUnsafe, dir)
		})
	}
}

func TestRead_RefusesDirSymlink(t *testing.T) {
	good := secretsDir(t)
	writeFile(t, filepath.Join(good, secretName), value, 0o600)
	link := filepath.Join(filepath.Dir(good), "link")
	symlink(t, good, link)
	s, err := read(t, link, secretName)
	wantRefusal(t, s, err, file.ErrUnsafe, filepath.Dir(good))
}

func TestRead_RefusesDirThatIsFile(t *testing.T) {
	path := filepath.Join(secretsDir(t), "plain")
	writeFile(t, path, value, 0o700)
	s, err := read(t, path, secretName)
	wantRefusal(t, s, err, file.ErrUnsafe, path)
}

func TestRead_AllowsParentSymlink(t *testing.T) {
	good := secretsDir(t)
	writeFile(t, filepath.Join(good, secretName), value, 0o600)
	link := filepath.Join(t.TempDir(), "link")
	symlink(t, filepath.Dir(good), link)
	s, err := read(t, filepath.Join(link, filepath.Base(good)), secretName)
	wantValue(t, s, err, value)
}

func TestRead_Missing(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		dir := secretsDir(t)
		s, err := read(t, dir, secretName)
		wantRefusal(t, s, err, file.ErrNotFound, dir)
		if err != nil && !strings.Contains(err.Error(), `"`+secretName+`"`) {
			t.Errorf("the error text lacks the quoted name: %v", err)
		}
	})
	t.Run("directory", func(t *testing.T) {
		dir := filepath.Join(secretsDir(t), "missing")
		s, err := read(t, dir, secretName)
		wantRefusal(t, s, err, fs.ErrNotExist, dir)
		if errors.Is(err, file.ErrNotFound) {
			t.Errorf("a missing directory is ErrNotFound: %v", err)
		}
	})
}

func TestRead_RefusesContent(t *testing.T) {
	tests := []struct {
		name, content string
		want          error
	}{
		{"zero bytes", "", file.ErrEmpty},
		{"only LF", "\n", file.ErrEmpty},
		{"only CRLF", "\r\n", file.ErrEmpty},
		{"only white space", " \t\r\n \n", file.ErrEmpty},
		{"MaxSize+1", value + strings.Repeat("a", file.MaxSize+1-len(value)), file.ErrTooLarge},
		{"MaxSize and LF", value + strings.Repeat("a", file.MaxSize-len(value)) + "\n", file.ErrTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := secretsDir(t)
			writeFile(t, filepath.Join(dir, secretName), tt.content, 0o600)
			s, err := read(t, dir, secretName)
			wantRefusal(t, s, err, tt.want, dir)
		})
	}
}

func TestRead_SeesReplacedFile(t *testing.T) {
	dir := secretsDir(t)
	path := filepath.Join(dir, secretName)
	writeFile(t, path, value, 0o600)
	r := newSecrets(t, dir)
	s, err := r.Read(context.Background(), secretName)
	wantValue(t, s, err, value)

	writeFile(t, path+".new", "test-secret-renewed\n", 0o600)
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	s, err = r.Read(context.Background(), secretName)
	wantValue(t, s, err, "test-secret-renewed")
}

func TestRead_CancelledContext(t *testing.T) {
	dir := secretsDir(t)
	writeFile(t, filepath.Join(dir, secretName), value, 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s, err := newSecrets(t, dir).Read(ctx, secretName)
	wantRefusal(t, s, err, context.Canceled, dir)
}

// Every refusal test checks its error text in wantRefusal too; this one
// lists the refusals of a file that has content in one place.
func TestRead_ErrorsHoldNoValueOrPath(t *testing.T) {
	tests := []struct {
		name    string
		content string
		file    fs.FileMode
		dir     fs.FileMode
		read    string
	}{
		{"pasted value as name", value, 0o600, 0o700, value + "/X"},
		{"file mode 0000", value, 0o000, 0o700, secretName},
		{"file mode 0400", value, 0o400, 0o700, secretName},
		{"file mode 0640", value, 0o640, 0o700, secretName},
		{"file mode 0604", value, 0o604, 0o700, secretName},
		{"file mode 0644", value, 0o644, 0o700, secretName},
		{"file mode 0700", value, 0o700, 0o700, secretName},
		{"directory mode 0500", value, 0o600, 0o500, secretName},
		{"directory mode 0750", value, 0o600, 0o750, secretName},
		{"directory mode 0755", value, 0o600, 0o755, secretName},
		{"directory mode 0770", value, 0o600, 0o770, secretName},
		{"too large", strings.Repeat(value, file.MaxSize/len(value)+1), 0o600, 0o700, secretName},
		{"other file missing", value, 0o600, 0o700, "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := secretsDir(t)
			writeFile(t, filepath.Join(dir, secretName), tt.content, tt.file)
			chmod(t, dir, tt.dir)
			s, err := read(t, dir, tt.read)
			wantRefusal(t, s, err, nil, dir)
		})
	}
	for _, target := range []string{"inside", "outside"} {
		t.Run("symlink "+target, func(t *testing.T) {
			dir := secretsDir(t)
			good := filepath.Join(dir, "good")
			if target == "outside" {
				good = filepath.Join(filepath.Dir(dir), "good")
			}
			writeFile(t, good, value, 0o600)
			symlink(t, good, filepath.Join(dir, secretName))
			s, err := read(t, dir, secretName)
			wantRefusal(t, s, err, nil, filepath.Dir(dir))
		})
	}
}

func TestFile_ReturnsPath(t *testing.T) {
	dir := secretsDir(t)
	want := filepath.Join(dir, secretName)
	for _, content := range []string{value, strings.Repeat("a", file.MaxSize)} {
		writeFile(t, want, content, 0o600)
		if got, err := newSecrets(t, dir).File(context.Background(), secretName); err != nil || got != want {
			t.Errorf("File = %q, %v; want %q", got, err, want)
		}
	}
}

func TestFile_Refuses(t *testing.T) {
	for _, tt := range []struct {
		name   string
		secret string
		want   error
		make   func(t *testing.T, dir, path string)
	}{
		{"missing file", secretName, file.ErrNotFound, func(*testing.T, string, string) {}},
		{"mode 0644", secretName, file.ErrUnsafe, func(t *testing.T, _, path string) { writeFile(t, path, value, 0o644) }},
		{"mode 0640", secretName, file.ErrUnsafe, func(t *testing.T, _, path string) { writeFile(t, path, value, 0o640) }},
		{"mode 0400", secretName, file.ErrUnsafe, func(t *testing.T, _, path string) { writeFile(t, path, value, 0o400) }},
		{"symlink", secretName, file.ErrUnsafe, func(t *testing.T, dir, path string) {
			writeFile(t, filepath.Join(dir, "good"), value, 0o600)
			symlink(t, "good", path)
		}},
		{"directory", secretName, file.ErrUnsafe, func(t *testing.T, _, path string) { makeDir(t, path, 0o700) }},
		{"FIFO", secretName, file.ErrUnsafe, func(t *testing.T, _, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"empty file", secretName, file.ErrEmpty, func(t *testing.T, _, path string) { writeFile(t, path, "", 0o600) }},
		{"too large", secretName, file.ErrTooLarge, func(t *testing.T, _, path string) {
			writeFile(t, path, strings.Repeat("a", file.MaxSize+1), 0o600)
		}},
		{"directory mode 0755", secretName, file.ErrUnsafe, func(t *testing.T, dir, path string) {
			writeFile(t, path, value, 0o600)
			chmod(t, dir, 0o755)
		}},
		{"bad name", "../" + secretName, file.ErrInvalidName, func(*testing.T, string, string) {}},
		{"name of 65 characters", strings.Repeat("a", 65), file.ErrInvalidName, func(*testing.T, string, string) {}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := secretsDir(t)
			tt.make(t, dir, filepath.Join(dir, secretName))
			got, err := newSecrets(t, dir).File(context.Background(), tt.secret)
			if got != "" {
				t.Errorf("File returned %q with an error", got)
			}
			wantRefusal(t, ports.Secret{}, err, tt.want, dir)
		})
	}
	t.Run("cancelled context", func(t *testing.T) {
		dir := secretsDir(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := newSecrets(t, dir).File(ctx, secretName)
		wantRefusal(t, ports.Secret{}, err, context.Canceled, dir)
	})
}
