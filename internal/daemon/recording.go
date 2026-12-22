package daemon

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// recordingMark is the fixed text a recordingSource prints as.
const recordingMark = "[credential source]"

// recordingSource is the credential source of one run attempt: it hands out
// the values of inner and keeps every one in memory, so all text and the
// patch of that run are redacted and checked with exactly the values it
// received, also after a rotation (spec §8.4). The values are never stored,
// logged or put into an error, and no digest of them either.
type recordingSource struct {
	inner ports.CredentialSource

	mu     sync.Mutex
	values []ports.Secret
}

// Credential implements ports.CredentialSource. It returns the value or the
// error of inner unchanged; a value that is not blank is recorded, once,
// before it is returned.
func (r *recordingSource) Credential(ctx context.Context) (ports.Secret, error) {
	s, err := r.inner.Credential(ctx)
	if err != nil {
		return ports.Secret{}, err
	}
	r.record(s)
	return s, nil
}

// record adds s unless it is blank or already recorded.
func (r *recordingSource) record(s ports.Secret) {
	b := s.Bytes()
	if len(bytes.TrimSpace(b)) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.ContainsFunc(r.values, func(v ports.Secret) bool { return bytes.Equal(v.Bytes(), b) }) {
		r.values = append(r.values, s)
	}
}

// loaded returns a copy of the values handed out so far.
func (r *recordingSource) loaded() []ports.Secret {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.values)
}

// Format writes a fixed marker for every verb and flag: fmt would print the
// bytes of a Secret it reaches through an unexported field.
func (r *recordingSource) Format(f fmt.State, _ rune) {
	// A write error cannot be reported from Format.
	_, _ = io.WriteString(f, recordingMark)
}
