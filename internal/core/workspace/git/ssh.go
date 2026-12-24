package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// sshCheckTimeout bounds the start check, which opens no connection.
	sshCheckTimeout = 10 * time.Second
	// sshStopDelay is the time between SIGTERM and the end of the wait.
	sshStopDelay = 5 * time.Second
)

// ErrRemoteTimeout is a RunRemote call that its own time limit ended. The
// outcome of a push is then unknown.
var ErrRemoteTimeout = errors.New("the remote did not answer within the time limit")

// SSH is how a Runner reaches ssh remotes: one key and one pinned known_hosts
// (docs/adapters/forge-local.md#ssh-credential).
type SSH struct {
	// Path is the absolute path of the OpenSSH client.
	Path string
	// Files checks the key and the known_hosts file and returns their absolute
	// paths. It is called before every remote call.
	Files func(ctx context.Context) (key, knownHosts string, err error)
	// Timeout limits one fetch or push, CloneTimeout one clone.
	Timeout      time.Duration
	CloneTimeout time.Duration
}

// WithSSH returns a copy of r that can also reach ssh remotes through
// RunRemote. It runs ssh once with the real options, which opens no
// connection but proves that the program knows them and runs for this user.
func (r *Runner) WithSSH(ctx context.Context, s SSH) (*Runner, error) {
	switch {
	case !validSSHFile(s.Path):
		return nil, errors.New("ssh program: " + sshFileRule)
	case s.Files == nil:
		return nil, errors.New("ssh: no function for the key and known_hosts files")
	case s.Timeout <= 0 || s.CloneTimeout <= 0:
		return nil, errors.New("ssh: a time limit is not above 0")
	}
	command, err := s.command(ctx)
	if err != nil {
		return nil, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, sshCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, command[0], append(command[1:], "-G", "ddf.invalid")...)
	cmd.Dir, cmd.Env = r.homeDir(), r.env(r.homeDir())
	if err := runGroup(cmd); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("check ssh program: %w", ctxErr)
		}
		return nil, fmt.Errorf("check ssh program: it is missing, does not know a needed option (OpenSSH 7.3 or later) or cannot run for this user: %w", err)
	}
	out := *r
	out.ssh = &s
	return &out, nil
}

// RunRemote runs a git command that talks to a remote. Without SSH it is Run
// with an empty stdin. With SSH it accepts only clone, fetch and push, allows
// only the ssh transport, checks the credential files again first and stops
// git and ssh together at the time limit (ErrRemoteTimeout). After every call
// it kills what is left of git's process group.
func (r *Runner) RunRemote(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if r.ssh == nil {
		return r.Run(ctx, dir, nil, args...)
	}
	sub, limit := subcommand(args), r.ssh.Timeout
	switch sub {
	case "clone":
		limit = r.ssh.CloneTimeout
	case "fetch", "push":
	default:
		return nil, fmt.Errorf("git %s: not a remote command", sub)
	}
	command, err := r.ssh.command(ctx)
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", sub, err)
	}
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	out, err := r.runWith(limited, dir, nil, nil, args, func(cmd *exec.Cmd) error {
		cmd.Env = append(cmd.Env, "GIT_ALLOW_PROTOCOL=ssh", "GIT_SSH_VARIANT=ssh",
			"GIT_SSH_COMMAND="+strings.Join(command, " "))
		return runGroup(cmd)
	})
	if err == nil {
		return out, nil
	}
	if ended := limited.Err(); ended != nil && errors.Is(err, ended) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("git %s: %w", sub, ctxErr)
		}
		return nil, fmt.Errorf("git %s: %w of %s", sub, ErrRemoteTimeout, limit)
	}
	return nil, withSSHHint(err)
}

// withSSHHint adds a fixed text for the operator. The server can fake the
// text it is chosen by, so no code may decide on it, and stderr itself is
// never shown.
func withSSHHint(err error) error {
	var ce *CommandError
	if !errors.As(err, &ce) {
		return err
	}
	switch {
	case strings.Contains(ce.Stderr, "Host key verification failed"):
		return fmt.Errorf("the host key of the server is unknown or changed: %w", err)
	case strings.Contains(ce.Stderr, "Permission denied ("):
		return fmt.Errorf("the server refused the key: %w", err)
	}
	return err
}

// command is the ssh program and its options. Git gives them to a shell as
// one string, so every variable part passes validSSHFile.
func (s *SSH) command(ctx context.Context) ([]string, error) {
	key, knownHosts, err := s.Files(ctx)
	if err != nil {
		return nil, fmt.Errorf("ssh credential: %w", err)
	}
	if !validSSHFile(key) {
		return nil, errors.New("ssh key file: " + sshFileRule)
	}
	if !validSSHFile(knownHosts) {
		return nil, errors.New("ssh known_hosts file: " + sshFileRule)
	}
	out := []string{s.Path, "-F", "/dev/null"}
	// Reasons: docs/adapters/forge-local.md#ssh-credential.
	for _, o := range []string{
		"BatchMode=yes",
		"StrictHostKeyChecking=yes",
		"UserKnownHostsFile=" + knownHosts,
		"GlobalKnownHostsFile=/dev/null",
		"UpdateHostKeys=no",
		"VerifyHostKeyDNS=no",
		"CheckHostIP=no",
		"IdentityFile=" + key,
		"IdentitiesOnly=yes",
		"IdentityAgent=none",
		"PreferredAuthentications=publickey",
		"ProxyCommand=none",
		"PermitLocalCommand=no",
		"ControlMaster=no",
		"ControlPath=none",
		"ClearAllForwardings=yes",
		"ForwardAgent=no",
		"ForwardX11=no",
		"ConnectTimeout=20",
		"ConnectionAttempts=1",
		"ServerAliveInterval=15",
		"ServerAliveCountMax=3",
		"LogLevel=ERROR",
	} {
		out = append(out, "-o", o)
	}
	return out, nil
}

const sshFileRule = "the path is not absolute or holds a character other than letters, digits and / . _ - + @"

// validSSHFile excludes everything a shell or the tokens and ${} expansions
// of ssh_config(5) would change.
func validSSHFile(p string) bool {
	return filepath.IsAbs(p) && onlyAlnumOr(p, "/._-+@")
}

// runGroup is cmd.Run in a process group of its own. When the context of cmd
// ends, the group gets SIGTERM, so git removes its lock files and ssh ends.
// After every call what is left of the group gets SIGKILL: cmd.Run hides a
// child that still holds an output when git itself failed, and a server could
// keep that ssh alive without a limit. cmd must come from exec.CommandContext.
func runGroup(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = sshStopDelay
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	err := cmd.Run()
	if cmd.Process != nil {
		killGroup(cmd.Process.Pid)
	}
	return err
}

// killGroup ends what is left of the process group of leader, which has been
// waited for. While a member is left, the system gives the number to no new
// process, so a process that has it now is a foreign one and the group is gone.
func killGroup(leader int) {
	if _, err := syscall.Getpgid(leader); !errors.Is(err, syscall.ESRCH) {
		return
	}
	// No member left is ESRCH, and on macOS EPERM while only zombies are left.
	// Neither may change the outcome of the call.
	_ = syscall.Kill(-leader, syscall.SIGKILL)
}
