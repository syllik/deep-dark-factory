package lifecycle

import (
	"errors"
	"reflect"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/model"
)

func TestRouteSyncMerge(t *testing.T) {
	l := DefaultLimits()
	s := Status{State: model.TaskStateMerge}
	owner := func(reason string) Outcome {
		return Outcome{State: model.TaskStateMerge, Flag: model.TaskFlagNeedsOwner, Reason: reason}
	}
	cases := []struct {
		name string
		r    SyncResult
		runs []model.Run
		want Outcome
	}{
		{"up-to-date", SyncResultUpToDate, nil, Outcome{State: model.TaskStateMerge}},
		{"merged", SyncResultMerged, nil, Outcome{State: model.TaskStateCI, Reason: "merged"}},
		{"conflict within bound", SyncResultConflict, boundsRuns(1, model.RunPurposeSync), Outcome{State: model.TaskStateFixing, Action: ActionSyncBatch, Reason: "conflict"}},
		{"conflict over bound", SyncResultConflict, boundsRuns(2, model.RunPurposeSync), owner("bound exceeded: sync batches per change (2)")},
		{"conflict over run budget", SyncResultConflict, boundsRuns(20, model.RunPurposeReview), owner("bound exceeded: agent runs per task (20)")},
		{"workflow-changed", SyncResultWorkflowChanged, boundsRuns(2, model.RunPurposeSync), owner(ReasonWorkflowFiles)},
		{"forge-refused-workflows", SyncResultForgeRefusedWorkflows, boundsRuns(2, model.RunPurposeSync), owner(ReasonWorkflowFiles)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := append([]model.Run(nil), c.runs...)
			got, err := RouteSync(s, c.r, c.runs, 1, l)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
			if !reflect.DeepEqual(c.runs, before) {
				t.Error("input runs mutated")
			}
		})
	}
}

// TestRouteSyncWorkflowConsumesNoBatch shows a workflow refusal leaves the
// sync budget untouched: with one batch left, a later conflict still gets it.
func TestRouteSyncWorkflowConsumesNoBatch(t *testing.T) {
	l := DefaultLimits()
	s := Status{State: model.TaskStateMerge}
	prior := boundsRuns(1, model.RunPurposeSync)
	if o, _ := RouteSync(s, SyncResultWorkflowChanged, prior, 1, l); o.Action != ActionNone || o.Reason != ReasonWorkflowFiles {
		t.Fatalf("workflow-changed = %+v", o)
	}
	if o, err := RouteSync(s, SyncResultConflict, prior, 1, l); err != nil || o.Action != ActionSyncBatch {
		t.Errorf("conflict after workflow refusal = %+v, %v, want ActionSyncBatch", o, err)
	}
}

// TestRouteSyncPerChange shows the sync batches of change 1 leave the budget
// of change 2 untouched.
func TestRouteSyncPerChange(t *testing.T) {
	l := DefaultLimits()
	s := Status{State: model.TaskStateMerge}
	first := boundsRuns(l.SyncBatches, model.RunPurposeSync)
	if o, err := RouteSync(s, SyncResultConflict, first, 1, l); err != nil || !isNeedsOwner(o) {
		t.Errorf("conflict on change 1 = %+v, %v, want needs-owner", o, err)
	}
	if o, err := RouteSync(s, SyncResultConflict, first, 2, l); err != nil || o.Action != ActionSyncBatch {
		t.Errorf("conflict on change 2 = %+v, %v, want ActionSyncBatch", o, err)
	}
	second := boundsOn(2, boundsRuns(l.SyncBatches, model.RunPurposeSync))
	if o, err := RouteSync(s, SyncResultConflict, second, 2, l); err != nil || !isNeedsOwner(o) {
		t.Errorf("conflict on change 2 over its bound = %+v, %v, want needs-owner", o, err)
	}
	if _, err := RouteSync(s, SyncResultConflict, nil, -1, l); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("change -1 err = %v, want ErrInvalidInput", err)
	}
}

func TestRouteSyncPublishing(t *testing.T) {
	l := DefaultLimits()
	s := Status{State: model.TaskStatePublishing}
	want := Outcome{State: model.TaskStatePublishing, Flag: model.TaskFlagNeedsOwner, Action: ActionDiscardSyncRun, Reason: ReasonWorkflowFiles}
	for _, r := range []SyncResult{SyncResultWorkflowChanged, SyncResultForgeRefusedWorkflows} {
		got, err := RouteSync(s, r, nil, 1, l)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v, want %+v", r, got, err, want)
		}
	}
	for _, r := range []SyncResult{SyncResultUpToDate, SyncResultMerged, SyncResultConflict, "bogus"} {
		if _, err := RouteSync(s, r, nil, 1, l); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", r, err)
		}
	}
}

// TestRouteSyncDiscardedSyncRunConsumesNoBatch shows the sync run discarded
// after a publishing-state workflow stop opens no sync batch: with one
// counted batch left, a later conflict still gets it.
func TestRouteSyncDiscardedSyncRunConsumesNoBatch(t *testing.T) {
	discarded := boundsRun(model.RunPurposeSync, 1, model.RunStatusDiscarded)
	c, err := CountRuns([]model.Run{discarded}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if c.SyncBatches != 0 {
		t.Errorf("SyncBatches = %d, want 0", c.SyncBatches)
	}
	l := DefaultLimits()
	l.SyncBatches = 2
	runs := append(boundsRuns(1, model.RunPurposeSync), discarded)
	o, err := RouteSync(Status{State: model.TaskStateMerge}, SyncResultConflict, runs, 1, l)
	if err != nil || o.Action != ActionSyncBatch {
		t.Errorf("conflict after discarded sync run = %+v, %v, want ActionSyncBatch", o, err)
	}
}

func TestRouteSyncInvalid(t *testing.T) {
	l := DefaultLimits()
	if _, err := RouteSync(Status{State: model.TaskStateMerge}, "bogus", nil, 1, l); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("unknown result err = %v, want ErrInvalidInput", err)
	}
	if _, err := RouteSync(Status{State: model.TaskStateReview}, SyncResultMerged, nil, 1, l); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("review state err = %v, want ErrInvalidTransition", err)
	}
	flagged := Status{State: model.TaskStateMerge, Flags: []model.TaskFlag{model.TaskFlagHold}}
	if _, err := RouteSync(flagged, SyncResultMerged, nil, 1, l); !errors.Is(err, ErrFlagged) {
		t.Errorf("flagged err = %v, want ErrFlagged", err)
	}
}
