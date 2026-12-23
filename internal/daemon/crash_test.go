package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/adapters/forge/local"
	"github.com/syllik/deep-dark-factory/internal/adapters/sandbox/fake"
	"github.com/syllik/deep-dark-factory/internal/core/config"
	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/policy/signature"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/fakes"
	"github.com/syllik/deep-dark-factory/test/faults"
)

// The crash matrix (#240): the engine crashes or gets an error at every
// intent operation. Each cell proves that no forge object is doubled, that
// nothing merges past the gate, and that the task goes on or is flagged.
//
// Three things the matrix leaves out on purpose:
//   - update-change has a second shape, the body-only update. No engine code
//     calls ForgeWrites.UpdateChangeBody, so no cell can reach it.
//   - A repeated reopen comment is documented behaviour (resumeReverted), and
//     a repeated projection of one reviewer and head replaces the file.
//     Neither counts as a second object.
//   - An intent that nothing proves stays pending and flags its task. No fault
//     here leaves one; reconcile_test.go covers it.

// Known gaps the cells pin down until they are fixed.
const (
	// An applied write whose call returned an error: its intent is failed, so an
	// applied rerun records no flake, and a merge is taken for the change being
	// closed or, on a revert change, its merge commit is not watched.
	crashGapParked = "#226"
	crashGapRerun  = "#229" // the merge-commit rerun has no intent
)

// crashColumn is one column of the matrix: the kind of fault, and whether it
// strikes the resolve of the row's intent instead of the row's write.
type crashColumn struct {
	name    string
	kind    faults.Kind
	resolve bool
}

func crashColumns() [6]crashColumn {
	return [6]crashColumn{
		{"C1 crash before the call", faults.KindCrashBefore, false},
		{"C2 crash after the call", faults.KindCrashAfter, false},
		{"C3 crash after the resolve", faults.KindCrashAfter, true},
		{"C4 call error, not applied", faults.KindFail, false},
		{"C5 call error, applied", faults.KindLoseAnswer, false},
		{"C6 resolve error", faults.KindFail, true},
	}
}

// crashCounts are the objects and writes of a cell that came after its
// start; a zero field means "nothing new".
type crashCounts struct {
	// On the forge and the remote. ForgeHead is 1 when the head of the change
	// record moved; Merges counts the daemon's commits on the integration
	// branch and Human everybody else's; ChecksDone counts passed and failed
	// check attempts.
	ForgeTasks, OpenTasks, Comments, ForgeChanges, ForgeHead, Projections, ChecksDone int
	Branches, Merges, Human                                                           int
	// In the store. StoredHead is 1 when the head of the stored change moved;
	// StoredMerges counts changes with a merge SHA.
	Runs, StoredTasks, StoredChanges, StoredHead, StoredMerges, Reviews, BaseMerges, Flakes, Questions, RerunEvents int
	// Reruns are the check reruns the forge applied.
	Reruns int
}

// crashEnd is a state of a cell. Reason is a part of the logged flag reason;
// crashUnreconcilable stands for the reason with the row's operation and
// intent ID. A task that was flagged at the start of the cell has no new
// reason unless an intent is held for the owner. Intents are the row's
// intents in creation order, as crashIntentString prints them. left is the
// reason why the revert change was left to the owner, empty when it was not;
// answered is set when the reverted question has its answer.
type crashEnd struct {
	state    model.TaskState
	flag     model.TaskFlag
	reason   string
	intents  []string
	counts   crashCounts
	left     string
	answered bool
}

// final reports whether e waits for the owner for good: nothing more may
// happen. A revert change that is neither held nor left goes on.
func (e crashEnd) final() bool { return e.reason != "" || e.left != "" }

const (
	crashUnreconcilable = "unreconcilable"
	crashWithoutPatch   = "task in publishing without its patch"
	crashPublishFailed  = "publish failed"

	crashOK         = "succeeded"
	crashPending    = "pending"
	crashError      = "failed error"
	crashNotApplied = "failed not-applied"
	crashUnproven   = "failed unproven"
)

// crashCell is one cell. held is what the faulted tick of a C6 cell leaves
// behind; no restart follows it. ticks is the number of ticks after the fault,
// or after the restart of a crash, that reach end; via are states the task
// passes through on the way. gap names the Issue of a known gap and skip says
// why the cell cannot occur.
type crashCell struct {
	held  *crashEnd
	ticks int
	via   []model.TaskState
	end   crashEnd
	gap   string
	skip  string
	// fault replaces the fault derived from the row and the column.
	fault *faults.Fault
	// answer is an owner answer given before the fault.
	answer string
	// again is the state after end, one more restart and one more tick; exits
	// are the exit codes of its sandbox runs, after those of the row.
	again *crashEnd
	exits []int
}

// crashRow is one operation (empty for the merge-commit rerun) with the
// snapshot it starts from, the forge or pusher method that writes it, the
// agent script and the exit codes of the sandbox runs. logged marks the row
// whose write error the engine logs and routes instead of returning. human
// are the files a human pushes to the integration branch before the fault.
type crashRow struct {
	name     string
	op       model.IntentOperation
	snapshot string
	port     faults.Port
	method   string
	script   func(a *fakes.Agent)
	exits    []int
	human    map[string]string
	logged   bool
	cells    [6]crashCell
}

// fault returns the fault of cell i.
func (r crashRow) fault(i int) faults.Fault {
	if f := r.cells[i].fault; f != nil {
		return *f
	}
	col := crashColumns()[i]
	if col.resolve {
		return faults.Fault{Port: faults.PortStore, Method: "ResolveIntent", Op: r.op, N: 1, Kind: col.kind}
	}
	return faults.Fault{Port: r.port, Method: r.method, N: 1, Kind: col.kind}
}

// Snapshot names that are not a task state.
const (
	crashSnapshotRed = "red"
	// The revert change is opened and stored and the task is in ready with
	// needs-owner; no step ran on the revert change and no question is asked.
	crashSnapshotReverted = "reverted"
	// The same after one step: the checks of the revert head are green, its
	// review is stored and the question is asked.
	crashSnapshotRevertReviewed = "revert-reviewed"
)

// onRevert reports whether the row starts at an open revert change.
func (r crashRow) onRevert() bool {
	return r.snapshot == crashSnapshotReverted || r.snapshot == crashSnapshotRevertReviewed
}

func crashOwner(state model.TaskState, reason string, intents []string, c crashCounts) crashEnd {
	return crashEnd{state: state, flag: model.TaskFlagNeedsOwner, reason: reason, intents: intents, counts: c}
}

// crashWaits is a task that still waits for its revert change: in ready, with
// the needs-owner it had at the start of the cell.
func crashWaits(intents []string, c crashCounts) crashEnd {
	return crashOwner(model.TaskStateReady, "", intents, c)
}

// crashLeft is e with the revert change left to the owner because of reason.
func crashLeft(e crashEnd, reason string) crashEnd {
	e.left = reason
	return e
}

func crashGoes(state model.TaskState, intents []string, c crashCounts) crashEnd {
	return crashEnd{state: state, intents: intents, counts: c}
}

// crashRows is the matrix.
func crashRows() []crashRow {
	const (
		planning   = model.TaskStatePlanning
		running    = model.TaskStateRunning
		publishing = model.TaskStatePublishing
		ci         = model.TaskStateCI
		review     = model.TaskStateReview
		fixing     = model.TaskStateFixing
		merge      = model.TaskStateMerge
		done       = model.TaskStateDone
		ready      = model.TaskStateReady
	)
	in := func(s ...string) []string { return s }
	held := func(e crashEnd) *crashEnd { return &e }
	const (
		reverted = "reverted: merge commit"
		revertOf = "revert of merge commit"
		moved    = "change head moved outside DDF"
		redTwice = "checks red after one rerun"
		refused  = "merge refused: review-stale"
	)

	hold := func(intent string) crashEnd {
		return crashEnd{state: merge, flag: model.TaskFlagHold, reason: "change-closed", intents: in(intent), counts: crashCounts{Merges: 1}}
	}
	executor := func(n int) func(*fakes.Agent) {
		return func(a *fakes.Agent) {
			for range n {
				a.Script(model.RoleExecutor, executorFix("hello again\n"))
			}
		}
	}

	// Counts several cells share.
	var (
		child    = crashCounts{Runs: 1, ForgeTasks: 1, OpenTasks: 1}
		children = crashCounts{Runs: 1, ForgeTasks: 2, OpenTasks: 2, StoredTasks: 2}
		pushed   = crashCounts{Runs: 1, Branches: 1}
		opened   = crashCounts{Runs: 1, Branches: 1, ForgeChanges: 1}
		adopted  = crashCounts{Runs: 1, Branches: 1, ForgeChanges: 1, StoredChanges: 1}
		updated  = crashCounts{Runs: 1, ForgeHead: 1}
		reviewed = crashCounts{Runs: 1, Reviews: 1, Projections: 1}
		again    = crashCounts{Runs: 2, Reviews: 2, Projections: 1}
		synced   = crashCounts{ForgeHead: 1, StoredHead: 1, BaseMerges: 1}
		flaked   = crashCounts{Reruns: 1, ChecksDone: 2, Flakes: 1}
		merged   = crashCounts{Merges: 1, StoredMerges: 1, OpenTasks: -1, Comments: 1}
		closed   = crashCounts{Merges: 1, StoredMerges: 1, OpenTasks: -1, Comments: 1, ChecksDone: 1}
		revertUp = crashCounts{ChecksDone: 1, ForgeChanges: 1, Branches: 1}
		stored   = crashCounts{ChecksDone: 1, ForgeChanges: 1, Branches: 1, StoredChanges: 1}
		reopened = crashCounts{ChecksDone: 1, ForgeChanges: 1, Branches: 1, StoredChanges: 1, OpenTasks: 1, Comments: 1}
		rerunOne = crashCounts{Reruns: 1, RerunEvents: 1, ChecksDone: 1}
		rerunTwo = crashCounts{Reruns: 2, RerunEvents: 1, ChecksDone: 2}
	)
	// The end of a reverted task: asked once, with n reopen comments.
	asked := func(c crashCounts, n int, intents ...string) crashEnd {
		c.OpenTasks, c.Comments, c.Questions = 1, n, 1
		return crashOwner(ready, reverted, intents, c)
	}
	// The revert head is red twice, so the revert is left to the owner. The
	// first of the three checks is the one of the merge commit.
	revertLeft := stored
	revertLeft.ChecksDone, revertLeft.Reruns = 3, 1
	redRevert := []int{1, 1, 1}

	// Counts of the rows on the revert change. The first tick after the
	// "reverted" snapshot also asks the reverted question.
	var (
		revertRed      = crashCounts{ChecksDone: 1, Questions: 1}
		revertRerun    = crashCounts{ChecksDone: 1, Reruns: 1} // before the question
		revertGreen    = crashCounts{ChecksDone: 2, Questions: 1, Reruns: 1, Flakes: 1, Runs: 1, Reviews: 1, Projections: 1}
		revertNoFlake  = crashCounts{ChecksDone: 2, Questions: 1, Reruns: 1, Runs: 1, Reviews: 1, Projections: 1}
		revertReviewed = crashCounts{ChecksDone: 1, Questions: 1, Runs: 1, Reviews: 1}
		revertPosted   = crashCounts{ChecksDone: 1, Questions: 1, Runs: 1, Reviews: 1, Projections: 1}
		revertMerged   = crashCounts{Merges: 1, StoredMerges: 1}
		revertWatched  = crashCounts{Merges: 1, StoredMerges: 1, ChecksDone: 1}
		revertMoved    = crashCounts{ForgeHead: 1}
		revertAdopted  = crashCounts{ForgeHead: 1, StoredHead: 1, ChecksDone: 1}
	)
	mergedToo := func(c crashCounts) crashCounts {
		c.Merges, c.StoredMerges = 1, 1
		return c
	}
	approve := func(a *fakes.Agent) { a.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApprove)}) }

	return []crashRow{
		{
			name: "create-task", op: model.IntentOperationCreateTask, snapshot: string(planning), port: faults.PortForge, method: "CreateTask",
			script: func(a *fakes.Agent) { a.Script(model.RolePlanner, fakes.AgentStep{Result: plannerDecompose(2)}) },
			cells: [6]crashCell{
				{ticks: 1, end: crashGoes(planning, in(crashNotApplied, crashOK, crashOK), children)},
				{ticks: 1, end: crashGoes(planning, in(crashOK, crashOK), children)},
				{ticks: 1, end: crashGoes(planning, in(crashOK, crashOK), children)},
				{ticks: 1, end: crashGoes(planning, in(crashError, crashOK, crashOK), children)},
				// Child 1 is found by its marker.
				{ticks: 1, end: crashGoes(planning, in(crashError, crashOK), children)},
				{held: held(crashGoes(planning, in(crashPending), child)), ticks: 1, end: crashGoes(planning, in(crashOK, crashOK), children)},
			},
		},
		{
			name: "push", op: model.IntentOperationPush, snapshot: string(running), port: faults.PortPusher, method: "Push",
			script: executor(2), exits: []int{0, 0},
			cells: [6]crashCell{
				{ticks: 2, via: []model.TaskState{running}, end: crashGoes(ci, in(crashNotApplied, crashOK),
					crashCounts{Runs: 2, Branches: 1, ForgeChanges: 1, StoredChanges: 1})},
				{ticks: 1, end: crashOwner(publishing, crashWithoutPatch, in(crashOK), pushed)},
				{ticks: 1, end: crashOwner(publishing, crashWithoutPatch, in(crashOK), pushed)},
				{end: crashOwner(publishing, crashPublishFailed, in(crashError), crashCounts{Runs: 1})},
				{end: crashOwner(publishing, crashPublishFailed, in(crashError), pushed)},
				{held: held(crashOwner(publishing, crashPublishFailed, in(crashPending), pushed)),
					ticks: 1, end: crashOwner(publishing, crashPublishFailed, in(crashOK), pushed)},
			},
		},
		{
			name: "open-change", op: model.IntentOperationOpenChange, snapshot: string(running), port: faults.PortForge, method: "PublishChange",
			script: executor(1), exits: []int{0},
			cells: [6]crashCell{
				{ticks: 1, end: crashOwner(publishing, crashWithoutPatch, in(crashNotApplied), pushed)},
				{ticks: 1, end: crashOwner(publishing, crashWithoutPatch, in(crashOK), adopted)},
				{ticks: 1, end: crashOwner(publishing, crashWithoutPatch, in(crashOK), adopted)},
				{end: crashOwner(publishing, crashPublishFailed, in(crashError), pushed)},
				{end: crashOwner(publishing, crashPublishFailed, in(crashError), opened)},
				{held: held(crashOwner(publishing, crashPublishFailed, in(crashPending), opened)),
					ticks: 1, end: crashOwner(publishing, crashPublishFailed, in(crashOK), adopted)},
			},
		},
		{
			name: "update-change", op: model.IntentOperationUpdateChange, snapshot: string(fixing), port: faults.PortForge, method: "PublishChange",
			script: executor(1), exits: []int{0},
			cells: [6]crashCell{
				{ticks: 1, end: crashOwner(publishing, crashWithoutPatch, in(crashNotApplied), crashCounts{Runs: 1})},
				{ticks: 1, end: crashOwner(publishing, crashWithoutPatch, in(crashOK), updated)},
				{ticks: 1, end: crashOwner(publishing, crashWithoutPatch, in(crashOK), updated)},
				{end: crashOwner(publishing, crashPublishFailed, in(crashError), crashCounts{Runs: 1})},
				{end: crashOwner(publishing, crashPublishFailed, in(crashError), updated)},
				{held: held(crashOwner(publishing, crashPublishFailed, in(crashPending), updated)),
					ticks: 1, end: crashOwner(publishing, crashPublishFailed, in(crashOK), updated)},
			},
		},
		{
			name: "post-review", op: model.IntentOperationPostReview, snapshot: string(review), port: faults.PortForge, method: "PostReview",
			script: func(a *fakes.Agent) {
				approve := fakes.AgentStep{Result: []byte(reviewerApprove)}
				a.Script(model.RoleR1, approve, approve)
			},
			cells: [6]crashCell{
				{ticks: 1, end: crashGoes(merge, in(crashUnproven, crashOK), again)},
				{ticks: 1, end: crashGoes(merge, in(crashUnproven, crashOK), again)},
				{ticks: 1, end: crashGoes(merge, in(crashOK, crashOK), again)},
				{ticks: 1, end: crashGoes(merge, in(crashError, crashOK), again)},
				{ticks: 1, end: crashGoes(merge, in(crashError, crashOK), again)},
				{held: held(crashGoes(review, in(crashPending), reviewed)), ticks: 1, end: crashGoes(merge, in(crashUnproven, crashOK), again)},
			},
		},
		{
			name: "update-branch", op: model.IntentOperationUpdateBranch, snapshot: string(merge), port: faults.PortForge, method: "UpdateBranchFromBase",
			human: map[string]string{"other.txt": "human\n"}, exits: []int{0},
			cells: [6]crashCell{
				{ticks: 1, end: crashGoes(ci, in(crashNotApplied, crashOK), synced)},
				// Nothing proves that DDF made the merge: no base merge is stored.
				{ticks: 1, end: crashGoes(ci, in(crashOK), crashCounts{ForgeHead: 1, StoredHead: 1})},
				{ticks: 1, end: crashGoes(ci, in(crashOK), synced)},
				{ticks: 1, end: crashGoes(ci, in(crashError, crashOK), synced)},
				{ticks: 2, via: []model.TaskState{ci}, end: crashOwner(ci, moved, in(crashError), crashCounts{ForgeHead: 1})},
				{held: held(crashGoes(merge, in(crashPending), crashCounts{ForgeHead: 1})),
					ticks: 1, end: crashGoes(ci, in(crashOK), crashCounts{ForgeHead: 1, StoredHead: 1})},
			},
		},
		{
			name: "rerun-checks", op: model.IntentOperationRerunChecks, snapshot: string(ci), port: faults.PortForge, method: "RerunChecks",
			exits: []int{1, 0},
			cells: [6]crashCell{
				{ticks: 1, end: crashGoes(fixing, in(crashUnproven), crashCounts{ChecksDone: 1})},
				{ticks: 1, end: crashGoes(review, in(crashOK), flaked)},
				{ticks: 1, end: crashGoes(review, in(crashOK), flaked)},
				// The failed intent counts as the one rerun of the head.
				{ticks: 1, end: crashGoes(fixing, in(crashError), crashCounts{ChecksDone: 1})},
				{ticks: 1, end: crashGoes(review, in(crashError), crashCounts{Reruns: 1, ChecksDone: 2}), gap: crashGapParked},
				{held: held(crashGoes(ci, in(crashPending), crashCounts{Reruns: 1, ChecksDone: 1})),
					ticks: 1, end: crashGoes(review, in(crashOK), flaked)},
			},
		},
		{
			name: "merge", op: model.IntentOperationMerge, snapshot: string(merge), port: faults.PortForge, method: "Merge",
			cells: [6]crashCell{
				{ticks: 1, end: crashGoes(done, in(crashNotApplied, crashOK+" sha"), merged)},
				{ticks: 1, end: crashGoes(done, in(crashOK+" sha"), merged)},
				{ticks: 1, end: crashGoes(done, in(crashOK+" sha"), merged)},
				{ticks: 1, end: crashGoes(done, in(crashError, crashOK+" sha"), merged)},
				{ticks: 1, end: hold(crashError), gap: crashGapParked},
				{held: held(crashGoes(merge, in(crashPending), crashCounts{Merges: 1})),
					ticks: 1, end: crashGoes(done, in(crashOK+" sha"), merged)},
			},
		},
		{
			name: "revert", op: model.IntentOperationRevert, snapshot: crashSnapshotRed, port: faults.PortForge, method: "Revert",
			exits: redRevert, logged: true,
			cells: [6]crashCell{
				{end: crashOwner(done, revertOf, in(crashNotApplied), crashCounts{ChecksDone: 1})},
				{ticks: 2, end: crashLeft(asked(revertLeft, 1, crashOK), redTwice)},
				{ticks: 2, end: crashLeft(asked(revertLeft, 1, crashOK), redTwice)},
				{end: crashOwner(done, revertOf, in(crashError), crashCounts{ChecksDone: 1})},
				{end: crashOwner(done, revertOf, in(crashError), revertUp)},
				{held: held(crashGoes(done, in(crashPending), revertUp)), ticks: 2, end: crashLeft(asked(revertLeft, 1, crashOK), redTwice)},
			},
		},
		{
			name: "reopen-task", op: model.IntentOperationReopenTask, snapshot: crashSnapshotRed, port: faults.PortForge, method: "ReopenTask",
			exits: redRevert,
			cells: [6]crashCell{
				{ticks: 2, end: crashLeft(asked(revertLeft, 1, crashNotApplied, crashOK), redTwice)},
				{ticks: 2, end: crashLeft(asked(revertLeft, 1, crashOK), redTwice)},
				{ticks: 2, end: crashLeft(asked(revertLeft, 1, crashOK), redTwice)},
				{ticks: 2, end: crashLeft(asked(revertLeft, 1, crashError, crashOK), redTwice)},
				{ticks: 2, end: crashLeft(asked(revertLeft, 2, crashError, crashOK), redTwice)},
				{held: held(crashGoes(done, in(crashPending), reopened)), ticks: 2, end: crashLeft(asked(revertLeft, 1, crashOK), redTwice)},
			},
		},
		{
			name: "close-task", op: model.IntentOperationCloseTask, snapshot: string(merge), port: faults.PortForge, method: "CloseTask",
			exits: []int{0},
			cells: [6]crashCell{
				{ticks: 1, end: crashGoes(done, in(crashNotApplied, crashOK), closed)},
				{ticks: 1, end: crashGoes(done, in(crashOK), closed)},
				{ticks: 1, end: crashGoes(done, in(crashOK), closed)},
				{ticks: 1, end: crashGoes(done, in(crashError, crashOK), closed)},
				{ticks: 1, end: crashGoes(done, in(crashError), closed)},
				{held: held(crashGoes(done, in(crashPending), merged)), ticks: 1, end: crashGoes(done, in(crashOK), closed)},
			},
		},
		{
			name: "merge-commit rerun", snapshot: string(done), port: faults.PortForge, method: "RerunChecks",
			script: approve, exits: []int{1, 1},
			cells: [6]crashCell{
				{ticks: 1, end: crashGoes(done, nil, rerunOne)},
				{ticks: 1, end: crashGoes(done, nil, rerunTwo), gap: crashGapRerun},
				{skip: "there is no intent, so no crash can come after its resolve"},
				{ticks: 1, end: crashGoes(done, nil, rerunOne)},
				{ticks: 1, end: crashGoes(done, nil, rerunTwo), gap: crashGapRerun},
				// The event is the store write that records this rerun.
				// The third attempt is red too: after one more restart the event
				// of the second rerun leads to the revert, not to a third rerun.
				{fault: &faults.Fault{Port: faults.PortStore, Method: "AppendEvent", N: 1, Kind: faults.KindFail},
					ticks: 1, end: crashGoes(done, nil, rerunTwo), gap: crashGapRerun,
					exits: []int{1, 0}, again: held(asked(crashCounts{Reruns: 2, RerunEvents: 1, ChecksDone: 4,
						ForgeChanges: 1, Branches: 1, StoredChanges: 1, Runs: 1, Reviews: 1, Projections: 1}, 1))},
			},
		},
		{
			name: "rerun-checks of a revert", op: model.IntentOperationRerunChecks, snapshot: crashSnapshotReverted, port: faults.PortForge, method: "RerunChecks",
			script: approve, exits: []int{1, 0},
			cells: [6]crashCell{
				{ticks: 1, end: crashLeft(crashWaits(in(crashUnproven), revertRed), redTwice)},
				{ticks: 1, end: crashWaits(in(crashOK), revertGreen)},
				{ticks: 1, end: crashWaits(in(crashOK), revertGreen)},
				// The failed intent counts as the one rerun of the head.
				{ticks: 1, end: crashLeft(crashWaits(in(crashError), revertRed), redTwice)},
				// The applied rerun turned the head green, but no flake is recorded.
				{ticks: 1, end: crashWaits(in(crashError), revertNoFlake), gap: crashGapParked},
				{held: held(crashWaits(in(crashPending), revertRerun)),
					ticks: 1, end: crashWaits(in(crashOK), revertGreen)},
			},
		},
		{
			// One review is scripted: a second reviewer run would fail the cell.
			name: "post-review of a revert", op: model.IntentOperationPostReview, snapshot: crashSnapshotReverted, port: faults.PortForge, method: "PostReview",
			script: approve, exits: []int{0},
			cells: [6]crashCell{
				{ticks: 1, end: crashWaits(in(crashUnproven), mergedToo(revertReviewed))},
				{ticks: 1, end: crashWaits(in(crashUnproven), mergedToo(revertPosted))},
				{ticks: 1, end: crashWaits(in(crashOK), mergedToo(revertPosted))},
				{ticks: 1, end: crashWaits(in(crashError), mergedToo(revertReviewed))},
				{ticks: 1, end: crashWaits(in(crashError), mergedToo(revertPosted))},
				{held: held(crashWaits(in(crashPending), crashCounts{ChecksDone: 1, Runs: 1, Reviews: 1, Projections: 1})),
					ticks: 1, end: crashWaits(in(crashUnproven), mergedToo(revertPosted))},
			},
		},
		{
			name: "update-branch of a revert", op: model.IntentOperationUpdateBranch, snapshot: crashSnapshotRevertReviewed, port: faults.PortForge, method: "UpdateBranchFromBase",
			human: map[string]string{"other.txt": "human\n"},
			cells: [6]crashCell{
				{ticks: 1, end: crashWaits(in(crashNotApplied, crashOK), synced)},
				// No base merge is stored, so the gate refuses the review of the old head.
				{exits: []int{0}, ticks: 1, end: crashLeft(crashWaits(in(crashOK), revertAdopted), refused)},
				{ticks: 1, end: crashWaits(in(crashOK), synced)},
				{ticks: 1, end: crashLeft(crashWaits(in(crashError), crashCounts{}), "a base sync of this head failed")},
				{ticks: 1, end: crashLeft(crashWaits(in(crashError), revertMoved), moved)},
				{held: held(crashWaits(in(crashPending), revertMoved)),
					exits: []int{0}, ticks: 1, end: crashLeft(crashWaits(in(crashOK), revertAdopted), refused)},
			},
		},
		{
			name: "merge of a revert", op: model.IntentOperationMerge, snapshot: crashSnapshotRevertReviewed, port: faults.PortForge, method: "Merge",
			exits: []int{0},
			cells: [6]crashCell{
				{ticks: 1, end: crashWaits(in(crashNotApplied, crashOK+" sha"), revertMerged)},
				// Recovery records the merge, so the next tick checks its commit. In C3
				// the first tick records it and the second one checks.
				{ticks: 1, end: crashWaits(in(crashOK+" sha"), revertWatched)},
				{ticks: 2, end: crashWaits(in(crashOK+" sha"), revertWatched)},
				{ticks: 1, end: crashLeft(crashWaits(in(crashError), crashCounts{}), "a merge of this head was tried and the change is still open")},
				// Without a succeeded intent the merge commit is not watched: the
				// second tick checks nothing.
				{ticks: 2, end: crashWaits(in(crashError), revertMerged), gap: crashGapParked},
				// The tick that records the merge also accepts the answer.
				{answer: "again", held: held(crashWaits(in(crashPending), crashCounts{Merges: 1})),
					ticks: 1, end: crashEnd{state: ready, intents: in(crashOK + " sha"), counts: revertWatched, answered: true}},
			},
		},
	}
}

// crashOperations reads the constants of type IntentOperation from the
// source of package model.
func crashOperations(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "core", "model", "enums.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, sp := range g.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "IntentOperation" {
				continue
			}
			for _, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok {
					t.Fatalf("%v: value is not a literal", vs.Names)
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, s)
			}
		}
	}
	return out
}

// crashCheckShape fails when an operation has no row, a row no operation, two
// rows the same name or a cell no end. An operation may have several rows.
func crashCheckShape(t *testing.T, rows []crashRow) {
	t.Helper()
	ops := crashOperations(t)
	if len(ops) == 0 {
		t.Fatal("no IntentOperation constant found")
	}
	var got []string
	reruns := 0
	names := map[string]bool{}
	for _, r := range rows {
		if names[r.name] {
			t.Errorf("two rows have the name %q", r.name)
		}
		names[r.name] = true
		if r.op == "" {
			reruns++
		} else {
			got = append(got, string(r.op))
		}
		for i, c := range r.cells {
			name := r.name + " " + crashColumns()[i].name
			switch {
			case c.skip != "":
				continue
			case c.end.state == "":
				t.Errorf("%s: empty cell", name)
			case r.op != "" && (c.held != nil) != (i == 5):
				t.Errorf("%s: C6, and no other cell, needs what the faulted tick leaves", name)
			case c.end.flag == "" && slices.Contains(c.end.intents, crashPending):
				t.Errorf("%s: a task that goes on may not end with a pending intent", name)
			case r.onRevert() && (c.end.state != model.TaskStateReady || (c.end.flag != model.TaskFlagNeedsOwner) != c.end.answered):
				t.Errorf("%s: the task must stay in ready, with needs-owner until its question is answered", name)
			case r.onRevert() && slices.Contains(c.end.intents, crashPending) != (c.end.reason == crashUnreconcilable):
				t.Errorf("%s: a pending intent, and nothing else, needs the reason of a held intent", name)
			case !r.onRevert() && (c.end.flag == "") != (c.end.reason == ""):
				t.Errorf("%s: a flag needs its reason", name)
			}
		}
	}
	if reruns != 1 {
		t.Errorf("rows without an operation = %d, want the merge-commit rerun only", reruns)
	}
	slices.Sort(ops)
	slices.Sort(got)
	got = slices.Compact(got)
	if !slices.Equal(got, ops) {
		t.Errorf("rows cover the operations %v, model has %v", got, ops)
	}
	if t.Failed() {
		t.FailNow()
	}
}

// crashTools are shared by every engine of the matrix and hold no state of a
// cell.
type crashTools struct {
	git       *git.Runner
	validator *model.ResultValidator
}

// crashEnv is one engine on a directory that holds everything: the bare
// remote, the clean clone, the forge-local data, the run and scratch
// directories and the store file.
type crashEnv struct {
	*engEnv
	root string
	host *fake.Host
	logs *syncBuffer
	// inj is nil in the fixture.
	inj *faults.Injector
}

func crashBare(root string) string { return filepath.Join(root, "remote.git") }

// newCrashEnv opens the engine of root at time start with IDs of prefix;
// inj, when set, wraps the forge, the pusher and the store.
func newCrashEnv(t *testing.T, tools crashTools, root string, start time.Time, prefix string, inj *faults.Injector) *crashEnv {
	t.Helper()
	ctx := t.Context()
	r := tools.git
	bare, clone, scratch := crashBare(root), filepath.Join(root, "clone.git"), filepath.Join(root, "scratch")
	dataDir := filepath.Join(root, "data")
	for _, d := range []string{scratch, dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(clone); err == nil {
		// A copied clone still names the remote of the fixture.
		engGit(t, r, clone, "config", "remote.origin.url", engFileURL(bare))
	}
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	host := fake.NewHost(ports.Capacity{CPUMillis: 1 << 40, MemoryBytes: 1 << 50, DiskBytes: 1 << 50})
	sb := host.Sandbox("ddfd-1")
	clock, ids := fakes.NewClock(start), fakes.NewIDs(prefix)
	f, err := local.Open(ctx, local.Config{
		ProjectID: engProject, DataDir: dataDir, RemoteURL: engFileURL(bare), Clock: clock, IDs: ids, Logger: logger,
		IntegrationBranch: engBranch, CloneDir: clone, RunDir: filepath.Join(root, "runs"), Git: r, Sandbox: sb,
		Verify: []string{"make verify"}, BranchPattern: "{type}/issue-{n}-{slug}", Identity: engIdentity,
	})
	if err != nil {
		t.Fatalf("open forge-local: %v", err)
	}
	dbPath := filepath.Join(root, "ddf.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cur := &st
	t.Cleanup(func() {
		if err := (*cur).Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	_, signer := engSigner(t, 1)
	verifier, err := signature.NewVerifier(signer.Public())
	if err != nil {
		t.Fatal(err)
	}
	key, err := model.NewTaskKey(model.TaskSource{Forge: local.ForgeName, Repository: engProject, SourceKind: "task", SourceID: "1"})
	if err != nil {
		t.Fatal(err)
	}

	var project config.Project
	project.IntegrationBranch = engBranch
	project.Verify = []string{"make verify"}
	project.Planning.MaxAutoChildren = 3
	var routing config.Routing
	routing.Tiers.Standard = []config.Entry{{Adapter: "fake", Provider: engProvider, Model: "fake-model"}}
	routing.Limits.MaxSubagentsPerRun = 3
	agent := fakes.NewAgent(tools.validator)
	d := daemon.Deps{
		Store: st, Forge: f, Sandbox: sb, Agent: agent,
		Secrets: fakes.NewSecrets(map[string]string{"agent/" + engProvider: "test-secret-agent"}),
		Clock:   clock, IDs: ids, Git: r,
		Publisher: &publisher.Publisher{Git: r, Clone: clone, Scratch: scratch, Sandbox: sb, Clock: clock, IDs: ids},
		Pusher:    daemon.NewGitPusher(r, logger), Checks: f,
		Ingest: func(ctx context.Context, mode ports.WriteMode) error {
			_, err := f.Ingest(ctx, mode)
			return err
		},
		Validator: tools.validator, Signer: signer, Verifier: verifier, Logger: logger,
	}
	if inj != nil {
		d.Store, d.Forge, d.Pusher = inj.Store(st), inj.Forge(f), inj.Pusher(d.Pusher)
	}
	e := &crashEnv{root: root, host: host, logs: logs, inj: inj, engEnv: &engEnv{
		git: r, bare: bare, dataDir: dataDir, forge: f, sandbox: sb, store: st, agent: agent, clock: clock,
		signer: signer, verifier: verifier, key: key, deps: d, dbPath: dbPath, cur: cur,
		settings: daemon.Settings{
			Project: project, Profile: policy.Profile{Autonomy: policy.AutonomyMergeIntegration, LowMaxLines: policy.DefaultLowMaxLines},
			Routing: routing, AllowedActors: []string{local.LocalOperator.ID}, Limits: lifecycle.DefaultLimits(),
			Mode: ports.WriteModeLive, Identity: engIdentity, CloneDir: clone, ScratchDir: scratch, ChangeTemplate: engTemplate,
			OperatorMax: policy.AutonomyMergeIntegration, WorkflowPaths: []string{".ddf/project.yaml"},
		},
	}}
	e.build(t)
	return e
}

// build makes a new engine on e's deps.
func (e *crashEnv) build(t *testing.T) {
	t.Helper()
	eng, err := daemon.New(e.settings, e.deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e.engine = eng
}

// restart replaces the engine by a new one on the same store, forge and
// clone, with a new instance lock, and recovers it. The clock moves past the
// age that ends an unproven intent.
func (e *crashEnv) restart(t *testing.T) {
	t.Helper()
	if err := e.clock.Advance(unprovenAfter); err != nil {
		t.Fatal(err)
	}
	e.deps.Sandbox = e.host.Sandbox("ddfd-2")
	e.deps.Lock = fakes.NewLock()
	e.build(t)
	recoverOK(t, e.engine)
}

// scriptExits scripts the exit codes of the next sandbox runs.
func (e *crashEnv) scriptExits(codes []int) {
	for _, c := range codes {
		e.host.ScriptRun(e.key, fake.RunStep{Outcome: ports.CellRunOutcome{ExitCode: c}})
	}
}

// answer gives the owner's answer body to the task now.
func (e *crashEnv) answer(t *testing.T, body string) {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"schema": "ddf.forge-local.answer/v1", "body": body, "author": local.LocalOperator.ID, "time": e.clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dataDir, "forge-local", engProject, "answers", "1", "a1.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// snapshot copies the directory of e with the store closed.
func (e *crashEnv) snapshot(t *testing.T, to string) {
	t.Helper()
	if err := e.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if err := os.CopyFS(to, os.DirFS(e.root)); err != nil {
		t.Fatalf("copy snapshot: %v", err)
	}
	st, err := store.Open(t.Context(), e.dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	e.store, *e.cur, e.deps.Store = st, st, st
	e.build(t)
}

// crashSnapshots runs one task from the inbox to done and returns, by name,
// a copy of its directory at every state the rows start from.
func crashSnapshots(t *testing.T, tools crashTools) map[string]string {
	t.Helper()
	dir := t.TempDir()
	out := map[string]string{}
	take := func(e *crashEnv, name string) {
		out[name] = filepath.Join(dir, "snapshot-"+name)
		e.snapshot(t, out[name])
	}

	root := filepath.Join(dir, "main")
	seed, _ := engSeedRepo(t, tools.git)
	if err := os.CopyFS(crashBare(root), os.DirFS(seed)); err != nil {
		t.Fatal(err)
	}
	e := newCrashEnv(t, tools, root, engStart, "fixture", nil)
	e.addInbox(t)
	e.scriptToMerge()
	for _, state := range []model.TaskState{model.TaskStatePlanning, model.TaskStateRunning, model.TaskStateCI,
		model.TaskStateReview, model.TaskStateMerge, model.TaskStateDone} {
		e.tickUntil(t, 3, state)
		take(e, string(state))
	}
	// The merge commit is red: its one rerun is started and recorded.
	e.scriptExits([]int{1})
	mustTick(t, e.engine)
	if n := len(globalEvents(t, e.engEnv, "merge-ci-rerun")); n != 1 {
		t.Fatalf("merge-ci-rerun events = %d, want 1", n)
	}
	take(e, crashSnapshotRed)
	// The forge orders the changes of a task by creation time.
	if err := e.clock.Advance(time.Second); err != nil {
		t.Fatal(err)
	}
	// Red again: the scan opens and stores the revert and moves the task. The
	// failed ingest ends the tick before the step on the revert change.
	e.scriptExits([]int{1})
	ingest, stop := e.deps.Ingest, errors.New("stop before the step on the revert change")
	e.deps.Ingest = func(context.Context, ports.WriteMode) error { return stop }
	e.build(t)
	if err := e.engine.Tick(t.Context()); !errors.Is(err, stop) {
		t.Fatalf("tick error = %v, want %v", err, stop)
	}
	e.deps.Ingest = ingest
	take(e, crashSnapshotReverted)
	e.scriptExits([]int{0})
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerApprove)})
	mustTick(t, e.engine)
	take(e, crashSnapshotRevertReviewed)

	root = filepath.Join(dir, "correction")
	if err := os.CopyFS(root, os.DirFS(out[string(model.TaskStateReview)])); err != nil {
		t.Fatal(err)
	}
	e = newCrashEnv(t, tools, root, engStart, "correction", nil)
	e.agent.Script(model.RoleR1, fakes.AgentStep{Result: []byte(reviewerRequestChanges)})
	e.tickUntil(t, 1, model.TaskStateFixing)
	take(e, string(model.TaskStateFixing))
	return out
}

// The fields of the forge-local records the checks read.
type (
	crashTaskRecord struct {
		State    string `json:"state"`
		Marker   string `json:"marker"`
		Comments []struct {
			Body string `json:"body"`
		} `json:"comments"`
	}
	crashChangeRecord struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		Branch   string `json:"branch"`
		HeadSHA  string `json:"headSha"`
		State    string `json:"state"`
		RevertOf string `json:"revertOf"`
		MergeSHA string `json:"mergeSha"`
	}
	crashReviewRecord struct {
		HeadSHA  string `json:"headSha"`
		Reviewer struct {
			ID string `json:"id"`
		} `json:"reviewer"`
	}
	crashCheckRecord struct {
		HeadSHA string `json:"headSha"`
		Status  string `json:"status"`
	}
)

// crashRecords decodes the forge-local records that match pattern.
func crashRecords[T any](t *testing.T, e *crashEnv, pattern ...string) []T {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(append([]string{e.dataDir, "forge-local", engProject}, pattern...)...))
	if err != nil {
		t.Fatal(err)
	}
	out := make([]T, 0, len(files))
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var v T
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatalf("decode %s: %v", p, err)
		}
		out = append(out, v)
	}
	return out
}

// crashCommit is one commit of the integration branch.
type crashCommit struct{ sha, tree, author string }

// crashView is everything a cell checks, read from the forge-local files,
// the bare remote and the store.
type crashView struct {
	task        model.Task
	flakes      int
	tasks       []crashTaskRecord
	changes     []crashChangeRecord
	projections []crashReviewRecord
	attempts    []crashCheckRecord
	branches    int
	commits     []crashCommit
	storedTasks int
	runs        []model.Run
	left        []model.Event
	stored      []model.Change
	reviews     []model.Review
	baseMerges  int
	questions   []model.Question
	intents     []model.Intent
	pending     []model.Intent
	rerunEvents int
	reruns      int
}

func crashMust[T any](t *testing.T) func(v T, err error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// view reads the state of e.
func (e *crashEnv) view(t *testing.T) crashView {
	t.Helper()
	ctx := t.Context()
	v := crashView{
		task:        getTask(t, e.engEnv, e.key),
		tasks:       crashRecords[crashTaskRecord](t, e, "tasks", "*.json"),
		changes:     crashRecords[crashChangeRecord](t, e, "changes", "*.json"),
		projections: crashRecords[crashReviewRecord](t, e, "reviews", "*", "*", "*.json"),
		attempts:    crashRecords[crashCheckRecord](t, e, "checks", "*", "*.json"),
		branches:    len(strings.Split(remoteHeads(t, e.git, e.bare), "\n")),
		storedTasks: len(crashMust[[]model.Task](t)(e.store.ListTasks(ctx))),
		runs:        crashMust[[]model.Run](t)(e.store.ListRuns(ctx, e.key)),
		left: slices.DeleteFunc(crashMust[[]model.Event](t)(e.store.ListEvents(ctx, e.key)),
			func(ev model.Event) bool { return ev.Type != "revert-left-to-owner" }),
		flakes:      len(crashMust[[]store.Flake](t)(e.store.ListFlakes(ctx, e.key))),
		stored:      crashMust[[]model.Change](t)(e.store.ListChanges(ctx, e.key)),
		questions:   questionsOf(t, e.engEnv, e.key),
		intents:     crashMust[[]model.Intent](t)(e.store.ListIntents(ctx, e.key)),
		pending:     crashMust[[]model.Intent](t)(e.store.PendingIntents(ctx)),
		rerunEvents: len(globalEvents(t, e.engEnv, "merge-ci-rerun")),
		reruns:      e.inj.Applied(faults.PortForge, "RerunChecks"),
	}
	for l := range strings.Lines(engGit(t, e.git, e.bare, "log", "--format=%H %T %ae", "refs/heads/"+engBranch)) {
		f := strings.Fields(l)
		v.commits = append(v.commits, crashCommit{f[0], f[1], f[2]})
	}
	for _, c := range v.stored {
		v.reviews = append(v.reviews, crashMust[[]model.Review](t)(e.store.ListReviews(ctx, e.key, c.ID))...)
		v.baseMerges += baseMerges(t, e.engEnv, c)
	}
	return v
}

// crashCount counts the elements of s that satisfy ok.
func crashCount[T any](s []T, ok func(T) bool) int {
	n := 0
	for _, v := range s {
		if ok(v) {
			n++
		}
	}
	return n
}

// totals are the counts of v; the head fields are set by since.
func (v crashView) totals() crashCounts {
	c := crashCounts{
		ForgeTasks: len(v.tasks), OpenTasks: crashCount(v.tasks, func(r crashTaskRecord) bool { return r.State == "open" }),
		ForgeChanges: len(v.changes), Projections: len(v.projections),
		ChecksDone: crashCount(v.attempts, func(r crashCheckRecord) bool { return r.Status == "passed" || r.Status == "failed" }),
		Branches:   v.branches, Merges: crashCount(v.commits, crashByDaemon), Runs: len(v.runs), StoredTasks: v.storedTasks,
		StoredChanges: len(v.stored), StoredMerges: crashCount(v.stored, func(c model.Change) bool { return c.MergeSHA != "" }),
		Reviews: len(v.reviews), BaseMerges: v.baseMerges, Flakes: v.flakes, Questions: len(v.questions),
		RerunEvents: v.rerunEvents, Reruns: v.reruns,
	}
	c.Human = len(v.commits) - c.Merges
	for _, r := range v.tasks {
		c.Comments += len(r.Comments)
	}
	return c
}

func crashByDaemon(c crashCommit) bool { return c.author == engIdentity.Email }

// since returns the counts of v that came after base.
func (v crashView) since(base crashView) crashCounts {
	got, was := v.totals(), base.totals()
	d, w := reflect.ValueOf(&got).Elem(), reflect.ValueOf(was)
	for i := range d.NumField() {
		d.Field(i).SetInt(d.Field(i).Int() - w.Field(i).Int())
	}
	// Only the open change of a cell can move: its change or its revert.
	for _, b := range base.changes {
		got.ForgeHead += crashCount(v.changes, func(c crashChangeRecord) bool { return c.ID == b.ID && c.HeadSHA != b.HeadSHA })
	}
	for _, b := range base.stored {
		got.StoredHead += crashCount(v.stored, func(c model.Change) bool { return c.ID == b.ID && c.HeadSHA != b.HeadSHA })
	}
	return got
}

// crashIntentString prints the outcome of an intent: its status, its error
// class when it failed, and "sha" when a merge recorded its commit.
func crashIntentString(in model.Intent) string {
	s := string(in.Status)
	if in.ErrorClass != "" {
		s += " " + in.ErrorClass
	}
	if in.Operation == model.IntentOperationMerge && in.NewSHA != "" {
		s += " sha"
	}
	return s
}

// crashUnique fails when two elements of s have the same non-empty key.
func crashUnique[T any](t *testing.T, what string, s []T, key func(T) string) {
	t.Helper()
	seen := map[string]bool{}
	for _, v := range s {
		k := key(v)
		if k != "" && seen[k] {
			t.Errorf("%s exists twice: %s", what, k)
		}
		seen[k] = true
	}
}

// check is the one check of every cell: the fault fired, no forge object
// exists twice, nothing merged past the gate, and the task, its intents and
// the counts since base are exactly want. scripted is the number of scripted
// sandbox runs.
func (e *crashEnv) check(t *testing.T, row crashRow, scripted int, base crashView, want crashEnd) {
	t.Helper()
	if !e.inj.Fired() {
		t.Fatal("the fault did not fire")
	}
	v := e.view(t)

	crashUnique(t, "forge task", v.tasks, func(r crashTaskRecord) string { return r.Marker })
	crashUnique(t, "open change of a branch", v.changes, func(c crashChangeRecord) string {
		if c.State != "open" {
			return ""
		}
		return c.Branch
	})
	crashUnique(t, "revert of a merge commit", v.changes, func(c crashChangeRecord) string { return c.RevertOf })
	crashUnique(t, "review projection", v.projections, func(r crashReviewRecord) string { return r.HeadSHA + " " + r.Reviewer.ID })
	for _, c := range v.stored {
		if !slices.ContainsFunc(v.changes, func(r crashChangeRecord) bool { return r.ID == c.ID }) {
			t.Errorf("stored change %s is not on the forge", c.ID)
		}
	}

	if got := v.since(base); got != want.counts {
		t.Errorf("new objects and writes:\n got %+v\nwant %+v", got, want.counts)
	}
	if n := v.since(base).Merges; n > 1 {
		t.Errorf("the daemon merged %d times", n)
	}
	for _, c := range v.commits {
		if crashByDaemon(c) && !e.gated(t, v, c) {
			t.Errorf("merge commit %s has the tree of no head of its change with an approving review and a passed check", c.sha)
		}
	}
	e.checkRevert(t, v, base, want)

	if v.task.State != want.state {
		t.Errorf("task state = %s, want %s", v.task.State, want.state)
	}
	var flags []model.TaskFlag
	if want.flag != "" {
		flags = []model.TaskFlag{want.flag}
	}
	if !slices.Equal(v.task.Flags, flags) {
		t.Errorf("task flags = %v, want %v", v.task.Flags, flags)
	}

	var got, pending, allPending []string
	for _, in := range v.intents {
		if slices.ContainsFunc(base.intents, func(b model.Intent) bool { return b.ID == in.ID }) || in.Operation != row.op {
			continue
		}
		got = append(got, crashIntentString(in))
		if in.Status == model.IntentStatusPending {
			pending = append(pending, in.ID)
		}
	}
	if !slices.Equal(got, want.intents) {
		t.Errorf("%s intents = %q, want %q", row.name, got, want.intents)
	}
	for _, in := range v.pending {
		allPending = append(allPending, in.ID)
	}
	if !slices.Equal(allPending, pending) {
		t.Errorf("pending intents = %v, want only %v of %s", allPending, pending, row.name)
	}

	flagged := logLines(e.logs, "task flagged")
	already := want.flag != "" && slices.Contains(base.task.Flags, want.flag)
	switch {
	case already:
		// An intent of a flagged task is held with a log line only.
		parked, lines := 0, logLines(e.logs, "pending intent left for the owner")
		if want.reason != "" {
			parked = 1
		}
		if len(flagged) != 0 || len(lines) != parked {
			t.Errorf("flag lines = %q, held intents = %q; want none and %d", flagged, lines, parked)
		}
	case want.flag == "" && len(flagged) != 0:
		t.Errorf("flag lines = %q, want none", flagged)
	case want.flag != "":
		reason := want.reason
		if reason == crashUnreconcilable {
			reason = fmt.Sprintf("unreconcilable %s intent %s", row.op, strings.Join(pending, ","))
		}
		if len(flagged) != 1 || len(logLines(e.logs, "task flagged", "flag="+string(want.flag), reason)) != 1 {
			t.Errorf("flag lines = %q, want one with %s and %q", flagged, want.flag, reason)
		}
	}

	for _, q := range v.questions {
		i := slices.IndexFunc(v.stored, func(c model.Change) bool { return c.Kind == model.ChangeKindRevert })
		if i < 0 || q.Category != "reverted" || q.HeadSHA != "" || len(q.Entries) != 0 || (q.AnsweredAt != nil) != want.answered ||
			!q.AskedAt.Equal(v.stored[i].CreatedAt) {
			t.Errorf("question = %+v, want a reverted one asked when the revert was created, answered: %v", q, want.answered)
		}
	}
	if n := len(e.host.Runs()); n > scripted {
		t.Errorf("sandbox runs = %d, only %d are scripted", n, scripted)
	} else if row.onRevert() && n != want.counts.ChecksDone {
		// Without an Executor every sandbox run is a check attempt.
		t.Errorf("sandbox runs = %d, want the %d check attempts", n, want.counts.ChecksDone)
	}
}

// checkRevert is the part of check for a stored revert change: no Executor
// works on it, its stored merge is the daemon's commit at the integration tip,
// and it is left to the owner exactly when want says so, once and by its
// stored head.
func (e *crashEnv) checkRevert(t *testing.T, v, base crashView, want crashEnd) {
	t.Helper()
	i := slices.IndexFunc(v.stored, func(c model.Change) bool { return c.Kind == model.ChangeKindRevert })
	if i < 0 {
		if want.left != "" || len(v.left) != 0 {
			t.Errorf("left to the owner = %+v without a stored revert change", v.left)
		}
		return
	}
	revert := v.stored[i]
	executor := func(r model.Run) bool { return r.Role == model.RoleExecutor }
	if n := crashCount(v.runs, executor) - crashCount(base.runs, executor); n != 0 {
		t.Errorf("Executor runs = %d, want none on a revert", n)
	}
	if tip := v.commits[0]; revert.MergeSHA == "" {
		if !revert.Open || revert.MergedAt != nil {
			t.Errorf("stored revert = %+v, want open", revert)
		}
	} else if revert.MergeSHA != tip.sha || !crashByDaemon(tip) || revert.Open || revert.MergedAt == nil {
		t.Errorf("stored revert = %+v, want merged by the daemon as %s", revert, tip.sha)
	}
	for _, in := range v.intents {
		if in.Operation == model.IntentOperationMerge && in.HeadSHA == revert.HeadSHA && in.NewSHA != "" && in.NewSHA != revert.MergeSHA {
			t.Errorf("merge intent of the revert has the SHA %s, the stored revert %q", in.NewSHA, revert.MergeSHA)
		}
	}
	var left [][]string
	for _, ev := range v.left {
		left = append(left, ev.Commits)
	}
	var wantLeft [][]string
	if want.left != "" {
		wantLeft = [][]string{{revert.HeadSHA}}
	}
	if !reflect.DeepEqual(left, wantLeft) {
		t.Errorf("commits of the revert-left-to-owner events = %v, want %v", left, wantLeft)
	}
	lines := logLines(e.logs, "revert change left to the owner")
	if len(lines) != len(wantLeft) || len(logLines(e.logs, "revert change left to the owner", want.left)) != len(wantLeft) {
		t.Errorf("lines of a revert left to the owner = %q, want %d with %q", lines, len(wantLeft), want.left)
	}
}

// gated reports whether the tree of merge commit c is the tree of a head
// with a stored approving r1 review, of the change c merged, without blocking
// findings and a passed check.
func (e *crashEnv) gated(t *testing.T, v crashView, c crashCommit) bool {
	t.Helper()
	return slices.ContainsFunc(v.reviews, func(r model.Review) bool {
		return r.Role == model.RoleR1 && r.Verdict == model.ReviewVerdictApprove && r.BlockingCount == 0 &&
			slices.ContainsFunc(v.changes, func(ch crashChangeRecord) bool { return ch.ID == r.ChangeID && ch.MergeSHA == c.sha }) &&
			slices.ContainsFunc(v.attempts, func(a crashCheckRecord) bool { return a.HeadSHA == r.HeadSHA && a.Status == "passed" }) &&
			engGit(t, e.git, e.bare, "rev-parse", r.HeadSHA+"^{tree}") == c.tree
	})
}

// still ticks twice and fails when the task, any applied write or the sandbox
// runs change.
func (e *crashEnv) still(t *testing.T) {
	t.Helper()
	applied := func() [4]int {
		return [4]int{e.inj.Applied(faults.PortForge, ""), e.inj.Applied(faults.PortPusher, ""), e.inj.Applied(faults.PortStore, ""),
			len(e.host.Runs())}
	}
	task, writes := getTask(t, e.engEnv, e.key), applied()
	tickEngine(t, e.engine, 2)
	if got := getTask(t, e.engEnv, e.key); !reflect.DeepEqual(got, task) {
		t.Errorf("two more ticks changed the task:\n got %+v\nwant %+v", got, task)
	}
	if got := applied(); got != writes {
		t.Errorf("two more ticks wrote or ran: forge, pusher, store, sandbox = %v, want %v", got, writes)
	}
}

// crashRunCell runs cell i of row on a copy of snapshot.
func crashRunCell(t *testing.T, tools crashTools, snapshot string, row crashRow, i int) {
	t.Helper()
	cell, kind := row.cells[i], row.fault(i).Kind
	inj, err := faults.New(row.fault(i))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "cell")
	if err := os.CopyFS(root, os.DirFS(snapshot)); err != nil {
		t.Fatal(err)
	}
	e := newCrashEnv(t, tools, root, engStart.Add(time.Minute), "cell", inj)
	if row.script != nil {
		row.script(e.agent)
	}
	exits := slices.Concat(row.exits, cell.exits)
	e.scriptExits(exits)
	if cell.answer != "" {
		e.answer(t, cell.answer)
	}
	if row.human != nil {
		pushBase(t, e.engEnv, row.human)
	}
	base := e.view(t)

	crashed, err := faults.Catch(func() error { return e.engine.Tick(t.Context()) })
	if !inj.Fired() {
		t.Fatalf("the fault did not fire in the first tick: %v", err)
	}
	switch wantCrash := kind == faults.KindCrashBefore || kind == faults.KindCrashAfter; {
	case crashed != wantCrash:
		t.Fatalf("crashed = %v (%v), want %v", crashed, err, wantCrash)
	case crashed:
		e.restart(t)
	case row.logged && err != nil:
		t.Fatalf("tick: %v, want the error logged only", err)
	case !row.logged && !errors.Is(err, faults.ErrInjected):
		t.Fatalf("tick error = %v, want the injected one", err)
	}
	next := func() {
		t.Helper()
		// Later writes get a later time, so intents list in creation order.
		if err := e.clock.Advance(time.Second); err != nil {
			t.Fatal(err)
		}
		mustTick(t, e.engine)
	}
	if cell.held != nil {
		e.check(t, row, len(exits), base, *cell.held)
	}

	var passed []model.TaskState
	for range cell.ticks {
		next()
		passed = append(passed, getTask(t, e.engEnv, e.key).State)
	}
	for _, s := range cell.via {
		if !slices.Contains(passed, s) {
			t.Errorf("states after the ticks = %v, want %s on the way", passed, s)
		}
	}
	e.check(t, row, len(exits), base, cell.end)
	if cell.end.final() {
		e.still(t)
	}
	if cell.again != nil {
		e.restart(t)
		next()
		e.check(t, row, len(exits), base, *cell.again)
	}
}

func TestEngine_CrashMatrix(t *testing.T) {
	rows := crashRows()
	crashCheckShape(t, rows)
	v, err := model.NewResultValidator()
	if err != nil {
		t.Fatal(err)
	}
	tools := crashTools{git: engRunner(t), validator: v}
	snapshots := crashSnapshots(t, tools)
	for _, row := range rows {
		for i, col := range crashColumns() {
			cell := row.cells[i]
			if cell.skip != "" {
				t.Logf("%s, %s cannot occur: %s", row.name, col.name, cell.skip)
				continue
			}
			snapshot, ok := snapshots[row.snapshot]
			if !ok {
				t.Fatalf("%s: no snapshot %q", row.name, row.snapshot)
			}
			t.Run(row.name+"/"+col.name, func(t *testing.T) {
				t.Parallel()
				if cell.gap != "" {
					t.Logf("this end is the known gap %s", cell.gap)
				}
				crashRunCell(t, tools, snapshot, row, i)
			})
		}
	}
}
