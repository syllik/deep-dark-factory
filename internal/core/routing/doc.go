// Package routing chooses the routing entry for an agent run: the tier of a
// role, the entry of that tier that is neither cooling nor excluded, and
// whether a Planner run belongs at the deep tier (spec §7.1, §7.2,
// docs/concepts/routing.md).
//
// The package is pure: it reads no clock, environment, file or network, does
// not log and never mutates its input. The caller passes the time and the
// cooling entries; storing them is the store's work, running the entry the
// daemon's. Every refused input is an error wrapping ErrInvalidInput.
package routing
