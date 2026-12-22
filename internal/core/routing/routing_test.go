package routing_test

import (
	"errors"
	"maps"
	"reflect"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/config"
	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/routing"
)

var now = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

func entry(adapter, provider, modelName string) config.Entry {
	return config.Entry{Adapter: adapter, Provider: provider, Model: modelName}
}

// Entries a1, a2 and b1, b2 stand for two logins (providers pa and pb).
// a1 and a2 are two model families of the first login.
var (
	a1 = entry("foo", "pa", "large")
	a2 = entry("foo", "pa", "small")
	b1 = entry("bar", "pb", "large")
	b2 = entry("bar", "pb", "small")
	c1 = entry("baz", "pc", "large")
	d1 = entry("baz", "pd", "large")
)

// standard returns a routing with the given standard tier, and one entry in
// each other tier.
func standard(entries ...config.Entry) config.Routing {
	var r config.Routing
	r.Tiers.Deep = []config.Entry{entry("foo", "pa", "deep")}
	r.Tiers.Standard = entries
	r.Tiers.Routine = []config.Entry{entry("foo", "pa", "routine")}
	r.Tiers.Fast = []config.Entry{entry("foo", "pa", "fast")}
	return r
}

// preferR2 sets the r2 prefer list of r.
func preferR2(r config.Routing, entries ...config.Entry) config.Routing {
	r.Roles.R2.Prefer = entries
	return r
}

// cool maps every entry to the same until.
func cool(until time.Time, entries ...config.Entry) map[string]time.Time {
	m := make(map[string]time.Time)
	for _, e := range entries {
		m[routing.EntryID(e)] = until
	}
	return m
}

func merge(ms ...map[string]time.Time) map[string]time.Time {
	out := make(map[string]time.Time)
	for _, m := range ms {
		maps.Copy(out, m)
	}
	return out
}

func ids(entries ...config.Entry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, routing.EntryID(e))
	}
	return out
}

func TestParseTier(t *testing.T) {
	tests := []struct {
		name, in string
		want     routing.Tier
		wantErr  bool
	}{
		{"deep", "deep", routing.TierDeep, false},
		{"standard", "standard", routing.TierStandard, false},
		{"routine", "routine", routing.TierRoutine, false},
		{"fast", "fast", routing.TierFast, false},
		{"refused: empty", "", "", true},
		{"refused: unknown", "turbo", "", true},
		{"refused: frontier is never selected", "frontier", "", true},
		{"refused: Deep, the spelling is exact", "Deep", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routing.ParseTier(tt.in)
			if tt.wantErr != errors.Is(err, routing.ErrInvalidInput) || (!tt.wantErr && err != nil) {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// spec §7.1 table.
func TestTierFor(t *testing.T) {
	tests := []struct {
		name    string
		role    model.Role
		deep    bool
		want    routing.Tier
		wantErr bool
	}{
		{"planner is standard", model.RolePlanner, false, routing.TierStandard, false},
		{"executor is standard", model.RoleExecutor, false, routing.TierStandard, false},
		{"r1 is standard", model.RoleR1, false, routing.TierStandard, false},
		{"r2 is standard", model.RoleR2, false, routing.TierStandard, false},
		{"planner with deep", model.RolePlanner, true, routing.TierDeep, false},
		{"r2 with deep", model.RoleR2, true, routing.TierDeep, false},
		{"refused: executor with deep", model.RoleExecutor, true, "", true},
		{"refused: r1 with deep", model.RoleR1, true, "", true},
		{"refused: unknown role", "boss", false, "", true},
		{"refused: empty role", "", false, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routing.TierFor(tt.role, tt.deep)
			if tt.wantErr != errors.Is(err, routing.ErrInvalidInput) || (!tt.wantErr && err != nil) {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEntryID_Golden(t *testing.T) {
	tests := []struct {
		name   string
		effort config.Effort
		want   string
	}{
		{"with effort", config.EffortHigh, "c2af5942f150d122b268c730c04d01216a29f053b396302ab3701f54b116b97c"},
		{"without effort", "", "cdb3d7585a71ac89f3994ef6ee82f5e05e5312b76d57df35470fe9c65437fdb8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := config.Entry{Adapter: "foo", Provider: "bar", Model: "model", Effort: tt.effort}
			if got := routing.EntryID(e); got != tt.want {
				t.Fatalf("EntryID = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestEntryID_Distinct(t *testing.T) {
	base := config.Entry{Adapter: "foo", Provider: "bar", Model: "model", Effort: config.EffortHigh}
	tests := []struct {
		name string
		mut  func(*config.Entry)
	}{
		{"adapter changed", func(e *config.Entry) { e.Adapter = "fox" }},
		{"provider changed", func(e *config.Entry) { e.Provider = "baz" }},
		{"model changed", func(e *config.Entry) { e.Model = "Model" }},
		{"effort changed", func(e *config.Entry) { e.Effort = config.EffortLow }},
		{"character moved from adapter to provider", func(e *config.Entry) { e.Adapter, e.Provider = "fo", "obar" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := base
			tt.mut(&e)
			if routing.EntryID(e) == routing.EntryID(base) {
				t.Fatalf("%+v and %+v share an ID", e, base)
			}
		})
	}
}

func TestSelect(t *testing.T) {
	byRole := standard(a1)
	byRole.Roles.Planner.Prefer = []config.Entry{a2}
	byRole.Roles.Executor.Prefer = []config.Entry{b1}
	byRole.Roles.R1.Prefer = []config.Entry{b2}
	byRole.Roles.R2.Prefer = []config.Entry{c1}
	var byTier config.Routing
	byTier.Tiers.Deep = []config.Entry{a1}
	byTier.Tiers.Standard = []config.Entry{a2}
	byTier.Tiers.Routine = []config.Entry{b1}
	byTier.Tiers.Fast = []config.Entry{b2}
	later := now.Add(time.Hour)
	std := func(role model.Role) routing.Request {
		return routing.Request{Role: role, Tier: routing.TierStandard, Now: now}
	}
	r2 := func(exclude string, cooling map[string]time.Time) routing.Request {
		q := std(model.RoleR2)
		q.ExcludeProvider, q.Cooling = exclude, cooling
		return q
	}
	tier := func(tr routing.Tier) routing.Request {
		return routing.Request{Role: model.RoleExecutor, Tier: tr, Now: now}
	}
	tests := []struct {
		name string
		r    config.Routing
		q    routing.Request
		want config.Entry
	}{
		{"first tier entry without a preference", standard(a1, b1), std(model.RoleR2), a1},
		{"planner uses its own prefer list first", byRole, std(model.RolePlanner), a2},
		{"executor uses its own prefer list first", byRole, std(model.RoleExecutor), b1},
		{"r1 uses its own prefer list first", byRole, std(model.RoleR1), b2},
		{"r2 uses its own prefer list first", byRole, std(model.RoleR2), c1},
		{"deep uses its own list", byTier, tier(routing.TierDeep), a1},
		{"standard uses its own list", byTier, tier(routing.TierStandard), a2},
		{"routine uses its own list", byTier, tier(routing.TierRoutine), b1},
		{"fast uses its own list", byTier, tier(routing.TierFast), b2},
		{"prefer[0] cooling gives prefer[1]", preferR2(standard(a1), b1, b2), r2("", cool(later, b1)), b2},
		{"all of prefer cooling gives the first tier entry", preferR2(standard(a1, a2), b1, b2), r2("", cool(later, b1, b2)), a1},
		{"first tier entry cooling gives the next", standard(a1, b1), r2("", cool(later, a1)), b1},
		{"entries of one login cooling gives another login", standard(a1, a2, b1), r2("", cool(later, a1, a2)), b1},
		{"one model family cooling leaves the other of the same login", standard(a1, a2, b1), r2("", cool(later, a1)), a2},
		{"entry in prefer and tier is skipped in both", preferR2(standard(a1, b1), a1), r2("", cool(later, a1)), b1},
		{"one millisecond before until still cools", standard(a1, b1), r2("", cool(now.Add(time.Millisecond), a1)), b1},
		{"Now equal to until is free", standard(a1, b1), r2("", cool(now, a1)), a1},
		{"cooling ID that is no candidate has no effect", standard(a1, b1), r2("", cool(later, c1)), a1},
		{"excluded provider skipped in prefer", preferR2(standard(b1), a1, c1), r2("pa", nil), c1},
		{"excluded provider skipped in tier", standard(a1, a2, b1), r2("pa", nil), b1},
		{"same adapter and model with another provider is allowed", standard(c1, d1), r2("pc", nil), d1},
		{"no exclusion with an empty field", standard(a1, b1), r2("", nil), a1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routing.Select(tt.r, tt.q)
			if err != nil {
				t.Fatal(err)
			}
			want := routing.Chosen{Entry: tt.want, ID: routing.EntryID(tt.want)}
			if got != routing.Result(want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestSelect_NoneLeft(t *testing.T) {
	const day = 24 * time.Hour
	at := func(d int) time.Time { return now.Add(time.Duration(d) * day) }
	tests := []struct {
		name    string
		r       config.Routing
		exclude string
		cooling map[string]time.Time
		want    routing.NoneLeft
	}{
		{"earliest reset of several, days apart", standard(a1, b1, c1), "",
			merge(cool(at(6), a1), cool(at(2), b1), cool(at(4), c1)),
			routing.NoneLeft{ResetAt: at(2), Cooling: ids(a1, b1, c1)}},
		{"candidate order without duplicates", preferR2(standard(a1, b1), b1, c1), "",
			cool(at(1), a1, b1, c1),
			routing.NoneLeft{ResetAt: at(1), Cooling: ids(b1, c1, a1)}},
		{"excluded entry with an earlier reset does not count", standard(a1, b1), "pa",
			merge(cool(at(1), a1), cool(at(3), b1)),
			routing.NoneLeft{ResetAt: at(3), Cooling: ids(b1)}},
		{"different-provider entries all cooling", standard(a1, b1, c1), "pa",
			merge(cool(at(5), b1), cool(at(3), c1)),
			routing.NoneLeft{ResetAt: at(3), Cooling: ids(b1, c1)}},
		{"every entry excluded", preferR2(standard(a1), a2), "pa",
			cool(at(1), a1),
			routing.NoneLeft{}},
		{"a cooling tier does not fall to another tier", standard(a1), "",
			cool(at(1), a1),
			routing.NoneLeft{ResetAt: at(1), Cooling: ids(a1)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routing.Select(tt.r, routing.Request{
				Role: model.RoleR2, Tier: routing.TierStandard, ExcludeProvider: tt.exclude, Cooling: tt.cooling, Now: now,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, routing.Result(tt.want)) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSelect_Refused(t *testing.T) {
	good := routing.Request{Role: model.RoleR2, Tier: routing.TierStandard, Now: now}
	req := func(mut func(*routing.Request)) routing.Request {
		q := good
		mut(&q)
		return q
	}
	tests := []struct {
		name string
		r    config.Routing
		q    routing.Request
	}{
		{"unknown role", standard(a1), req(func(q *routing.Request) { q.Role = "boss" })},
		{"empty role", standard(a1), req(func(q *routing.Request) { q.Role = "" })},
		{"unknown tier", standard(a1), req(func(q *routing.Request) { q.Tier = "turbo" })},
		{"empty tier value", standard(a1), req(func(q *routing.Request) { q.Tier = "" })},
		{"frontier", standard(a1), req(func(q *routing.Request) { q.Tier = "frontier" })},
		{"zero Now", standard(a1), req(func(q *routing.Request) { q.Now = time.Time{} })},
		{"empty tier list", standard(), good},
		{"empty tier list although prefer is set", preferR2(standard(), a1), good},
		{"empty adapter behind a usable entry", standard(a1, entry("", "pb", "m")), good},
		{"empty provider behind a usable entry", standard(a1, entry("foo", "", "m")), good},
		{"empty model behind a usable entry", standard(a1, entry("foo", "pb", "")), good},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routing.Select(tt.r, tt.q)
			if !errors.Is(err, routing.ErrInvalidInput) {
				t.Fatalf("err = %v, want ErrInvalidInput", err)
			}
			if got != nil {
				t.Fatalf("got %+v with an error", got)
			}
		})
	}
}

func TestSelect_DoesNotMutate(t *testing.T) {
	build := func() (config.Routing, map[string]time.Time) {
		// Spare capacity in prefer: an append to it would write into the caller's array.
		prefer := append(make([]config.Entry, 0, 8), a1, b1)
		return preferR2(standard(a2, c1), prefer...), cool(now.Add(time.Hour), a1, b1, a2)
	}
	r, cooling := build()
	if _, err := routing.Select(r, routing.Request{
		Role: model.RoleR2, Tier: routing.TierStandard, ExcludeProvider: "pb", Cooling: cooling, Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	wantR, wantCooling := build()
	if !reflect.DeepEqual(r, wantR) || !reflect.DeepEqual(cooling, wantCooling) {
		t.Fatalf("input changed: %+v, %+v", r, cooling)
	}
	if tail := r.Roles.R2.Prefer[:3][2]; tail != (config.Entry{}) {
		t.Fatalf("wrote %+v behind the prefer list", tail)
	}
}

func TestR2Exclusion(t *testing.T) {
	tests := []struct {
		name     string
		on       bool
		provider string
		want     string
		wantErr  bool
	}{
		{"off with a provider", false, "pa", "", false},
		{"off without a provider", false, "", "", false},
		{"on with a provider", true, "pa", "pa", false},
		{"on without a provider is refused", true, "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := routing.R2Exclusion(tt.on, tt.provider)
			if tt.wantErr != errors.Is(err, routing.ErrInvalidInput) || (!tt.wantErr && err != nil) {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
