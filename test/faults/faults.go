package faults

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
)

// Port names a wrapped port.
type Port string

// Port values.
const (
	PortForge  Port = "forge"
	PortPusher Port = "pusher"
	PortStore  Port = "store"
)

// Kind is what happens at the faulted write.
type Kind string

// Kind values.
const (
	// KindFail applies nothing and returns ErrInjected.
	KindFail Kind = "fail"
	// KindLoseAnswer applies the write and returns zero results and
	// ErrInjected.
	KindLoseAnswer Kind = "lose-answer"
	// KindCrashBefore panics with a Crash and applies nothing.
	KindCrashBefore Kind = "crash-before"
	// KindCrashAfter applies the write, then panics with a Crash.
	KindCrashAfter Kind = "crash-after"
)

// Fault is one injected fault.
type Fault struct {
	Port Port
	// Method is the interface method name; empty means every write of Port.
	Method string
	// Op limits the store methods CreateIntent and ResolveIntent to one
	// operation; empty means any.
	Op model.IntentOperation
	// N selects the matching write, 1 being the first.
	N    int
	Kind Kind
}

// Crash is the panic value of a simulated crash: the daemon stops at that
// write, as a killed process would.
type Crash struct{ Fault Fault }

// ErrInjected is the error of a faulted write.
var ErrInjected = errors.New("injected fault")

// write identifies one method of one port.
type write struct {
	port   Port
	method string
}

// Injector holds one fault and wraps the ports it may strike.
type Injector struct {
	fault Fault

	mu      sync.Mutex
	matched int
	fired   bool
	applied map[write]int
	// ops holds the operation of every intent ID seen in CreateIntent:
	// ResolveIntent gets only the ID.
	ops map[string]model.IntentOperation
}

// New returns an Injector for f. A fault that no write can match is an
// error.
func New(f Fault) (*Injector, error) {
	methods, err := writeMethods(f.Port)
	if err != nil {
		return nil, err
	}
	if f.Method != "" && !slices.Contains(methods, f.Method) {
		return nil, fmt.Errorf("fault: %q is not a write of the %s port", f.Method, f.Port)
	}
	if f.Op != "" {
		if f.Port != PortStore || (f.Method != createIntent && f.Method != resolveIntent) {
			return nil, fmt.Errorf("fault: operation %q needs the store method %s or %s", f.Op, createIntent, resolveIntent)
		}
		if _, err := model.ParseIntentOperation(string(f.Op)); err != nil {
			return nil, fmt.Errorf("fault: %w", err)
		}
	}
	if f.N < 1 {
		return nil, fmt.Errorf("fault: N is %d, want at least 1", f.N)
	}
	switch f.Kind {
	case KindFail, KindLoseAnswer, KindCrashBefore, KindCrashAfter:
	default:
		return nil, fmt.Errorf("fault: unknown kind %q", f.Kind)
	}
	return &Injector{fault: f, applied: map[write]int{}, ops: map[string]model.IntentOperation{}}, nil
}

// writeMethods returns the methods of p that write.
func writeMethods(p Port) ([]string, error) {
	switch p {
	case PortForge:
		return forgeWrites(), nil
	case PortPusher:
		return pusherWrites(), nil
	case PortStore:
		return storeWrites(), nil
	}
	return nil, fmt.Errorf("fault: unknown port %q", p)
}

// Fired reports whether the fault happened as its kind describes. A fault
// whose inner write failed did not, and does not fire at a later write.
func (in *Injector) Fired() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.fired
}

// Applied returns the number of live writes of method that the inner port
// applied without an error, the faulted one included. An empty method
// counts every write of p.
func (in *Injector) Applied(p Port, method string) int {
	in.mu.Lock()
	defer in.mu.Unlock()
	if method != "" {
		return in.applied[write{p, method}]
	}
	n := 0
	for w, c := range in.applied {
		if w.port == p {
			n += c
		}
	}
	return n
}

// Catch calls run and reports whether a Crash stopped it; any other panic
// goes on.
func Catch(run func() error) (crashed bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(Crash); !ok {
				panic(r)
			}
			crashed, err = true, nil
		}
	}()
	return false, run()
}

// strikes counts one write and reports whether it is the faulted one.
func (in *Injector) strikes(w write, op model.IntentOperation) bool {
	f := in.fault
	if w.port != f.Port || (f.Method != "" && w.method != f.Method) || (f.Op != "" && op != f.Op) {
		return false
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	in.matched++
	return in.matched == f.N
}

// noteApplied records a write the inner port applied.
func (in *Injector) noteApplied(w write) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.applied[w]++
}

// fire records that the fault happened.
func (in *Injector) fire() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.fired = true
}

// noteIntent remembers the operation of an intent.
func (in *Injector) noteIntent(id string, op model.IntentOperation) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.ops[id] = op
}

// intentOp returns the operation of an intent, empty when its CreateIntent
// was not seen.
func (in *Injector) intentOp(id string) model.IntentOperation {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.ops[id]
}

// result runs one live write through the fault. No lock is held while call
// runs or while a crash unwinds the stack.
func result[T any](in *Injector, w write, op model.IntentOperation, call func() (T, error)) (T, error) {
	var zero T
	hit := in.strikes(w, op)
	if hit {
		switch in.fault.Kind {
		case KindFail:
			in.fire()
			return zero, ErrInjected
		case KindCrashBefore:
			in.fire()
			panic(Crash{in.fault})
		case KindLoseAnswer, KindCrashAfter:
		}
	}
	v, err := call()
	if err != nil {
		return v, err
	}
	in.noteApplied(w)
	if !hit {
		return v, nil
	}
	in.fire()
	if in.fault.Kind == KindCrashAfter {
		panic(Crash{in.fault})
	}
	return zero, ErrInjected
}

// only is result for a write that returns nothing but an error.
func only(in *Injector, w write, op model.IntentOperation, call func() error) error {
	_, err := result(in, w, op, func() (struct{}, error) { return struct{}{}, call() })
	return err
}

// liveResult is result for a write with a mode: in any mode but live the
// inner port changes nothing, so the call is delegated and not counted.
func liveResult[T any](in *Injector, w write, mode ports.WriteMode, call func() (T, error)) (T, error) {
	if mode != ports.WriteModeLive {
		return call()
	}
	return result(in, w, "", call)
}

// liveOnly is only for a write with a mode.
func liveOnly(in *Injector, w write, mode ports.WriteMode, call func() error) error {
	if mode != ports.WriteModeLive {
		return call()
	}
	return only(in, w, "", call)
}
