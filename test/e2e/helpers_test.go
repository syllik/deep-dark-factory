package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/forge/local"
	"github.com/syllik/deep-dark-factory/internal/adapters/sandbox/fake"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

const (
	projectID = "demo"
	branch    = "main"
	provider  = "example-provider"
	maxTicks  = 20
)

var identity = git.Identity{Name: "DDF E2E Daemon", Email: "daemon@example.invalid"}

// logBuffer captures the daemon's text log lines; flag reasons are only
// logged ("task flagged"), so tests read them here.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// env is one daemon opened through daemon.Open from the testdata config on
// a bare remote seeded with one commit, plus the outside observers.
type env struct {
	cfg    daemon.Config
	ports  daemon.Ports
	agent  *fakes.Agent
	host   *fake.Host
	clock  *fakes.Clock
	logs   *logBuffer
	daemon *daemon.Daemon
	git    *git.Runner
	bare   string
	seed   string
	gitBin string
	// obs is a second handle on the daemon's store file.
	obs *store.Store
	key model.TaskKey
}

func gitPath(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("git")
	if err == nil {
		p, err = filepath.Abs(p)
	}
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	return p
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// signingKey returns a review-signing key as the Secrets port holds it: PEM
// PKCS#8 Ed25519 from a fixed test seed.
func signingKey(t *testing.T) string {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// runGit runs git through r in dir with a test identity and returns the
// trimmed stdout.
func runGit(t *testing.T, r *git.Runner, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=test", "-c", "user.email=test@example.invalid"}, args...)
	out, err := r.Run(context.Background(), dir, nil, full...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// newEnv seeds a bare remote, renders the testdata config with the project
// autonomy and the operator maximum, opens the daemon with a fake instance
// lock and runs its recovery, as a starting daemon does.
func newEnv(t *testing.T, autonomy, maxAutonomy string) *env {
	t.Helper()
	ctx := t.Context()
	bin := gitPath(t)
	root := t.TempDir()
	r, err := git.NewRunner(ctx, bin, filepath.Join(root, "test-git-state"))
	if err != nil {
		t.Fatal(err)
	}
	bare, work := filepath.Join(root, "remote.git"), filepath.Join(root, "work")
	remote := (&url.URL{Scheme: "file", Path: bare}).String()
	runGit(t, r, root, "init", "-q", "--bare", "--initial-branch="+branch, bare)
	runGit(t, r, root, "init", "-q", "--initial-branch="+branch, work)
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, r, work, "add", "--", "README")
	runGit(t, r, work, "commit", "-q", "-m", "seed")
	runGit(t, r, work, "push", "-q", remote, "refs/heads/"+branch+":refs/heads/"+branch)
	seed := runGit(t, r, work, "rev-parse", "HEAD")

	daemonDir := filepath.Join(root, "daemon")
	dataDir := filepath.Join(daemonDir, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	validator, err := model.NewResultValidator()
	if err != nil {
		t.Fatal(err)
	}
	agent := fakes.NewAgent(validator)
	host := fake.NewHost(ports.Capacity{CPUMillis: 1 << 40, MemoryBytes: 1 << 50, DiskBytes: 1 << 50})
	clock := fakes.NewClock(time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC))
	logs := &logBuffer{}
	e := &env{
		cfg: daemon.Config{
			ProjectYAML: bytes.ReplaceAll(readTestdata(t, "project.yaml"), []byte("AUTONOMY"), []byte(autonomy)),
			ProjectsYAML: []byte(strings.NewReplacer(
				"REMOTE_URL", remote, "MAX_AUTONOMY", maxAutonomy,
			).Replace(string(readTestdata(t, "projects.yaml")))),
			RoutingYAML: readTestdata(t, "routing.yaml"),
			ProjectID:   projectID,
			StorePath:   filepath.Join(daemonDir, "ddf.db"),
			DataDir:     dataDir,
			CloneDir:    filepath.Join(daemonDir, "clone"),
			RunDir:      filepath.Join(daemonDir, "runs"),
			ScratchDir:  filepath.Join(daemonDir, "scratch"),
			GitPath:     bin,
			GitStateDir: filepath.Join(daemonDir, "git-state"),
			Mode:        ports.WriteModeLive,
			Identity:    identity,
		},
		ports: daemon.Ports{
			Agent:   agent,
			Sandbox: host.Sandbox("ddfd"),
			Secrets: fakes.NewSecrets(map[string]string{
				"agent/" + provider:  "test-secret-agent",
				"review-signing-key": signingKey(t),
			}),
			Clock:  clock,
			IDs:    fakes.NewIDs("id"),
			Logger: slog.New(slog.NewTextHandler(logs, nil)),
			Lock:   fakes.NewLock(),
		},
		agent:  agent,
		host:   host,
		clock:  clock,
		logs:   logs,
		git:    r,
		bare:   bare,
		seed:   seed,
		gitBin: bin,
	}
	if err := os.Mkdir(e.cfg.ScratchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := daemon.Open(ctx, e.cfg, e.ports)
	if err != nil {
		t.Fatalf("daemon.Open: %v", err)
	}
	e.daemon = d
	t.Cleanup(func() {
		if err := e.daemon.Close(); err != nil {
			t.Errorf("close daemon: %v", err)
		}
	})
	if err := d.Recover(ctx); err != nil {
		t.Fatalf("daemon.Recover: %v", err)
	}
	obs, err := store.Open(ctx, e.cfg.StorePath)
	if err != nil {
		t.Fatalf("open observer store: %v", err)
	}
	e.obs = obs
	t.Cleanup(func() {
		if err := obs.Close(); err != nil {
			t.Errorf("close observer store: %v", err)
		}
	})
	// The inbox file becomes forge-local task 1.
	e.key = forgeTaskKey(t, 1)
	return e
}

// forgeTaskKey is the key of forge-local task n, derived from its source as
// every forge-local task key is.
func forgeTaskKey(t *testing.T, n int) model.TaskKey {
	t.Helper()
	key, err := model.NewTaskKey(model.TaskSource{
		Forge: local.ForgeName, Repository: projectID, SourceKind: "task", SourceID: formatInt(n),
	})
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// addInbox writes one task file into forge-local's inbox.
func (e *env) addInbox(t *testing.T) {
	t.Helper()
	p := filepath.Join(e.forgeRoot(), "inbox", "0001-hello.task.md")
	if err := os.WriteFile(p, []byte("# Add hello\n\nPlease add hello.txt.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *env) tick(t *testing.T) {
	t.Helper()
	if err := e.daemon.Engine.Tick(t.Context()); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

// task reads the inbox task through the observer store handle; found is
// false before intake.
func (e *env) task(t *testing.T) (model.Task, bool) {
	t.Helper()
	return e.taskOf(t, e.key)
}

// taskOf reads the task of key through the observer store handle; found is
// false when it is not stored.
func (e *env) taskOf(t *testing.T, key model.TaskKey) (model.Task, bool) {
	t.Helper()
	task, err := e.obs.GetTask(t.Context(), key)
	if errors.Is(err, store.ErrNotFound) {
		return model.Task{}, false
	}
	if err != nil {
		t.Fatalf("observer GetTask: %v", err)
	}
	return task, true
}

// tickUntil ticks at most maxTicks times until the task is in want.
func (e *env) tickUntil(t *testing.T, want model.TaskState) model.Task {
	t.Helper()
	return e.tickUntilTask(t, string(want), func(task model.Task) bool { return task.State == want })
}

// tickUntilNeedsOwner ticks at most maxTicks times until the task is
// flagged needs-owner.
func (e *env) tickUntilNeedsOwner(t *testing.T) model.Task {
	t.Helper()
	return e.tickUntilTask(t, "needs-owner", func(task model.Task) bool {
		return slices.Contains(task.Flags, model.TaskFlagNeedsOwner)
	})
}

// tickUntilTask ticks at most maxTicks times until the stored task
// satisfies done.
func (e *env) tickUntilTask(t *testing.T, want string, done func(model.Task) bool) model.Task {
	t.Helper()
	var last model.Task
	for range maxTicks {
		e.tick(t)
		task, found := e.task(t)
		if !found {
			continue
		}
		last = task
		if done(task) {
			return task
		}
	}
	t.Fatalf("after %d ticks task is %q %v, want %s", maxTicks, last.State, last.Flags, want)
	return last
}

// integrationTip is the integration branch tip of the bare remote.
func (e *env) integrationTip(t *testing.T) string {
	t.Helper()
	return runGit(t, e.git, e.bare, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}")
}

// change returns the one stored change of the inbox task.
func (e *env) change(t *testing.T) model.Change {
	t.Helper()
	changes, err := e.obs.ListChanges(t.Context(), e.key)
	if err != nil || len(changes) != 1 {
		t.Fatalf("stored changes = %v, %v; want one", changes, err)
	}
	return changes[0]
}

// executorRuns returns the stored executor runs of the inbox task with
// purpose.
func (e *env) executorRuns(t *testing.T, purpose model.RunPurpose) []model.Run {
	t.Helper()
	runs, err := e.obs.ListRuns(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Run
	for _, r := range runs {
		if r.Role == model.RoleExecutor && r.Purpose == purpose {
			out = append(out, r)
		}
	}
	return out
}

// reopenForge closes the daemon and opens forge-local again on the same
// data directory, with its own clone and run directories, to read the
// forge's state from outside the engine.
func (e *env) reopenForge(t *testing.T) *local.Forge {
	t.Helper()
	if err := e.daemon.Close(); err != nil {
		t.Fatalf("close daemon: %v", err)
	}
	ctx := t.Context()
	dir := t.TempDir()
	r, err := git.NewRunner(ctx, e.gitBin, filepath.Join(dir, "git-state"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := local.Open(ctx, local.Config{
		ProjectID: projectID, DataDir: e.cfg.DataDir,
		RemoteURL: (&url.URL{Scheme: "file", Path: e.bare}).String(),
		Clock:     e.ports.Clock, IDs: fakes.NewIDs("observer"), Logger: e.ports.Logger,
		IntegrationBranch: branch, CloneDir: filepath.Join(dir, "clone"), RunDir: filepath.Join(dir, "runs"),
		Git: r, Sandbox: e.ports.Sandbox, Verify: []string{"make verify"},
		BranchPattern: "{type}/issue-{n}-{slug}", Identity: identity,
	})
	if err != nil {
		t.Fatalf("reopen forge-local: %v", err)
	}
	return f
}
