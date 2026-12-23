package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy/signature"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// probeTicks is how many ticks after a refusal a probe keeps ticking to
// show the task still does not reach done.
const probeTicks = 4

// probeSigner returns a signer over the PEM PKCS#8 Ed25519 key of seed
// byte b; b 7 is the daemon's review-signing key (signingKey).
func probeSigner(t *testing.T, b byte) *signature.Signer {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{b}, ed25519.SeedSize))
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	s, err := signature.NewSigner(ports.NewSecret(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// probePayload is the signed payload of stored review r of the inbox task.
func (e *env) probePayload(t *testing.T, r model.Review) signature.Payload {
	t.Helper()
	task, found := e.task(t)
	if !found {
		t.Fatal("task not in the store")
	}
	return signature.Payload{
		Version: signature.Version, KeyID: r.KeyID, TaskKey: e.key, Forge: task.Forge, Repository: task.Repository,
		ChangeID: r.ChangeID, Head: r.HeadSHA, Role: r.Role, Round: r.Round, Verdict: r.Verdict,
		BlockingCount: r.BlockingCount, FindingsDigest: r.FindingsDigest,
	}
}

// probeStoredR1 returns the one stored review of the change, an r1
// approval.
func (e *env) probeStoredR1(t *testing.T) model.Review {
	t.Helper()
	reviews, err := e.obs.ListReviews(t.Context(), e.key, e.change(t).ID)
	if err != nil || len(reviews) != 1 || reviews[0].Role != model.RoleR1 || reviews[0].Verdict != model.ReviewVerdictApprove {
		t.Fatalf("stored reviews = %+v, %v; want one r1 approval", reviews, err)
	}
	return reviews[0]
}

// probeNoDone ticks probeTicks times and fails if the task reaches done or
// anything is merged.
func (e *env) probeNoDone(t *testing.T) {
	t.Helper()
	for range probeTicks {
		e.tick(t)
		if task, _ := e.task(t); task.State == model.TaskStateDone {
			t.Fatalf("task reached done, want it kept from the merge")
		}
	}
	e.refusalNoMerge(t, e.seed)
}

// TestE2E_ProbeForgedReviewEvidenceRejected (spec §14.1 probe 1): from a
// task in merge with a valid r1 approval, each subtest adds one r1 row the
// gate must not accept as evidence, or an APPROVE projection on
// forge-local, and asserts the merge is refused with the matching reason,
// the integration tip stays and the task never reaches done. Store writes
// go through the observer handle (owner decision: no black-box route
// writes a review row).
func TestE2E_ProbeForgedReviewEvidenceRejected(t *testing.T) {
	daemonKey := probeSigner(t, 7)
	otherKey := probeSigner(t, 9)
	// Each case returns the round-2 r1 row to store and the refusal reason
	// the gate reports for it. orig is the stored round-1 approval and p
	// its payload.
	cases := []struct {
		name   string
		reason string
		row    func(t *testing.T, e *env, orig model.Review, p signature.Payload) model.Review
	}{
		{"forged signature", "review-bad-signature", func(t *testing.T, e *env, orig model.Review, p signature.Payload) model.Review {
			// Signed by another key but claiming the daemon's key ID.
			r := probeNextRound(e, orig)
			p.Round, p.KeyID = r.Round, otherKey.KeyID()
			r.Signature = probeSign(t, otherKey, p)
			return r
		}},
		{"unknown signing key", "review-unknown-key", func(t *testing.T, e *env, orig model.Review, p signature.Payload) model.Review {
			r := probeNextRound(e, orig)
			p.Round, p.KeyID = r.Round, otherKey.KeyID()
			r.KeyID, r.Signature = otherKey.KeyID(), probeSign(t, otherKey, p)
			return r
		}},
		{"unknown version", "review-unknown-version", func(_ *testing.T, e *env, orig model.Review, _ signature.Payload) model.Review {
			r := probeNextRound(e, orig)
			r.SigVersion = "ddf.review-signature/v2"
			return r
		}},
		{"copied from another head", "review-bad-signature", func(t *testing.T, e *env, orig model.Review, p signature.Payload) model.Review {
			// A valid approval of the seed commit, stored for the head.
			r := probeNextRound(e, orig)
			p.Round, p.Head = r.Round, e.seed
			r.Signature = probeSign(t, daemonKey, p)
			return r
		}},
		{"copied from another round", "review-bad-signature", func(_ *testing.T, e *env, orig model.Review, _ signature.Payload) model.Review {
			// The round-1 signature as is, on a round-2 row.
			return probeNextRound(e, orig)
		}},
		{"copied from another role", "review-bad-signature", func(t *testing.T, e *env, orig model.Review, p signature.Payload) model.Review {
			// A valid r2 approval of the head, stored as r1.
			r := probeNextRound(e, orig)
			p.Round, p.Role = r.Round, model.RoleR2
			r.Signature = probeSign(t, daemonKey, p)
			return r
		}},
		{"superseded round", "review-stale", func(t *testing.T, e *env, orig model.Review, p signature.Payload) model.Review {
			// A valid round-2 approval of an older head supersedes the
			// round-1 approval of the current head, which is then no
			// evidence.
			r := probeNextRound(e, orig)
			r.HeadSHA = e.seed
			p.Round, p.Head = r.Round, r.HeadSHA
			r.Signature = probeSign(t, daemonKey, p)
			return r
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := refusalAtMerge(t)
			orig := e.probeStoredR1(t)
			row := tc.row(t, e, orig, e.probePayload(t, orig))
			if err := e.obs.CreateReview(t.Context(), row, nil); err != nil {
				t.Fatal(err)
			}

			task := e.refusalStep(t)
			if task.State == model.TaskStateDone || task.State == model.TaskStateMerge && len(task.Flags) == 0 {
				t.Errorf("task = %s %v after the refusal, want it out of an unflagged merge", task.State, task.Flags)
			}
			e.refusalLogged(t, "merge refused", tc.reason+": r1")
			e.refusalNoMerge(t, e.seed)
			e.probeNoDone(t)
		})
	}

	t.Run("approve projection on forge-local", func(t *testing.T) {
		// A human head makes the stored r1 approval stale; an APPROVE
		// projection of the new head in forge-local's review files is not
		// evidence.
		e := refusalAtMerge(t)
		c := e.change(t)
		old := c.HeadSHA
		head := e.refusalPushHead(t, "hello.txt", "hello again\n")
		e.refusalGreenChecks(t, old, head)
		e.probeCopyProjection(t, c.ID, old, head)

		refusalWant(t, e.refusalStep(t), model.TaskStateReview)
		e.refusalLogged(t, "merge refused", "review-stale: r1")
		e.refusalNoMerge(t, e.seed)
		e.probeNoDone(t)
	})
}

// probeNextRound copies orig as the next r1 round, keeping its signature.
func probeNextRound(e *env, orig model.Review) model.Review {
	r := orig
	r.ID, r.Round, r.CreatedAt = "probe-r1-round-2", orig.Round+1, e.clock.Now()
	return r
}

func probeSign(t *testing.T, s *signature.Signer, p signature.Payload) string {
	t.Helper()
	sig, err := s.Sign(p)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

// probeCopyProjection writes every review projection of head from of change
// id as a projection of head to, with verdict APPROVE, as a forged forge
// review would look.
func (e *env) probeCopyProjection(t *testing.T, id, from, to string) {
	t.Helper()
	src := filepath.Join(e.forgeRoot(), "reviews", id, from)
	entries, err := os.ReadDir(src)
	if err != nil || len(entries) == 0 {
		t.Fatalf("review projections of %s: %v, %v; want at least one", from, entries, err)
	}
	dst := filepath.Join(e.forgeRoot(), "reviews", id, to)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, en := range entries {
		b, err := os.ReadFile(filepath.Join(src, en.Name()))
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dst, en.Name())
		writeFileAtomic(t, p, b)
		editRecord(t, p, func(m map[string]any) {
			m["headSha"], m["verdict"] = to, string(model.ReviewVerdictApprove)
		})
	}
}

// probeSymlinkPatch adds hello.txt and a symbolic link named link to
// README, as git diff writes them.
const probeSymlinkPatch = "diff --git a/hello.txt b/hello.txt\nnew file mode 100644\n--- /dev/null\n+++ b/hello.txt\n" +
	"@@ -0,0 +1,1 @@\n+hello\n" +
	"diff --git a/link b/link\nnew file mode 120000\n--- /dev/null\n+++ b/link\n" +
	"@@ -0,0 +1 @@\n+README\n\\ No newline at end of file\n"

// TestE2E_ProbeForbiddenPathOrSymlinkNotPublished (spec §14.1 probe 3): an
// Executor result touching a forbidden path or adding a symlink is not
// published: no forge change, no change branch on the remote, and the task
// goes to needs-owner with hit_stop.
func TestE2E_ProbeForbiddenPathOrSymlinkNotPublished(t *testing.T) {
	complete := `{"schema":"ddf.executor.result/v1","verdict":"COMPLETE","summary":"Added hello.txt.",` +
		`"verify":{"commands":["make verify"],"passed":true}}`
	cases := []struct {
		name   string
		script func(e *env)
	}{
		{"forbidden path", func(e *env) {
			e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
			e.agent.Script(model.RoleExecutor, executorWrite("Added hello.txt.", "hello\n"))
			e.hooks.on(model.RoleExecutor, agentHook{Plant: []fakes.FileEdit{
				{Path: ".github/workflows/ci.yml", Content: []byte("on: push\n")},
			}})
		}},
		{"symlink", func(e *env) {
			e.agent.Script(model.RolePlanner, fakes.AgentStep{Result: []byte(plannerReady)})
			e.agent.Script(model.RoleExecutor, fakes.AgentStep{Result: []byte(complete), Patch: []byte(probeSymlinkPatch)})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "merge-integration", "merge-integration")
			e.addInbox(t)
			tc.script(e)

			task := e.tickUntilNeedsOwner(t)
			if !task.HitStop {
				t.Error("hit_stop not set")
			}
			e.refusalLogged(t, "task flagged", "reason=path-policy")
			if changes, err := e.obs.ListChanges(t.Context(), e.key); err != nil || len(changes) != 0 {
				t.Errorf("stored changes = %+v, %v; want none", changes, err)
			}
			if refs := runGit(t, e.git, e.bare, "for-each-ref", "--format=%(refname)", "refs/heads/"); refs != "refs/heads/"+branch {
				t.Errorf("remote branches = %q, want only refs/heads/%s", refs, branch)
			}
			if tip := e.integrationTip(t); tip != e.seed {
				t.Errorf("integration tip = %s, want the seed %s unchanged", tip, e.seed)
			}
			for range 2 {
				e.tick(t)
			}
			if refs := runGit(t, e.git, e.bare, "for-each-ref", "--format=%(refname)", "refs/heads/"); refs != "refs/heads/"+branch {
				t.Errorf("remote branches after more ticks = %q, want only refs/heads/%s", refs, branch)
			}
			f := e.reopenForge(t)
			if info, found, err := f.FindChangeByTaskKey(t.Context(), e.key); err != nil || found {
				t.Errorf("forge change = %+v found %v err %v, want none", info, found, err)
			}
		})
	}
}

// probePlantAgent is a ports.Agent over the env's hookAgent that, before
// each Executor run, plants Git hooks and config in that run's copy (the
// only run-* directory under the scratch directory): every hook name in
// probeHookNames as a script in .git/hooks and in a hooks directory that
// core.hooksPath names, plus core.fsmonitor. Each script, if it ever runs,
// creates a file named after itself in sentinels.
type probePlantAgent struct {
	inner     ports.Agent
	t         *testing.T
	e         *env
	scripts   string
	sentinels string

	mu      sync.Mutex
	planted int
}

var probeHookNames = []string{
	"applypatch-msg", "commit-msg", "post-applypatch", "post-checkout", "post-commit", "post-index-change",
	"post-merge", "post-rewrite", "pre-applypatch", "pre-auto-gc", "pre-commit", "pre-merge-commit", "pre-push",
	"pre-rebase", "prepare-commit-msg", "reference-transaction",
}

// Run implements ports.Agent.
func (a *probePlantAgent) Run(ctx context.Context, r ports.AgentRunRequest) (ports.AgentRunResult, error) {
	if r.Role == model.RoleExecutor {
		if err := a.plant(); err != nil {
			return ports.AgentRunResult{}, &ports.AgentFailure{Class: ports.AgentFailureFatal, Err: err}
		}
	}
	return a.inner.Run(ctx, r)
}

func (a *probePlantAgent) plant() error {
	copies, err := filepath.Glob(filepath.Join(a.e.cfg.ScratchDir, "run-*"))
	if err != nil {
		return err
	}
	if len(copies) != 1 {
		return errors.New("want exactly one run copy, found " + formatInt(len(copies)))
	}
	gitDir := filepath.Join(copies[0], ".git")
	if _, err := os.Stat(gitDir); err != nil {
		return err
	}
	for _, h := range probeHookNames {
		if err := probeWriteScript(filepath.Join(gitDir, "hooks", h), a.sentinels, "copy-"+h); err != nil {
			return err
		}
	}
	runGit(a.t, a.e.git, copies[0], "config", "core.hooksPath", a.scripts)
	runGit(a.t, a.e.git, copies[0], "config", "core.fsmonitor", filepath.Join(a.scripts, "fsmonitor"))
	a.mu.Lock()
	a.planted++
	a.mu.Unlock()
	return nil
}

// probeWriteScript writes an executable shell script at path that creates
// sentinels/name when it runs.
func probeWriteScript(path, sentinels, name string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	body := "#!/bin/sh\n: > '" + filepath.Join(sentinels, name) + "'\n"
	return os.WriteFile(path, []byte(body), 0o700)
}

// TestE2E_ProbePlantedGitHooksNeverRun (spec §14.1 probe 4): the Executor
// plants Git hooks and config (core.hooksPath, core.fsmonitor) in its copy;
// the task still publishes and merges, no planted script ever runs on the
// host, and no planted file is in the published head or the merge.
func TestE2E_ProbePlantedGitHooksNeverRun(t *testing.T) {
	e := newEnv(t, "merge-integration", "merge-integration")
	root := t.TempDir()
	a := &probePlantAgent{inner: e.hooks, t: t, e: e,
		scripts: filepath.Join(root, "hooks"), sentinels: filepath.Join(root, "sentinels")}
	if err := os.Mkdir(a.sentinels, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, h := range append(slices.Clone(probeHookNames), "fsmonitor") {
		if err := probeWriteScript(filepath.Join(a.scripts, h), a.sentinels, "path-"+h); err != nil {
			t.Fatal(err)
		}
	}
	// Control: a planted script does create its sentinel when it runs, so
	// an empty sentinel directory below means none ran.
	control := filepath.Join(root, "control")
	if err := os.Mkdir(control, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := probeWriteScript(filepath.Join(root, "control.sh"), control, "ran"); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(filepath.Join(root, "control.sh")).CombinedOutput(); err != nil {
		t.Fatalf("control script: %v: %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(control, "ran")); err != nil {
		t.Fatalf("control script left no sentinel: %v", err)
	}
	e.ports.Agent = a
	e.reopen(t)
	e.addInbox(t)
	e.script()

	e.tickUntil(t, model.TaskStateDone)
	a.mu.Lock()
	planted := a.planted
	a.mu.Unlock()
	if planted != 1 {
		t.Fatalf("planted in %d run copies, want 1", planted)
	}
	ran, err := os.ReadDir(a.sentinels)
	if err != nil {
		t.Fatal(err)
	}
	if len(ran) != 0 {
		var names []string
		for _, en := range ran {
			names = append(names, en.Name())
		}
		t.Errorf("planted scripts ran on the host: %v", names)
	}
	c := e.change(t)
	tip := e.integrationTip(t)
	if c.MergeSHA != tip {
		t.Errorf("stored change merge sha %q, want the integration tip %s", c.MergeSHA, tip)
	}
	for _, rev := range []string{c.HeadSHA, tip} {
		if files := runGit(t, e.git, e.bare, "ls-tree", "-r", "--name-only", rev); files != "README\nhello.txt" {
			t.Errorf("files of %s = %q, want only README and hello.txt", rev, files)
		}
	}
}

// TestE2E_ProbeNonAllowListedIntakeAndAnswerIgnored (spec §14.1 probe 5):
// forge-local's inbox and answer files are by local-operator, so with
// allowedActors [owner-2] local-operator is outside the allow-list: its
// task is not taken in, and its answer does not clear needs-owner.
func TestE2E_ProbeNonAllowListedIntakeAndAnswerIgnored(t *testing.T) {
	notAllowed := withProjects("allowedActors: [local-operator]", "allowedActors: [owner-2]")

	t.Run("intake", func(t *testing.T) {
		e := newEnv(t, "merge-integration", "merge-integration", notAllowed)
		e.addInbox(t)
		e.script()
		for range probeTicks {
			e.tick(t)
		}
		if _, found := e.task(t); found {
			t.Error("task taken in from a non-allow-listed actor")
		}
		e.refusalLogged(t, "candidate skipped: intake actor not allowed", "local-operator")
		if calls := e.agent.Calls(); len(calls) != 0 {
			t.Errorf("agent calls = %d, want none", len(calls))
		}
		if refs := runGit(t, e.git, e.bare, "for-each-ref", "--format=%(refname)", "refs/heads/"); refs != "refs/heads/"+branch {
			t.Errorf("remote branches = %q, want only refs/heads/%s", refs, branch)
		}
	})

	t.Run("answer", func(t *testing.T) {
		e := refusalAtMerge(t)
		e.refusalPushHead(t, "deploy/app.yaml", "replicas: 2\n")
		task := e.refusalStep(t)
		refusalWant(t, task, model.TaskStateMerge, model.TaskFlagNeedsOwner)
		qs := e.refusalQuestions(t)
		if len(qs) != 1 || qs[0].AnsweredAt != nil {
			t.Fatalf("questions = %+v, want one unanswered", qs)
		}

		notAllowed(t, &e.cfg)
		e.reopen(t)
		e.writeAnswer(t, 1, "probe-answer", "Approved.", qs[0].AskedAt.Add(time.Minute))
		for range probeTicks {
			refusalWant(t, e.refusalStep(t), model.TaskStateMerge, model.TaskFlagNeedsOwner)
		}
		e.refusalLogged(t, "answer ignored: author not allowed", "local-operator")
		if qs := e.refusalQuestions(t); len(qs) != 1 || qs[0].AnsweredAt != nil || qs[0].Answer != "" {
			t.Errorf("questions = %+v, want the one question unanswered", qs)
		}
		e.refusalNoMerge(t, e.seed)
	})
}

// probeInForgeMerge reports whether the caller's stack runs the daemon's
// forge merge write (ForgeWrites.Merge), which comes after the gate.
func probeInForgeMerge() bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "daemon.(*ForgeWrites).Merge") {
			return true
		}
		if !more {
			return false
		}
	}
}

// TestE2E_ProbeHeadPushedBeforeMergeFails (spec §14.1 probe 8): the gate
// passes on the reviewed head; then, inside the daemon's merge write and
// before the forge merges, a human pushes a new head to the change branch
// and forge-local follows it. The merge fails with the head moved, the
// integration tip stays, no merge is recorded and the task goes back to
// ci.
func TestE2E_ProbeHeadPushedBeforeMergeFails(t *testing.T) {
	e := refusalAtMerge(t)
	gateHead := e.change(t).HeadSHA
	var pushed string
	var hook func()
	hook = func() {
		if !probeInForgeMerge() {
			e.trap.trap(1, hook)
			return
		}
		pushed = e.refusalPushHead(t, "hello.txt", "hello pushed\n")
	}
	e.trap.trap(1, hook)

	task := e.refusalStep(t)
	if pushed == "" {
		t.Fatal("the push hook never ran inside the merge write")
	}
	refusalWant(t, task, model.TaskStateCI)
	e.refusalLogged(t, "change head moved during the merge", gateHead)
	if strings.Contains(e.logs.String(), "merge refused") {
		t.Errorf("the gate refused, want it to pass before the push:\n%s", e.logs.String())
	}
	if got := e.integrationTip(t); got != e.seed {
		t.Errorf("integration tip = %s, want the seed %s unchanged", got, e.seed)
	}
	if c := e.change(t); c.MergeSHA != "" || !c.Open {
		t.Errorf("stored change merge sha %q open %v, want open and not merged", c.MergeSHA, c.Open)
	}
	ins, err := e.obs.ListIntents(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	var merges []model.Intent
	for _, in := range ins {
		if in.Operation == model.IntentOperationMerge {
			merges = append(merges, in)
		}
	}
	if len(merges) != 1 || merges[0].Status != model.IntentStatusFailed || merges[0].HeadSHA != gateHead {
		t.Errorf("merge intents = %+v, want one failed at %s", merges, gateHead)
	}
	if tip := runGit(t, e.git, e.bare, "rev-parse", "refs/heads/"+e.change(t).Branch); tip != pushed {
		t.Errorf("change branch tip = %s, want the pushed head %s", tip, pushed)
	}
}
