package routing

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/policy"
)

// namedWord is one word of a task text, trimmed to a repository path.
type namedWord struct {
	path string
	bare bool // the word had neither '/' nor '.'
}

// PlannerDeep reports whether a task text (title, body, any other text)
// names a path that the profile classes sensitive, so that the Planner runs
// at the deep tier (spec §7.1). It is a prediction and can miss a path;
// PlannerRerun covers that. An invalid profile is an error, also without
// text.
func PlannerDeep(p policy.Profile, texts ...string) (bool, error) {
	if err := p.Validate(); err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	seen := make(map[namedWord]bool)
	for _, text := range texts {
		for _, raw := range strings.FieldsFunc(text, isSeparator) {
			w := trimWord(raw)
			if w.path == "" || seen[w] {
				continue
			}
			seen[w] = true
			named, err := namesSensitive(p, w)
			if err != nil {
				return false, fmt.Errorf("%w: %w", ErrInvalidInput, err)
			}
			if named {
				return true, nil
			}
		}
	}
	return false, nil
}

func isSeparator(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && !strings.ContainsRune("/._-+@", r)
}

func trimWord(s string) namedWord {
	s = strings.TrimRight(s, ".") // the end of a sentence
	w := namedWord{bare: !strings.ContainsAny(s, "/.")}
	for strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(strings.TrimPrefix(s, "."), "/")
	}
	w.path = strings.TrimRight(s, "/")
	return w
}

func namesSensitive(p policy.Profile, w namedWord) (bool, error) {
	sensitive, err := policy.SensitivePath(p, w.path)
	if errors.Is(err, policy.ErrInvalidChangedPath) {
		return false, nil // not a repository path, so the text names none
	}
	if err != nil || !sensitive || !w.bare {
		return sensitive, err
	}
	// A bare word that also matches as a directory ("deploy", "infra") is
	// taken as an ordinary word; only a file name ("Dockerfile") counts.
	dir, err := policy.SensitivePath(p, w.path+"/x")
	if err != nil {
		return false, err
	}
	return !dir, nil
}

// PlannerRerun reports whether the caller discards a Planner result and
// plans once more at the deep tier (spec §7.1): the run was below deep and
// returned READY with the proposal sensitive. The new run has deep true, so
// there is never a second re-run. It counts toward maxRunsPerTask and is not
// the retry of an invalid result. The proposal is read only for READY.
func PlannerRerun(deep bool, verdict model.PlannerVerdict, proposal model.RiskClass) (bool, error) {
	switch verdict {
	case model.PlannerVerdictReady:
	case model.PlannerVerdictDecompose, model.PlannerVerdictAsk, model.PlannerVerdictReject:
		return false, nil
	default:
		return false, fmt.Errorf("%w: planner verdict %q", ErrInvalidInput, verdict)
	}
	switch proposal {
	case model.RiskClassSensitive:
		return !deep, nil
	case model.RiskClassDocs, model.RiskClassLow, model.RiskClassStandard:
		return false, nil
	case model.RiskClassRevert: // never a proposal
	}
	return false, fmt.Errorf("%w: risk proposal %q", ErrInvalidInput, proposal)
}
