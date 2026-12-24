// Package daemon is the DDF engine (spec §4.4, §4.5): it wires the core
// modules to the adapters and advances tasks through the lifecycle one tick
// at a time.
//
// Open loads the project, projects and routing config, opens the store, the
// git runner, forge-local and the Publisher, and builds the Engine. Every
// forge write and the daemon push run inside an intent (spec §4.5): the
// intent is stored before the write and resolved after it, so a crash
// between the two is found and never retried blindly. A live write has three
// outcomes (ports.Forge): applied, refused with ports.ErrNotApplied, and
// unknown, which is every other error. An unknown one leaves the intent
// pending, so no further step of the task runs before it is reconciled, and the
// write is made again only when it is proven not applied and the step judged it
// again.
//
// The title and body stored at intake are the accepted text of a task: every
// brief is built from them and nothing replaces them. The text on the forge is
// only compared with them, before each step (tasktext.go). A difference stores
// one task-text question per new text with needs-owner; it holds a digest and no
// part of either text, and its answer continues the task with the accepted text
// and reaches no agent.
//
// Every agent run is stored, and the run budget is checked before each
// attempt. In review the required reviewers run on the change head; each
// review is signed with the review-signing key from the Secrets port, stored,
// and projected to the forge. In merge the gate is fed only from the store,
// git and forge reads (the change's head, open and draft state), and a passing
// gate merges the pinned head and closes the task. A hard stop or path policy
// on a head not asked about yet stores one question for that head together
// with needs-owner and hit_stop; a later refusal on an asked head only stays.
// For a task flagged needs-owner with an unanswered question, the tick reads
// the owner answers instead of any other step: the first answer by an allowed
// actor after the question answers it and clears needs-owner (hit_stop, hold
// and failed stay), and the gate takes the entries of every answered question
// as approved hard-stop entries.
// A path-policy or hard-stop refusal of the Publisher stores one publish-time
// question (no head, since nothing was published) with needs-owner and
// hit_stop; the task stays in publishing. An allowed answer to it moves the
// task back to running, or to fixing when it has a current change, in the same
// transaction, and every later Executor brief carries the answered
// publish-time and reverted questions as ownerAnswers. Publish passes the entries of every
// answered question to the Publisher as approved, so a rerun with the same
// hard-stop entries is published while a forbidden path or symlink is
// refused again; hit_stop keeps the change from merging autonomously. Any
// other headless question is left alone (fail closed).
// In ci the first red of a change head reruns its failed checks once through
// a rerun-checks intent, which stores the run numbers of the failed checks. A red
// counts as the red after the rerun only from a newer run and goes to a CI-fix;
// an old one waits up to the CI wait. A pass of a newer run records the check as
// a flake.
// Correction, CI-fix and sync batches run within their bounds.
//
// The pending intents are reconciled first in every tick, also while paused,
// and in Recover on start (reconcile.go). A write proven applied is recorded
// at once; one proven not applied fails, and one without proof goes to the
// owner, only when the intent is five minutes old. A write that succeeded but
// was never recorded is adopted by the step that would repeat it.
//
// Text an agent or its adapter wrote never reaches the daemon log, or an
// error that Tick returns, uncleaned. The text of a failed or invalid run is
// not logged at all, not even redacted: the log gets the failure class and,
// for an invalid result, the failing location in DDF's own schema or the
// position of a finding. ASK and REJECT text is logged only after agentLogText
// cleaned it with the credential values recorded for that attempt. Reviewer
// findings are named by position, never by id; the finding ids of a wontFix
// list are logged only cleaned with the Redactor of the run that wrote them.
//
// Each live tick then runs the revert scan over the DDF merge commits of
// the last 24 h: a red commit is rerun once, a red after the rerun, which
// counts only from a newer run than the one that was rerun, opens a
// revert change, reopens the task to ready with needs-owner, and a second
// DDF-attributed red within 24 h also sets the revert-red pause, once per
// merge commit. The merge commit of a revert that DDF itself merged is watched
// too: a red after its rerun only sets that pause, once, and is never
// reverted. The global pause set is persisted in the store: while it is
// non-empty a tick takes no other step, and the merge gate reads it again at
// gate time. Only Resume clears it.
//
// A reverted task runs again on a second change (spec §5.2). The answer step
// stores one question of category reverted for it and reads the answers only
// once the revert change is merged: the forge reports its stored head as merged
// with a commit on the integration branch, or a git search finds its patch
// there. The search checks each commit after the base of the revert once, and a
// commit git cannot read holds only that task. An allowed answer clears
// needs-owner; the scheduler then admits the task as usual, without a new
// Planner run. change.go decides which stored change is the current one: the
// unmerged change of kind change. A merged change is never worked on again,
// the next change has its own branch, and the batch bounds count per change
// number while the run budget counts per task.
//
// The open revert change of such a task is driven by revertchange.go, right
// before the answer step and never while paused: checks with one rerun, one R1
// review with the hard-stop checklist, a clean base sync when the base moved,
// and the unchanged merge gate, judged on the position of the revert change
// while the task itself stays in ready with needs-owner. Its position is read
// from the store on every tick, so a restart continues or stops and repeats no
// write. Any doubt leaves the change to the owner with one
// revert-left-to-owner event, after which DDF never acts on it again. No
// Executor works on a revert.
package daemon
