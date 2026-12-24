package e2e

import (
	"bytes"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/adapters/secrets/file"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/test/sshserver"
)

// fileSecrets reads values from the fake and files from a secrets directory.
type fileSecrets struct {
	ports.Secrets
	ports.SecretFiles
}

// TestE2E_IntakeToMergeOverSSH: a daemon reopened on an ssh:// remote takes a
// task from intake to merge, and neither the key nor the secrets path reaches
// its log, store or forge-local storage.
func TestE2E_IntakeToMergeOverSSH(t *testing.T) {
	srv := sshserver.Start(t)
	e := newEnv(t, "merge-integration", "merge-integration")

	dir := filepath.Join(t.TempDir(), "ddf-secrets")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(srv.Key)
	if err != nil {
		t.Fatal(err)
	}
	known, err := os.ReadFile(srv.KnownHosts)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"ssh-key." + projectID: key, "ssh-known-hosts." + projectID: known} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := file.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	e.ports.Secrets = fileSecrets{e.ports.Secrets, files}
	e.cfg.SSHPath = sshserver.Client(t)
	fileURL := (&url.URL{Scheme: "file", Path: e.bare}).String()
	e.cfg.ProjectsYAML = replaceIn(t, e.cfg.ProjectsYAML, "projects.yaml", fileURL, srv.URL(e.bare))
	if err := os.RemoveAll(e.cfg.CloneDir); err != nil {
		t.Fatal(err)
	}
	e.reopen(t)

	e.addInbox(t)
	e.script()
	task := e.tickUntil(t, model.TaskStateDone)
	if len(task.Flags) != 0 || task.HitStop {
		t.Errorf("task flags %v hitStop %v, want none", task.Flags, task.HitStop)
	}
	tip := e.integrationTip(t)
	if got := runGit(t, e.git, e.bare, "show", tip+":hello.txt"); tip == e.seed || got != "hello" {
		t.Errorf("integration tip %s has hello.txt %q, want a merge with it", tip, got)
	}
	if srv.Connections() == 0 {
		t.Fatal("the daemon never used ssh")
	}
	if err := e.daemon.Close(); err != nil {
		t.Fatalf("close daemon: %v", err)
	}

	forbidden := []string{dir}
	for line := range strings.Lines(string(key)) {
		if line = strings.TrimSpace(line); line != "" {
			forbidden = append(forbidden, line)
		}
	}
	check := func(name string, b []byte) {
		for i, s := range forbidden {
			if bytes.Contains(b, []byte(s)) {
				t.Errorf("%s holds forbidden text %d (0 is the secrets path, others are key lines)", name, i)
			}
		}
	}
	check("the log", []byte(e.logs.String()))
	stores, err := filepath.Glob(e.cfg.StorePath + "*") // the WAL too
	if err != nil || len(stores) == 0 {
		t.Fatalf("store files = %v, %v", stores, err)
	}
	for _, p := range stores {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		check(filepath.Base(p), b)
	}
	err = filepath.WalkDir(e.forgeRoot(), func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		check(filepath.Base(p), b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
