package publisher

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/syllik/deep-dark-factory/internal/core/policy"
	"github.com/syllik/deep-dark-factory/internal/core/workspace/patch"
)

// blobPair is the old and new blob of one changed path; old is "" when the
// path has no old side.
type blobPair struct{ path, old, new string }

// scan looks for secrets that are new in the revision (spec §8.4): in the
// blobs of every changed path that is not deleted (for a rename the old
// blob is the source blob) and in every changed path name against its old
// name (nameHits). It returns Failed when a blob is too large
// to scan, NeedsOwner on a hit and a nil Outcome when clean; every path in the
// outcome passes redactPath.
func (p *Publisher) scan(ctx context.Context, red Redactor, paths []policy.ChangedPath) (Outcome, error) {
	var pairs []blobPair
	var tooLarge []string
	var hitPaths, patterns []string
	loaded := false
	hit := func(path string, h Hit) {
		if h.Loaded || len(h.Patterns) > 0 {
			hitPaths = append(hitPaths, path)
			patterns = append(patterns, h.Patterns...)
			loaded = loaded || h.Loaded
		}
	}
	for _, c := range paths {
		for _, h := range nameHits(red, c) {
			hit(c.Path, h)
		}
		if c.Status == policy.ChangeStatusDeleted {
			continue
		}
		bp := blobPair{path: c.Path, new: c.NewBlob}
		if strings.Trim(c.OldBlob, "0") != "" {
			bp.old = c.OldBlob
		}
		for _, sha := range []string{bp.old, bp.new} {
			if sha == "" {
				continue
			}
			n, err := p.blobSize(ctx, sha)
			if err != nil {
				return nil, err
			}
			if n > patch.MaxPatchBytes {
				tooLarge = append(tooLarge, c.Path)
				break
			}
		}
		pairs = append(pairs, bp)
	}
	if len(tooLarge) > 0 {
		return Failed{Reason: FailScanTooLarge, Paths: redactAll(red, slices.Compact(slices.Sorted(slices.Values(tooLarge))))}, nil
	}
	for _, bp := range pairs {
		var old []byte
		if bp.old != "" {
			b, err := p.blob(ctx, bp.old)
			if err != nil {
				return nil, err
			}
			old = b
		}
		nw, err := p.blob(ctx, bp.new)
		if err != nil {
			return nil, err
		}
		hit(bp.path, red.NewHits(old, nw))
	}
	if len(hitPaths) == 0 {
		return nil, nil
	}
	hitPaths = slices.Compact(slices.Sorted(slices.Values(redactAll(red, hitPaths))))
	patterns = slices.Compact(slices.Sorted(slices.Values(patterns)))
	var what []string
	if loaded {
		what = append(what, "a loaded secret value")
	}
	if len(patterns) > 0 {
		what = append(what, "secret patterns "+strings.Join(patterns, ", "))
	}
	q := fmt.Sprintf("Hard stop (secrets and credentials): the revision adds %s in %s. Nothing was published and the run failed. How should DDF proceed?",
		strings.Join(what, " and "), quoteAll(red, hitPaths))
	return NeedsOwner{Stop: StopSecrets, Category: "secrets and credentials", SecretPatterns: patterns,
		Paths: hitPaths, HitStop: true, FailedRun: true, Question: red.Redact(q)}, nil
}

// oldName is the name c had in the base: the source of a rename, Path for
// a path that already existed, nil for an addition.
func oldName(c policy.ChangedPath) []byte {
	switch c.Status {
	case policy.ChangeStatusRenamed:
		return []byte(c.OldPath)
	case policy.ChangeStatusModified, policy.ChangeStatusTypeChanged, policy.ChangeStatusDeleted:
		return []byte(c.Path)
	case policy.ChangeStatusAdded:
		return nil
	}
	return nil
}

// newName is the name c has in the revision, nil for a deletion.
func newName(c policy.ChangedPath) []byte {
	if c.Status == policy.ChangeStatusDeleted {
		return nil
	}
	return []byte(c.Path)
}

// nameHits compares the new name of c with its old name: raw, with control and
// hidden characters removed, and sanitized as DDF shows it, the last two also
// with the same forms of the loaded values. Both names are always in the same
// view, so a name that already held a secret gives no hit. The joined view
// finds a value that sanitizing rewrites because of the text next to it, and a
// new value whose sanitized form the old name already held.
func nameHits(red Redactor, c policy.ChangedPath) []Hit {
	hits := []Hit{red.NewHits(oldName(c), newName(c))}
	for _, v := range []view{joinedView, textView} {
		hits = append(hits, red.withForms(v).NewHits(viewName(v, oldName(c)), viewName(v, newName(c))))
	}
	return hits
}

// viewName is a path name in view v; a name that does not settle stays raw and
// nil stays nil.
func viewName(v view, name []byte) []byte {
	if name == nil {
		return nil
	}
	if out, ok := v(string(name)); ok {
		return []byte(out)
	}
	return name
}

// blobSize returns the size of blob sha in the clone.
func (p *Publisher) blobSize(ctx context.Context, sha string) (int64, error) {
	if !isFullSHA(sha) {
		return 0, fmt.Errorf("scan: blob %q is not a full sha", sha)
	}
	out, err := p.Git.Run(ctx, p.Clone, nil, "cat-file", "-s", sha)
	if err != nil {
		return 0, fmt.Errorf("scan: size of blob %s: %w", sha, err)
	}
	n, err := strconv.ParseInt(strings.TrimSuffix(string(out), "\n"), 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("scan: size of blob %s: unexpected output %q", sha, out)
	}
	return n, nil
}

// blob returns the content of blob sha in the clone.
func (p *Publisher) blob(ctx context.Context, sha string) ([]byte, error) {
	out, err := p.Git.Run(ctx, p.Clone, nil, "cat-file", "blob", sha)
	if err != nil {
		return nil, fmt.Errorf("scan: read blob %s: %w", sha, err)
	}
	return out, nil
}

// quotePath renders an agent-controlled path for an owner question:
// cleaned to one line (CleanLine), then quoted Go-style.
func quotePath(red Redactor, path string) string {
	return strconv.Quote(red.CleanLine(path))
}

// quoteAll applies quotePath to each path and joins them with ", ".
func quoteAll(red Redactor, paths []string) string {
	q := make([]string, 0, len(paths))
	for _, p := range paths {
		q = append(q, quotePath(red, p))
	}
	return strings.Join(q, ", ")
}
