package local_test

import (
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/forge/local"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
	"github.com/syllik/deep-dark-factory/test/sshserver"
)

// overSSH makes the next Open of e reach the same bare repository through an
// sshd. The work repository keeps its file remote.
func (e *env) overSSH(t *testing.T) *sshserver.Server {
	t.Helper()
	srv := sshserver.Start(t)
	r, err := e.git.WithSSH(t.Context(), srv.SSH(t))
	if err != nil {
		t.Fatalf("WithSSH: %v", err)
	}
	e.cfg.Git, e.cfg.RemoteURL = r, srv.URL(e.remote)
	return srv
}

// reopenOverSSH reopens the project of fx on a new clone over ssh.
func (fx *mergeFixture) reopenOverSSH(t *testing.T) *sshserver.Server {
	t.Helper()
	srv := fx.e.overSSH(t)
	if err := os.RemoveAll(fx.e.cfg.CloneDir); err != nil {
		t.Fatal(err)
	}
	fx.f = fx.e.open(t)
	return srv
}

func TestSSH_OpenClonesThenFetches(t *testing.T) {
	e := newEnv(t)
	srv := e.overSSH(t)
	e.open(t)
	if got := gitOut(t, e.git, e.cfg.CloneDir, "rev-parse", "refs/heads/main"); got != e.mainSHA {
		t.Fatalf("clone main = %s, want %s", got, e.mainSHA)
	}
	head := e.commitOn(t, "feature", "f.txt", "feature\n")
	n := srv.Connections()
	e.open(t)
	if got := gitOut(t, e.git, e.cfg.CloneDir, "rev-parse", "refs/heads/feature"); got != head {
		t.Errorf("clone feature = %s, want %s", got, head)
	}
	if got := srv.Connections() - n; got != 1 {
		t.Errorf("the second Open made %d connections, want 1", got)
	}
}

// Publish, update from base, merge and revert give the same results over
// both kinds of remote.
func TestSSH_SameResultsAsFile(t *testing.T) {
	for _, kind := range []string{"file", "ssh"} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			if kind == "ssh" {
				e.overSSH(t)
			}
			f := e.open(t)
			key := testKey(t, "1")
			createTask(t, f, key, "Task one")
			head := e.commitOn(t, "feat/a", "a.txt", "a\n")
			change := publish(t, f, publishReq(key, "feat/a", head))
			if !change.Open || change.HeadSHA != head || e.attemptCount(t, head) != 1 {
				t.Fatalf("published change = %+v with %d attempts", change, e.attemptCount(t, head))
			}
			base := e.commitOn(t, integrationBranch, "b.txt", "b\n")
			if _, err := f.Merge(ctx, ports.WriteModeLive, change.ID, head); !errors.Is(err, ports.ErrBehindBase) {
				t.Fatalf("merge behind base = %v, want ErrBehindBase", err)
			}
			synced, err := f.UpdateBranchFromBase(ctx, ports.WriteModeLive, change.ID)
			if err != nil {
				t.Fatalf("update branch from base: %v", err)
			}
			if got := e.parents(t, synced); !slices.Equal(got, []string{head, base}) || e.remoteTip(t, "feat/a") != synced {
				t.Errorf("synced head parents = %v, want [%s %s] at the tip of feat/a", got, head, base)
			}
			merge, err := f.Merge(ctx, ports.WriteModeLive, change.ID, synced)
			if err != nil {
				t.Fatalf("merge: %v", err)
			}
			if got := e.parents(t, merge); !slices.Equal(got, []string{base}) || e.remoteTip(t, integrationBranch) != merge ||
				e.treeOn(t, merge) != e.treeOn(t, synced) {
				t.Errorf("merge %s: parents %v, want [%s], the tree of the head and the integration tip", merge, got, base)
			}
			if rec := e.readChange(t, change.ID); rec["state"] != "merged" || rec["mergeSha"] != merge {
				t.Errorf("change record = %v", rec)
			}
			revert, err := f.Revert(ctx, ports.WriteModeLive, key, merge)
			if err != nil {
				t.Fatalf("revert: %v", err)
			}
			if got := e.parents(t, revert.HeadSHA); !slices.Equal(got, []string{merge}) || !revert.Open ||
				revert.Branch != revertBranch(merge) || e.remoteTip(t, revert.Branch) != revert.HeadSHA {
				t.Errorf("revert = %+v with parents %v", revert, got)
			}
			if got, want := e.treeOn(t, revert.HeadSHA), e.treeOn(t, base); got != want {
				t.Errorf("revert tree = %s, want %s", got, want)
			}
			for _, sha := range []string{synced, merge, revert.HeadSHA} {
				if n := e.attemptCount(t, sha); n != 1 {
					t.Errorf("attempts of %s = %d, want 1", sha, n)
				}
			}
		})
	}
}

// The lease refuses a base that moves after the last fetch.
func TestSSH_BaseMoved(t *testing.T) {
	fx := newMergeFixture(t)
	fx.reopenOverSSH(t)
	var tip string
	local.SetBeforeMergePush(fx.f, func() { tip = fx.e.commitOn(t, integrationBranch, "b.txt", "b\n") })
	_, err := fx.f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
	wantOutcome(t, err, true)
	if !errors.Is(err, ports.ErrBehindBase) {
		t.Errorf("merge = %v, want ErrBehindBase", err)
	}
	if got := fx.e.remoteTip(t, integrationBranch); got != tip {
		t.Errorf("integration tip = %s, want %s", got, tip)
	}
	fx.wantUnmerged(t)
}

// sshWrite is one write that pushes, on a project opened over ssh.
type sshWrite struct {
	e *env
	// call runs the write and returns the pushed commit.
	call func() (string, error)
	// branch is the branch the write pushes.
	branch string
	// recorded reports whether the storage has the result sha.
	recorded func(t *testing.T, sha string) bool
	srv      *sshserver.Server
}

func sshWrites() map[string]func(t *testing.T) sshWrite {
	return map[string]func(t *testing.T) sshWrite{
		"merge": func(t *testing.T) sshWrite {
			fx := newMergeFixture(t)
			w := sshWrite{e: fx.e, branch: integrationBranch, srv: fx.reopenOverSSH(t)}
			w.call = func() (string, error) {
				return fx.f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
			}
			w.recorded = func(t *testing.T, sha string) bool {
				rec := fx.e.readChange(t, fx.change.ID)
				return rec["state"] == "merged" && (sha == "" || rec["mergeSha"] == sha)
			}
			return w
		},
		"update from base": func(t *testing.T) sshWrite {
			fx := newSyncFixture(t, "a.txt", "a\n")
			fx.e.commitOn(t, integrationBranch, "b.txt", "b\n")
			w := sshWrite{e: fx.e, branch: "feat/a", srv: fx.reopenOverSSH(t)}
			w.call = func() (string, error) {
				return fx.f.UpdateBranchFromBase(ctx, ports.WriteModeLive, fx.change.ID)
			}
			w.recorded = func(t *testing.T, sha string) bool {
				head := fx.e.readChange(t, fx.change.ID)["headSha"]
				return head != fx.change.HeadSHA && (sha == "" || head == sha)
			}
			return w
		},
		"revert": func(t *testing.T) sshWrite {
			fx := newRevertFixture(t)
			w := sshWrite{e: fx.e, branch: revertBranch(fx.merge), srv: fx.reopenOverSSH(t)}
			w.call = func() (string, error) {
				info, err := fx.f.Revert(ctx, ports.WriteModeLive, fx.key, fx.merge)
				return info.HeadSHA, err
			}
			w.recorded = func(t *testing.T, sha string) bool {
				return len(fx.e.changeFiles(t)) == 2
			}
			return w
		},
	}
}

func TestSSH_LostConnection(t *testing.T) {
	for name, setup := range sshWrites() {
		t.Run(name+"/before the write", func(t *testing.T) {
			w := setup(t)
			w.srv.Break(t, w.e.remote, sshserver.FaultBeforeWrite)
			refs, heads := w.e.remoteRefs(t), w.e.checkHeads(t)
			_, err := w.call()
			wantPlainUnknown(t, err)
			if got := w.e.remoteRefs(t); got != refs {
				t.Errorf("remote refs changed: before %q, after %q", refs, got)
			}
			if got := w.e.checkHeads(t); !slices.Equal(got, heads) || w.recorded(t, "") {
				t.Errorf("the storage records a write that did not land")
			}
		})
		t.Run(name+"/after the write", func(t *testing.T) {
			w := setup(t)
			w.srv.Break(t, w.e.remote, sshserver.FaultAfterWrite)
			sha, err := w.call()
			if err != nil {
				t.Fatalf("write: %v", err)
			}
			if got := w.e.remoteTip(t, w.branch); got != sha {
				t.Errorf("remote %s = %s, want %s", w.branch, got, sha)
			}
			if !w.recorded(t, sha) {
				t.Error("the storage lacks the write")
			}
			if n := w.e.attemptCount(t, sha); n != 1 {
				t.Errorf("attempts = %d, want 1", n)
			}
		})
		t.Run(name+"/after the write and server gone", func(t *testing.T) {
			w := setup(t)
			w.srv.Break(t, w.e.remote, sshserver.FaultAfterWriteGone)
			refs, heads := w.e.remoteRefs(t), w.e.checkHeads(t)
			_, err := w.call()
			wantPlainUnknown(t, err)
			if got := w.e.remoteRefs(t); got == refs {
				t.Error("the write did not land")
			}
			if got := w.e.checkHeads(t); !slices.Equal(got, heads) || w.recorded(t, "") {
				t.Error("the storage records a write of unknown outcome")
			}
		})
		t.Run(name+"/server gone before the push", func(t *testing.T) {
			w := setup(t)
			w.srv.SetRefuse(t, true)
			refs := w.e.remoteRefs(t)
			_, err := w.call()
			wantOutcome(t, err, true)
			if got := w.e.remoteRefs(t); got != refs || w.recorded(t, "") {
				t.Error("a refused write changed something")
			}
		})
	}
}

// A push that runs into the time limit is unknown at once: no fetch follows.
func TestSSH_PushTimeout(t *testing.T) {
	fx := newMergeFixture(t)
	srv := fx.e.overSSH(t)
	s := srv.SSH(t)
	s.Timeout = 5 * time.Second
	r, err := fx.e.git.WithSSH(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	fx.e.cfg.Git = r
	if err := os.RemoveAll(fx.e.cfg.CloneDir); err != nil {
		t.Fatal(err)
	}
	fx.f = fx.e.open(t)
	srv.HangPush(t, true)
	n := srv.Connections()
	_, err = fx.f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
	wantPlainUnknown(t, err)
	if !errors.Is(err, git.ErrRemoteTimeout) {
		t.Errorf("merge = %v, want ErrRemoteTimeout", err)
	}
	if got := srv.Connections() - n; got != 3 {
		t.Errorf("the merge made %d connections, want two fetches and one push", got)
	}
	fx.wantUnmerged(t)
}
