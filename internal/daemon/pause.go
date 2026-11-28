package daemon

import (
	"context"
	"fmt"

	"github.com/syllik/deep-dark-factory/internal/core/lifecycle"
	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// Global event types of the global pause (spec §9 Global pause).
const (
	eventPauseOwner     = "pause-owner"
	eventPauseRevertRed = "pause-revert-red"
	eventResume         = "resume"
)

// readPause reads the persisted global pause set (spec §9 Global pause).
// Any read or parse error is returned, so the caller fails closed. There is
// no in-memory pause state: every pause decision reads the store.
func (e *Engine) readPause(ctx context.Context) ([]lifecycle.PauseReason, error) {
	rows, err := e.deps.Store.ListPauseReasons(ctx)
	if err != nil {
		return nil, fmt.Errorf("read pause: %w", err)
	}
	var set []lifecycle.PauseReason
	for _, r := range rows {
		p, err := lifecycle.ParsePauseReason(string(r.Reason))
		if err != nil {
			return nil, fmt.Errorf("read pause: %w", err)
		}
		set = append(set, p)
	}
	return set, nil
}

// pauseStrings returns set as reason strings.
func pauseStrings(set []lifecycle.PauseReason) []string {
	var out []string
	for _, r := range set {
		out = append(out, string(r))
	}
	return out
}

// Pause adds reason owner with detail to the persisted global pause set
// (ddf pause or /pause). A global pause-owner event is appended only when
// the reason was not set before.
func (e *Engine) Pause(ctx context.Context, detail string) error {
	now := e.deps.Clock.Now()
	set, err := e.deps.Store.SetPauseReason(ctx, model.PauseReasonOwner, detail, now)
	if err != nil {
		return fmt.Errorf("pause: %w", err)
	}
	if set {
		if err := e.deps.Store.AppendEvent(ctx, model.Event{Type: eventPauseOwner, At: now}); err != nil {
			return fmt.Errorf("pause: %w", err)
		}
	}
	e.deps.Logger.Warn("global pause set", "reason", string(model.PauseReasonOwner), "detail", detail)
	return nil
}

// Resume clears every reason of the global pause set, runtime included
// (ddf resume or /resume, lifecycle.Resume), and returns the cleared
// reasons. An empty set writes nothing. A global resume event is appended
// when a reason was cleared. Resume is the only code path that clears a
// reason.
func (e *Engine) Resume(ctx context.Context) ([]model.PauseReason, error) {
	set, err := e.readPause(ctx)
	if err != nil {
		return nil, fmt.Errorf("resume: %w", err)
	}
	if !lifecycle.Paused(set) {
		return nil, nil
	}
	reasons := make([]model.PauseReason, 0, len(set))
	for _, r := range set {
		reasons = append(reasons, model.PauseReason(r))
	}
	cleared, err := e.deps.Store.ClearPauseReasons(ctx, reasons...)
	if err != nil {
		return nil, fmt.Errorf("resume: %w", err)
	}
	if len(cleared) > 0 {
		if err := e.deps.Store.AppendEvent(ctx, model.Event{Type: eventResume, At: e.deps.Clock.Now()}); err != nil {
			return nil, fmt.Errorf("resume: %w", err)
		}
	}
	e.deps.Logger.Info("global pause cleared", "reasons", fmt.Sprint(cleared))
	return cleared, nil
}
