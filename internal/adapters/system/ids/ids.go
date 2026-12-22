// Package ids implements ports.IDSource with random IDs.
package ids

import (
	"crypto/rand"
	"encoding/hex"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

var _ ports.IDSource = Source{}

// Source makes random IDs. It is safe for concurrent use.
type Source struct{}

// NewID returns 16 random bytes as 32 lower-case hex characters. The form is
// valid in file, container and label names, also on a case-insensitive file
// system. IDs carry no order.
func (Source) NewID() string {
	var b [16]byte
	// rand.Read never returns an error; it ends the program instead.
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
