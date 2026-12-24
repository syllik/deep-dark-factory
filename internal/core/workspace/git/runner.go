package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// stderrLimit bounds the stderr excerpt kept in a CommandError.
const stderrLimit = 2048

// Runner runs the git CLI with a fixed environment and fixed global options,
// so no system, global or inherited configuration, hook, fsmonitor or filter
// driver outside DDF's control takes effect (spec §8.3).
type Runner struct {
	gitPath  string
	stateDir string
	ssh      *SSH // nil: no ssh remote; set by WithSSH only
}

// CommandError is a git run that exited non-zero.
type CommandError struct {
	Args     []string
	ExitCode int
	// Stderr is the first 2048 bytes of git's stderr.
	Stderr string
}

// Error names the git subcommand and the exit code.
func (e *CommandError) Error() string {
	return fmt.Sprintf("git %s: exit code %d", subcommand(e.Args), e.ExitCode)
}

// NewRunner prepares stateDir (with the empty hooks and template directory
// stateDir/empty and the home directory stateDir/home) and checks that the
// git at gitPath is at least MinVersion. Both paths must be absolute: the
// core does no PATH lookup and reads no environment.
func NewRunner(ctx context.Context, gitPath, stateDir string) (*Runner, error) {
	if !filepath.IsAbs(gitPath) {
		return nil, fmt.Errorf("git path %q is not absolute", gitPath)
	}
	if !filepath.IsAbs(stateDir) {
		return nil, fmt.Errorf("git state dir %q is not absolute", stateDir)
	}
	r := &Runner{gitPath: filepath.Clean(gitPath), stateDir: filepath.Clean(stateDir)}
	for _, d := range []string{r.stateDir, r.emptyDir(), r.homeDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create git state dir: %w", err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return nil, fmt.Errorf("restrict git state dir: %w", err)
		}
	}
	out, err := r.Run(ctx, r.homeDir(), nil, "version")
	if err != nil {
		return nil, err
	}
	v, err := ParseVersion(string(out))
	if err != nil {
		return nil, fmt.Errorf("check git version: %w", err)
	}
	if v.Less(MinVersion()) {
		return nil, &VersionError{Found: v, Min: MinVersion()}
	}
	return r, nil
}

// ErrGlobalOption is a leading git option Run refuses: anything before the
// subcommand other than a -c pair whose key is an allowedConfigKey.
var ErrGlobalOption = errors.New("refused git global option")

// Run runs git with args in dir (absolute) and returns its stdout. A nil
// stdin is empty. Leading global options other than allowed -c pairs are
// ErrGlobalOption, git not started. A non-zero exit is a *CommandError; a
// cancelled context gives an error wrapping ctx.Err().
func (r *Runner) Run(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	out, err := r.run(ctx, dir, stdin, nil, args)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MaxMemory bounds the data memory of each git process that reads untrusted
// content. It is enforced on Linux only.
const MaxMemory = 512 << 20

// ErrMemoryLimit is a RunLimited git that failed because it was out of memory.
var ErrMemoryLimit = errors.New("git is out of memory")

// RunLimited is Run with the data memory of the git process limited to
// maxBytes, for a git that reads untrusted content. The limit is in place
// before git gets the first byte of stdin. On systems other than Linux
// nothing is enforced. A non-zero exit whose stderr excerpt says out of memory
// is ErrMemoryLimit as well as a *CommandError; a limit that cannot be set is
// neither.
func (r *Runner) RunLimited(ctx context.Context, dir string, maxBytes uint64, stdin []byte, args ...string) ([]byte, error) {
	out, err := r.runWith(ctx, dir, stdin, nil, args, func(cmd *exec.Cmd) error {
		return runLimited(cmd, func(pid int) error { return limitMemory(pid, maxBytes) })
	})
	var ce *CommandError
	if errors.As(err, &ce) && strings.Contains(strings.ToLower(ce.Stderr), "out of memory") {
		return nil, fmt.Errorf("%w: %w", ErrMemoryLimit, err)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// runLimited is cmd.Run with limit called on the started process before any
// stdin reaches it. If limit fails, the process is killed and waited for.
func runLimited(cmd *exec.Cmd, limit func(pid int) error) error {
	limited := make(chan struct{})
	cmd.Stdin = gatedReader{open: limited, r: cmd.Stdin}
	if err := cmd.Start(); err != nil {
		return err
	}
	err := limit(cmd.Process.Pid)
	if err != nil {
		err = fmt.Errorf("limit memory: %w", err)
		if kErr := cmd.Process.Kill(); kErr != nil && !errors.Is(kErr, os.ErrProcessDone) {
			err = errors.Join(err, fmt.Errorf("kill: %w", kErr))
		}
	}
	// Wait also waits for the copy of stdin, so the gate opens on every path.
	close(limited)
	waitErr := cmd.Wait()
	if err != nil {
		return err // the exit of a killed git says nothing about its input
	}
	return waitErr
}

// gatedReader blocks every Read of r until open is closed.
type gatedReader struct {
	open <-chan struct{}
	r    io.Reader
}

func (g gatedReader) Read(p []byte) (int, error) {
	<-g.open
	return g.r.Read(p)
}

// run is Run with extra "KEY=value" environment entries, each keyed by an
// identityKey. On a *CommandError it also returns git's stdout.
func (r *Runner) run(ctx context.Context, dir string, stdin []byte, extraEnv, args []string) ([]byte, error) {
	return r.runWith(ctx, dir, stdin, extraEnv, args, (*exec.Cmd).Run)
}

// runWith is run with execute in place of (*exec.Cmd).Run.
func (r *Runner) runWith(ctx context.Context, dir string, stdin []byte, extraEnv, args []string, execute func(*exec.Cmd) error) ([]byte, error) {
	sub := subcommand(args)
	if err := checkGlobalOptions(args); err != nil {
		return nil, fmt.Errorf("git %s: %w", sub, err)
	}
	for _, kv := range extraEnv {
		if k, _, ok := strings.Cut(kv, "="); !ok || !identityKey(k) {
			return nil, fmt.Errorf("git %s: environment entry %q is not an identity key=value", sub, k)
		}
	}
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("git %s: dir %q is not absolute", sub, dir)
	}
	if err := r.checkEmptyDir(); err != nil {
		return nil, fmt.Errorf("git %s: %w", sub, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("git %s: %w", sub, err)
	}
	cmd := exec.CommandContext(ctx, r.gitPath, append(r.globalOptions(), args...)...)
	cmd.Dir = dir
	cmd.Env = append(r.env(dir), extraEnv...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout bytes.Buffer
	stderr := &headWriter{max: stderrLimit}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	err := execute(cmd)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("git %s: %w", sub, ctxErr)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.Bytes(), &CommandError{Args: slices.Clone(args), ExitCode: exitErr.ExitCode(), Stderr: string(stderr.buf)}
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", sub, err)
	}
	return stdout.Bytes(), nil
}

// checkGlobalOptions accepts, before the first non-option argument, only
// "-c key=value" pairs whose key is an allowedConfigKey.
func checkGlobalOptions(args []string) error {
	for i := 0; i < len(args) && strings.HasPrefix(args[i], "-"); i += 2 {
		if args[i] != "-c" || i+1 == len(args) {
			return fmt.Errorf("%q: %w", args[i], ErrGlobalOption)
		}
		key, _, ok := strings.Cut(args[i+1], "=")
		if !ok || !allowedConfigKey(key) {
			return fmt.Errorf("-c %q: %w", args[i+1], ErrGlobalOption)
		}
	}
	return nil
}

// allowedConfigKey reports whether a caller may set key with a leading -c,
// compared case-insensitively as git does for keys without a subsection.
// Every other global option could redirect git or re-enable a hook, driver
// or transport the fixed options disable (spec §8.3).
func allowedConfigKey(key string) bool {
	switch strings.ToLower(key) {
	case "user.name", "user.email", "core.logallrefupdates":
		return true
	}
	return false
}

// identityKey reports whether run accepts key in extraEnv.
func identityKey(key string) bool {
	switch key {
	case "GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
		"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE":
		return true
	}
	return false
}

// env is the whole child environment; nothing is inherited from the daemon.
// GIT_CEILING_DIRECTORIES keeps discovery from reaching an enclosing
// repository.
func (r *Runner) env(dir string) []string {
	return []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_ATTR_NOSYSTEM=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_CEILING_DIRECTORIES=" + filepath.Dir(dir),
		"HOME=" + r.homeDir(), "XDG_CONFIG_HOME=" + r.homeDir(), "LC_ALL=C", "PATH=/usr/bin:/bin"}
}

// globalOptions override any repository-local value: command-line config has
// the highest precedence (spec §8.3: no hooks, fsmonitor or filter drivers).
func (r *Runner) globalOptions() []string {
	return []string{"-c", "core.hooksPath=" + r.emptyDir(), "-c", "core.fsmonitor=false",
		"-c", "core.attributesFile=/dev/null", "-c", "core.symlinks=false",
		"-c", "core.protectHFS=true", "-c", "core.protectNTFS=true",
		"-c", "protocol.allow=never", "-c", "protocol.file.allow=always",
		"-c", "gc.auto=0", "-c", "maintenance.auto=false"}
}

func (r *Runner) emptyDir() string { return filepath.Join(r.stateDir, "empty") }
func (r *Runner) homeDir() string  { return filepath.Join(r.stateDir, "home") }

// checkEmptyDir refuses to start git when the hooks and template directory
// holds anything, since git would run or copy it.
func (r *Runner) checkEmptyDir() error {
	entries, err := os.ReadDir(r.emptyDir())
	if err != nil {
		return fmt.Errorf("read empty hooks dir: %w", err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("empty hooks dir %s holds %q", r.emptyDir(), entries[0].Name())
	}
	return nil
}

// subcommand is the first argument that is neither an option nor the value
// of a -c or -C option.
func subcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-c" || a == "-C":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return "(no subcommand)"
}

// headWriter keeps the first max bytes written to it and drops the rest.
type headWriter struct {
	buf []byte
	max int
}

func (w *headWriter) Write(p []byte) (int, error) {
	if n := w.max - len(w.buf); n > 0 {
		w.buf = append(w.buf, p[:min(n, len(p))]...)
	}
	return len(p), nil
}
