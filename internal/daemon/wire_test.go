package daemon_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/sandbox/fake"
	"github.com/syllik/deep-dark-factory/internal/adapters/secrets/file"
	"github.com/syllik/deep-dark-factory/internal/core/config"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

const wireTemplate = "{task}\n\n{summary}\n\n{verify}\n\n{agentNotes}\n"

// wireEnv is one Open fixture: a bare remote seeded with one commit on main
// (README and .ddf/change-template.md), the daemon's directories under
// t.TempDir() and the test fakes.
type wireEnv struct {
	cfg   daemon.Config
	ports daemon.Ports
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newWireEnv(t *testing.T) *wireEnv {
	t.Helper()
	ctx := context.Background()
	gitPath, err := exec.LookPath("git")
	if err == nil {
		gitPath, err = filepath.Abs(gitPath)
	}
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	root := t.TempDir()
	seedRunner, err := git.NewRunner(ctx, gitPath, filepath.Join(root, "seed-git-state"))
	if err != nil {
		t.Fatal(err)
	}
	bare, work := filepath.Join(root, "remote.git"), filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(work, ".ddf"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"README": "base\n", ".ddf/change-template.md": wireTemplate} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	remote := (&url.URL{Scheme: "file", Path: bare}).String()
	for _, st := range []struct {
		dir  string
		args []string
	}{
		{root, []string{"init", "-q", "--bare", "--initial-branch=main", bare}},
		{root, []string{"init", "-q", "--initial-branch=main", work}},
		{work, []string{"remote", "add", "origin", remote}},
		{work, []string{"add", "--", "README", ".ddf/change-template.md"}},
		{work, []string{"-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "seed"}},
		{work, []string{"push", "-q", "origin", "refs/heads/main:refs/heads/main"}},
	} {
		if _, err := seedRunner.Run(ctx, st.dir, nil, st.args...); err != nil {
			t.Fatalf("git %v: %v", st.args, err)
		}
	}
	daemonDir := filepath.Join(root, "daemon")
	dataDir := filepath.Join(daemonDir, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	validator, err := model.NewResultValidator()
	if err != nil {
		t.Fatal(err)
	}
	key, _ := engSigner(t, 1)
	return &wireEnv{
		cfg: daemon.Config{
			ProjectYAML:  readTestdata(t, "project.yaml"),
			ProjectsYAML: bytes.ReplaceAll(readTestdata(t, "projects.yaml"), []byte("REMOTE_URL"), []byte(remote)),
			RoutingYAML:  readTestdata(t, "routing.yaml"),
			ProjectID:    "demo",
			StorePath:    filepath.Join(daemonDir, "ddf.db"),
			DataDir:      dataDir,
			CloneDir:     filepath.Join(daemonDir, "clone"),
			RunDir:       filepath.Join(daemonDir, "runs"),
			ScratchDir:   filepath.Join(daemonDir, "scratch"),
			GitPath:      gitPath,
			GitStateDir:  filepath.Join(daemonDir, "git-state"),
			Mode:         ports.WriteModeLive,
			Identity:     git.Identity{Name: "DDF Test Daemon", Email: "daemon@example.invalid"},
		},
		ports: daemon.Ports{
			Agent:   fakes.NewAgent(validator),
			Sandbox: fake.NewHost(ports.Capacity{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 64 << 30}).Sandbox("ddfd"),
			Secrets: fakes.NewSecrets(map[string]string{
				"agent/example-provider": "test-secret-agent",
				"review-signing-key":     string(key.Bytes()),
			}),
			Clock:  fakes.NewClock(time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)),
			IDs:    fakes.NewIDs("id"),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	}
}

func TestOpen_ValidConfig(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*daemon.Config)
	}{
		{"change template read from the integration branch", func(*daemon.Config) {}},
		{"built-in change template when change.template is absent", func(c *daemon.Config) {
			c.ProjectYAML = bytes.ReplaceAll(c.ProjectYAML, []byte("  template: .ddf/change-template.md\n"), nil)
		}},
		{"dry-run mode", func(c *daemon.Config) { c.Mode = ports.WriteModeDryRun }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWireEnv(t)
			tc.mutate(&e.cfg)
			d, err := daemon.Open(context.Background(), e.cfg, e.ports)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if d == nil || d.Engine == nil {
				t.Fatal("Open returned a nil Engine")
			}
			if err := d.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := d.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
		})
	}
}

func TestOpen_InvalidProjectYAML(t *testing.T) {
	e := newWireEnv(t)
	e.cfg.ProjectYAML = readTestdata(t, "project-invalid.yaml")
	d, err := daemon.Open(context.Background(), e.cfg, e.ports)
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Open error = %v, want config.ErrInvalidConfig", err)
	}
	if d != nil {
		t.Fatal("Open returned a Daemon with an error")
	}
}

func TestOpen_RefusesProject(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{"unknown project id", "missing"},
		{"forge github (M4)", "example-app"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWireEnv(t)
			e.cfg.ProjectID = tc.id
			d, err := daemon.Open(context.Background(), e.cfg, e.ports)
			if err == nil {
				_ = d.Close() // the test fails anyway; release the store
				t.Fatal("Open succeeded, want an error")
			}
			if d != nil {
				t.Fatal("Open returned a Daemon with an error")
			}
			if _, err := os.Stat(e.cfg.StorePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("store file stat = %v, want not created", err)
			}
		})
	}
}

// TestOpen_ClosesStoreOnLaterError makes forge-local refuse to open after
// the store is open; Open returns the error, and a second Open on the same
// store path then succeeds, so nothing was left half-open in the way.
func TestOpen_ClosesStoreOnLaterError(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*daemon.Config)
	}{
		{"forge-local refuses a relative clone dir", func(c *daemon.Config) { c.CloneDir = "clone" }},
		{"change template missing on the integration branch", func(c *daemon.Config) {
			c.ProjectYAML = bytes.ReplaceAll(c.ProjectYAML, []byte(".ddf/change-template.md"), []byte(".ddf/missing.md"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWireEnv(t)
			good := e.cfg
			tc.mutate(&e.cfg)
			if d, err := daemon.Open(context.Background(), e.cfg, e.ports); err == nil {
				_ = d.Close() // the test fails anyway; release the store
				t.Fatal("Open succeeded, want an error")
			}
			if _, err := os.Stat(e.cfg.StorePath); err != nil {
				t.Fatalf("store was not opened before the failing step: %v", err)
			}
			d, err := daemon.Open(context.Background(), good, e.ports)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			if err := d.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

func TestOpen_RefusesNilPortsAndBadMode(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*wireEnv)
	}{
		{"nil agent", func(e *wireEnv) { e.ports.Agent = nil }},
		{"nil sandbox", func(e *wireEnv) { e.ports.Sandbox = nil }},
		{"nil secrets", func(e *wireEnv) { e.ports.Secrets = nil }},
		{"nil clock", func(e *wireEnv) { e.ports.Clock = nil }},
		{"nil id source", func(e *wireEnv) { e.ports.IDs = nil }},
		{"nil logger", func(e *wireEnv) { e.ports.Logger = nil }},
		{"zero write mode", func(e *wireEnv) { e.cfg.Mode = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWireEnv(t)
			tc.mutate(e)
			if d, err := daemon.Open(context.Background(), e.cfg, e.ports); err == nil {
				_ = d.Close() // the test fails anyway; release the store
				t.Fatal("Open succeeded, want an error")
			}
		})
	}
}

func TestOpen_MissingSigningKey(t *testing.T) {
	cases := []struct {
		name    string
		secrets map[string]string
	}{
		{"no review-signing key", map[string]string{"agent/example-provider": "test-secret-agent"}},
		{"review-signing key not a PEM key", map[string]string{"review-signing-key": "test-not-a-key"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWireEnv(t)
			e.ports.Secrets = fakes.NewSecrets(tc.secrets)
			d, err := daemon.Open(context.Background(), e.cfg, e.ports)
			if err == nil {
				_ = d.Close() // the test fails anyway; release the store
				t.Fatal("Open succeeded, want an error")
			}
			if !strings.Contains(err.Error(), "review-signing key") {
				t.Errorf("Open error = %v, want it to name the review-signing key", err)
			}
			if strings.Contains(err.Error(), "test-not-a-key") {
				t.Errorf("Open error %v contains the secret value", err)
			}
			if _, err := os.Stat(e.cfg.StorePath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("store file stat = %v, want not created", err)
			}
		})
	}
}

func TestDaemon_RecoverHoldsLockUntilClose(t *testing.T) {
	e := newWireEnv(t)
	lock := fakes.NewLock()
	e.ports.Lock = lock
	d, err := daemon.Open(context.Background(), e.cfg, e.ports)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Engine.Tick(context.Background()); err == nil {
		t.Fatal("Tick before Recover succeeded, want error")
	}
	if err := d.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := d.Recover(context.Background()); err == nil {
		t.Error("second Recover succeeded, want error")
	}
	if _, err := lock.TryAcquire(context.Background()); !errors.Is(err, ports.ErrLocked) {
		t.Fatalf("TryAcquire while recovered = %v, want ports.ErrLocked", err)
	}
	if err := d.Engine.Tick(context.Background()); err != nil {
		t.Fatalf("Tick after Recover: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	rel, err := lock.TryAcquire(context.Background())
	if err != nil {
		t.Fatalf("TryAcquire after Close = %v, want the lock released", err)
	}
	if err := rel(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestDaemon_RecoverWithoutLock(t *testing.T) {
	e := newWireEnv(t)
	d, err := daemon.Open(context.Background(), e.cfg, e.ports)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Recover(context.Background()); err == nil {
		t.Error("Recover without a Lock succeeded, want error")
	}
}

// fileSecrets reads values from the fake and files from a secrets directory.
type fileSecrets struct {
	ports.Secrets
	ports.SecretFiles
}

// overSSH makes the project of e an ssh one, on a port where nothing
// listens, with both credential files in a real secrets directory. It
// returns the paths of the key and the known_hosts file.
func (e *wireEnv) overSSH(t *testing.T) (key, known string) {
	t.Helper()
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatalf("ssh not found: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "secrets")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	key, known = filepath.Join(dir, "ssh-key.demo"), filepath.Join(dir, "ssh-known-hosts.demo")
	for _, p := range []string{key, known} {
		if err := os.WriteFile(p, []byte("test-secret-file\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := file.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	e.ports.Secrets = fileSecrets{e.ports.Secrets, files}
	e.cfg.SSHPath = ssh
	projects := string(readTestdata(t, "projects.yaml"))
	e.cfg.ProjectsYAML = []byte(strings.ReplaceAll(projects, "REMOTE_URL", "ssh://git@127.0.0.1:1/srv/demo.git"))
	return key, known
}

func TestOpen_SSHRefusedBeforeStore(t *testing.T) {
	chmod := func(t *testing.T, p string) {
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(t *testing.T, p string) {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	link := func(t *testing.T, p string) {
		if err := os.Rename(p, p+".real"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p+".real", p); err != nil {
			t.Fatal(err)
		}
	}
	const keyName, knownName = "ssh-key.demo", "ssh-known-hosts.demo"
	for _, tc := range []struct {
		name   string
		want   []string
		mutate func(t *testing.T, e *wireEnv, key, known string)
	}{
		{"key missing", []string{keyName, "not found"}, func(t *testing.T, _ *wireEnv, key, _ string) { remove(t, key) }},
		{"key with mode 0644", []string{keyName, "mode"}, func(t *testing.T, _ *wireEnv, key, _ string) { chmod(t, key) }},
		{"key is a symlink", []string{keyName, "type"}, func(t *testing.T, _ *wireEnv, key, _ string) { link(t, key) }},
		{"known_hosts missing", []string{knownName, "not found"}, func(t *testing.T, _ *wireEnv, _, known string) { remove(t, known) }},
		{"known_hosts with mode 0644", []string{knownName, "mode"}, func(t *testing.T, _ *wireEnv, _, known string) { chmod(t, known) }},
		{"known_hosts is a symlink", []string{knownName, "type"}, func(t *testing.T, _ *wireEnv, _, known string) { link(t, known) }},
		{"empty ssh path", []string{"ssh", "path"}, func(_ *testing.T, e *wireEnv, _, _ string) { e.cfg.SSHPath = "" }},
		{"relative ssh path", []string{"ssh", "path"}, func(_ *testing.T, e *wireEnv, _, _ string) { e.cfg.SSHPath = "ssh" }},
		{"secrets port without files", []string{"secrets port"}, func(_ *testing.T, e *wireEnv, _, _ string) {
			e.ports.Secrets = e.ports.Secrets.(fileSecrets).Secrets
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWireEnv(t)
			key, known := e.overSSH(t)
			tc.mutate(t, e, key, known)
			d, err := daemon.Open(context.Background(), e.cfg, e.ports)
			if err == nil {
				_ = d.Close() // the test fails anyway; release the store
				t.Fatal("Open succeeded, want an error")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("Open error %q lacks %q", err, w)
				}
			}
			if strings.Contains(err.Error(), filepath.Dir(key)) {
				t.Errorf("Open error %q shows the secrets directory", err)
			}
			if _, err := os.Stat(e.cfg.StorePath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("store file stat = %v, want not created", err)
			}
		})
	}
	// With good files Open gets past the store to the first clone.
	t.Run("good files", func(t *testing.T) {
		e := newWireEnv(t)
		e.overSSH(t)
		d, err := daemon.Open(context.Background(), e.cfg, e.ports)
		if err == nil {
			_ = d.Close() // the test fails anyway; release the store
			t.Fatal("Open reached a server that does not exist")
		}
		var ce *git.CommandError
		if !errors.As(err, &ce) {
			t.Errorf("Open = %v, want the CommandError of the clone", err)
		}
		if _, err := os.Stat(e.cfg.StorePath); err != nil {
			t.Errorf("store file: %v", err)
		}
	})
}
