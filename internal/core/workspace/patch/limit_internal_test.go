package patch

import (
	"context"

	"github.com/syllik/deep-dark-factory/internal/core/workspace/git"
)

// ApplyLimited exports applyLimited to the external test package.
func ApplyLimited(ctx context.Context, r *git.Runner, clone, scratch string, in Input, maxMemory uint64) (Outcome, error) {
	return applyLimited(ctx, r, clone, scratch, in, maxMemory)
}
