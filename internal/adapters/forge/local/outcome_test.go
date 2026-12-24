package local_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
)

// portWrites returns the dryRunCalls of the ports.Forge writes and fails when
// one is missing.
func portWrites(t *testing.T) []dryRunCall {
	t.Helper()
	calls := slices.DeleteFunc(dryRunCalls(), func(c dryRunCall) bool { return c.name == "Ingest" })
	typ, mode := reflect.TypeFor[ports.Forge](), reflect.TypeFor[ports.WriteMode]()
	for i := range typ.NumMethod() {
		m := typ.Method(i)
		if m.Type.NumIn() < 2 || m.Type.In(1) != mode {
			continue
		}
		if !slices.ContainsFunc(calls, func(c dryRunCall) bool { return c.name == m.Name }) {
			t.Fatalf("no call for the write %s", m.Name)
		}
	}
	return calls
}

// wantOutcome asserts that err is an error that matches ports.ErrNotApplied
// exactly when notApplied is set.
func wantOutcome(t *testing.T, err error, notApplied bool) {
	t.Helper()
	if err == nil {
		t.Fatal("write succeeded, want an error")
	}
	if got := errors.Is(err, ports.ErrNotApplied); got != notApplied {
		t.Fatalf("error %v: ErrNotApplied = %v, want %v", err, got, notApplied)
	}
}

func TestWrites_RefusedBeforeMutationIsNotApplied(t *testing.T) {
	// The record each write reads first after its argument checks.
	reads := map[string]func(fx dryRunFixture) string{
		"CreateTask":           func(dryRunFixture) string { return "tasks/1.json" },
		"CloseTask":            func(dryRunFixture) string { return "tasks/1.json" },
		"ReopenTask":           func(dryRunFixture) string { return "tasks/1.json" },
		"SetProjectionLabels":  func(dryRunFixture) string { return "tasks/1.json" },
		"PublishChange":        func(fx dryRunFixture) string { return "changes/" + fx.change.ID + ".json" },
		"UpdateChangeBody":     func(fx dryRunFixture) string { return "changes/" + fx.change.ID + ".json" },
		"PostReview":           func(fx dryRunFixture) string { return "changes/" + fx.change.ID + ".json" },
		"RerunChecks":          func(fx dryRunFixture) string { return "checks/" + fx.change.HeadSHA + "/1.json" },
		"Merge":                func(fx dryRunFixture) string { return "changes/" + fx.change.ID + ".json" },
		"UpdateBranchFromBase": func(fx dryRunFixture) string { return "changes/" + fx.change.ID + ".json" },
		"Revert":               func(fx dryRunFixture) string { return "changes/" + fx.change.ID + ".json" },
	}
	for _, c := range portWrites(t) {
		t.Run(c.name, func(t *testing.T) {
			e, f, fx := dryRunEnv(t)
			live := ctx
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			refused := func(name string, mode ports.WriteMode) {
				t.Run(name, func(t *testing.T) {
					before, refs := snapshot(t, e.root()), e.remoteRefs(t)
					_, err := c.call(f, fx, mode)
					wantOutcome(t, err, true)
					sameSnapshot(t, before, snapshot(t, e.root()))
					if got := e.remoteRefs(t); got != refs {
						t.Errorf("remote refs changed: before %q, after %q", refs, got)
					}
				})
			}
			refused("invalid mode", "bogus")
			ctx = canceled
			refused("canceled context", ports.WriteModeLive)
			ctx = live
			read, ok := reads[c.name]
			if !ok {
				t.Fatalf("no record read for %s", c.name)
			}
			e.writeFile(t, read(fx), []byte("{"))
			refused("unreadable record", ports.WriteModeLive)
		})
	}
}

// Refusals by the arguments or by the state of the forge.
func TestWrites_RefusalIsNotApplied(t *testing.T) {
	e, f, fx := dryRunEnv(t)
	const sha = "0123456789abcdef0123456789abcdef01234567"
	noTask := source("task", 99)
	pub := func(edit func(*ports.PublishRequest)) error {
		r := publishReq(fx.key, fx.newBranch, fx.newHead)
		edit(&r)
		_, err := f.PublishChange(ctx, ports.WriteModeLive, r)
		return err
	}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"CreateTask empty title", func() error {
			_, err := f.CreateTask(ctx, ports.WriteModeLive, ports.NewTask{Key: fx.key})
			return err
		}},
		{"CloseTask unknown task", func() error { return f.CloseTask(ctx, ports.WriteModeLive, noTask, "c") }},
		{"ReopenTask unknown task", func() error { return f.ReopenTask(ctx, ports.WriteModeLive, noTask, "c") }},
		{"SetProjectionLabels empty label", func() error {
			return f.SetProjectionLabels(ctx, ports.WriteModeLive, fx.src, []string{""})
		}},
		{"PublishChange empty title", func() error { return pub(func(r *ports.PublishRequest) { r.Title = "" }) }},
		{"PublishChange other tip", func() error { return pub(func(r *ports.PublishRequest) { r.HeadSHA = e.mainSHA }) }},
		{"PublishChange open change on another branch", func() error {
			return pub(func(r *ports.PublishRequest) { r.Key = testKey(t, "existing") })
		}},
		{"UpdateChangeBody unknown change", func() error {
			return f.UpdateChangeBody(ctx, ports.WriteModeLive, "nope", "b")
		}},
		{"UpdateBranchFromBase unknown change", func() error {
			_, err := f.UpdateBranchFromBase(ctx, ports.WriteModeLive, "nope")
			return err
		}},
		{"RerunChecks unknown sha", func() error { return f.RerunChecks(ctx, ports.WriteModeLive, sha) }},
		{"PostReview unknown verdict", func() error {
			return f.PostReview(ctx, ports.WriteModeLive, ports.ReviewPost{
				ChangeID: fx.change.ID, HeadSHA: sha, Reviewer: ports.Identity{ID: "r"}, Verdict: "maybe"})
		}},
		{"Merge behind base", func() error {
			_, err := f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
			return err
		}},
		{"Merge unknown change", func() error {
			_, err := f.Merge(ctx, ports.WriteModeLive, "nope", sha)
			return err
		}},
		{"Revert of no merge", func() error {
			_, err := f.Revert(ctx, ports.WriteModeLive, fx.mergedKey, sha)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, refs := snapshot(t, e.root()), e.remoteRefs(t)
			wantOutcome(t, tc.call(), true)
			sameSnapshot(t, before, snapshot(t, e.root()))
			if got := e.remoteRefs(t); got != refs {
				t.Errorf("remote refs changed: before %q, after %q", refs, got)
			}
		})
	}
	t.Run("fetch fails", func(t *testing.T) {
		if err := os.Rename(e.remote, e.remote+".away"); err != nil {
			t.Fatal(err)
		}
		wantOutcome(t, pub(func(*ports.PublishRequest) {}), true)
		_, err := f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
		wantOutcome(t, err, true)
		_, err = f.UpdateBranchFromBase(ctx, ports.WriteModeLive, fx.change.ID)
		wantOutcome(t, err, true)
		_, err = f.Revert(ctx, ports.WriteModeLive, fx.mergedKey, fx.mergeSHA)
		wantOutcome(t, err, true)
	})
}

// A failed record write is unknown for every write method, also after a
// landed push.
func TestWrites_FailedRecordWriteIsUnknown(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory modes do not restrict root")
	}
	pushes := []string{"Merge", "UpdateBranchFromBase", "Revert"}
	for _, c := range portWrites(t) {
		t.Run(c.name, func(t *testing.T) {
			e, f, fx := dryRunEnv(t)
			if c.name == "Merge" {
				// The merge of dryRunEnv left the change behind its base.
				head, err := f.UpdateBranchFromBase(ctx, ports.WriteModeLive, fx.change.ID)
				if err != nil {
					t.Fatal(err)
				}
				fx.change.HeadSHA = head
			}
			for _, d := range []string{"tasks", "changes", "reviews", "checks/" + fx.change.HeadSHA} {
				dir := e.path(d)
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // lets TempDir remove it
			}
			refs := e.remoteRefs(t)
			_, err := c.call(f, fx, ports.WriteModeLive)
			wantOutcome(t, err, false)
			if pushed := e.remoteRefs(t) != refs; pushed != slices.Contains(pushes, c.name) {
				t.Errorf("remote refs changed = %v", pushed)
			}
		})
	}
}

// interceptPush makes the next Open of e use a git whose push runs the shell
// script body and exits 1. In body, realpush is the push itself, "$REMOTE" the
// bare remote and child REF moves REF to a new commit on top of it. Every
// other git command runs unchanged.
func (e *env) interceptPush(t *testing.T, body string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if real, err = filepath.Abs(real); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := `#!/bin/sh
REAL='` + real + `'
REMOTE='` + e.remote + `'
ispush=
for a in "$@"; do [ "$a" = push ] && ispush=1; done
[ -n "$ispush" ] || exec "$REAL" "$@"
bare() { "$REAL" -C "$REMOTE" -c user.name=test -c user.email=test@example.invalid "$@"; }
child() { bare update-ref "$1" "$(bare commit-tree "$1^{tree}" -p "$1" -m child)"; }
realpush() { "$REAL" "$@"; }
` + strings.ReplaceAll(body, "realpush", `realpush "$@"`) + `
exit 1
`
	p := filepath.Join(dir, "git")
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := git.NewRunner(ctx, p, filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.Git = r
}

// reopenIntercepted reopens the project of fx with interceptPush(body).
func (fx *mergeFixture) reopenIntercepted(t *testing.T, body string) {
	t.Helper()
	fx.e.interceptPush(t, body)
	if err := os.RemoveAll(fx.e.cfg.CloneDir); err != nil {
		t.Fatal(err)
	}
	fx.f = fx.e.open(t)
}

func wantPlainUnknown(t *testing.T, err error) {
	t.Helper()
	wantOutcome(t, err, false)
	if errors.Is(err, ports.ErrBehindBase) || errors.Is(err, ports.ErrHeadMoved) {
		t.Fatalf("error %v is a typed refusal, want a plain one", err)
	}
}

func TestMerge_LostPushAnswer(t *testing.T) {
	for name, body := range map[string]string{
		"tip is the merge":       "realpush",
		"tip contains the merge": "realpush; child refs/heads/main",
		"change head moved too":  "realpush; child refs/heads/feat/a",
	} {
		t.Run(name, func(t *testing.T) {
			fx := newMergeFixture(t)
			fx.reopenIntercepted(t, body)
			merge, err := fx.f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
			if err != nil {
				t.Fatalf("merge: %v", err)
			}
			if got := fx.e.parents(t, merge); !slices.Equal(got, []string{fx.e.mainSHA}) {
				t.Errorf("merge parents = %v, want [%s]", got, fx.e.mainSHA)
			}
			gitOut(t, fx.e.git, fx.e.remote, "merge-base", "--is-ancestor", merge, "refs/heads/"+integrationBranch)
			rec := fx.e.readChange(t, fx.change.ID)
			if rec["state"] != "merged" || rec["mergeSha"] != merge {
				t.Errorf("change record = state %v mergeSha %v, want merged %s", rec["state"], rec["mergeSha"], merge)
			}
			if n := fx.e.attemptCount(t, merge); n != 1 {
				t.Errorf("attempts of the merge = %d, want 1", n)
			}
		})
	}
}

func TestMerge_FailedPush(t *testing.T) {
	for name, body := range map[string]string{
		"nothing moved":     "",
		"change head moved": "child refs/heads/feat/a",
		"remote gone":       `mv "$REMOTE" "$REMOTE.away"`,
		"landed, then gone": `realpush; mv "$REMOTE" "$REMOTE.away"`,
	} {
		t.Run(name, func(t *testing.T) {
			fx := newMergeFixture(t)
			fx.reopenIntercepted(t, body)
			heads := fx.e.checkHeads(t)
			_, err := fx.f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
			wantPlainUnknown(t, err)
			if rec := fx.e.readChange(t, fx.change.ID); rec["state"] != "open" {
				t.Errorf("change state = %v, want open", rec["state"])
			}
			if got := fx.e.checkHeads(t); !slices.Equal(got, heads) {
				t.Errorf("checks heads = %v, want %v", got, heads)
			}
		})
	}
	t.Run("base moved", func(t *testing.T) {
		fx := newMergeFixture(t)
		fx.reopenIntercepted(t, "child refs/heads/main; realpush")
		heads := fx.e.checkHeads(t)
		_, err := fx.f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
		wantOutcome(t, err, true)
		if !errors.Is(err, ports.ErrBehindBase) || errors.Is(err, ports.ErrHeadMoved) {
			t.Fatalf("merge = %v, want ErrBehindBase only", err)
		}
		if got := fx.e.checkHeads(t); !slices.Equal(got, heads) {
			t.Errorf("checks heads = %v, want %v", got, heads)
		}
	})
}

// mergeReadOnly merges the change of fx while the storage directory dir is
// read-only, which must fail as unknown after the push landed. It returns the
// merge commit and leaves dir writable again.
func (fx *mergeFixture) mergeReadOnly(t *testing.T, dir string) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("directory modes do not restrict root")
	}
	p := fx.e.path(dir)
	if err := os.Chmod(p, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o700) }) // lets TempDir remove it
	_, err := fx.f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
	wantPlainUnknown(t, err)
	if err := os.Chmod(p, 0o700); err != nil {
		t.Fatal(err)
	}
	merge := fx.e.remoteTip(t, integrationBranch)
	if got := fx.e.parents(t, merge); !slices.Equal(got, []string{fx.e.mainSHA}) {
		t.Fatalf("integration tip parents = %v, want the merge on [%s]", got, fx.e.mainSHA)
	}
	if got, want := fx.e.treeOn(t, merge), fx.e.treeOn(t, fx.change.HeadSHA); got != want {
		t.Fatalf("integration tip tree = %s, want head tree %s", got, want)
	}
	fx.wantUnmerged(t)
	return merge
}

// wantUnmerged asserts that the change record is open and names no merge.
func (fx *mergeFixture) wantUnmerged(t *testing.T) {
	t.Helper()
	rec := fx.e.readChange(t, fx.change.ID)
	if _, ok := rec["mergeSha"]; ok || rec["state"] != "open" {
		t.Errorf("change record = state %v mergeSha %v, want open without one", rec["state"], rec["mergeSha"])
	}
}

// wantMergeRefused asserts that a repeated Merge is refused, not as a typed
// refusal, and changes neither the storage nor the remote.
func (fx *mergeFixture) wantMergeRefused(t *testing.T) {
	t.Helper()
	before, refs := snapshot(t, fx.e.root()), fx.e.remoteRefs(t)
	_, err := fx.f.Merge(ctx, ports.WriteModeLive, fx.change.ID, fx.change.HeadSHA)
	wantOutcome(t, err, true)
	if errors.Is(err, ports.ErrBehindBase) || errors.Is(err, ports.ErrHeadMoved) {
		t.Errorf("second merge = %v, want a plain refusal", err)
	}
	sameSnapshot(t, before, snapshot(t, fx.e.root()))
	if got := fx.e.remoteRefs(t); got != refs {
		t.Errorf("remote refs changed: before %q, after %q", refs, got)
	}
}

// A landed merge without a check attempt is never recorded as merged.
func TestMerge_AttemptWriteFails(t *testing.T) {
	fx := newMergeFixture(t)
	heads := fx.e.checkHeads(t)
	fx.mergeReadOnly(t, "checks")
	if got := fx.e.checkHeads(t); !slices.Equal(got, heads) {
		t.Errorf("checks heads = %v, want %v", got, heads)
	}
	fx.wantMergeRefused(t)
}

// The failed record write leaves the files of a stop between the two writes:
// the attempt runs, also after a restart, and the change stays open.
func TestMerge_StopBeforeRecord(t *testing.T) {
	fx := newMergeFixture(t)
	merge := fx.mergeReadOnly(t, "changes")
	wantAttempts := func(want ...string) {
		t.Helper()
		if n := fx.e.attemptCount(t, merge); n != len(want) {
			t.Fatalf("attempts of the merge = %d, want %d", n, len(want))
		}
		for i, status := range want {
			if got := fx.e.readAttempt(t, merge, i+1)["status"]; got != status {
				t.Errorf("attempt %d = %v, want %s", i+1, got, status)
			}
		}
	}
	wantAttempts("running")

	fx.f = fx.e.open(t)
	wantAttempts("lost", "running")
	runChecks(t, fx.f)
	wantAttempts("lost", "passed")
	wantCheck(t, readChecks(t, fx.f, merge), merge, true, true, 2)
	fx.wantUnmerged(t)
	fx.wantMergeRefused(t)

	fx.f = fx.e.open(t)
	wantAttempts("lost", "passed")
	fx.wantUnmerged(t)
}

func TestUpdateBranchFromBase_LostPushAnswer(t *testing.T) {
	fx := newSyncFixture(t, "a.txt", "a\n")
	base := fx.e.commitOn(t, integrationBranch, "b.txt", "b\n")
	fx.reopenIntercepted(t, "realpush")
	head, err := fx.f.UpdateBranchFromBase(ctx, ports.WriteModeLive, fx.change.ID)
	if err != nil {
		t.Fatalf("update branch from base: %v", err)
	}
	if got := fx.e.remoteTip(t, "feat/a"); got != head {
		t.Errorf("remote feat/a = %s, want %s", got, head)
	}
	if got := fx.e.parents(t, head); !slices.Equal(got, []string{fx.change.HeadSHA, base}) {
		t.Errorf("head parents = %v", got)
	}
	if got := fx.e.readChange(t, fx.change.ID)["headSha"]; got != head {
		t.Errorf("record head = %v, want %s", got, head)
	}
	if n := fx.e.attemptCount(t, head); n != 1 {
		t.Errorf("attempts of the head = %d, want 1", n)
	}
}

func TestUpdateBranchFromBase_FailedPush(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		headMoved  bool
	}{
		{"nothing moved", "", false},
		{"landed, then moved on", "realpush; child refs/heads/feat/a", false},
		{"branch gone", "bare update-ref -d refs/heads/feat/a", false},
		{"remote gone", `mv "$REMOTE" "$REMOTE.away"`, false},
		{"head moved", "child refs/heads/feat/a; realpush", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newSyncFixture(t, "a.txt", "a\n")
			fx.e.commitOn(t, integrationBranch, "b.txt", "b\n")
			fx.reopenIntercepted(t, tc.body)
			_, err := fx.f.UpdateBranchFromBase(ctx, ports.WriteModeLive, fx.change.ID)
			if tc.headMoved {
				wantOutcome(t, err, true)
				if !errors.Is(err, ports.ErrHeadMoved) {
					t.Fatalf("update branch from base = %v, want ErrHeadMoved", err)
				}
			} else {
				wantPlainUnknown(t, err)
			}
			if got := fx.e.readChange(t, fx.change.ID)["headSha"]; got != fx.change.HeadSHA {
				t.Errorf("record head = %v, want %s", got, fx.change.HeadSHA)
			}
		})
	}
}

func TestRevert_LostPushAnswer(t *testing.T) {
	fx := newRevertFixture(t)
	fx.reopenIntercepted(t, "realpush")
	info, err := fx.f.Revert(ctx, ports.WriteModeLive, fx.key, fx.merge)
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	if got := fx.e.remoteTip(t, revertBranch(fx.merge)); got != info.HeadSHA {
		t.Errorf("remote revert branch = %s, want %s", got, info.HeadSHA)
	}
	if rec := fx.e.readChange(t, info.ID); rec["state"] != "open" || rec["revertOf"] != fx.merge {
		t.Errorf("revert record = %v", rec)
	}
	if n := fx.e.attemptCount(t, info.HeadSHA); n != 1 {
		t.Errorf("attempts of the revert = %d, want 1", n)
	}
}

func TestRevert_FailedPush(t *testing.T) {
	for name, body := range map[string]string{
		"nothing moved":         "",
		"landed, then moved on": "realpush; child refs/heads/BRANCH",
		"branch taken":          "bare update-ref refs/heads/BRANCH refs/heads/main; realpush",
		"remote gone":           `mv "$REMOTE" "$REMOTE.away"`,
	} {
		t.Run(name, func(t *testing.T) {
			fx := newRevertFixture(t)
			fx.reopenIntercepted(t, strings.ReplaceAll(body, "BRANCH", revertBranch(fx.merge)))
			n := len(fx.e.changeFiles(t))
			_, err := fx.f.Revert(ctx, ports.WriteModeLive, fx.key, fx.merge)
			wantPlainUnknown(t, err)
			if got := len(fx.e.changeFiles(t)); got != n {
				t.Errorf("change records = %d, want %d", got, n)
			}
		})
	}
}

// The typed refusals keep their class next to ErrNotApplied.
func TestWrites_TypedRefusalIsNotApplied(t *testing.T) {
	t.Run("sync conflict", func(t *testing.T) {
		fx := newSyncFixture(t, "README", "feature\n")
		fx.e.commitOn(t, integrationBranch, "README", "main\n")
		_, err := fx.f.UpdateBranchFromBase(ctx, ports.WriteModeLive, fx.change.ID)
		wantOutcome(t, err, true)
		var ce *ports.SyncConflictError
		if !errors.As(err, &ce) {
			t.Fatalf("update branch from base = %v, want *SyncConflictError", err)
		}
	})
	t.Run("revert conflict", func(t *testing.T) {
		fx := newRevertFixture(t)
		fx.e.commitOnMain(t, "a.txt", "a changed later\n")
		_, err := fx.f.Revert(ctx, ports.WriteModeLive, fx.key, fx.merge)
		wantOutcome(t, err, true)
		if !errors.Is(err, ports.ErrRevertConflict) {
			t.Fatalf("revert = %v, want ErrRevertConflict", err)
		}
	})
}
