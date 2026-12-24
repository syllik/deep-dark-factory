package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/store"
)

// unprovenAfter is the age of a pending intent, from its stored creation time,
// from which a proof of not applied counts and a missing proof ends. Before
// it, the forge or an orphaned git process may still apply the call.
const unprovenAfter = 5 * time.Minute

// Error classes of an intent that reconciliation ends as failed.
const (
	// errorClassNotApplied: the write is proven not to have been applied.
	errorClassNotApplied errorClass = "not-applied"
	// errorClassUnproven: nothing proves the write and no decision needs it.
	errorClassUnproven errorClass = "unproven"
)

// verdict is what reconciliation decided for one pending intent: resolve it
// with status and out, or leave it to the owner (owner). wait means that this
// holds only from unprovenAfter on. flag, when set, is the needs-owner reason
// stored before the resolve, and cause is why a commit could not be read.
type verdict struct {
	owner, wait bool
	status      model.IntentStatus
	out         store.IntentOutcome
	flag        string
	cause       error
}

var (
	neither    = verdict{owner: true, wait: true}
	notApplied = failedAs(errorClassNotApplied)
	unproven   = failedAs(errorClassUnproven)
)

func failedAs(c errorClass) verdict {
	return verdict{wait: true, status: model.IntentStatusFailed, out: store.IntentOutcome{ErrorClass: string(c)}}
}

// atOnce is v without the wait.
func (v verdict) atOnce() verdict {
	v.wait = false
	return v
}

// applied is the verdict of a write proven applied. Its effect must be in the
// store already, recorded in a way that is safe to repeat: a crash before the
// resolve runs the same reconciliation again.
func applied(objectID, newSHA string) verdict {
	return verdict{status: model.IntentStatusSucceeded, out: store.IntentOutcome{ObjectID: objectID, NewSHA: newSHA}}
}

// reconcile decides every pending intent in order from forge and clean-clone
// reads (spec §9, lifecycle.md#store-and-intents). It never writes to the
// forge or the remote, and without a pending intent it reads neither. A read
// error ends it; an unreadable single commit proves nothing. An intent whose
// task is not in the store stays pending and makes reconcile return an error
// naming it, after the other intents are reconciled.
func (e *Engine) reconcile(ctx context.Context) error {
	pending, err := e.deps.Store.PendingIntents(ctx)
	if err != nil || len(pending) == 0 {
		return err
	}
	if err := e.deps.Git.Fetch(ctx, e.settings.CloneDir); err != nil {
		return err
	}
	var unknown []string
	for _, in := range pending {
		log := e.deps.Logger.With("key", string(in.Key), "intentId", in.ID, "op", string(in.Operation))
		t, err := e.deps.Store.GetTask(ctx, in.Key)
		if errors.Is(err, store.ErrNotFound) {
			log.Error("pending intent of a task not in the store stays pending")
			unknown = append(unknown, fmt.Sprintf("%s intent %s of task %s", in.Operation, in.ID, in.Key))
			continue
		}
		if err != nil {
			return err
		}
		v, err := e.reconcileIntent(ctx, t, in)
		if errors.Is(err, errUnreadableCommit) || errors.Is(err, errInconsistentChanges) {
			v = neither
			v.cause, err = err, nil
		}
		if err != nil {
			return fmt.Errorf("reconcile %s intent %s: %w", in.Operation, in.ID, err)
		}
		switch {
		case v.wait && e.deps.Clock.Now().Sub(in.CreatedAt) < unprovenAfter:
			continue
		case v.owner:
			if err := e.holdIntent(ctx, t, in, v.cause); err != nil {
				return err
			}
			continue
		case v.flag != "" && !slices.Contains(t.Flags, model.TaskFlagNeedsOwner):
			if _, err := e.apply(ctx, t, *ownerOutcome(statusOf(t), v.flag), nil); err != nil {
				return err
			}
		}
		if err := e.deps.Store.ResolveIntent(ctx, in.ID, v.status, v.out, e.deps.Clock.Now()); err != nil {
			return err
		}
		log.Info("pending intent reconciled", "status", string(v.status), "errorClass", v.out.ErrorClass)
	}
	if len(unknown) > 0 {
		return fmt.Errorf("pending intents of tasks not in the store: %s", strings.Join(unknown, ", "))
	}
	return nil
}

// holdIntent leaves in pending and flags t needs-owner, unless the flag is
// already set. The Warn line comes once per intent and process.
func (e *Engine) holdIntent(ctx context.Context, t model.Task, in model.Intent, cause error) error {
	reason := fmt.Sprintf("unreconcilable %s intent %s", in.Operation, in.ID)
	if !e.heldLogged[in.ID] {
		e.heldLogged[in.ID] = true
		args := []any{"key", string(t.Key), "intentId", in.ID, "reason", reason}
		if cause != nil {
			args = append(args, "err", cause)
		}
		e.deps.Logger.Warn("pending intent left for the owner", args...)
	}
	if slices.Contains(t.Flags, model.TaskFlagNeedsOwner) {
		return nil
	}
	_, err := e.apply(ctx, t, *ownerOutcome(statusOf(t), reason), nil)
	return err
}

// reconcileIntent decides one pending intent of stored task t. Of an applied
// write it first records the effect in the store.
func (e *Engine) reconcileIntent(ctx context.Context, t model.Task, in model.Intent) (verdict, error) {
	if in.DryRun {
		return notApplied.atOnce(), nil
	}
	switch in.Operation {
	case model.IntentOperationCreateTask:
		return e.reconcileCreateTask(ctx, in)
	case model.IntentOperationPush:
		return e.reconcilePush(ctx, in)
	case model.IntentOperationOpenChange:
		return e.reconcileOpenChange(ctx, t, in)
	case model.IntentOperationUpdateChange:
		if in.HeadSHA != "" {
			return e.reconcileUpdateHead(ctx, t, in)
		}
		return e.reconcileUpdateBody(ctx, t, in)
	case model.IntentOperationPostReview:
		// The signed review in the store counts; its projection feeds no
		// decision.
		return unproven.atOnce(), nil
	case model.IntentOperationRerunChecks:
		return e.reconcileRerun(ctx, in)
	case model.IntentOperationUpdateBranch:
		return e.reconcileUpdateBranch(ctx, in)
	case model.IntentOperationMerge:
		return e.reconcileMerge(ctx, in)
	case model.IntentOperationRevert:
		var a revertArgs
		if err := json.Unmarshal(in.Args, &a); err != nil || a.MergeSHA == "" {
			return neither, nil
		}
		return e.adoptRevert(ctx, t.Key, a.MergeSHA)
	case model.IntentOperationCloseTask:
		return e.reconcileTaskState(ctx, in, ports.SourceStateClosed, unproven)
	case model.IntentOperationReopenTask:
		return e.reconcileTaskState(ctx, in, ports.SourceStateOpen, neither)
	}
	return neither, nil
}

// reconcileCreateTask looks for the created task by its marker.
func (e *Engine) reconcileCreateTask(ctx context.Context, in model.Intent) (verdict, error) {
	var a ports.NewTask
	if err := json.Unmarshal(in.Args, &a); err != nil || a.Key == "" {
		return neither, nil
	}
	src, found, err := e.deps.Forge.FindTaskByKey(ctx, a.Key)
	if err != nil {
		return verdict{}, err
	}
	if !found {
		return notApplied, nil
	}
	return applied(src.SourceID, ""), nil
}

// reconcilePush compares the clean-clone branch of a push intent with its
// head and expected old SHA.
func (e *Engine) reconcilePush(ctx context.Context, in model.Intent) (verdict, error) {
	ref := in.TargetRef
	if !strings.HasPrefix(ref, "refs/heads/") || len(ref) == len("refs/heads/") || strings.ContainsAny(ref, "*?[\\ ") {
		return neither, nil
	}
	sha, found, err := e.cloneRef(ctx, ref)
	if err != nil {
		return verdict{}, err
	}
	switch {
	case found && in.HeadSHA != "" && sha == in.HeadSHA:
		return applied("", in.HeadSHA), nil
	case found && in.ExpectedOldSHA != "" && sha == in.ExpectedOldSHA, !found && in.ExpectedOldSHA == "":
		return notApplied, nil
	}
	return neither, nil
}

// cloneRef reads the exact ref of the clean clone; found is false when it
// does not exist.
func (e *Engine) cloneRef(ctx context.Context, ref string) (sha string, found bool, err error) {
	out, err := e.deps.Git.Run(ctx, e.settings.CloneDir, nil, "for-each-ref", "--format=%(refname) %(objectname)", ref)
	if err != nil {
		return "", false, fmt.Errorf("read clean-clone ref %s: %w", ref, err)
	}
	for line := range strings.Lines(string(out)) {
		name, obj, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && name == ref {
			return obj, true, nil
		}
	}
	return "", false, nil
}

// reconcileOpenChange looks for the change open at the intent's head and
// adopts it. The forge returns the open change of the key, else the most
// recent one, so a change that is not open and is on another branch than the
// intent's is an earlier one and proves that the intent was not applied.
func (e *Engine) reconcileOpenChange(ctx context.Context, t model.Task, in model.Intent) (verdict, error) {
	info, found, err := e.deps.Forge.FindChangeByTaskKey(ctx, t.Key)
	if err != nil {
		return verdict{}, err
	}
	if !found || (!info.Open && in.TargetRef != "" && branchRef(info.Branch) != in.TargetRef) {
		return notApplied, nil
	}
	if !info.Open || in.HeadSHA == "" || info.HeadSHA != in.HeadSHA {
		return neither, nil
	}
	if err := e.adoptChange(ctx, t, info); err != nil {
		return verdict{}, err
	}
	return applied(info.ID, ""), nil
}

// adoptChange stores the open change info that DDF opened for t, unless t has
// a current change.
func (e *Engine) adoptChange(ctx context.Context, t model.Task, info ports.ChangeInfo) error {
	if _, stored, err := e.currentChange(ctx, t.Key); err != nil || stored {
		return err
	}
	base, err := e.integrationTip(ctx)
	if err != nil {
		return err
	}
	if err := e.recordChange(ctx, t, info.ID, info.Branch, base, info.HeadSHA); err != nil {
		return err
	}
	e.deps.Logger.Info("published change adopted", "key", string(t.Key), "changeId", info.ID, "head", info.HeadSHA)
	return nil
}

// reconcileUpdateHead resolves an update-change intent that carries a head.
func (e *Engine) reconcileUpdateHead(ctx context.Context, t model.Task, in model.Intent) (verdict, error) {
	info, found, err := e.deps.Forge.FindChangeByTaskKey(ctx, t.Key)
	if err != nil {
		return verdict{}, err
	}
	if !found {
		return neither, nil
	}
	if info.Open && info.HeadSHA == in.HeadSHA {
		return applied(info.ID, ""), nil
	}
	c, stored, err := e.currentChange(ctx, t.Key)
	if err != nil {
		return verdict{}, err
	}
	if stored && c.HeadSHA != "" && info.HeadSHA == c.HeadSHA {
		return notApplied, nil
	}
	return neither, nil
}

// reconcileUpdateBody resolves a body-only update-change intent.
func (e *Engine) reconcileUpdateBody(ctx context.Context, t model.Task, in model.Intent) (verdict, error) {
	var a changeBodyArgs
	if err := json.Unmarshal(in.Args, &a); err != nil || a.ChangeID == "" {
		return neither, nil
	}
	info, found, err := e.deps.Forge.FindChangeByTaskKey(ctx, t.Key)
	if err != nil {
		return verdict{}, err
	}
	if !found || info.ID != a.ChangeID {
		return neither, nil
	}
	if info.Body == a.Body {
		return applied(a.ChangeID, ""), nil
	}
	return notApplied, nil
}

// reconcileRerun takes the rerun as applied when a check it was made for has a
// newer run, whatever its result. Missing checks or a result of the same run
// prove nothing. An intent of any status is the one rerun of its head, so an
// unproven one needs no owner.
func (e *Engine) reconcileRerun(ctx context.Context, in model.Intent) (verdict, error) {
	var a rerunArgs
	if err := json.Unmarshal(in.Args, &a); err != nil || in.HeadSHA == "" || len(a.Checks) == 0 {
		return neither, nil
	}
	checks, err := e.deps.Forge.ReadChecks(ctx, in.HeadSHA)
	if err != nil {
		return verdict{}, err
	}
	if slices.ContainsFunc(checks, func(c ports.Check) bool {
		run, ok := a.Checks[c.Name]
		return ok && c.HeadSHA == in.HeadSHA && c.Run > run
	}) {
		return applied("", ""), nil
	}
	return unproven, nil
}

// reconcileTaskState compares the state of the forge task of a close-task or
// reopen-task intent with want; a missing one ends as missing.
func (e *Engine) reconcileTaskState(ctx context.Context, in model.Intent, want ports.SourceState, missing verdict) (verdict, error) {
	var a taskCommentArgs
	if err := json.Unmarshal(in.Args, &a); err != nil || a.Source.SourceID == "" {
		return neither, nil
	}
	state, err := e.deps.Forge.ReadTaskState(ctx, a.Source)
	if err != nil {
		return verdict{}, err
	}
	switch state {
	case want:
		return applied(a.Source.SourceID, ""), nil
	case ports.SourceStateMissing:
		return missing, nil
	case ports.SourceStateOpen, ports.SourceStateClosed:
		return notApplied, nil
	}
	return verdict{}, fmt.Errorf("unknown source state %q", state)
}

// intentChange returns the stored change id of the task of in and that change
// on the forge; found is false when either of them is missing.
func (e *Engine) intentChange(ctx context.Context, in model.Intent, id string) (c model.Change, info ports.ChangeInfo, found bool, err error) {
	tc, err := e.storedChanges(ctx, in.Key)
	if err != nil {
		return model.Change{}, ports.ChangeInfo{}, false, err
	}
	all := slices.Concat(tc.merged, tc.reverts)
	if tc.current != nil {
		all = append(all, *tc.current)
	}
	i := slices.IndexFunc(all, func(c model.Change) bool { return c.ID == id })
	if i < 0 {
		return model.Change{}, ports.ChangeInfo{}, false, nil
	}
	info, found, err = e.deps.Forge.FindChangeByTaskKey(ctx, in.Key)
	return all[i], info, found && info.ID == id, err
}

// reconcileUpdateBranch takes a new head of the change as DDF's update only
// when it is the exact clean merge of the integration branch into the expected
// head. It stores that head without a base merge: a human may have made the
// same merge, so the approvals of the old head must not carry over (gate rule
// 4). Not applied needs the change and its branch at the expected head: a forge
// may push the merge and stop before it records it.
func (e *Engine) reconcileUpdateBranch(ctx context.Context, in model.Intent) (verdict, error) {
	var a updateBranchArgs
	if err := json.Unmarshal(in.Args, &a); err != nil {
		return neither, nil
	}
	c, info, found, err := e.intentChange(ctx, in, a.ChangeID)
	if err != nil {
		return verdict{}, err
	}
	old, n := in.ExpectedOldSHA, info.HeadSHA
	switch {
	case !found || !info.Open || old == "" || n == "" || branchRef(c.Branch) != in.TargetRef:
		return neither, nil
	case n == old:
		if sha, found, err := e.cloneRef(ctx, in.TargetRef); err != nil || !found || sha != old {
			return neither, err
		}
		return notApplied, nil
	case c.HeadSHA != old && c.HeadSHA != n:
		return neither, nil
	}
	base, ok, err := e.baseMerged(ctx, old, n)
	if err != nil {
		return verdict{}, err
	}
	if !ok {
		return neither, nil
	}
	want, conflicts, err := e.mergeTree(ctx, old, base)
	if err != nil {
		return verdict{}, unreadable(ctx, "merge of "+base, err)
	}
	tree, err := e.deps.Git.Run(ctx, e.settings.CloneDir, nil, "rev-parse", "--verify", n+"^{tree}")
	if err != nil {
		return verdict{}, unreadable(ctx, "tree of "+n, err)
	}
	if len(conflicts) > 0 || strings.TrimSpace(string(tree)) != want {
		return neither, nil
	}
	if c.HeadSHA != n {
		if err := e.storeHead(ctx, c, n); err != nil {
			return verdict{}, err
		}
		e.deps.Logger.Info("updated branch adopted", "key", string(in.Key), "changeId", c.ID, "oldHead", old, "head", n)
	}
	return applied(c.ID, n), nil
}

// reconcileMerge records the merge the forge reports for the change and head
// of in. That does not say who merged, so a human merge of the same head while
// the intent is pending counts as DDF's own. Not merged is proven only
// together with git: a forge may push the merge commit and stop before it
// records it.
func (e *Engine) reconcileMerge(ctx context.Context, in model.Intent) (verdict, error) {
	var a mergeArgs
	if err := json.Unmarshal(in.Args, &a); err != nil {
		return neither, nil
	}
	c, info, found, err := e.intentChange(ctx, in, a.ChangeID)
	if err != nil {
		return verdict{}, err
	}
	if !found || in.HeadSHA == "" || c.HeadSHA != in.HeadSHA || info.HeadSHA != in.HeadSHA {
		return neither, nil
	}
	if !info.Merged {
		if c.PatchID == "" {
			return neither, nil
		}
		landed, err := e.landed(ctx, c)
		if err != nil {
			return verdict{}, err
		}
		if landed || c.MergeSHA != "" {
			return neither, nil
		}
		return notApplied, nil
	}
	sha, ok, err := e.forgeMerge(ctx, c, info)
	if err != nil {
		return verdict{}, err
	}
	if !ok || (c.MergeSHA != "" && c.MergeSHA != sha) {
		return neither, nil
	}
	if c.MergeSHA == "" {
		if _, err := e.recordMerge(ctx, c, sha); err != nil {
			return verdict{}, err
		}
	}
	return applied(c.ID, sha), nil
}

// landed reports whether a commit on the first-parent line of the fetched
// integration branch, after its merge base with the head of c, has the
// patch-id of c.
func (e *Engine) landed(ctx context.Context, c model.Change) (bool, error) {
	if err := e.deps.Git.Fetch(ctx, e.settings.CloneDir); err != nil {
		return false, err
	}
	tip, err := e.integrationTip(ctx)
	if err != nil {
		return false, err
	}
	mb, err := e.mergeBase(ctx, tip, c.HeadSHA)
	if err != nil {
		return false, unreadable(ctx, "head of change "+c.ID, err)
	}
	out, err := e.deps.Git.Run(ctx, e.settings.CloneDir, nil, "rev-list", "--first-parent", mb+".."+tip)
	if err != nil {
		return false, unreadable(ctx, "commits after "+mb, err)
	}
	for _, sha := range strings.Fields(string(out)) {
		if match, err := e.revertsAs(ctx, sha, c.PatchID); err != nil || match {
			return match, err
		}
	}
	return false, nil
}

// adoptRevert looks for the revert change of merge commit sha that DDF opened
// for the task of key and stores it: the open change of the key that is not
// stored yet and is the exact reverse of sha. Without one the revert was not
// applied, and because there is one revert write per merge commit, the verdict
// then flags the task.
func (e *Engine) adoptRevert(ctx context.Context, key model.TaskKey, sha string) (verdict, error) {
	tc, err := e.storedChanges(ctx, key)
	if err != nil {
		return verdict{}, err
	}
	i := slices.IndexFunc(tc.merged, func(c model.Change) bool { return c.MergeSHA == sha })
	if i < 0 {
		return neither, nil
	}
	if rv, paired := revertOf(tc.reverts, tc.merged[i]); paired {
		return applied(rv.ID, rv.HeadSHA), nil
	}
	info, found, err := e.deps.Forge.FindChangeByTaskKey(ctx, key)
	if err != nil {
		return verdict{}, err
	}
	if !found || slices.ContainsFunc(slices.Concat(tc.merged, tc.reverts), func(c model.Change) bool { return c.ID == info.ID }) {
		v := notApplied
		v.flag = fmt.Sprintf("revert of merge commit %s failed; a revert branch without a change record may be on the remote", sha)
		return v, nil
	}
	if !info.Open || tc.current != nil || info.ID == "" || info.Branch == "" || info.HeadSHA == "" {
		return neither, nil
	}
	if err := e.deps.Git.Fetch(ctx, e.settings.CloneDir); err != nil {
		return verdict{}, err
	}
	want, exact, err := e.reversePatchID(ctx, sha)
	if err != nil {
		return verdict{}, err
	}
	pid, err := e.changePatchID(ctx, info.HeadSHA)
	if err != nil {
		return verdict{}, err
	}
	if !exact || pid != want {
		return neither, nil
	}
	if err := e.recordRevert(ctx, key, info, pid); err != nil {
		return verdict{}, err
	}
	e.deps.Logger.Info("revert change adopted", "key", string(key), "mergeSha", sha, "changeId", info.ID)
	return applied(info.ID, info.HeadSHA), nil
}

// changePatchID is the patch-id of head against the integration tip. A git
// error wraps errUnreadableCommit.
func (e *Engine) changePatchID(ctx context.Context, head string) (string, error) {
	tip, err := e.integrationTip(ctx)
	if err != nil {
		return "", err
	}
	pid, err := e.deps.Git.PatchID(ctx, e.settings.CloneDir, tip, head)
	if err != nil {
		return "", unreadable(ctx, "change head "+head, err)
	}
	return pid, nil
}

// unrecorded returns the last succeeded live intent of op of the task of c
// that match accepts and that names a new SHA: a write whose result a crash or
// a store error may have kept from the stored change.
func (e *Engine) unrecorded(ctx context.Context, c model.Change, op model.IntentOperation, match func(model.Intent) bool) (model.Intent, bool, error) {
	intents, err := e.deps.Store.ListIntents(ctx, c.Key)
	if err != nil {
		return model.Intent{}, false, err
	}
	for _, in := range slices.Backward(intents) {
		if in.Operation == op && in.Status == model.IntentStatusSucceeded && !in.DryRun && in.NewSHA != "" && match(in) {
			return in, true, nil
		}
	}
	return model.Intent{}, false, nil
}

// adoptMerge records the merge of a succeeded merge intent of the stored head
// of c, which has no merge yet. It creates no merge past the gate: such an
// intent exists only after the gate passed that head.
func (e *Engine) adoptMerge(ctx context.Context, c model.Change) (model.Change, bool, error) {
	in, found, err := e.unrecorded(ctx, c, model.IntentOperationMerge, func(in model.Intent) bool {
		return in.ObjectID == c.ID && in.HeadSHA == c.HeadSHA
	})
	if err != nil || !found {
		return c, false, err
	}
	if c, err = e.recordMerge(ctx, c, in.NewSHA); err != nil {
		return c, false, err
	}
	e.deps.Logger.Info("merge adopted", "key", string(c.Key), "changeId", c.ID, "mergeSha", c.MergeSHA)
	return c, true, nil
}

// adoptBaseSync records the base merge of a succeeded update-branch intent of
// the stored head of c. A new head git cannot read is an owner reason.
func (e *Engine) adoptBaseSync(ctx context.Context, c model.Change) (baseSync, bool, error) {
	in, found, err := e.unrecorded(ctx, c, model.IntentOperationUpdateBranch, func(in model.Intent) bool {
		return in.ExpectedOldSHA == c.HeadSHA && in.TargetRef == branchRef(c.Branch) && in.NewSHA != c.HeadSHA
	})
	if err != nil || !found {
		return baseSync{}, false, err
	}
	s, err := e.recordBaseMerge(ctx, c.Key, c, in.NewSHA, in.ID)
	if errors.Is(err, errUnreadableCommit) {
		e.deps.Logger.Warn("base merge of the forge unreadable", "key", string(c.Key), "changeId", c.ID, "err", err)
		s, err = baseSync{owner: "update-branch head " + in.NewSHA + " cannot be read"}, nil
	}
	return s, err == nil, err
}

// recordMerge stores c as merged now as commit sha.
func (e *Engine) recordMerge(ctx context.Context, c model.Change, sha string) (model.Change, error) {
	now := e.deps.Clock.Now()
	c.MergeSHA, c.MergedAt, c.Open, c.UpdatedAt = sha, &now, false, now
	if err := e.deps.Store.UpdateChange(ctx, c); err != nil {
		return c, fmt.Errorf("record merge: %w", err)
	}
	return c, nil
}

// storeHead stores head as the new head of c, with its patch-id against the
// integration tip and its CI wait starting now.
func (e *Engine) storeHead(ctx context.Context, c model.Change, head string) error {
	pid, err := e.changePatchID(ctx, head)
	if err != nil {
		return err
	}
	now := e.deps.Clock.Now()
	c.HeadSHA, c.PatchID, c.CISince, c.UpdatedAt = head, pid, &now, now
	return e.deps.Store.UpdateChange(ctx, c)
}
