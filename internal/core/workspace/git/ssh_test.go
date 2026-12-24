package git_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
	"github.com/syllik/deep-dark-factory/test/sshserver"
)

// sshOptions are the options of docs/adapters/forge-local.md#ssh-credential
// that do not name a file.
var sshOptions = []string{
	"BatchMode=yes", "StrictHostKeyChecking=yes", "GlobalKnownHostsFile=/dev/null", "UpdateHostKeys=no",
	"VerifyHostKeyDNS=no", "CheckHostIP=no", "IdentitiesOnly=yes", "IdentityAgent=none",
	"PreferredAuthentications=publickey", "ProxyCommand=none", "PermitLocalCommand=no", "ControlMaster=no",
	"ControlPath=none", "ClearAllForwardings=yes", "ForwardAgent=no", "ForwardX11=no", "ConnectTimeout=20",
	"ConnectionAttempts=1", "ServerAliveInterval=15", "ServerAliveCountMax=3", "LogLevel=ERROR",
}

// sshFixture is a bare repository with one commit behind an sshd, and a
// runner that can reach it.
type sshFixture struct {
	srv  *sshserver.Server
	r    *git.Runner
	src  string
	bare string
	url  string
}

func newSSHFixture(t *testing.T) *sshFixture {
	t.Helper()
	srv := sshserver.Start(t)
	r, _ := newRunner(t)
	src := newSourceRepo(t, r)
	bare := cleanClone(t, r, src)
	fx := &sshFixture{srv: srv, src: src, bare: bare, url: srv.URL(bare)}
	fx.r = withSSH(t, r, srv.SSH(t))
	return fx
}

func withSSH(t *testing.T, r *git.Runner, s git.SSH) *git.Runner {
	t.Helper()
	out, err := r.WithSSH(t.Context(), s)
	if err != nil {
		t.Fatalf("WithSSH: %v", err)
	}
	return out
}

func (fx *sshFixture) clone(t *testing.T) string {
	t.Helper()
	return cleanClone(t, fx.r, fx.url)
}

func TestSSH_CloneFetchPush(t *testing.T) {
	fx := newSSHFixture(t)
	dir := fx.clone(t)
	if got, want := heads(t, fx.r, dir), heads(t, fx.r, fx.bare); got != want {
		t.Fatalf("clone heads = %q, want %q", got, want)
	}
	old := gitOut(t, fx.r, dir, nil, "rev-parse", "refs/heads/main")
	next := commitFile(t, fx.r, fx.src, "next", "next\n")
	gitOut(t, fx.r, fx.src, nil, "push", "-q", fx.bare, "HEAD:refs/heads/main")
	if err := fx.r.Fetch(t.Context(), dir); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got := gitOut(t, fx.r, dir, nil, "rev-parse", "refs/heads/main"); got != next {
		t.Errorf("fetched main = %s, want %s", got, next)
	}
	if _, err := fx.r.RunRemote(t.Context(), dir, "push", "origin", next+":refs/heads/new"); err != nil {
		t.Errorf("push: %v", err)
	}
	if _, err := fx.r.RunRemote(t.Context(), dir, "push", "--force-with-lease=refs/heads/new:"+next, "origin", old+":refs/heads/new"); err != nil {
		t.Errorf("push with the right lease: %v", err)
	}
	before := heads(t, fx.r, fx.bare)
	_, err := fx.r.RunRemote(t.Context(), dir, "push", "--force-with-lease=refs/heads/new:"+next, "origin", next+":refs/heads/new")
	var ce *git.CommandError
	if !errors.As(err, &ce) {
		t.Errorf("push with a wrong lease = %v, want a CommandError", err)
	}
	if got := heads(t, fx.r, fx.bare); got != before {
		t.Errorf("remote heads = %q, want %q", got, before)
	}
}

func TestSSH_RefusedKeys(t *testing.T) {
	const hostHint, keyHint = "host key of the server is unknown or changed", "server refused the key"
	for _, tc := range []struct {
		name, hint string
		change     func(t *testing.T, fx *sshFixture)
	}{
		{"unknown host key", hostHint, func(t *testing.T, fx *sshFixture) {
			writeFile(t, fx.srv.KnownHosts, "# none\n", 0o600)
		}},
		{"changed host key", hostHint, func(t *testing.T, fx *sshFixture) {
			fx.srv.PinHostKey(t, sshserver.NewKey(t, filepath.Join(t.TempDir(), "other")))
		}},
		{"wrong client key", keyHint, func(t *testing.T, fx *sshFixture) {
			fx.srv.Key = sshserver.NewKey(t, filepath.Join(t.TempDir(), "other"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newSSHFixture(t)
			dir := fx.clone(t)
			tc.change(t, fx)
			known := readFile(t, fx.srv.KnownHosts)
			err := fx.r.Fetch(t.Context(), dir)
			var ce *git.CommandError
			if !errors.As(err, &ce) || !strings.Contains(err.Error(), tc.hint) {
				t.Fatalf("Fetch = %v, want a CommandError with %q", err, tc.hint)
			}
			for line := range strings.Lines(ce.Stderr) {
				if line = strings.TrimSpace(line); line != "" && strings.Contains(err.Error(), line) {
					t.Errorf("error %q holds the stderr line %q", err, line)
				}
			}
			if got := readFile(t, fx.srv.KnownHosts); got != known {
				t.Errorf("known_hosts changed to %q", got)
			}
		})
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// recordingRunner returns a runner whose git writes its environment to the
// file of the returned function before it runs the host git; the function
// returns and removes the record, nil when git did not start.
func recordingRunner(t *testing.T) (*git.Runner, func() []string) {
	t.Helper()
	dir := t.TempDir()
	record := filepath.Join(dir, "env")
	p := filepath.Join(dir, "git")
	writeFile(t, p, "#!/bin/sh\n/usr/bin/env >'"+record+"'\nexec '"+gitPath(t)+"' \"$@\"\n", 0o755)
	r, err := git.NewRunner(t.Context(), p, filepath.Join(dir, "state"))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	take := func() []string {
		t.Helper()
		b, err := os.ReadFile(record)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(record); err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	take()
	return r, take
}

func TestRunRemote_Environment(t *testing.T) {
	srv := sshserver.Start(t)
	plain, record := recordingRunner(t)
	src := newSourceRepo(t, plain)
	r := withSSH(t, plain, srv.SSH(t))
	dir := cleanClone(t, r, srv.URL(filepath.Join(src, ".git")))
	record()

	if _, err := r.Run(t.Context(), dir, nil, "status"); err == nil {
		t.Error("status in a bare repository succeeded")
	}
	base := record()
	if err := r.Fetch(t.Context(), dir); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	added := slices.DeleteFunc(record(), func(kv string) bool { return slices.Contains(base, kv) })
	slices.Sort(added)
	if len(added) != 3 || added[0] != "GIT_ALLOW_PROTOCOL=ssh" || added[2] != "GIT_SSH_VARIANT=ssh" ||
		!strings.HasPrefix(added[1], "GIT_SSH_COMMAND=") {
		t.Fatalf("added environment = %q", added)
	}
	command := strings.TrimPrefix(added[1], "GIT_SSH_COMMAND=")
	want := sshserver.Client(t) + " -F /dev/null "
	if !strings.HasPrefix(command, want) {
		t.Errorf("command = %q, want the prefix %q", command, want)
	}
	options := append(slices.Clone(sshOptions), "UserKnownHostsFile="+srv.KnownHosts, "IdentityFile="+srv.Key)
	for _, o := range options {
		if !strings.Contains(command+" ", " -o "+o+" ") {
			t.Errorf("command lacks -o %s", o)
		}
	}
	if got := strings.Count(command, " -o "); got != len(options) {
		t.Errorf("command has %d options, want %d", got, len(options))
	}
	for line := range strings.Lines(readFile(t, srv.Key)) {
		if strings.Contains(strings.Join(added, "\n"), strings.TrimSpace(line)) {
			t.Error("the environment holds a line of the key")
		}
	}

	// A local fetch gets none of the entries.
	head := gitOut(t, r, dir, nil, "rev-parse", "HEAD")
	if err := r.NewRunCopy(t.Context(), dir, head, filepath.Join(t.TempDir(), "copy")); err != nil {
		t.Fatalf("NewRunCopy: %v", err)
	}
	for _, kv := range record() {
		if strings.HasPrefix(kv, "GIT_SSH") || strings.HasPrefix(kv, "GIT_ALLOW_PROTOCOL") {
			t.Errorf("NewRunCopy got %q", kv)
		}
	}
	if _, err := r.Run(t.Context(), dir, nil, "fetch", "origin"); err == nil {
		t.Error("Run reached an ssh remote")
	}
	record()
	for _, args := range [][]string{{"ls-remote", "origin"}, {"status"}, {}, {"-c", "core.sshCommand=x", "fetch", "origin"}} {
		if _, err := r.RunRemote(t.Context(), dir, args...); err == nil {
			t.Errorf("RunRemote(%q) succeeded", args)
		}
		if got := record(); got != nil {
			t.Errorf("RunRemote(%q) started git", args)
		}
	}
}

func TestRunRemote_WithoutSSHIsRun(t *testing.T) {
	r, record := recordingRunner(t)
	src := newSourceRepo(t, r)
	record()
	out, err := r.Run(t.Context(), src, nil, "rev-parse", "HEAD")
	runEnv := record()
	outRemote, errRemote := r.RunRemote(t.Context(), src, "rev-parse", "HEAD")
	if err != nil || errRemote != nil || !bytes.Equal(out, outRemote) {
		t.Errorf("RunRemote = %q, %v; Run = %q, %v", outRemote, errRemote, out, err)
	}
	if got := record(); !slices.Equal(got, runEnv) {
		t.Errorf("RunRemote environment = %q, want %q", got, runEnv)
	}
	_, err = r.Run(t.Context(), src, nil, "rev-parse", "--verify", "nosuch")
	_, errRemote = r.RunRemote(t.Context(), src, "rev-parse", "--verify", "nosuch")
	if err == nil || errRemote == nil || err.Error() != errRemote.Error() {
		t.Errorf("RunRemote error = %v, want %v", errRemote, err)
	}
}

// Neither an agent nor the files of a home directory give ssh a key or an
// option.
func TestSSH_Decoys(t *testing.T) {
	fx := newSSHFixture(t)
	dir := fx.clone(t)
	home, markers := t.TempDir(), t.TempDir()
	sock := filepath.Join(home, "s")
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() }) // only ends Accept
	asked := make(chan struct{}, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			_ = c.Close()
			asked <- struct{}{}
		}
	}()
	proxy := filepath.Join(home, "proxy")
	markerScript(t, proxy, markers, "proxy")
	writeFile(t, filepath.Join(home, ".ssh", "config"), "Host *\n  ProxyCommand "+proxy+"\n", 0o600)
	for _, name := range []string{"id_ed25519", "id_rsa"} {
		writeFile(t, filepath.Join(home, ".ssh", name), readFile(t, fx.srv.Key), 0o600)
	}
	t.Setenv("SSH_AUTH_SOCK", sock)
	t.Setenv("HOME", home)
	t.Setenv("GIT_SSH_COMMAND", proxy)
	t.Setenv("GIT_SSH", proxy)
	if err := fx.r.Fetch(t.Context(), dir); err != nil {
		t.Errorf("Fetch: %v", err)
	}
	fx.srv.Key = sshserver.NewKey(t, filepath.Join(t.TempDir(), "other"))
	if err := fx.r.Fetch(t.Context(), dir); err == nil {
		t.Error("Fetch with a wrong key succeeded")
	}
	noMarkers(t, markers)
	select {
	case <-asked:
		t.Error("ssh asked the agent")
	default:
	}
}

func TestWithSSH_Refuses(t *testing.T) {
	r, _ := newRunner(t)
	files := func(key, known string) func(context.Context) (string, string, error) {
		return func(context.Context) (string, string, error) { return key, known, nil }
	}
	good := git.SSH{Path: sshserver.Client(t), Files: files("/s/key", "/s/known"), Timeout: time.Minute, CloneTimeout: time.Minute}
	withSSH(t, r, good)
	failing := filepath.Join(t.TempDir(), "ssh")
	writeFile(t, failing, "#!/bin/sh\necho test-secret-output >&2\necho test-secret-output\nexit 1\n", 0o755)
	errFiles := errors.New("files refused")

	type row struct {
		name, want string
		change     func(s *git.SSH)
	}
	rows := []row{
		{"missing program", "ssh", func(s *git.SSH) { s.Path = failing + "-missing" }},
		{"relative path", "ssh", func(s *git.SSH) { s.Path = "ssh" }},
		{"empty path", "ssh", func(s *git.SSH) { s.Path = "" }},
		{"program that fails", "ssh", func(s *git.SSH) { s.Path = failing }},
		{"no files function", "ssh", func(s *git.SSH) { s.Files = nil }},
		{"zero timeout", "limit", func(s *git.SSH) { s.Timeout = 0 }},
		{"zero clone timeout", "limit", func(s *git.SSH) { s.CloneTimeout = 0 }},
		{"negative timeout", "limit", func(s *git.SSH) { s.Timeout = -1 }},
		{"relative key", "key", func(s *git.SSH) { s.Files = files("key", "/s/known") }},
		{"relative known_hosts", "known_hosts", func(s *git.SSH) { s.Files = files("/s/key", "known") }},
		{"files error", errFiles.Error(), func(s *git.SSH) {
			s.Files = func(context.Context) (string, string, error) { return "", "", errFiles }
		}},
	}
	for _, c := range []string{" ", "'", `"`, "$", "%", "~", "\\", ";", "`", "\n", ",", "\u00e4"} {
		rows = append(rows,
			row{"program with " + strconv.Quote(c), "ssh", func(s *git.SSH) { s.Path = "/bad" + c + "dir/ssh" }},
			row{"key with " + strconv.Quote(c), "key", func(s *git.SSH) { s.Files = files("/bad"+c+"dir/key", "/s/known") }},
			row{"known_hosts with " + strconv.Quote(c), "known_hosts", func(s *git.SSH) { s.Files = files("/s/key", "/bad"+c+"dir/known") }})
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := good
			tc.change(&s)
			got, err := r.WithSSH(t.Context(), s)
			if err == nil || got != nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("WithSSH = %v, %v; want an error with %q", got, err, tc.want)
			}
			for _, s := range []string{"test-secret", "/bad"} {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error %q holds %q", err, s)
				}
			}
		})
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.WithSSH(canceled, good); !errors.Is(err, context.Canceled) {
		t.Errorf("WithSSH with a cancelled context = %v", err)
	}
}

func TestSSH_HangingServer(t *testing.T) {
	const limit = 2 * time.Second
	wantTimeout := func(t *testing.T, err error, start time.Time) {
		t.Helper()
		var ce *git.CommandError
		if !errors.Is(err, git.ErrRemoteTimeout) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ce) {
			t.Errorf("error = %v, want only ErrRemoteTimeout", err)
		}
		if d := time.Since(start); d > 15*time.Second {
			t.Errorf("the call took %s", d)
		}
	}
	setup := func(t *testing.T) (*sshFixture, *git.Runner, string) {
		fx := newSSHFixture(t)
		s := fx.srv.SSH(t)
		s.Timeout, s.CloneTimeout = limit, limit
		return fx, withSSH(t, fx.r, s), fx.clone(t)
	}
	t.Run("command that never answers", func(t *testing.T) {
		fx, r, dir := setup(t)
		fx.srv.SetHang(t, true)
		start := time.Now()
		wantTimeout(t, r.Fetch(t.Context(), dir), start)
		fx.srv.WaitIdle(t)
		noLocks(t, dir)
		start = time.Now()
		_, err := r.RunRemote(t.Context(), dir, "push", "origin", "refs/heads/main:refs/heads/new")
		wantTimeout(t, err, start)
		start = time.Now()
		target := filepath.Join(t.TempDir(), "c.git")
		wantTimeout(t, r.CleanClone(t.Context(), fx.url, target), start)
		if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a stopped clone left its directory: %v", err)
		}
		fx.srv.WaitIdle(t)
		fx.srv.SetHang(t, false)
		if err := fx.r.Fetch(t.Context(), dir); err != nil {
			t.Errorf("next Fetch: %v", err)
		}
	})
	t.Run("server that stays silent", func(t *testing.T) {
		fx, r, dir := setup(t)
		port, closed := sshserver.Silent(t)
		gitOut(t, r, dir, nil, "config", "remote.origin.url", "ssh://u@127.0.0.1:"+strconv.Itoa(port)+"/r")
		start := time.Now()
		wantTimeout(t, r.Fetch(t.Context(), dir), start)
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Error("the connection is still open")
		}
		noLocks(t, dir)
		gitOut(t, r, dir, nil, "config", "remote.origin.url", fx.url)
		if err := fx.r.Fetch(t.Context(), dir); err != nil {
			t.Errorf("next Fetch: %v", err)
		}
	})
	t.Run("context of the caller ends", func(t *testing.T) {
		fx := newSSHFixture(t)
		dir := fx.clone(t)
		fx.srv.SetHang(t, true)
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		err := fx.r.Fetch(ctx, dir)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, git.ErrRemoteTimeout) {
			t.Errorf("Fetch = %v, want the error of the context", err)
		}
		fx.srv.WaitIdle(t)
	})
}

// noLocks fails the test when git left a lock file in the repository dir.
func noLocks(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, ".lock") {
			t.Errorf("lock file %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestSSH_StopKillsGroup has a child of git that ignores SIGTERM. Only
// processes of the group hold the FIFO alive open for writing, so its reader
// ends when none is left.
func TestSSH_StopKillsGroup(t *testing.T) {
	const noOutput = ">/dev/null 2>&1"
	for _, tt := range []struct {
		name     string
		redirect string // of the child
		end      string // of the fake git
		limit    time.Duration
		wantErr  error
		wantCode int // of a CommandError, 0 for none
		wantText string
		wantOut  string
	}{
		{name: "time limit", end: "wait", limit: 2 * time.Second, wantErr: git.ErrRemoteTimeout},
		{name: "exit 1, child holds stderr", end: "echo 'Permission denied (publickey).' >&2; exit 1",
			limit: time.Minute, wantCode: 1, wantText: "the server refused the key"},
		{name: "ended by a signal, child holds stderr", end: "kill -KILL $$", limit: time.Minute, wantCode: -1},
		{name: "exit 1, child holds no output", redirect: noOutput, end: "exit 1", limit: time.Minute, wantCode: 1},
		{name: "exit 0, child holds stderr", end: "exit 0", limit: time.Minute, wantErr: exec.ErrWaitDelay},
		{name: "exit 0, child holds no output", redirect: noOutput, end: "echo out; exit 0", limit: time.Minute, wantOut: "out\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			alive, ready := filepath.Join(dir, "alive"), filepath.Join(dir, "ready")
			for _, p := range []string{alive, ready} {
				if err := syscall.Mkfifo(p, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			p := filepath.Join(dir, "git")
			writeFile(t, p, "#!/bin/sh\ncase \"$*\" in *' version') exec '"+gitPath(t)+"' \"$@\";; esac\n"+
				"exec 3>'"+alive+"'\n"+
				"(trap '' TERM; echo ready >'"+ready+"'; exec sleep 60) "+tt.redirect+" &\n"+
				"read x <'"+ready+"'\n"+tt.end+"\n", 0o755)
			r, err := git.NewRunner(t.Context(), p, filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			r = withSSH(t, r, git.SSH{
				Path:    sshserver.Client(t),
				Files:   func(context.Context) (string, string, error) { return "/s/key", "/s/known", nil },
				Timeout: tt.limit, CloneTimeout: time.Minute,
			})
			// Only now: a script written while another row starts a process
			// can fail with "text file busy" on Linux.
			t.Parallel()

			ended := make(chan error, 1)
			go func() {
				_, err := os.ReadFile(alive)
				ended <- err
			}()
			start := time.Now()
			out, err := r.RunRemote(t.Context(), dir, "fetch")
			if d := time.Since(start); d >= 15*time.Second {
				t.Errorf("RunRemote took %s", d)
			}
			code := 0
			var ce *git.CommandError
			if errors.As(err, &ce) {
				code = ce.ExitCode
			}
			if (ce != nil) != (tt.wantCode != 0) || code != tt.wantCode {
				t.Errorf("RunRemote = %v, exit code %d, want exit code %d", err, code, tt.wantCode)
			}
			if tt.wantCode == 0 && !errors.Is(err, tt.wantErr) {
				t.Errorf("RunRemote = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != git.ErrRemoteTimeout && errors.Is(err, git.ErrRemoteTimeout) {
				t.Errorf("RunRemote = %v, want no ErrRemoteTimeout", err)
			}
			if tt.wantText != "" && (err == nil || !strings.Contains(err.Error(), tt.wantText)) {
				t.Errorf("RunRemote = %v, want the text %q", err, tt.wantText)
			}
			if string(out) != tt.wantOut {
				t.Errorf("output = %q, want %q", out, tt.wantOut)
			}
			select {
			case err := <-ended:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("a process of the group is still alive")
			}
		})
	}
}

func TestSSH_FailedFetchRemovesTemporaryPacks(t *testing.T) {
	fx := newSSHFixture(t)
	dir := fx.clone(t)
	pack := filepath.Join(dir, "objects", "pack")
	writeFile(t, filepath.Join(pack, "tmp_pack_x"), "partial", 0o600)
	writeFile(t, filepath.Join(pack, "pack-x.keep"), "", 0o600)
	writeFile(t, filepath.Join(pack, "tmp_dir", "tmp_file"), "", 0o600)
	if err := os.Symlink("pack-x.keep", filepath.Join(pack, "tmp_link")); err != nil {
		t.Fatal(err)
	}
	before := dirNames(t, pack)
	if err := fx.r.Fetch(t.Context(), dir); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got := dirNames(t, pack); !slices.Equal(got, before) {
		t.Errorf("a good Fetch changed the packs from %v to %v", before, got)
	}
	fx.srv.SetRefuse(t, true)
	if err := fx.r.Fetch(t.Context(), dir); err == nil {
		t.Fatal("Fetch succeeded")
	}
	want := slices.DeleteFunc(before, func(n string) bool { return n == "tmp_pack_x" })
	if got := dirNames(t, pack); !slices.Equal(got, want) {
		t.Errorf("packs after a failed Fetch = %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(pack, "tmp_dir", "tmp_file")); err != nil {
		t.Error(err)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestSSH_FilesBeforeEveryCall(t *testing.T) {
	srv := sshserver.Start(t)
	plain, record := recordingRunner(t)
	src := newSourceRepo(t, plain)
	errMode := errors.New("mode is not 0600")
	s := srv.SSH(t)
	s.Files = func(context.Context) (string, string, error) {
		info, err := os.Stat(srv.Key)
		if err != nil {
			return "", "", err
		}
		if info.Mode().Perm() != 0o600 {
			return "", "", errMode
		}
		return srv.Key, srv.KnownHosts, nil
	}
	r := withSSH(t, plain, s)
	dir := cleanClone(t, r, srv.URL(filepath.Join(src, ".git")))
	record()
	if err := os.Chmod(srv.Key, 0o644); err != nil {
		t.Fatal(err)
	}
	n := srv.Connections()
	target := filepath.Join(t.TempDir(), "c.git")
	_, push := r.RunRemote(t.Context(), dir, "push", "origin", "refs/heads/main:refs/heads/new")
	for name, err := range map[string]error{
		"fetch": r.Fetch(t.Context(), dir),
		"clone": r.CleanClone(t.Context(), srv.URL(filepath.Join(src, ".git")), target),
		"push":  push,
	} {
		if !errors.Is(err, errMode) {
			t.Errorf("%s = %v, want the error of Files", name, err)
		}
	}
	if got := record(); got != nil || srv.Connections() != n {
		t.Errorf("git started (%t) or the server got a connection", got != nil)
	}
}
