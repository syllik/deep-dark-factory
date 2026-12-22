package routing

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/config"
	"github.com/syllik/deep-dark-factory/internal/core/model"
)

// ErrInvalidInput reports an input this package refuses.
var ErrInvalidInput = errors.New("invalid input")

// Tier is a routable model tier. frontier is not a value: DDF never selects
// it (spec §7.1).
type Tier string

// Tier values.
const (
	TierDeep     Tier = "deep"
	TierStandard Tier = "standard"
	TierRoutine  Tier = "routine"
	TierFast     Tier = "fast"
)

// ParseTier returns the Tier spelled s; an unknown or empty value, and
// frontier, is an error wrapping ErrInvalidInput.
func ParseTier(s string) (Tier, error) {
	switch t := Tier(s); t {
	case TierDeep, TierStandard, TierRoutine, TierFast:
		return t, nil
	}
	return "", fmt.Errorf("%w: tier %q", ErrInvalidInput, s)
}

// TierFor returns the tier of a role run (spec §7.1 table). Only planner and
// r2 have a deep run; deep for another role is an error. It never returns
// routine or fast.
func TierFor(role model.Role, deep bool) (Tier, error) {
	if _, err := model.ParseRole(string(role)); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if !deep {
		return TierStandard, nil
	}
	switch role {
	case model.RolePlanner, model.RoleR2:
		return TierDeep, nil
	case model.RoleExecutor, model.RoleR1:
	}
	return "", fmt.Errorf("%w: role %s has no deep run", ErrInvalidInput, role)
}

// entryIDVersion names the encoding of EntryID. Stored IDs depend on it, so
// another encoding needs another constant.
const entryIDVersion = "ddf.routing-entry/v1"

// EntryID returns the stable ID of a routing entry, used as cooling.entry_id:
// the lowercase hex SHA-256 of entryIDVersion, adapter, provider, model and
// effort, each written as its byte length in decimal, ':' and its raw bytes.
// Position, tier and role are not part of it, so an entry listed in several
// places cools everywhere at once.
func EntryID(e config.Entry) string {
	var b []byte
	for _, s := range []string{entryIDVersion, e.Adapter, e.Provider, e.Model, string(e.Effort)} {
		b = strconv.AppendInt(b, int64(len(s)), 10)
		b = append(b, ':')
		b = append(b, s...)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Request is one question to Select.
type Request struct {
	Role            model.Role
	Tier            Tier
	ExcludeProvider string               // "" excludes nothing
	Cooling         map[string]time.Time // entry ID -> until; nil is empty
	Now             time.Time
}

// Result is the answer of Select: Chosen or NoneLeft.
type Result interface{ isResult() }

// Chosen is the entry to run.
type Chosen struct {
	Entry config.Entry
	ID    string // EntryID(Entry)
}

// NoneLeft says that no entry is usable now. An empty Cooling with a zero
// ResetAt means that every candidate was excluded, so no entry can become
// free by waiting.
type NoneLeft struct {
	ResetAt time.Time // earliest until among Cooling; zero when Cooling is empty
	Cooling []string  // IDs of the cooling candidates, in candidate order, without duplicates
}

func (Chosen) isResult()   {}
func (NoneLeft) isResult() {}

// Select returns the first usable entry for q: the role's prefer entries in
// order, then the tier's entries in order (spec §7.2), without the entries
// of q.ExcludeProvider and those still cooling at q.Now. With no such entry
// the result is NoneLeft; Select never falls to another tier. An unknown
// role or tier, a zero Now, a tier without entries (even when prefer is set)
// and a candidate without adapter, provider or model are errors.
func Select(r config.Routing, q Request) (Result, error) {
	if q.Now.IsZero() {
		return nil, fmt.Errorf("%w: zero time", ErrInvalidInput)
	}
	prefer, err := preferEntries(r, q.Role)
	if err != nil {
		return nil, err
	}
	tier, err := tierEntries(r, q.Tier)
	if err != nil {
		return nil, err
	}
	if len(tier) == 0 {
		return nil, fmt.Errorf("%w: tier %s has no entries", ErrInvalidInput, q.Tier)
	}
	candidates := slices.Concat(prefer, tier)
	for i, e := range candidates {
		if e.Adapter == "" || e.Provider == "" || e.Model == "" {
			return nil, fmt.Errorf("%w: candidate %d of role %s at tier %s lacks an adapter, provider or model", ErrInvalidInput, i, q.Role, q.Tier)
		}
	}
	var none NoneLeft
	for _, e := range candidates {
		if q.ExcludeProvider != "" && e.Provider == q.ExcludeProvider {
			continue
		}
		id := EntryID(e)
		until, ok := q.Cooling[id]
		if !ok || !q.Now.Before(until) {
			return Chosen{Entry: e, ID: id}, nil
		}
		if slices.Contains(none.Cooling, id) {
			continue
		}
		if len(none.Cooling) == 0 || until.Before(none.ResetAt) {
			none.ResetAt = until
		}
		none.Cooling = append(none.Cooling, id)
	}
	return none, nil
}

func preferEntries(r config.Routing, role model.Role) ([]config.Entry, error) {
	switch role {
	case model.RolePlanner:
		return r.Roles.Planner.Prefer, nil
	case model.RoleExecutor:
		return r.Roles.Executor.Prefer, nil
	case model.RoleR1:
		return r.Roles.R1.Prefer, nil
	case model.RoleR2:
		return r.Roles.R2.Prefer, nil
	}
	return nil, fmt.Errorf("%w: role %q", ErrInvalidInput, role)
}

func tierEntries(r config.Routing, tier Tier) ([]config.Entry, error) {
	switch tier {
	case TierDeep:
		return r.Tiers.Deep, nil
	case TierStandard:
		return r.Tiers.Standard, nil
	case TierRoutine:
		return r.Tiers.Routine, nil
	case TierFast:
		return r.Tiers.Fast, nil
	}
	return nil, fmt.Errorf("%w: tier %q", ErrInvalidInput, tier)
}

// R2Exclusion returns the Request.ExcludeProvider of an R2 run from
// reviewers.r2DifferentProvider and the provider of the entry that ran the
// Executor for the reviewed head. With the setting on, an empty provider is
// an error, so that a missing Executor run cannot switch the rule off.
func R2Exclusion(differentProvider bool, executorProvider string) (string, error) {
	if !differentProvider {
		return "", nil
	}
	if executorProvider == "" {
		return "", fmt.Errorf("%w: r2DifferentProvider is on and the provider of the Executor is unknown", ErrInvalidInput)
	}
	return executorProvider, nil
}
