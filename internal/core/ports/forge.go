package ports

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// parseEnum returns the member of values spelled s, or an error naming what.
func parseEnum[T ~string](what, s string, values []T) (T, error) {
	for _, v := range values {
		if string(v) == s {
			return v, nil
		}
	}
	return "", fmt.Errorf("parse %s: unknown value %q", what, s)
}

// unmarshalEnum parses b with parse and stores the result in dst.
func unmarshalEnum[T ~string](dst *T, b []byte, parse func(string) (T, error)) error {
	v, err := parse(string(b))
	if err != nil {
		return err
	}
	*dst = v
	return nil
}

// WriteMode selects whether a forge write is performed.
type WriteMode string

// WriteMode values.
const (
	WriteModeLive   WriteMode = "live"
	WriteModeDryRun WriteMode = "dry-run"
)

// ParseWriteMode returns the WriteMode spelled s; an unknown or empty value is an error.
func ParseWriteMode(s string) (WriteMode, error) {
	return parseEnum("write mode", s, []WriteMode{WriteModeLive, WriteModeDryRun})
}

// UnmarshalText implements encoding.TextUnmarshaler through ParseWriteMode.
func (wm *WriteMode) UnmarshalText(b []byte) error {
	return unmarshalEnum(wm, b, ParseWriteMode)
}

// ErrNotApplied marks the error of a live write that is proven not applied: no
// part of it reached the forge or the remote. Every other error of a live
// write leaves its outcome unknown.
var ErrNotApplied = errors.New("write not applied")

// ErrHeadMoved is returned by Forge.Merge when the change head no longer
// equals the pinned SHA (spec §5.2, head moved during merge).
var ErrHeadMoved = fmt.Errorf("change head moved: %w", ErrNotApplied)

// ErrBehindBase is returned, wrapped, by Forge.Merge when the integration
// branch is not an ancestor of the pinned head, or moved during the merge. An
// error never matches both ErrBehindBase and ErrHeadMoved.
var ErrBehindBase = fmt.Errorf("change is behind its base: %w", ErrNotApplied)

// ErrWorkflowChanged is returned, wrapped, by Forge.UpdateBranchFromBase when
// the base changed the CI configuration, so it is not merged in.
var ErrWorkflowChanged = fmt.Errorf("base changed the workflow configuration: %w", ErrNotApplied)

// ErrRevertConflict is returned, wrapped, by Forge.Revert when undoing the
// merge on the current integration tip conflicts. Nothing is pushed or
// recorded.
var ErrRevertConflict = fmt.Errorf("revert conflicts with the integration branch: %w", ErrNotApplied)

// ErrTextNotAccepted is returned, wrapped, by Forge.ReadIntakeActor when no
// intake mark covers the given title and body. It is a read result, so it does
// not match ErrNotApplied.
var ErrTextNotAccepted = errors.New("no intake mark covers the task text")

// SyncConflictError is returned by Forge.UpdateBranchFromBase when merging the
// integration branch into the change head conflicts. Nothing is pushed.
type SyncConflictError struct {
	// Paths are the conflicting paths, sorted and unique.
	Paths []string
}

func (e *SyncConflictError) Error() string {
	return "merging the base conflicts on " + strings.Join(e.Paths, ", ")
}

// Unwrap makes the conflict match ErrNotApplied.
func (e *SyncConflictError) Unwrap() error { return ErrNotApplied }

// SourceState is the state of the forge object a task came from.
type SourceState string

// SourceState values.
const (
	SourceStateOpen   SourceState = "open"
	SourceStateClosed SourceState = "closed"
	// SourceStateMissing means that the forge positively says that the object
	// does not exist.
	SourceStateMissing SourceState = "missing"
)

// ParseSourceState returns the SourceState spelled s; an unknown or empty value is an error.
func ParseSourceState(s string) (SourceState, error) {
	return parseEnum("source state", s, []SourceState{SourceStateOpen, SourceStateClosed, SourceStateMissing})
}

// UnmarshalText implements encoding.TextUnmarshaler through ParseSourceState.
func (st *SourceState) UnmarshalText(b []byte) error {
	return unmarshalEnum(st, b, ParseSourceState)
}

// Identity is a forge or notify account: an intake actor, an answer author,
// a reviewer or a message sender.
type Identity struct {
	ID, Name string
}

// CandidateTask is a forge object that may become a task. Title and Body are
// valid UTF-8 and byte for byte the same in every read until somebody edits
// them. For an object DDF created they equal the text of its NewTask, without
// any marker the adapter added. A text that cannot be read is an error, never
// an empty text.
type CandidateTask struct {
	Source      model.TaskSource
	Title, Body string
	Labels      []string
}

// NewTask is a task DDF creates on the forge. Key goes into the hidden
// ddf:task-key marker (spec §4.5).
type NewTask struct {
	Key         model.TaskKey
	Title, Body string
	Labels      []string
}

// ChangeInfo is the forge's view of a change. A closed change has both Open
// and Merged false.
type ChangeInfo struct {
	ID, Branch, HeadSHA, Body string
	Open                      bool
	// Draft reports a change marked as draft on the forge; the merge gate
	// refuses it.
	Draft bool
	// Merged means that the forge itself reports the change as merged; then
	// Open is false and MergeSHA is the full SHA of the commit on the base
	// branch. An adapter that cannot name the SHA returns an error, never
	// Merged with an empty MergeSHA.
	Merged   bool
	MergeSHA string
}

// PublishRequest opens or updates the change of a task for a pushed head.
type PublishRequest struct {
	Key                         model.TaskKey
	Branch, BaseBranch, HeadSHA string
	Title, Body                 string
}

// Check is one CI check result for a head.
type Check struct {
	Name, HeadSHA     string
	Completed, Passed bool
	// Run is the number of the check run the result comes from. It is positive
	// and stays the same while that run goes from started to completed. A later
	// run of the same check name on the same head has a greater number than every
	// earlier one. Numbers of different names or heads are not comparable.
	Run uint64
}

// Answer is one answer on a task, with its author.
type Answer struct {
	ID, Body string
	Author   Identity
	At       time.Time
}

// ReviewPost is a review posted on one head of a change under Reviewer's
// identity; the port fixes no number of reviewer identities.
type ReviewPost struct {
	ChangeID, HeadSHA string
	Reviewer          Identity
	Verdict           model.ReviewVerdict
	Body              string
}

// Forge is the forge port (spec §4.2). Every write takes a WriteMode
// second. In WriteModeDryRun the adapter logs the write, performs no forge
// mutation and returns the zero result and a nil error. For any other
// value than WriteModeLive, including the zero value, it returns an error
// and writes nothing.
//
// A live write has three outcomes. A nil error: applied. An error for which
// errors.Is(err, ErrNotApplied) holds: proven not applied, no part of the
// write reached the forge or the remote. Every other error: unknown, the
// write may have been applied; this includes a canceled or timed out context
// and any error an adapter does not classify. An adapter must not join a
// refusal with an error of a write that may have landed.
type Forge interface {
	ListCandidateTasks(ctx context.Context) ([]CandidateTask, error)
	// ReadIntakeActor returns the actor whose intake mark covers exactly c.Title
	// and c.Body. A mark covers a text when the object still has that text and
	// every edit of its title or body after the mark was made by the actor who
	// set the mark. For an object DDF created, the creation is the mark and DDF
	// is the actor.
	//
	// Otherwise the error wraps ErrTextNotAccepted. An edit in the same time unit
	// as the mark, whose order is not known, counts as later. An edit history
	// that cannot be read is another error, never a guess.
	ReadIntakeActor(ctx context.Context, c CandidateTask) (Identity, error)
	// FindChangeByTaskKey reports found=false when no change carries key.
	FindChangeByTaskKey(ctx context.Context, key model.TaskKey) (change ChangeInfo, found bool, err error)
	// ReadChecks reports only the latest run of each check of headSHA.
	ReadChecks(ctx context.Context, headSHA string) ([]Check, error)
	// ReadAnswers never returns an intake mark as an answer.
	ReadAnswers(ctx context.Context, source model.TaskSource) ([]Answer, error)
	// ReadTaskState reads the current state of the object source names. An
	// unreadable or ambiguous answer is an error, never SourceStateMissing.
	ReadTaskState(ctx context.Context, source model.TaskSource) (SourceState, error)
	// FindTaskByKey returns the task DDF itself created with the marker of key
	// (CreateTask), open or closed. found=false comes only after a complete
	// read; an incomplete or ambiguous one is an error.
	FindTaskByKey(ctx context.Context, key model.TaskKey) (source model.TaskSource, found bool, err error)

	CreateTask(ctx context.Context, mode WriteMode, t NewTask) (model.TaskSource, error)
	PublishChange(ctx context.Context, mode WriteMode, r PublishRequest) (ChangeInfo, error)
	UpdateChangeBody(ctx context.Context, mode WriteMode, changeID, body string) error
	// UpdateBranchFromBase returns the new head SHA. It refuses with
	// *SyncConflictError, ErrWorkflowChanged or ErrHeadMoved.
	UpdateBranchFromBase(ctx context.Context, mode WriteMode, changeID string) (string, error)
	// RerunChecks starts a new run of every completed failed check of headSHA. A
	// forge that cannot rerun one of them starts none and returns an error that
	// wraps ErrNotApplied. It returns no run number: the next ReadChecks shows it.
	RerunChecks(ctx context.Context, mode WriteMode, headSHA string) error
	PostReview(ctx context.Context, mode WriteMode, r ReviewPost) error
	// Merge merges changeID only if its head equals headSHA, else returns
	// ErrHeadMoved, and ErrBehindBase when the base moved on; it returns the
	// merge commit SHA. An adapter that starts the checks of the merge commit
	// itself starts them before it reports the change as merged.
	Merge(ctx context.Context, mode WriteMode, changeID, headSHA string) (string, error)
	// Revert opens a change that reverts mergeSHA for the task key, or returns
	// ErrRevertConflict.
	Revert(ctx context.Context, mode WriteMode, key model.TaskKey, mergeSHA string) (ChangeInfo, error)
	CloseTask(ctx context.Context, mode WriteMode, source model.TaskSource, comment string) error
	ReopenTask(ctx context.Context, mode WriteMode, source model.TaskSource, comment string) error
	SetProjectionLabels(ctx context.Context, mode WriteMode, source model.TaskSource, labels []string) error
}
