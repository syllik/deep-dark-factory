package daemon_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

const lineHeldIntent = "pending intent left for the owner"

// atMerge runs a new task to the state merge.
func atMerge(t *testing.T) *rerunEnv {
	t.Helper()
	r := newRerunEnv(t, nil)
	r.addInbox(t)
	r.scriptToMerge()
	r.tickUntil(t, 15, model.TaskStateMerge)
	return r
}

// intentsOf returns the intents of op of the task.
func (r *rerunEnv) intentsOf(t *testing.T, op model.IntentOperation) []model.Intent {
	t.Helper()
	ins, err := r.store.ListIntents(t.Context(), r.key)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(ins, func(in model.Intent) bool { return in.Operation != op })
}

// wantIntents checks the status and the error class of every intent of op.
func (r *rerunEnv) wantIntents(t *testing.T, op model.IntentOperation, want ...string) {
	t.Helper()
	var got []string
	for _, in := range r.intentsOf(t, op) {
		got = append(got, strings.TrimSpace(string(in.Status)+" "+in.ErrorClass))
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s intents = %q, want %q; logs:\n%s", op, got, want, r.logs.String())
	}
}

// failTick ticks once a minute later and expects an injected error.
func (r *rerunEnv) failTick(t *testing.T) {
	t.Helper()
	if err := r.clock.Advance(unprovenAfter / 5); err != nil {
		t.Fatal(err)
	}
	if err := r.engine.Tick(t.Context()); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("tick error = %v, want an injected one", err)
	}
}

func (r *rerunEnv) forgeWrites(op model.IntentOperation) int {
	n := 0
	for _, s := range r.rec.eventStrings() {
		if s == "write "+string(op)+" live" {
			n++
		}
	}
	return n
}

// wantState checks the state of the task and that it has no flag.
func (r *rerunEnv) wantState(t *testing.T, state model.TaskState) {
	t.Helper()
	if got := getTask(t, r.engEnv, r.key); got.State != state || len(got.Flags) != 0 {
		t.Fatalf("task = %s %v, want %s without flags; logs:\n%s", got.State, got.Flags, state, r.logs.String())
	}
}

// A merge that was applied but not recorded is found and recorded once, and
// its commit is watched, whatever stopped the daemon in between.
func TestTick_UnrecordedMerge(t *testing.T) {
	const beforeResolve = "before resolve merge"
	crash := func(points ...string) func(*testing.T, *rerunEnv) {
		return func(t *testing.T, r *rerunEnv) {
			for _, p := range points {
				r.crash(t, p)
				r.restartNow(t, nil)
			}
		}
	}
	for _, tc := range []struct {
		name string
		stop func(t *testing.T, r *rerunEnv)
	}{
		{"crash before the resolve", crash(beforeResolve)},
		{"crash after the resolve", crash(crashChange)},
		{"resolve error", func(t *testing.T, r *rerunEnv) {
			r.cs.failResolve = model.IntentOperationMerge
			r.failTick(t)
			r.cs.failResolve = ""
		}},
		{"lost answer", func(t *testing.T, r *rerunEnv) {
			r.fault.loseMerge = true
			r.failTick(t)
		}},
		{"record error", func(t *testing.T, r *rerunEnv) {
			r.cs.failChange = true
			r.failTick(t)
		}},
		{"record error of the reconciliation", func(t *testing.T, r *rerunEnv) {
			r.cs.failResolve = model.IntentOperationMerge
			r.failTick(t)
			r.cs.failResolve, r.cs.failChange = "", true
			r.failTick(t)
		}},
		{"resolve error of the reconciliation", func(t *testing.T, r *rerunEnv) {
			r.cs.failResolve = model.IntentOperationMerge
			r.failTick(t)
			r.failTick(t)
			r.cs.failResolve = ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := atMerge(t)
			tc.stop(t, r)
			r.next(t)
			r.wantState(t, model.TaskStateDone)
			c := storedChange(t, r.engEnv, r.key)
			if tip := mainTip(t, r.engEnv); c.MergeSHA != tip || c.MergedAt == nil || c.Open {
				t.Fatalf("stored change = %+v, want merged as %s", c, tip)
			}
			r.wantIntents(t, model.IntentOperationMerge, "succeeded")
			if in := r.intentsOf(t, model.IntentOperationMerge)[0]; in.NewSHA != c.MergeSHA {
				t.Errorf("merge intent SHA = %q, want %s", in.NewSHA, c.MergeSHA)
			}
			if n := r.forgeWrites(model.IntentOperationMerge); n != 1 {
				t.Errorf("merge calls = %d, want 1", n)
			}
			r.wantCloseComments(t, 1, c.MergeSHA)
			r.red(t)
			if n := r.ci.rerunCount(c.MergeSHA); n != 1 {
				t.Errorf("reruns of the merge commit = %d, want 1", n)
			}
			r.revert(t)
		})
	}
}

// A merge that was not applied is proven so only at unprovenAfter, counted
// from the stored creation time, and then the gate judges the change again.
func TestTick_YoungMergeIntentStaysPending(t *testing.T) {
	r := atMerge(t)
	r.crash(t, "after create merge")
	pushBase(t, r.engEnv, map[string]string{"other.txt": "other\n"})
	r.restartNow(t, nil)
	for i := range 4 {
		if i == 2 {
			r.restartNow(t, nil)
		}
		r.next(t)
		r.wantState(t, model.TaskStateMerge)
		r.wantIntents(t, model.IntentOperationMerge, "pending")
	}
	r.next(t)
	r.wantIntents(t, model.IntentOperationMerge, "failed not-applied")
	r.wantIntents(t, model.IntentOperationUpdateBranch, "succeeded")
	r.wantState(t, model.TaskStateCI)
	if n := r.forgeWrites(model.IntentOperationMerge); n != 0 {
		t.Errorf("merge calls = %d, want 0", n)
	}
}

// A squash commit on the integration branch whose forge record still says open
// is never merged again; the owner is asked once, and a later proof records it.
// forge-local leaves this state when it stops between its check attempt and its
// change record.
func TestTick_LandedMergeWithOpenRecord(t *testing.T) {
	r := atMerge(t)
	r.crash(t, "before resolve merge")
	sha, c := mainTip(t, r.engEnv), storedChange(t, r.engEnv, r.key)
	editChangeRecord(t, r.engEnv, c.ID, "state", "open")
	editChangeRecord(t, r.engEnv, c.ID, "mergeSha", "")
	r.restartNow(t, nil)
	for range 4 {
		r.next(t)
		r.wantState(t, model.TaskStateMerge)
	}
	task := r.next(t)
	wantOwner(t, task, model.TaskStateMerge)
	for range 3 {
		if got := r.next(t); !got.UpdatedAt.Equal(task.UpdatedAt) {
			t.Error("a later tick wrote the task")
		}
	}
	r.wantIntents(t, model.IntentOperationMerge, "pending")
	if n := len(logLines(r.logs, lineHeldIntent)); n != 1 {
		t.Errorf("lines of a held intent = %d, want 1", n)
	}
	if n := r.forgeWrites(model.IntentOperationMerge); n != 1 {
		t.Errorf("merge calls = %d, want 1", n)
	}
	if got := storedChange(t, r.engEnv, r.key); got.MergeSHA != "" {
		t.Errorf("stored change = %+v, want unmerged", got)
	}

	editChangeRecord(t, r.engEnv, c.ID, "mergeSha", sha)
	editChangeRecord(t, r.engEnv, c.ID, "state", "merged")
	wantOwner(t, r.next(t), model.TaskStateMerge)
	r.wantIntents(t, model.IntentOperationMerge, "succeeded")
	if got := storedChange(t, r.engEnv, r.key); got.MergeSHA != sha || got.Open {
		t.Errorf("stored change = %+v, want merged as %s", got, sha)
	}
}

// A landed merge whose check attempt could not be written never ends in done,
// where nobody would watch its commit: the owner gets it.
func TestTick_MergeWithoutCheckAttempt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory modes do not restrict root")
	}
	r := atMerge(t)
	was := mainTip(t, r.engEnv)
	checks := filepath.Join(r.dataDir, "forge-local", engProject, "checks")
	if err := os.Chmod(checks, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(checks, 0o700) }) // lets TempDir remove it
	if err := r.engine.Tick(t.Context()); err == nil {
		t.Fatal("tick succeeded, want the error of the attempt write")
	}
	if err := os.Chmod(checks, 0o700); err != nil {
		t.Fatal(err)
	}
	if mainTip(t, r.engEnv) == was {
		t.Fatal("the merge did not land")
	}
	for range 4 {
		r.next(t)
		r.wantState(t, model.TaskStateMerge)
	}
	for range 2 {
		wantOwner(t, r.next(t), model.TaskStateMerge)
	}
	r.wantIntents(t, model.IntentOperationMerge, "pending")
	if n := r.forgeWrites(model.IntentOperationMerge); n != 1 {
		t.Errorf("merge calls = %d, want 1", n)
	}
	if c := storedChange(t, r.engEnv, r.key); c.MergeSHA != "" {
		t.Errorf("stored change = %+v, want no merge", c)
	}
}

func TestTick_MergeIntentWithoutMerge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(t *testing.T, r *rerunEnv, id string)
		flag   model.TaskFlag
		intent string
	}{
		{"merged with another head", func(t *testing.T, r *rerunEnv, id string) {
			editChangeRecord(t, r.engEnv, id, "headSha", strings.Repeat("d", 40))
			editChangeRecord(t, r.engEnv, id, "mergeSha", mainTip(t, r.engEnv))
			editChangeRecord(t, r.engEnv, id, "state", "merged")
		}, model.TaskFlagNeedsOwner, "pending"},
		{"merged as an unreadable commit", func(t *testing.T, r *rerunEnv, id string) {
			editChangeRecord(t, r.engEnv, id, "mergeSha", strings.Repeat("e", 40))
			editChangeRecord(t, r.engEnv, id, "state", "merged")
		}, model.TaskFlagNeedsOwner, "pending"},
		{"closed without a merge", func(t *testing.T, r *rerunEnv, id string) {
			editChangeRecord(t, r.engEnv, id, "state", "closed")
		}, model.TaskFlagHold, "failed not-applied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := atMerge(t)
			r.crash(t, "after create merge")
			tc.edit(t, r, storedChange(t, r.engEnv, r.key).ID)
			r.restart(t, nil)
			if got := r.next(t); got.State != model.TaskStateMerge || !slices.Equal(got.Flags, []model.TaskFlag{tc.flag}) {
				t.Errorf("task = %s %v, want merge with %s", got.State, got.Flags, tc.flag)
			}
			r.wantIntents(t, model.IntentOperationMerge, tc.intent)
			if c := storedChange(t, r.engEnv, r.key); c.MergeSHA != "" {
				t.Errorf("stored change = %+v, want no merge", c)
			}
			if n := r.forgeWrites(model.IntentOperationMerge); n != 0 {
				t.Errorf("merge calls = %d, want 0", n)
			}
		})
	}
}

// humanSync merges the base into the change branch as a human, with files
// added to the merge commit, and moves the forge record to it.
func humanSync(t *testing.T, r *rerunEnv, files map[string]string) string {
	t.Helper()
	c := storedChange(t, r.engEnv, r.key)
	work := workClone(t, r.engEnv)
	engGit(t, r.git, work, "fetch", "-q", "origin", "refs/heads/"+c.Branch)
	engGit(t, r.git, work, "checkout", "-q", "-b", "human", "FETCH_HEAD")
	engGit(t, r.git, work, "merge", "-q", "--no-commit", "--no-ff", "origin/"+engBranch)
	writeFiles(t, work, files)
	engGit(t, r.git, work, "add", "-A")
	engGit(t, r.git, work, "commit", "-q", "-m", "sync")
	engGit(t, r.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+c.Branch)
	head := engGit(t, r.git, work, "rev-parse", "HEAD")
	editChangeRecord(t, r.engEnv, c.ID, "headSha", head)
	return head
}

// Only the exact clean merge of the base is taken as the update of a branch,
// and it carries no approval over, because a human may have made it.
func TestTick_PendingUpdateBranch(t *testing.T) {
	t.Run("clean merge", func(t *testing.T) {
		r := atMerge(t)
		old := storedChange(t, r.engEnv, r.key)
		pushBase(t, r.engEnv, map[string]string{"other.txt": "other\n"})
		r.crash(t, "after create update-branch")
		head := humanSync(t, r, nil)
		r.restartNow(t, nil)
		r.wantIntents(t, model.IntentOperationUpdateBranch, "succeeded")
		c := storedChange(t, r.engEnv, r.key)
		if c.HeadSHA != head || c.PatchID != old.PatchID || c.Revision != old.Revision || !c.CISince.After(*old.CISince) {
			t.Errorf("stored change = %+v, want the head %s with a new CI wait", c, head)
		}
		if n := baseMerges(t, r.engEnv, c); n != 0 {
			t.Errorf("base merges = %d, want 0", n)
		}
		scriptR1(r.engEnv, reviewerApprove)
		r.until(t, model.TaskStateDone)
		if n := roleCalls(r.engEnv, model.RoleR1); n != 2 {
			t.Errorf("r1 calls = %d, want 2: the new head is reviewed again", n)
		}
	})
	t.Run("merge with extra content", func(t *testing.T) {
		r := atMerge(t)
		old := storedChange(t, r.engEnv, r.key)
		pushBase(t, r.engEnv, map[string]string{"other.txt": "other\n"})
		r.crash(t, "after create update-branch")
		humanSync(t, r, map[string]string{"extra.txt": "extra\n"})
		r.restartNow(t, nil)
		r.wantState(t, model.TaskStateMerge)
		r.restart(t, nil)
		wantOwner(t, getTask(t, r.engEnv, r.key), model.TaskStateMerge)
		r.wantIntents(t, model.IntentOperationUpdateBranch, "pending")
		if c := storedChange(t, r.engEnv, r.key); c.HeadSHA != old.HeadSHA || baseMerges(t, r.engEnv, c) != 0 {
			t.Errorf("stored change = %+v, want the old head and no base merge", c)
		}
	})
	t.Run("branch moved, record still at the old head", func(t *testing.T) {
		r := atMerge(t)
		old := storedChange(t, r.engEnv, r.key)
		pushBase(t, r.engEnv, map[string]string{"other.txt": "other\n"})
		r.crash(t, "after create update-branch")
		humanSync(t, r, nil)
		editChangeRecord(t, r.engEnv, old.ID, "headSha", old.HeadSHA)
		r.restart(t, nil)
		wantOwner(t, r.next(t), model.TaskStateMerge)
		r.wantIntents(t, model.IntentOperationUpdateBranch, "pending")
	})
}

// A base merge the forge answered but the store lost is recorded as DDF's own.
func TestTick_UnrecordedBaseMerge(t *testing.T) {
	for _, point := range []string{"after resolve update-branch", crashChange} {
		t.Run(point, func(t *testing.T) {
			r := atMerge(t)
			pushBase(t, r.engEnv, map[string]string{"other.txt": "other\n"})
			r.crash(t, point)
			r.restartNow(t, nil)
			r.next(t)
			r.wantState(t, model.TaskStateCI)
			if n := baseMerges(t, r.engEnv, storedChange(t, r.engEnv, r.key)); n != 1 {
				t.Errorf("base merges = %d, want 1", n)
			}
			r.until(t, model.TaskStateDone)
			r.wantIntents(t, model.IntentOperationUpdateBranch, "succeeded")
			if n := roleCalls(r.engEnv, model.RoleR1); n != 1 {
				t.Errorf("r1 calls = %d, want 1", n)
			}
		})
	}
	t.Run("commit no longer readable", func(t *testing.T) {
		r := atMerge(t)
		pushBase(t, r.engEnv, map[string]string{"other.txt": "other\n"})
		old := storedChange(t, r.engEnv, r.key)
		in := model.Intent{ID: "lost", Key: r.key, Operation: model.IntentOperationUpdateBranch, Status: model.IntentStatusPending,
			Marker: daemon.Marker(r.key), Args: []byte(`{"changeId":"` + old.ID + `","oldHead":"` + old.HeadSHA + `"}`),
			TargetRef: "refs/heads/" + old.Branch, ExpectedOldSHA: old.HeadSHA, CreatedAt: r.clock.Now()}
		if err := r.store.CreateIntent(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		if err := r.store.ResolveIntent(t.Context(), in.ID, model.IntentStatusSucceeded, store.IntentOutcome{ObjectID: old.ID, NewSHA: strings.Repeat("e", 40)}, r.clock.Now()); err != nil {
			t.Fatal(err)
		}
		wantOwner(t, r.next(t), model.TaskStateMerge)
	})
}

// Reconciliation runs while paused and writes nothing to the forge; without a
// pending intent it does not even fetch.
func TestTick_ReconcileWhilePaused(t *testing.T) {
	r := atMerge(t)
	r.crash(t, "after create merge")
	r.restartNow(t, nil)
	if err := r.engine.Pause(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}
	if err := r.clock.Advance(unprovenAfter); err != nil {
		t.Fatal(err)
	}
	calls := len(r.rec.eventStrings())
	r.next(t)
	if got := r.rec.eventStrings()[calls:]; !slices.Equal(got, []string{"resolve merge failed"}) {
		t.Errorf("calls while paused = %q, want one resolve", got)
	}
	r.wantState(t, model.TaskStateMerge)

	clone := func() string {
		return engGit(t, r.git, r.settings.CloneDir, "rev-parse", "refs/heads/"+engBranch)
	}
	was := clone()
	if tip := pushBase(t, r.engEnv, map[string]string{"other.txt": "other\n"}); tip == was {
		t.Fatal("the base did not move")
	}
	r.next(t)
	if got := clone(); got != was {
		t.Errorf("clone tip = %s, want %s: no fetch without a pending intent", got, was)
	}
}

// A close-task that is pending stops the revert watch only until the state of
// the forge task is known; a missing forge task needs no owner.
func TestTick_PendingCloseKeepsRevertWatch(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		missing    bool
	}{
		{name: "closed", want: "succeeded"},
		{name: "missing", want: "failed unproven", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := atMerge(t)
			r.cs.failResolve = model.IntentOperationCloseTask
			r.failTick(t)
			r.cs.failResolve = ""
			r.wantState(t, model.TaskStateDone)
			r.wantIntents(t, model.IntentOperationCloseTask, "pending")
			if tc.missing {
				if err := os.Remove(filepath.Join(r.dataDir, "forge-local", engProject, "tasks", "1.json")); err != nil {
					t.Fatal(err)
				}
				if err := r.clock.Advance(unprovenAfter); err != nil {
					t.Fatal(err)
				}
			}
			sha := r.lastMerge(t)
			r.red(t)
			r.wantState(t, model.TaskStateDone)
			r.wantIntents(t, model.IntentOperationCloseTask, tc.want)
			if n := r.ci.rerunCount(sha); n != 1 {
				t.Errorf("reruns of the merge commit = %d, want 1", n)
			}
		})
	}
}

func TestTick_RevertIntentEnds(t *testing.T) {
	const op = model.IntentOperationRevert
	redOnce := func(t *testing.T) *rerunEnv {
		t.Helper()
		r := newRerunEnv(t, nil)
		doneWithMerge(t, r.engEnv)
		r.red(t)
		return r
	}
	for _, point := range []string{"before resolve revert", "after resolve revert", "resolve error"} {
		t.Run(point, func(t *testing.T) {
			r := redOnce(t)
			if point == "resolve error" {
				r.cs.failResolve = op
				r.next(t)
				r.cs.failResolve = ""
				r.wantState(t, model.TaskStateDone)
				r.wantIntents(t, op, "pending")
				if n := len(logLines(r.logs, "level=WARN", "revert")); n != 1 {
					t.Errorf("revert warnings = %d, want 1; logs:\n%s", n, r.logs.String())
				}
			} else {
				r.crash(t, point)
				r.restartNow(t, nil)
			}
			wantReadyOwner(t, r.next(t))
			r.wantIntents(t, op, "succeeded")
			r.wantIntents(t, model.IntentOperationReopenTask, "succeeded")
			if rv := r.changesOf(t, model.ChangeKindRevert); len(rv) != 1 || !rv[0].Open || rv[0].PatchID == "" {
				t.Errorf("stored reverts = %+v, want one open", rv)
			}
		})
	}
	t.Run("not applied", func(t *testing.T) {
		r := redOnce(t)
		sha := r.lastMerge(t)
		r.crash(t, "after create revert")
		r.restartNow(t, nil)
		r.next(t)
		r.wantState(t, model.TaskStateDone)
		// The flag is stored before the resolve, so a crash between them asks once.
		if err := r.clock.Advance(unprovenAfter); err != nil {
			t.Fatal(err)
		}
		r.crash(t, "before resolve revert")
		wantOwner(t, getTask(t, r.engEnv, r.key), model.TaskStateDone)
		r.restartNow(t, nil)
		wantOwner(t, r.next(t), model.TaskStateDone)
		r.wantIntents(t, op, "failed not-applied")
		if n := len(logLines(r.logs, "task flagged", "revert of merge commit "+sha+" failed")); n != 1 {
			t.Errorf("flag lines = %d, want 1", n)
		}
		if n := len(logLines(r.logs, "task flagged", "a revert branch without a change record may be on the remote")); n != 1 {
			t.Errorf("flag lines naming the revert branch = %d, want 1; logs:\n%s", n, r.logs.String())
		}
	})
	// moveRevert adds a commit to the open revert change on the forge.
	moveRevert := func(t *testing.T, r *rerunEnv) {
		t.Helper()
		info, found, err := r.forge.FindChangeByTaskKey(t.Context(), r.key)
		if err != nil || !found {
			t.Fatalf("forge change: %v, %v", found, err)
		}
		work := workClone(t, r.engEnv)
		engGit(t, r.git, work, "fetch", "-q", "origin", info.Branch)
		engGit(t, r.git, work, "checkout", "-q", "FETCH_HEAD")
		writeFiles(t, work, map[string]string{"more.txt": "more\n"})
		engGit(t, r.git, work, "add", "-A")
		engGit(t, r.git, work, "commit", "-q", "-m", "more")
		engGit(t, r.git, work, "push", "-q", "origin", "HEAD:refs/heads/"+info.Branch)
		editChangeRecord(t, r.engEnv, info.ID, "headSha", engGit(t, r.git, work, "rev-parse", "HEAD"))
	}
	t.Run("moved after the resolve", func(t *testing.T) {
		r := redOnce(t)
		sha := r.lastMerge(t)
		r.crash(t, "after resolve revert")
		moveRevert(t, r)
		r.restartNow(t, nil)
		wantOwner(t, r.next(t), model.TaskStateDone)
		r.wantIntents(t, op, "succeeded")
		if n := r.forgeWrites(op); n != 1 {
			t.Errorf("revert calls = %d, want 1", n)
		}
		if n := len(logLines(r.logs, "task flagged", sha)); n != 1 {
			t.Errorf("flag lines naming the merge commit = %d, want 1; logs:\n%s", n, r.logs.String())
		}
	})
	// unreadable leaves an opened revert that is not stored and whose head git
	// cannot read. restore sets the head back.
	unreadable := func(t *testing.T) (r *rerunEnv, restore func()) {
		t.Helper()
		r = redOnce(t)
		r.crash(t, "after resolve revert")
		info, found, err := r.forge.FindChangeByTaskKey(t.Context(), r.key)
		if err != nil || !found {
			t.Fatalf("forge change: %v, %v", found, err)
		}
		editChangeRecord(t, r.engEnv, info.ID, "headSha", strings.Repeat("e", 40))
		r.restartNow(t, nil)
		for range 2 {
			r.next(t)
			r.wantState(t, model.TaskStateDone)
		}
		return r, func() { editChangeRecord(t, r.engEnv, info.ID, "headSha", info.HeadSHA) }
	}
	wantOneRevertCall := func(t *testing.T, r *rerunEnv) {
		t.Helper()
		r.wantIntents(t, op, "succeeded")
		if n := r.forgeWrites(op); n != 1 {
			t.Errorf("revert calls = %d, want 1", n)
		}
	}
	t.Run("unreadable for a while", func(t *testing.T) {
		r, restore := unreadable(t)
		wantOneRevertCall(t, r)
		restore()
		wantReadyOwner(t, r.next(t))
		if rv := r.changesOf(t, model.ChangeKindRevert); len(rv) != 1 || !rv[0].Open {
			t.Errorf("stored reverts = %+v, want one open", rv)
		}
		wantOneRevertCall(t, r)
	})
	t.Run("unreadable until the window ends", func(t *testing.T) {
		r, _ := unreadable(t)
		if err := r.clock.Advance(lifecycle.RevertRedWindow); err != nil {
			t.Fatal(err)
		}
		wantOwner(t, r.next(t), model.TaskStateDone)
		if rv := r.changesOf(t, model.ChangeKindRevert); len(rv) != 0 {
			t.Errorf("stored reverts = %+v, want none", rv)
		}
		wantOneRevertCall(t, r)
	})
	t.Run("another open change", func(t *testing.T) {
		r := redOnce(t)
		r.crash(t, "before resolve revert")
		moveRevert(t, r)
		r.restart(t, nil)
		wantOwner(t, r.next(t), model.TaskStateDone)
		r.wantIntents(t, op, "pending")
		if rv := r.changesOf(t, model.ChangeKindRevert); len(rv) != 0 {
			t.Errorf("stored reverts = %+v, want none", rv)
		}
	})
}

// A reopened task gets one comment: the reopen is repeated only when it was
// not applied.
func TestTick_ReopenIntentEnds(t *testing.T) {
	const op = model.IntentOperationReopenTask
	for _, tc := range []struct {
		point string
		want  []string
	}{
		{"after create reopen-task", []string{"failed not-applied", "succeeded"}},
		{"before resolve reopen-task", []string{"succeeded"}},
		{"after resolve reopen-task", []string{"succeeded"}},
		{"resolve error", []string{"succeeded"}},
	} {
		t.Run(tc.point, func(t *testing.T) {
			r := newRerunEnv(t, nil)
			doneWithMerge(t, r.engEnv)
			r.red(t)
			if tc.point == "resolve error" {
				r.cs.failResolve = op
				r.failTick(t)
				r.cs.failResolve = ""
			} else {
				r.crash(t, tc.point)
				r.restart(t, nil)
			}
			wantReadyOwner(t, r.next(t))
			r.wantIntents(t, op, tc.want...)
			if n := r.forgeWrites(op); n != 1 {
				t.Errorf("reopen calls = %d, want 1", n)
			}
		})
	}
}

// A post-review intent has no proof and needs none: the stored review counts.
func TestTick_PendingPostReviewGoesOn(t *testing.T) {
	r := newRerunEnv(t, nil)
	r.addInbox(t)
	r.scriptToMerge()
	r.tickUntil(t, 3, model.TaskStatePlanning)
	r.crash(t, "after create post-review")
	r.restartNow(t, nil)
	r.wantIntents(t, model.IntentOperationPostReview, "failed unproven")
	scriptR1(r.engEnv, reviewerApprove)
	r.until(t, model.TaskStateDone)
}

// A child the forge created is found by its marker, not created again.
func TestTick_PendingCreateTask(t *testing.T) {
	for _, tc := range []struct {
		point string
		want  []string
	}{
		{"after create create-task", []string{"failed not-applied", "succeeded", "succeeded"}},
		{"before resolve create-task", []string{"succeeded", "succeeded"}},
		{"after resolve create-task", []string{"succeeded", "succeeded"}},
	} {
		t.Run(tc.point, func(t *testing.T) {
			r := newRerunEnv(t, nil)
			r.addInbox(t)
			r.agent.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(2)})
			r.tickUntil(t, 3, model.TaskStatePlanning)
			r.crash(t, tc.point)
			r.restart(t, nil)
			r.next(t)
			r.wantIntents(t, model.IntentOperationCreateTask, tc.want...)
			checkChildren(t, r.engEnv, r.key, 2)
			if n := r.forgeWrites(model.IntentOperationCreateTask); n != 2 {
				t.Errorf("create calls = %d, want 2", n)
			}
		})
	}
}
