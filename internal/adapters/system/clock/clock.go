// Package clock implements ports.Clock with the clock of the host.
package clock

import (
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

var _ ports.Clock = Clock{}

// Clock reads the wall clock of the host.
type Clock struct{}

// Now returns the current time in UTC without a monotonic reading: that one
// stands still while the host sleeps, and times read back from the store have
// none.
func (Clock) Now() time.Time {
	return time.Now().UTC().Round(0)
}
