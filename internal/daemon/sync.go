package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
)

// reasonHeadMoved is the needs-owner reason of a change head that moved
// outside DDF.
const reasonHeadMoved = "change head moved outside DDF"

// isAncestor reports whether a is an ancestor of b (or equal to it) in the
// clean clone.
func (e *Engine) isAncestor(ctx context.Context, a, b string) (bool, error) {
	_, err := e.deps.Git.Run(ctx, e.settings.CloneDir, nil, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	var ce *git.CommandError
	if errors.As(err, &ce) && ce.ExitCode == 1 {
		return false, nil
	}
	return false, fmt.Errorf("is %s an ancestor of %s: %w", a, b, err)
}

// mergeTree merges base into head in the clean clone without touching a
// ref and returns the merged tree, conflict markers included, and the
// sorted conflicting paths (none for a clean merge). The --stdin form exits
// 0 for a conflicted merge too, so its output is always readable.
func (e *Engine) mergeTree(ctx context.Context, head, base string) (tree string, conflicts []string, err error) {
	out, err := e.deps.Git.Run(ctx, e.settings.CloneDir, []byte(head+" "+base+"\n"),
		"merge-tree", "--write-tree", "--no-messages", "--name-only", "-z", "--stdin")
	if err != nil {
		return "", nil, fmt.Errorf("merge tree of %s into %s: %w", base, head, err)
	}
	fields := slices.DeleteFunc(strings.Split(string(out), "\x00"), func(s string) bool { return s == "" })
	if len(fields) < 2 || !isPushSHA(fields[1]) {
		return "", nil, fmt.Errorf("merge tree of %s into %s: unexpected output %q", base, head, out)
	}
	switch status, paths := fields[0], fields[2:]; {
	case status == "1" && len(paths) == 0:
		return fields[1], nil, nil
	case status == "0" && len(paths) > 0:
		return fields[1], slices.Compact(slices.Sorted(slices.Values(paths))), nil
	}
	return "", nil, fmt.Errorf("merge tree of %s into %s: unexpected output %q", base, head, out)
}

// routeSync applies lifecycle.RouteSync of r to t over its stored runs and
// the number of its current change and returns the outcome.
func (e *Engine) routeSync(ctx context.Context, t model.Task, r lifecycle.SyncResult) (lifecycle.Outcome, error) {
	runs, err := e.deps.Store.ListRuns(ctx, t.Key)
	if err != nil {
		return lifecycle.Outcome{}, err
	}
	tc, err := e.storedChanges(ctx, t.Key)
	if err != nil {
		return lifecycle.Outcome{}, err
	}
	o, err := lifecycle.RouteSync(statusOf(t), r, runs, tc.number(), e.settings.Limits)
	if err != nil {
		return lifecycle.Outcome{}, fmt.Errorf("route sync %s: %w", r, err)
	}
	return o, nil
}

// applySync routes sync result r for t in merge and applies the outcome:
// up-to-date stays, merged goes to ci, conflict goes to fixing (or
// needs-owner at the sync bound) and a workflow result is needs-owner.
func (e *Engine) applySync(ctx context.Context, t model.Task, r lifecycle.SyncResult) error {
	o, err := e.routeSync(ctx, t, r)
	if err != nil {
		return err
	}
	switch o.Action {
	case lifecycle.ActionNone, lifecycle.ActionSyncBatch:
		// The sync batch runs in fixing on a later tick.
	case lifecycle.ActionDiscardSyncRun, lifecycle.ActionMerge, lifecycle.ActionBackoff, lifecycle.ActionSync,
		lifecycle.ActionNotify, lifecycle.ActionCreateChildren, lifecycle.ActionRerunReviewer, lifecycle.ActionAddReviewer,
		lifecycle.ActionLeave, lifecycle.ActionRetry, lifecycle.ActionRerunCI, lifecycle.ActionOpenRevert, lifecycle.ActionPause:
		return fmt.Errorf("route sync %s: unexpected action %q", r, o.Action)
	default:
		return fmt.Errorf("route sync %s: unknown action %q", r, o.Action)
	}
	e.deps.Logger.Info("sync with base", "key", string(t.Key), "result", string(r), "next", string(o.State), "reason", o.Reason)
	_, err = e.apply(ctx, t, o, nil)
	return err
}

// syncWithBase syncs the stored change of t, a task in merge whose gate
// asked for a sync, with the integration tip (syncChange) and applies the
// result to t: up to date stays, a clean merge goes to ci, a conflict to
// fixing for a sync batch, and an owner reason is needs-owner.
func (e *Engine) syncWithBase(ctx context.Context, t model.Task, change model.Change) error {
	s, err := e.syncChange(ctx, t.Key, change)
	if err != nil {
		return err
	}
	return e.applyBaseSync(ctx, t, change, s)
}

// applyBaseSync applies the end s of a sync of change to t.
func (e *Engine) applyBaseSync(ctx context.Context, t model.Task, change model.Change, s baseSync) error {
	switch {
	case s.owner != "":
		_, err := e.apply(ctx, t, *ownerOutcome(statusOf(t), s.owner), nil)
		return err
	case s.result == "":
		e.deps.Logger.Info("dry-run update-branch; task stays in merge", "key", string(t.Key), "head", change.HeadSHA)
		return nil
	}
	return e.applySync(ctx, t, s.result)
}

// baseSync is how a sync of a change with its base ended: a result, or the
// daemon-written reason why the owner must look. Both are empty when the
// forge returned no head, as in dry-run.
type baseSync struct {
	result lifecycle.SyncResult
	owner  string
}

// syncChange syncs change of the task of key with the integration tip
// (lifecycle.md#sync-with-base) and writes nothing to the task. In the clean
// clone, in order: a head that contains the tip is up to date; a tip that
// changed a workflow path since the merge base ends with no forge call; so
// does a conflicting merge; a clean merge runs the update-branch intent and
// records the forge's merge commit as a base merge.
func (e *Engine) syncChange(ctx context.Context, key model.TaskKey, change model.Change) (baseSync, error) {
	log := e.deps.Logger.With("key", string(key))
	clone := e.settings.CloneDir
	if err := e.deps.Git.Fetch(ctx, clone); err != nil {
		return baseSync{}, err
	}
	tip, err := e.integrationTip(ctx)
	if err != nil {
		return baseSync{}, err
	}
	head := change.HeadSHA
	switch contains, err := e.isAncestor(ctx, tip, head); {
	case err != nil:
		return baseSync{}, err
	case contains:
		return baseSync{result: lifecycle.SyncResultUpToDate}, nil
	}
	changed, err := e.deps.Git.WorkflowFilesChanged(ctx, clone, tip, head, e.settings.WorkflowPaths)
	if err != nil {
		return baseSync{}, err
	}
	if len(changed) > 0 {
		log.Warn("base changed workflow files", "paths", changed)
		return baseSync{result: lifecycle.SyncResultWorkflowChanged}, nil
	}
	if _, conflicts, err := e.mergeTree(ctx, head, tip); err != nil {
		return baseSync{}, err
	} else if len(conflicts) > 0 {
		log.Info("merging the base conflicts", "paths", conflicts)
		return baseSync{result: lifecycle.SyncResultConflict}, nil
	}

	newHead, intentID, err := e.intents.Forge(e.deps.Forge).UpdateBranchFromBase(ctx, key, change.ID, change.Branch, head)
	var conflict *ports.SyncConflictError
	switch {
	case errors.Is(err, ports.ErrWorkflowChanged):
		return baseSync{result: lifecycle.SyncResultForgeRefusedWorkflows}, nil
	case errors.As(err, &conflict):
		log.Info("forge reports a conflict with the base", "paths", conflict.Paths)
		return baseSync{result: lifecycle.SyncResultConflict}, nil
	case errors.Is(err, ports.ErrHeadMoved):
		return baseSync{owner: reasonHeadMoved}, nil
	case err != nil:
		return baseSync{}, err
	}
	switch newHead {
	case "":
		return baseSync{}, nil
	case head:
		return baseSync{result: lifecycle.SyncResultUpToDate}, nil
	}
	return e.recordBaseMerge(ctx, key, change, newHead, intentID)
}

// recordBaseMerge records the new head n of change, made by the
// update-branch intent intentID, as a daemon base merge and as the stored
// head of change. n must be a two-parent commit whose first parent is the old
// head and whose second parent is contained in the integration tip; anything
// else is an owner reason with no record. A base merge that already cites
// intentID is not inserted again. An unreadable n wraps errUnreadableCommit.
func (e *Engine) recordBaseMerge(ctx context.Context, key model.TaskKey, change model.Change, n, intentID string) (baseSync, error) {
	if err := e.deps.Git.Fetch(ctx, e.settings.CloneDir); err != nil {
		return baseSync{}, err
	}
	b, ok, err := e.baseMerged(ctx, change.HeadSHA, n)
	if err != nil {
		return baseSync{}, fmt.Errorf("record base merge: %w", err)
	}
	if !ok {
		return baseSync{owner: fmt.Sprintf("update-branch head %s is not a merge of the base into %s", n, change.HeadSHA)}, nil
	}
	bms, err := e.deps.Store.ListBaseMerges(ctx, key, change.ID)
	if err != nil {
		return baseSync{}, fmt.Errorf("record base merge: %w", err)
	}
	if !slices.ContainsFunc(bms, func(bm store.BaseMerge) bool { return bm.IntentID == intentID }) {
		if err := e.deps.Store.CreateBaseMerge(ctx, store.BaseMerge{Key: key, ChangeID: change.ID, MergeSHA: n, BaseSHA: b,
			ParentHeadSHA: change.HeadSHA, IntentID: intentID, CreatedAt: e.deps.Clock.Now()}); err != nil {
			return baseSync{}, fmt.Errorf("record base merge: %w", err)
		}
	}
	if err := e.storeHead(ctx, change, n); err != nil {
		return baseSync{}, fmt.Errorf("record base merge: %w", err)
	}
	e.deps.Logger.Info("change synced with the base", "key", string(key), "oldHead", change.HeadSHA, "head", n, "baseSha", b)
	return baseSync{result: lifecycle.SyncResultMerged}, nil
}

// baseMerged returns the second parent of n when n is a two-parent commit on
// old whose second parent is contained in the fetched integration tip.
func (e *Engine) baseMerged(ctx context.Context, old, n string) (base string, ok bool, err error) {
	tip, err := e.integrationTip(ctx)
	if err != nil {
		return "", false, err
	}
	out, err := e.deps.Git.Run(ctx, e.settings.CloneDir, nil, "rev-list", "--parents", "-n", "1", n)
	if err != nil {
		return "", false, unreadable(ctx, "parents of "+n, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 3 || fields[0] != n || fields[1] != old {
		return "", false, nil
	}
	if ok, err = e.isAncestor(ctx, fields[2], tip); err != nil {
		return "", false, unreadable(ctx, "base of "+n, err)
	}
	return fields[2], ok, nil
}

// syncBrief is the brief of a sync batch: the task brief plus the purpose,
// the change head, the integration tip merged into it, the conflicting
// paths, whose conflict markers are in the run copy, and the answered owner
// questions of ownerAnswersOf (omitted when none).
func syncBrief(it tickTask, head, base string, conflicts []string, answers []ownerAnswer) ([]byte, error) {
	b, err := json.Marshal(struct {
		Title        string           `json:"title"`
		Body         string           `json:"body"`
		Spec         string           `json:"spec"`
		Acceptance   []string         `json:"acceptance"`
		Purpose      model.RunPurpose `json:"purpose"`
		Head         string           `json:"head"`
		Base         string           `json:"base"`
		Conflicts    []string         `json:"conflicts"`
		OwnerAnswers []ownerAnswer    `json:"ownerAnswers,omitempty"`
	}{it.task.Title, it.cand.Body, it.task.Spec, it.task.Acceptance, model.RunPurposeSync, head, base, conflicts, answers})
	if err != nil {
		return nil, fmt.Errorf("encode sync brief: %w", err)
	}
	return b, nil
}

// syncBatch runs the conflict sync batch of t in fixing when the stored
// change (open, at the forge head, checked by fix) does not contain the
// integration tip and merging the tip conflicts; done is false when the
// rule does not apply. The Publisher builds only single-parent revisions,
// so the daemon first writes a local merge commit M of the conflicted
// merge tree with parents [head, tip]; the Executor resolves the conflicts
// in a run copy of M and the revision is published on M through a sync
// pusher leased on the real head. M is never pushed on its own.
func (e *Engine) syncBatch(ctx context.Context, it tickTask, t model.Task, stored model.Change, answers []ownerAnswer) (done bool, err error) {
	clone := e.settings.CloneDir
	head := stored.HeadSHA
	tip, err := e.integrationTip(ctx)
	if err != nil {
		return false, err
	}
	if contains, err := e.isAncestor(ctx, tip, head); err != nil || contains {
		return false, err
	}
	tree, conflicts, err := e.mergeTree(ctx, head, tip)
	if err != nil || len(conflicts) == 0 {
		return false, err
	}
	m, err := e.deps.Git.CommitTree(ctx, clone, git.CommitInput{Tree: tree, Parents: []string{head, tip},
		Identity: e.settings.Identity, When: e.deps.Clock.Now(),
		Message: "Merge branch '" + e.settings.Project.IntegrationBranch + "' into " + stored.Branch})
	if err != nil {
		return true, fmt.Errorf("sync batch: %w", err)
	}
	br, err := syncBrief(it, head, tip, conflicts, answers)
	if err != nil {
		return true, err
	}
	e.deps.Logger.Info("sync batch on a local merge commit", "key", string(t.Key), "head", head, "base", tip,
		"merge", m, "paths", conflicts)
	runID, ar, owner, err := e.runExecutor(ctx, t, batch{purpose: model.RunPurposeSync, change: &stored,
		base: m, brief: br, keepOpen: true})
	if err != nil {
		return true, err
	}
	run, open := &runInfo{role: model.RoleExecutor, usage: ar.res.Usage}, ar.run
	if owner != nil {
		_, err := e.apply(ctx, t, *owner, run)
		return true, err
	}
	// The kept-open run is finished on every path below; an error before
	// its outcome is decided discards it, so it opens no batch.
	finished := false
	finish := func(status model.RunStatus) error {
		finished = true
		now := e.deps.Clock.Now()
		open.Status, open.FinishedAt = status, &now
		return e.deps.Store.FinishRun(context.WithoutCancel(ctx), open)
	}
	defer func() {
		if !finished {
			err = errors.Join(err, finish(model.RunStatusDiscarded))
		}
	}()

	var r executorResult
	if err := decodeResult(model.ResultKindExecutor, ar.res.Result, &r); err != nil {
		return true, err
	}
	o, err := lifecycle.RouteExecutor(statusOf(t), r.Verdict)
	if err != nil {
		return true, fmt.Errorf("route executor verdict: %w", err)
	}
	if o.Flag != "" {
		if err := finish(model.RunStatusSucceeded); err != nil {
			return true, err
		}
		_, err := e.apply(ctx, t, o, run)
		return true, err
	}
	if t, err = e.apply(ctx, t, o, run); err != nil {
		return true, err
	}

	// The workflow check runs again before the push, on a fresh tip: a base
	// that changed a workflow path since the move to fixing discards the run.
	if err := e.deps.Git.Fetch(ctx, clone); err != nil {
		return true, err
	}
	fresh, err := e.integrationTip(ctx)
	if err != nil {
		return true, err
	}
	changed, err := e.deps.Git.WorkflowFilesChanged(ctx, clone, fresh, head, e.settings.WorkflowPaths)
	if err != nil {
		return true, err
	}
	if len(changed) > 0 {
		so, err := e.routeSync(ctx, t, lifecycle.SyncResultWorkflowChanged)
		if err != nil {
			return true, err
		}
		if so.Action != lifecycle.ActionDiscardSyncRun {
			return true, fmt.Errorf("route sync %s in publishing: unexpected action %q", lifecycle.SyncResultWorkflowChanged, so.Action)
		}
		e.deps.Logger.Warn("base changed workflow files during the sync batch; run discarded", "key", string(t.Key), "paths", changed)
		if err := finish(model.RunStatusDiscarded); err != nil {
			return true, err
		}
		_, err = e.apply(ctx, t, so, nil)
		return true, err
	}
	if err := finish(model.RunStatusSucceeded); err != nil {
		return true, err
	}
	if _, _, err := e.publish(ctx, t, revision{runID: runID, loaded: ar.loaded, kind: model.RunPurposeSync, change: &stored, base: m,
		syncTip: tip, patch: ar.res.Patch, summary: r.Summary, wontFix: r.WontFix}); err != nil {
		// The patch is never stored, so a task left in publishing cannot
		// resume (#146). The flag is written even when ctx is canceled.
		_, applyErr := e.apply(context.WithoutCancel(ctx), t, *ownerOutcome(statusOf(t), "publish failed"), nil)
		return true, errors.Join(err, applyErr)
	}
	return true, nil
}
