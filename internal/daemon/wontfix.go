package daemon

import (
	"context"
	"fmt"
	"slices"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

// wontFixReason is the stored form of an Executor's wontFix reason: redacted
// with red (the Publisher's secret pattern table and the values loaded into
// the run, #200) and sanitized to one line, as the change body's Won't fix
// lines are.
func wontFixReason(reason string, red publisher.Redactor) string {
	return publisher.SanitizeLine(red.Redact(reason))
}

// storeWontFix stores the wontFix list of a correction revision of change c
// before it is published, so a later CI-fix revision, which rewrites the
// change body, cannot lose it (#166). For the latest review of each required
// role (policy.Reviewers of the task risk) on the change head, every
// blocking finding gets the reason of the wontFix entry with its id (the
// first such entry), or an empty reason when none names it; non-blocking
// findings are untouched. Ids that name no such finding are logged and not
// stored. red is the Redactor of the run's loaded values: reasons and
// logged ids are redacted with it.
func (e *Engine) storeWontFix(ctx context.Context, t model.Task, c model.Change, list []wontFix, red publisher.Redactor) error {
	required, err := policy.Reviewers(t.Risk)
	if err != nil {
		return fmt.Errorf("store wontFix: %w", err)
	}
	reasons := map[string]string{}
	for _, w := range list {
		if _, dup := reasons[w.FindingID]; !dup {
			reasons[w.FindingID] = wontFixReason(w.Reason, red)
		}
	}
	reviews, err := e.deps.Store.ListReviews(ctx, t.Key, c.ID)
	if err != nil {
		return fmt.Errorf("store wontFix: %w", err)
	}
	matched := map[string]bool{}
	for _, rv := range required {
		r, ok := latestReview(reviews, rv.Role, func(h string) bool { return h == c.HeadSHA })
		if !ok {
			continue
		}
		fs, err := e.deps.Store.ListFindings(ctx, r.ID)
		if err != nil {
			return fmt.Errorf("store wontFix: %w", err)
		}
		set := map[string]string{}
		for _, f := range fs {
			if !f.Blocking {
				continue
			}
			reason, named := reasons[f.ID]
			set[f.ID] = reason
			if named {
				matched[f.ID] = true
			}
		}
		if len(set) == 0 {
			continue
		}
		if err := e.deps.Store.SetWontFixReasons(ctx, t.Key, r.ID, set); err != nil {
			return fmt.Errorf("store wontFix: %w", err)
		}
	}
	var unmatched []string
	for id := range reasons {
		if !matched[id] {
			unmatched = append(unmatched, publisher.SanitizeLine(red.Redact(id)))
		}
	}
	if len(unmatched) > 0 {
		slices.Sort(unmatched)
		e.deps.Logger.Info("wontFix ids name no blocking finding; not stored",
			"key", string(t.Key), "ids", fmt.Sprint(unmatched))
	}
	return nil
}
