package local

import (
	"context"
	"errors"
	"fmt"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
)

// writeOutcome classifies the error of one write method (ports.Forge
// contract). The method defers classify first of all and calls begin right
// before its first push or record write.
type writeOutcome struct{ begun bool }

// begin notes that from now on a part of the write may have been applied.
func (w *writeOutcome) begin() { w.begun = true }

// classify marks *err with ports.ErrNotApplied when the write never began. A
// later error stays as it is: unknown, unless it wraps a proven refusal.
func (w *writeOutcome) classify(err *error) {
	if *err == nil || w.begun || errors.Is(*err, ports.ErrNotApplied) {
		return
	}
	*err = fmt.Errorf("%w: %w", ports.ErrNotApplied, *err)
}

// containsCommit reports whether commit is tip or an ancestor of it in the
// clean clone.
func (f *Forge) containsCommit(ctx context.Context, tip, commit string) (bool, error) {
	_, err := f.cfg.Git.Run(ctx, f.cfg.CloneDir, nil, "merge-base", "--is-ancestor", commit, tip)
	if err == nil {
		return true, nil
	}
	var ce *git.CommandError
	if errors.As(err, &ce) && ce.ExitCode == 1 {
		return false, nil
	}
	return false, fmt.Errorf("ancestry of %s and %s: %w", commit, tip, err)
}
