// Package sshserver runs the sshd of the system on the loopback interface for
// tests of ssh:// remotes. It serves only git-upload-pack and
// git-receive-pack, with its own host key and one client key, and can inject
// connection faults. Nothing outside tests may import it.
package sshserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
)

// Server is one running server; it stops when the test ends.
type Server struct {
	// Key and KnownHosts are the files a client needs, both with mode 0600.
	Key        string
	KnownHosts string

	dir      string
	user     string
	port     int
	listener net.Listener

	mu    sync.Mutex
	conns []*connection
}

type connection struct {
	done chan struct{}
	stop func()
}

// Fault is a way to lose the connection of a push.
type Fault string

// Fault values.
const (
	// FaultBeforeWrite ends the session before a ref changes.
	FaultBeforeWrite Fault = "before-write"
	// FaultAfterWrite ends the session after the refs changed.
	FaultAfterWrite Fault = "after-write"
	// FaultAfterWriteGone is FaultAfterWrite, and the server refuses every
	// later connection.
	FaultAfterWriteGone Fault = "after-write-gone"
)

// Start starts a server. It fails the test without sshd or ssh-keygen and
// skips it only for root, whose sshd needs a system directory.
func Start(t testing.TB) *Server {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("sshd of root needs a system directory")
	}
	sshd := lookup(t, "sshd", "/usr/sbin/sshd")
	gitBin := lookup(t, "git", "")
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{dir: t.TempDir(), user: u.Username}
	s.Key = NewKey(t, filepath.Join(s.dir, "client"))
	hostKey := NewKey(t, filepath.Join(s.dir, "host"))
	s.KnownHosts = filepath.Join(s.dir, "known_hosts")
	force := filepath.Join(s.dir, "force")
	write(t, force, `#!/bin/sh
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
[ -e '`+s.marker("hang")+`' ] && exec cat >/dev/null
[ -e '`+s.marker("hang-push")+`' ] && [ "${SSH_ORIGINAL_COMMAND%% *}" = git-receive-pack ] && exec cat >/dev/null
case "$SSH_ORIGINAL_COMMAND" in
"git-upload-pack '"*|"git-receive-pack '"*) eval "exec '`+gitBin+`' ${SSH_ORIGINAL_COMMAND#git-}" ;;
esac
exit 1
`, 0o700)
	conf := filepath.Join(s.dir, "sshd_config")
	write(t, conf, "HostKey "+hostKey+"\nAuthorizedKeysFile "+s.Key+".pub\nStrictModes no\n"+
		"AuthenticationMethods publickey\nPubkeyAuthentication yes\nPasswordAuthentication no\n"+
		"KbdInteractiveAuthentication no\nAcceptEnv GIT_PROTOCOL\nPidFile none\nForceCommand "+force+"\n", 0o600)
	log, err := os.Create(filepath.Join(s.dir, "sshd.log"))
	if err != nil {
		t.Fatal(err)
	}
	s.listener, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.port = s.listener.Addr().(*net.TCPAddr).Port
	s.PinHostKey(t, hostKey)

	accepting := make(chan struct{})
	go func() {
		defer close(accepting)
		for {
			c, err := s.listener.Accept()
			if err != nil {
				return
			}
			if err := s.serve(c.(*net.TCPConn), sshd, conf, log); err != nil {
				_, _ = fmt.Fprintln(log, "test server:", err) // the client sees the closed connection
			}
		}
	}()
	t.Cleanup(func() {
		_ = s.listener.Close() // only ends Accept
		<-accepting
		for _, c := range s.connections() {
			c.stop()
			<-c.done
		}
		_ = log.Close() // a log for failed tests only
		if b, err := os.ReadFile(log.Name()); t.Failed() && err == nil {
			t.Logf("sshd log:\n%s", b)
		}
	})
	return s
}

// serve hands c to an sshd process of its own.
func (s *Server) serve(c *net.TCPConn, sshd, conf string, log *os.File) error {
	defer func() { _ = c.Close() }() // sshd has a copy
	if _, err := os.Stat(s.marker("refuse")); err == nil {
		return nil
	}
	f, err := c.File()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	ctx, stop := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, sshd, "-i", "-e", "-f", conf)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = f, f, log
	if err := cmd.Start(); err != nil {
		stop()
		return err
	}
	conn := &connection{done: make(chan struct{}), stop: stop}
	s.mu.Lock()
	s.conns = append(s.conns, conn)
	s.mu.Unlock()
	go func() {
		defer close(conn.done)
		defer stop()
		_ = cmd.Wait() // the exit code of a session says nothing here
	}()
	return nil
}

func (s *Server) connections() []*connection {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*connection(nil), s.conns...)
}

// Connections returns how many connections reached sshd so far.
func (s *Server) Connections() int { return len(s.connections()) }

// WaitIdle fails the test when a connection is still open after 10 s.
func (s *Server) WaitIdle(t testing.TB) {
	t.Helper()
	late := time.After(10 * time.Second)
	for i, c := range s.connections() {
		select {
		case <-c.done:
		case <-late:
			t.Fatalf("connection %d is still open", i)
		}
	}
}

// URL is the ssh URL of the repository at the absolute path.
func (s *Server) URL(path string) string {
	return "ssh://" + s.user + "@127.0.0.1:" + strconv.Itoa(s.port) + path
}

// SSH is the client side: the ssh of the system with the files of s.
func (s *Server) SSH(t testing.TB) git.SSH {
	t.Helper()
	return git.SSH{
		Path:         Client(t),
		Files:        func(context.Context) (string, string, error) { return s.Key, s.KnownHosts, nil },
		Timeout:      time.Minute,
		CloneTimeout: time.Minute,
	}
}

// PinHostKey writes KnownHosts with the public half of key as the only key.
func (s *Server) PinHostKey(t testing.TB, key string) {
	t.Helper()
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	write(t, s.KnownHosts, fmt.Sprintf("[127.0.0.1]:%d %s", s.port, pub), 0o600)
}

// SetHang makes every later session accept its command and never answer.
func (s *Server) SetHang(t testing.TB, on bool) { s.mark(t, "hang", on) }

// HangPush is SetHang for pushes only.
func (s *Server) HangPush(t testing.TB, on bool) { s.mark(t, "hang-push", on) }

// SetRefuse makes the server close every later connection at once.
func (s *Server) SetRefuse(t testing.TB, on bool) { s.mark(t, "refuse", on) }

// Break installs f as a hook of the bare repository repo.
func (s *Server) Break(t testing.TB, repo string, f Fault) {
	t.Helper()
	hooks := filepath.Join(repo, "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	const end = "kill -9 $PPID\nexit 1\n"
	switch f {
	case FaultBeforeWrite:
		write(t, filepath.Join(hooks, "pre-receive"), "#!/bin/sh\n"+end, 0o700)
	case FaultAfterWrite:
		write(t, filepath.Join(hooks, "reference-transaction"), "#!/bin/sh\n[ \"$1\" = committed ] || exit 0\n"+end, 0o700)
	case FaultAfterWriteGone:
		write(t, filepath.Join(hooks, "reference-transaction"),
			"#!/bin/sh\n[ \"$1\" = committed ] || exit 0\n: >'"+s.marker("refuse")+"'\n"+end, 0o700)
	default:
		t.Fatalf("unknown fault %q", f)
	}
}

func (s *Server) marker(name string) string { return filepath.Join(s.dir, name) }

func (s *Server) mark(t testing.TB, name string, on bool) {
	t.Helper()
	if on {
		write(t, s.marker(name), "", 0o600)
		return
	}
	if err := os.Remove(s.marker(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// Silent listens and never answers. It returns the port and a channel that
// is closed when the first client has closed its connection.
func Silent(t testing.TB) (int, <-chan struct{}) {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() }) // only ends Accept
	closed := make(chan struct{})
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, c) // any end is the end of the client
		_ = c.Close()
		close(closed)
	}()
	return l.Addr().(*net.TCPAddr).Port, closed
}

// NewKey makes an Ed25519 key pair without a passphrase at path and
// path.pub, and returns path.
func NewKey(t testing.TB, path string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), lookup(t, "ssh-keygen", ""), "-q", "-t", "ed25519", "-N", "", "-C", "", "-f", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	return path
}

// Client is the absolute path of the ssh of the system.
func Client(t testing.TB) string {
	t.Helper()
	return lookup(t, "ssh", "")
}

func lookup(t testing.TB, name, fallback string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil && fallback != "" {
		p, err = exec.LookPath(fallback)
	}
	if err == nil {
		p, err = filepath.Abs(p)
	}
	if err != nil {
		t.Fatalf("%s not found: %v", name, err)
	}
	return p
}

func write(t testing.TB, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
