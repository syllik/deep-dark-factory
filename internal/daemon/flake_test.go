package daemon_test

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/adapters/sandbox/fake"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
)

// flakyForge reports a completed check read as failed when red(i, n) holds,
// where i is the order in which the head was first read completed (0 for
// the first head) and n counts the completed reads of that head from 1.
type flakyForge struct {
	ports.Forge
	mu    *sync.Mutex
	red   func(i, n int) bool
	heads map[string]int
	reads map[string]int
}

func newFlakyForge(inner ports.Forge, red func(i, n int) bool) flakyForge {
	return flakyForge{Forge: inner, mu: &sync.Mutex{}, red: red, heads: map[string]int{}, reads: map[string]int{}}
}

func (f flakyForge) ReadChecks(ctx context.Context, head string) ([]ports.Check, error) {
	cs, err := f.Forge.ReadChecks(ctx, head)
	if err != nil || len(cs) == 0 || !cs[0].Completed {
		return cs, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, seen := f.heads[head]; !seen {
		f.heads[head] = len(f.heads)
	}
	f.reads[head]++
	if !f.red(f.heads[head], f.reads[head]) {
		return cs, nil
	}
	out := slices.Clone(cs)
	for i := range out {
		out[i].Passed = false
	}
	return out, nil
}

// skipRerunForge drops RerunChecks before the inner forge, as a daemon
// that crashed before the rerun reached the forge.
type skipRerunForge struct {
	ports.Forge
}

func (skipRerunForge) RerunChecks(context.Context, ports.WriteMode, string) error { return nil }

// rerunIntents returns the rerun-checks intents of key on head.
func rerunIntents(t *testing.T, e *engEnv, key model.TaskKey, head string) []model.Intent {
	t.Helper()
	ins, err := e.store.ListIntents(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Intent
	for _, in := range ins {
		if in.Operation == model.IntentOperationRerunChecks && in.HeadSHA == head {
			out = append(out, in)
		}
	}
	return out
}

// rerunRuns returns the run numbers per check name that in stores.
func rerunRuns(t *testing.T, in model.Intent) map[string]uint64 {
	t.Helper()
	var a struct {
		HeadSHA string            `json:"headSha"`
		Checks  map[string]uint64 `json:"checks"`
	}
	if err := json.Unmarshal(in.Args, &a); err != nil {
		t.Fatal(err)
	}
	if a.HeadSHA != in.HeadSHA {
		t.Errorf("rerun args head = %s, intent head %s", a.HeadSHA, in.HeadSHA)
	}
	return a.Checks
}

func rerunChecksArg(t *testing.T, in model.Intent) []string {
	t.Helper()
	return slices.Sorted(maps.Keys(rerunRuns(t, in)))
}

func TestTick_CIFlakeRerunPasses(t *testing.T) {
	e := newEngEnv(t, ports.WriteModeLive, func(_ *daemon.Settings, d *daemon.Deps) {
		d.Forge = newFlakyForge(d.Forge, func(_, n int) bool { return n == 1 })
	})
	e.addInbox(t)
	e.scriptToMerge()
	task := e.tickUntil(t, 12, model.TaskStateCI)
	c := storedChange(t, e, task.Key)

	task = tickOnce(t, e)
	if task.State != model.TaskStateCI || len(task.Flags) != 0 {
		t.Fatalf("task = %s %v after the red, want ci", task.State, task.Flags)
	}
	if got := storedChange(t, e, task.Key); got.CISince == nil || !got.CISince.Equal(*c.CISince) {
		t.Errorf("ci wait start = %v, want unchanged %v", got.CISince, c.CISince)
	}
	reruns := rerunIntents(t, e, task.Key, c.HeadSHA)
	if len(reruns) != 1 || reruns[0].Status != model.IntentStatusSucceeded || reruns[0].DryRun {
		t.Fatalf("rerun intents = %+v, want one succeeded live", reruns)
	}
	if got := rerunChecksArg(t, reruns[0]); !slices.Equal(got, []string{"verify"}) {
		t.Errorf("rerun checks = %v, want [verify]", got)
	}
	if got := rerunRuns(t, reruns[0])["verify"]; got != 1 {
		t.Errorf("stored run of verify = %d, want 1", got)
	}

	task = e.tickUntil(t, 2, model.TaskStateReview)
	if n := len(executorRuns(t, e, task.Key, model.RunPurposeCIFix)); n != 0 {
		t.Errorf("ci-fix runs = %d, want 0", n)
	}
	flakes, err := e.store.ListFlakes(t.Context(), task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(flakes) != 1 || flakes[0].TestID != "verify" || flakes[0].ChangeID != c.ID || flakes[0].HeadSHA != c.HeadSHA {
		t.Errorf("flakes = %+v, want verify on %s at %s", flakes, c.ID, c.HeadSHA)
	}
	if len(e.rec.outside) != 0 {
		t.Errorf("writes outside an intent: %v", e.rec.outside)
	}
}

func TestTick_CIRedAfterRerunFixes(t *testing.T) {
	// The first head is always red; every later head is red on its first
	// completed read only.
	e := newEngEnv(t, ports.WriteModeLive, func(_ *daemon.Settings, d *daemon.Deps) {
		d.Forge = newFlakyForge(d.Forge, func(i, n int) bool { return i == 0 || n == 1 })
	})
	e.addInbox(t)
	e.scriptToMerge()
	e.agent.Script(model.RoleExecutor, executorFix("hello fixed\n"))
	task := e.tickUntil(t, 12, model.TaskStateCI)
	rev1 := storedChange(t, e, task.Key)
	if task = tickOnce(t, e); task.State != model.TaskStateCI {
		t.Fatalf("task = %s after the first red, want ci", task.State)
	}
	if task = tickOnce(t, e); task.State != model.TaskStateFixing {
		t.Fatalf("task = %s after the red rerun, want fixing", task.State)
	}
	if reruns := rerunIntents(t, e, task.Key, rev1.HeadSHA); len(reruns) != 1 {
		t.Errorf("rerun intents on %s = %d, want 1", rev1.HeadSHA, len(reruns))
	}
	if task = tickOnce(t, e); task.State != model.TaskStateCI {
		t.Fatalf("task = %s after the ci-fix, want ci", task.State)
	}
	runs := executorRuns(t, e, task.Key, model.RunPurposeCIFix)
	if len(runs) != 1 || runs[0].HeadSHA != rev1.HeadSHA {
		t.Fatalf("ci-fix runs = %+v, want one at %s", runs, rev1.HeadSHA)
	}
	head2 := storedChange(t, e, task.Key).HeadSHA
	if head2 == rev1.HeadSHA {
		t.Fatal("ci-fix left the head unchanged")
	}
	if task = tickOnce(t, e); task.State != model.TaskStateCI {
		t.Fatalf("task = %s after the new head's first red, want ci", task.State)
	}
	if reruns := rerunIntents(t, e, task.Key, head2); len(reruns) != 1 || reruns[0].Status != model.IntentStatusSucceeded {
		t.Errorf("rerun intents on the new head = %+v, want one succeeded", reruns)
	}
	e.tickUntil(t, 2, model.TaskStateReview)
	if reruns := rerunIntents(t, e, task.Key, rev1.HeadSHA); len(reruns) != 1 {
		t.Errorf("rerun intents on %s = %d, want 1", rev1.HeadSHA, len(reruns))
	}
	// recForge records an updating PublishChange as open-change; only the
	// reruns matter here.
	if slices.Contains(e.rec.outside, string(model.IntentOperationRerunChecks)) {
		t.Errorf("rerun outside an intent: %v", e.rec.outside)
	}
}

// flakeRecEnv is a recovery env whose forge reports every completed read
// of the first head red; with skip the rerun never reaches the forge.
func flakeRecEnv(t *testing.T, skip bool) *recEnv {
	t.Helper()
	host := fake.NewHost(ports.Capacity{CPUMillis: 1 << 40, MemoryBytes: 1 << 50, DiskBytes: 1 << 50})
	r := &recEnv{host: host, lock: fakes.NewLock()}
	r.engEnv = newEngEnv(t, ports.WriteModeLive, func(_ *daemon.Settings, d *daemon.Deps) {
		r.rs = newRecoverStore(d.Store)
		d.Store = r.rs
		d.Sandbox = host.Sandbox("ddfd-1")
		d.Forge = newFlakyForge(d.Forge, func(i, _ int) bool { return i == 0 })
		if skip {
			d.Forge = skipRerunForge{Forge: d.Forge}
		}
		r.deps = *d
	})
	r.addInbox(t)
	r.scriptToMerge()
	r.rs.setFailResolve(model.IntentOperationRerunChecks, true)
	if err := r.tickUntilError(t, 14); !strings.Contains(err.Error(), "injected resolve fault") {
		t.Fatalf("tick error = %v, want the injected resolve fault", err)
	}
	r.rs.setFailResolve(model.IntentOperationRerunChecks, false)
	return r
}

func TestRecover_PendingRerunChecks(t *testing.T) {
	t.Run("rerun applied", func(t *testing.T) {
		r := flakeRecEnv(t, false)
		pending := r.pending(t)
		if len(pending) != 1 || pending[0].Operation != model.IntentOperationRerunChecks {
			t.Fatalf("pending intents = %+v, want one rerun-checks", pending)
		}
		in := pending[0]
		eng := r.restart(t, "ddfd-2", nil)
		recoverOK(t, eng)
		if st, _ := r.rs.outcome(in.ID); st != model.IntentStatusSucceeded {
			t.Fatalf("rerun-checks outcome = %s, want succeeded", st)
		}
		task := r.tickEngine(t, eng, 2, model.TaskStateFixing)
		if reruns := rerunIntents(t, r.engEnv, task.Key, in.HeadSHA); len(reruns) != 1 {
			t.Errorf("rerun intents on %s = %+v, want only the recovered one", in.HeadSHA, reruns)
		}
	})
	t.Run("checks still red", func(t *testing.T) {
		r := flakeRecEnv(t, true)
		pending := r.pending(t)
		if len(pending) != 1 || pending[0].Operation != model.IntentOperationRerunChecks {
			t.Fatalf("pending intents = %+v, want one rerun-checks", pending)
		}
		in := pending[0]
		eng := r.restart(t, "ddfd-2", nil)
		recoverOK(t, eng)
		if got := getTask(t, r.engEnv, in.Key); got.State != model.TaskStateCI || len(got.Flags) != 0 {
			t.Errorf("task = %s %v, want ci without flags", got.State, got.Flags)
		}
		if st, out := r.rs.outcome(in.ID); st != model.IntentStatusFailed || out.ErrorClass != "unproven" {
			t.Errorf("rerun-checks outcome = %s %s, want failed unproven", st, out.ErrorClass)
		}
		// It counts as the one rerun of the head, and the old red means wait.
		r.engine = eng
		r.clock.Set(storedChange(t, r.engEnv, in.Key).CISince.Add(r.settings.Limits.CIWait))
		if got := tickOnce(t, r.engEnv); got.State != model.TaskStateCI || len(got.Flags) != 0 {
			t.Errorf("at exactly CIWait task = %s %v, want ci without flags", got.State, got.Flags)
		}
		if err := r.clock.Advance(1); err != nil {
			t.Fatal(err)
		}
		wantOwner(t, tickOnce(t, r.engEnv), model.TaskStateCI)
		if n := len(executorRuns(t, r.engEnv, in.Key, model.RunPurposeCIFix)); n != 0 {
			t.Errorf("ci-fix runs = %d, want 0", n)
		}
		if reruns := rerunIntents(t, r.engEnv, in.Key, in.HeadSHA); len(reruns) != 1 {
			t.Errorf("rerun intents on %s = %+v, want only the recovered one", in.HeadSHA, reruns)
		}
	})
}
