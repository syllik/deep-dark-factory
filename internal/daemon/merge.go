package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/policy/gate"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/patch"
)

// Merge gate read names recorded in gate.Input.ReadErrors.
const (
	readChange = "change"
	// readChangeMissing is a successful read that found no change; the gate
	// refuses it like a failed one.
	readChangeMissing = "change-missing"
	readBehindBase    = "behind-base"
	readMergeable     = "mergeable"
	readChangedPaths  = "changed-paths"
	readPatchID       = "patch-id"
	readChecks        = "checks"
	readReviews       = "reviews"
	readBaseMerges    = "base-merges"
	readPauseSet      = "pause"
	readQuestions     = "questions"
	// readGitMemory is recorded next to the name of a read that failed because
	// git was out of memory. That depends on the content, so it would fail
	// again on every tick.
	readGitMemory = "git-memory"
)

// reasonGitMemory is the owner reason of a merge refused for readGitMemory.
const reasonGitMemory = "git ran out of memory on the change; a human must merge it"

// Question categories of a merge-refusal question.
const (
	categoryPathPolicy = string(gate.ReasonPathPolicy)
	categoryHardStop   = string(gate.ReasonHardStop)
)

// merge evaluates the merge gate for a task in merge and, when the refusal
// routing allows it, merges the change pinned to the gate's head, records
// the merge and closes the task. A stored merge SHA of the latest change
// resumes at the close. A merge or a base sync that DDF made but could not
// record is recorded first, before any gate read (adoptMerge, adoptBaseSync).
// Then a changed task text is asked about (askTextChange), before the gate.
// A hard stop or path policy on a head not asked about yet stores one
// question for that head together with needs-owner and hit_stop.
func (e *Engine) merge(ctx context.Context, it tickTask) error {
	t := it.task
	forge := e.deps.Forge
	log := e.deps.Logger.With("key", string(t.Key))
	change, found, err := e.latestChange(ctx, t.Key)
	if err != nil {
		return err
	}
	if !found {
		_, err := e.apply(ctx, t, *ownerOutcome(statusOf(t), "task in merge has no stored change"), nil)
		return err
	}
	w := e.intents.Forge(forge)
	if change.MergeSHA != "" {
		return e.closeMerged(ctx, t, change.MergeSHA, w)
	}
	if c, adopted, err := e.adoptMerge(ctx, change); err != nil {
		return err
	} else if adopted {
		return e.closeMerged(ctx, t, c.MergeSHA, w)
	}
	if s, adopted, err := e.adoptBaseSync(ctx, change); err != nil {
		return err
	} else if adopted {
		return e.applyBaseSync(ctx, t, change, s)
	}
	// Not earlier: a question would keep a landed merge out of done, and the
	// revert scan would not watch its commit.
	if asked, err := e.askTextChange(ctx, it); err != nil || asked {
		return err
	}

	in, questions, err := e.gateInput(ctx, t, change)
	if err != nil {
		return err
	}
	if slices.Contains(in.ReadErrors, readChangeMissing) {
		return e.changeMissing(ctx, t, change)
	}
	d := gate.EvaluateMerge(in, e.deps.Verifier)
	status := statusOf(t)
	o, err := lifecycle.RouteRefusals(d, status, askedHeads(questions))
	if err != nil {
		return fmt.Errorf("route merge refusals: %w", err)
	}
	switch o.Action {
	case lifecycle.ActionMerge:
		// Handled below.
	case lifecycle.ActionBackoff:
		if slices.Contains(in.ReadErrors, readGitMemory) {
			_, err := e.apply(ctx, t, *ownerOutcome(status, reasonGitMemory), nil)
			return err
		}
		log.Info("merge backs off", "reason", o.Reason)
		return nil
	case lifecycle.ActionSync:
		log.Info("merge refused; syncing with the base", "reason", o.Reason)
		return e.syncWithBase(ctx, t, change)
	case lifecycle.ActionNotify:
		// The hold flag is set; the owner notification is a later task.
		_, err := e.apply(ctx, t, o, nil)
		return err
	case lifecycle.ActionNone:
		if o.Reason != "" {
			log.Info("merge refused", "reason", o.Reason, "next", string(o.State), "refusals", refusalReasons(d))
		}
		if o.AskedHead != "" {
			return e.ask(ctx, t, o, d)
		}
		_, err := e.apply(ctx, t, o, nil)
		return err
	case lifecycle.ActionCreateChildren, lifecycle.ActionRerunReviewer, lifecycle.ActionAddReviewer, lifecycle.ActionLeave,
		lifecycle.ActionRetry, lifecycle.ActionSyncBatch, lifecycle.ActionDiscardSyncRun,
		// These come only from lifecycle.RouteMergeCI (the revert scan),
		// never from refusal routing; they stay fail-closed here.
		lifecycle.ActionRerunCI, lifecycle.ActionOpenRevert, lifecycle.ActionPause:
		return fmt.Errorf("route merge refusals: unexpected action %q", o.Action)
	default:
		return fmt.Errorf("route merge refusals: unknown action %q", o.Action)
	}

	sha, err := w.Merge(ctx, t.Key, change.ID, d.Head)
	if errors.Is(err, ports.ErrHeadMoved) {
		log.Warn("change head moved during the merge", "head", d.Head)
		mo, rerr := lifecycle.RouteMerge(status, lifecycle.MergeResultHeadMoved)
		if rerr != nil {
			return rerr
		}
		_, err := e.apply(ctx, t, mo, nil)
		return err
	}
	if err != nil {
		// The next tick evaluates the gate again.
		return err
	}
	if sha == "" {
		log.Info("dry-run merge; task stays in merge", "head", d.Head)
		return nil
	}
	if change, err = e.recordMerge(ctx, change, sha); err != nil {
		return err
	}
	log.Info("change merged", "changeId", change.ID, "head", d.Head, "mergeSha", sha)
	return e.closeMerged(ctx, t, sha, w)
}

// closeMerged moves t, merged as mergeSHA, to done and then closes its
// forge task. Done comes first, so a failed close leaves a done task that
// closeDone closes on a later tick (#154).
func (e *Engine) closeMerged(ctx context.Context, t model.Task, mergeSHA string, w *ForgeWrites) error {
	o, err := lifecycle.RouteMerge(statusOf(t), lifecycle.MergeResultMerged)
	if err != nil {
		return err
	}
	if t, err = e.apply(ctx, t, o, nil); err != nil {
		return err
	}
	return e.closeTask(ctx, t, mergeSHA, w)
}

// closeTask runs the close-task intent of t merged as mergeSHA.
func (e *Engine) closeTask(ctx context.Context, t model.Task, mergeSHA string, w *ForgeWrites) error {
	src := model.TaskSource{Forge: t.Forge, Repository: t.Repository, SourceKind: t.SourceKind, SourceID: t.SourceID}
	return w.CloseTask(ctx, t.Key, src, "Merged by DDF as "+mergeSHA+".")
}

// closeDone runs the close-task intent again, with the same comment, for a
// task in done whose latest stored change has a merge SHA. Tick steps only
// tasks that Forge.ListCandidateTasks lists, which is the read that proves
// the forge task is still open. A done task whose latest change has a paired
// revert change is the revert scan's: its forge task may have been reopened
// already; the revert of an earlier change does not count. Any other done
// task is left alone.
func (e *Engine) closeDone(ctx context.Context, t model.Task) error {
	tc, err := e.storedChanges(ctx, t.Key)
	if err != nil {
		return fmt.Errorf("close done: %w", err)
	}
	change, found := tc.latest()
	if !found || change.MergeSHA == "" {
		return nil
	}
	if _, paired := revertOf(tc.reverts, change); paired {
		e.deps.Logger.Info("done task has a revert; left to the revert scan", "key", string(t.Key))
		return nil
	}
	e.deps.Logger.Info("done task still open on the forge; closing it again", "key", string(t.Key), "mergeSha", change.MergeSHA)
	return e.closeTask(ctx, t, change.MergeSHA, e.intents.Forge(e.deps.Forge))
}

// ask writes the merge-refusal outcome o of decision d, which asks the owner
// about head o.AskedHead, as one question stored with the needs-owner flag,
// hit_stop and a flag event in one transaction.
func (e *Engine) ask(ctx context.Context, t model.Task, o lifecycle.Outcome, d gate.Decision) error {
	st, err := lifecycle.SetFlag(statusOf(t), o.Flag)
	if err != nil {
		return fmt.Errorf("ask: %w", err)
	}
	now := e.deps.Clock.Now()
	next := t
	next.State, next.Flags, next.HitStop, next.UpdatedAt = o.State, st.Flags, true, now
	evType := eventFlag
	if o.State != t.State {
		evType = eventTransition
	}
	category := categoryHardStop
	if len(d.Paths.Forbidden) > 0 || len(d.Paths.Symlinks) > 0 {
		category = categoryPathPolicy
	}
	paths := slices.Concat(d.Paths.Forbidden, d.Paths.Symlinks)
	var entries []model.QuestionEntry
	for _, en := range d.Paths.Unapproved {
		paths = append(paths, en.Path)
		entries = append(entries, model.QuestionEntry{Path: en.Path, Deleted: en.Deleted, Mode: string(en.Mode), BlobID: en.BlobID})
	}
	slices.Sort(paths)
	q := model.Question{
		Key: t.Key, ID: e.deps.IDs.NewID(), Category: category,
		Text:    fmt.Sprintf("%s (head %s)", o.Reason, o.AskedHead),
		Paths:   slices.Compact(paths),
		HeadSHA: o.AskedHead, Entries: entries, AskedAt: now,
	}
	if err := e.deps.Store.AskQuestion(ctx, next, q, model.Event{Key: t.Key, Type: evType, At: now}); err != nil {
		return fmt.Errorf("ask: %w", err)
	}
	e.deps.Logger.Warn("task flagged", "key", string(t.Key), "flag", string(o.Flag), "reason", o.Reason,
		"questionId", q.ID, "head", o.AskedHead)
	return nil
}

// askedHeads returns the head of every question that has one, answered or
// not: the heads already asked about for a hard stop or path policy.
func askedHeads(qs []model.Question) []string {
	var out []string
	for _, q := range qs {
		if q.HeadSHA != "" {
			out = append(out, q.HeadSHA)
		}
	}
	return out
}

// approvedEntries returns the entries of every answered question: the
// hard-stop entries the owner approved.
func approvedEntries(qs []model.Question) []policy.HardStopEntry {
	var out []policy.HardStopEntry
	for _, q := range qs {
		if q.AnsweredAt == nil {
			continue
		}
		for _, en := range q.Entries {
			out = append(out, policy.HardStopEntry{Path: en.Path, Deleted: en.Deleted, Mode: policy.Mode(en.Mode), BlobID: en.BlobID})
		}
	}
	return out
}

// refusalReasons lists the reasons of d's refusals, joined by ",".
func refusalReasons(d gate.Decision) string {
	names := make([]string, 0, len(d.Refusals))
	for _, r := range d.Refusals {
		names = append(names, string(r.Reason))
	}
	return strings.Join(names, ",")
}

// gateInput builds the merge gate input of t and its stored change from the
// store, the clean clone and forge reads only, and returns the task's
// questions with it. Each failed read is recorded by name in ReadErrors,
// which refuses the merge.
func (e *Engine) gateInput(ctx context.Context, t model.Task, change model.Change) (gate.Input, []model.Question, error) {
	forge := e.deps.Forge
	g := e.deps.Git
	clone := e.settings.CloneDir
	if err := g.Fetch(ctx, clone); err != nil {
		return gate.Input{}, nil, err
	}
	base, err := e.integrationTip(ctx)
	if err != nil {
		return gate.Input{}, nil, err
	}
	in := gate.Input{
		OperatorMax: e.settings.OperatorMax,
		Profile:     e.settings.Profile,
		Task: gate.Task{Key: t.Key, Forge: t.Forge, Repository: t.Repository, State: t.State, Flags: t.Flags,
			HitStop: t.HitStop, Risk: t.Risk},
	}
	failed := func(name string, err error) {
		e.deps.Logger.Warn("merge gate read failed", "key", string(t.Key), "read", name, "err", err)
		in.ReadErrors = append(in.ReadErrors, name)
		if errors.Is(err, git.ErrMemoryLimit) && !slices.Contains(in.ReadErrors, readGitMemory) {
			in.ReadErrors = append(in.ReadErrors, readGitMemory)
		}
	}
	// The pause is read again at gate time, not taken from the tick's read;
	// an unreadable pause set counts as paused (fail closed).
	if pause, err := e.readPause(ctx); err != nil {
		in.Paused = true
		failed(readPauseSet, err)
	} else {
		in.Paused = lifecycle.Paused(pause)
	}
	// One read of the task's questions gives the asked heads and the
	// approved hard-stop entries.
	questions, err := e.deps.Store.ListQuestions(ctx, t.Key)
	if err != nil {
		questions = nil
		failed(readQuestions, err)
	}
	in.Approved = approvedEntries(questions)

	// The forge's head, open and draft state win; on a failed read the
	// stored values stay, and the failed read refuses anyway.
	head, open, draft := change.HeadSHA, change.Open, change.Draft
	switch info, found, err := e.forgeChange(ctx, t.Key, change); {
	case err != nil:
		failed(readChange, err)
	case !found:
		failed(readChangeMissing, errors.New("change not found on the forge"))
	default:
		head, open, draft = info.HeadSHA, info.Open, info.Draft
	}
	in.Change = gate.Change{ID: change.ID, HeadSHA: head, Open: open, Draft: draft, Mergeable: gate.MergeabilityUnknown}

	if contains, ok := e.gitTest(ctx, failed, readBehindBase, "merge-base", "--is-ancestor", base, head); ok {
		in.Change.Behind = !contains
		if !in.Change.Behind {
			in.Change.Mergeable = gate.MergeabilityMergeable
		} else if clean, ok := e.gitTest(ctx, failed, readMergeable, "merge-tree", "--write-tree", "--no-messages", head, base); ok {
			in.Change.Mergeable = gate.MergeabilityConflicting
			if clean {
				in.Change.Mergeable = gate.MergeabilityMergeable
			}
		}
	}

	if mb, err := e.mergeBase(ctx, base, head); err != nil {
		failed(readChangedPaths, err)
	} else if in.ChangedPaths, err = patch.ChangedPaths(ctx, g, clone, mb, head); err != nil {
		failed(readChangedPaths, err)
	}
	if pid, err := g.PatchID(ctx, clone, base, head); err != nil {
		failed(readPatchID, err)
	} else {
		in.PatchIDs = map[string]string{head: pid}
	}
	if in.Checks, err = forge.ReadChecks(ctx, head); err != nil {
		failed(readChecks, err)
	}
	if reviews, err := e.deps.Store.ListReviews(ctx, t.Key, change.ID); err != nil {
		failed(readReviews, err)
	} else {
		for _, r := range reviews {
			in.Reviews = append(in.Reviews, gate.Review{
				Role: r.Role, Head: r.HeadSHA, Round: r.Round, Verdict: r.Verdict, BlockingCount: r.BlockingCount,
				FindingsDigest: r.FindingsDigest, Version: r.SigVersion,
				KeyID: r.KeyID, Signature: r.Signature, Deep: r.Deep,
			})
		}
	}
	if bms, err := e.deps.Store.ListBaseMerges(ctx, t.Key, change.ID); err != nil {
		failed(readBaseMerges, err)
	} else {
		for _, bm := range bms {
			in.BaseMerges = append(in.BaseMerges, gate.BaseMerge{MergeSHA: bm.MergeSHA, ParentHeadSHA: bm.ParentHeadSHA, BaseSHA: bm.BaseSHA})
			// Rule 4 compares the patch-id of an earlier reviewed head with
			// the head's. A parent head without one only makes its reviews
			// stale (fail closed), so its error is not a failed read.
			if _, ok := in.PatchIDs[bm.ParentHeadSHA]; ok || in.PatchIDs == nil {
				continue
			}
			pid, err := g.PatchID(ctx, clone, base, bm.ParentHeadSHA)
			if err != nil {
				e.deps.Logger.Warn("base merge parent patch-id unreadable", "key", string(t.Key), "head", bm.ParentHeadSHA, "err", err)
				continue
			}
			in.PatchIDs[bm.ParentHeadSHA] = pid
		}
	}
	return in, questions, nil
}

// gitTest runs a git command in the clean clone whose exit code is its
// answer: exit 0 is true, exit 1 is false. Any other result records name as
// a failed read and reports ok false.
func (e *Engine) gitTest(ctx context.Context, failed func(string, error), name string, args ...string) (answer, ok bool) {
	_, err := e.deps.Git.Run(ctx, e.settings.CloneDir, nil, args...)
	if err == nil {
		return true, true
	}
	var ce *git.CommandError
	if errors.As(err, &ce) && ce.ExitCode == 1 {
		return false, true
	}
	failed(name, err)
	return false, false
}
