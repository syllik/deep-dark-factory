package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// answer is one scripted answer of a scriptedSource.
type answer struct {
	value string
	err   error
}

// scriptedSource answers each call with the next answer.
type scriptedSource struct{ answers []answer }

func (s *scriptedSource) Credential(context.Context) (ports.Secret, error) {
	a := s.answers[0]
	s.answers = s.answers[1:]
	return ports.NewSecret([]byte(a.value)), a.err
}

func TestRecordingSource_Records(t *testing.T) {
	errRead := errors.New("test source: unavailable")
	answers := []answer{{"value-one", nil}, {"value-two", nil}, {"value-one", nil}, {"", nil}, {" \r\n\t", nil}, {"value-of-error", errRead}}
	r := &recordingSource{inner: &scriptedSource{answers: answers}}
	if got := r.loaded(); len(got) != 0 {
		t.Errorf("loaded before the first call = %d values, want none", len(got))
	}
	for i, a := range answers {
		s, err := r.Credential(t.Context())
		want := a.value
		if a.err != nil {
			want = ""
		}
		// The inner error is returned as it is, not wrapped.
		if err != a.err || string(s.Bytes()) != want {
			t.Errorf("call %d = %d bytes, %v; want %d bytes, %v", i+1, len(s.Bytes()), err, len(want), a.err)
		}
	}
	got := r.loaded()
	if len(got) != 2 || string(got[0].Bytes()) != "value-one" || string(got[1].Bytes()) != "value-two" {
		t.Fatalf("loaded = %d values, want value-one and value-two", len(got))
	}
	got[0] = ports.NewSecret([]byte("changed"))
	if again := r.loaded(); string(again[0].Bytes()) != "value-one" {
		t.Error("loaded returned the internal list, want a copy")
	}
}

func TestRecordingSource_Concurrent(t *testing.T) {
	r := &recordingSource{inner: fixedSource("value-one")}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := r.Credential(t.Context()); err != nil {
				t.Error(err)
			}
			_ = r.loaded()
		})
	}
	wg.Wait()
	if got := r.loaded(); len(got) != 1 {
		t.Errorf("loaded = %d values, want 1", len(got))
	}
}

// fixedSource always yields its value.
type fixedSource string

func (s fixedSource) Credential(context.Context) (ports.Secret, error) {
	return ports.NewSecret([]byte(s)), nil
}

func TestRecordingSource_PrintsNoValue(t *testing.T) {
	const value = "value-one"
	r := &recordingSource{}
	r.record(ports.NewSecret([]byte(value)))
	req := ports.AgentRunRequest{Credentials: r}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if got := fmt.Sprintf(verb, r); got != recordingMark {
			t.Errorf("%s = %q, want %q", verb, got, recordingMark)
		}
		got := fmt.Sprintf(verb, req)
		// fmt prints the bytes of a nested Secret as numbers.
		for _, bad := range []string{value, strings.Trim(fmt.Sprint([]byte(value)), "[]"), "0x76, 0x61"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s of a run request holds the value: %q", verb, got)
			}
		}
	}
}
