package faults_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syllik/deep-dark-factory/internal/core/model"
	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
	"github.com/syllik/deep-dark-factory/internal/core/store"
	"github.com/syllik/deep-dark-factory/internal/daemon"
	"github.com/syllik/deep-dark-factory/test/faults"
)

// recorder records the calls of a stub port and answers them with err.
type recorder struct {
	calls []recorded
	err   error
	// during, when set, runs inside every call.
	during func()
}

type recorded struct {
	method string
	args   []any
}

func (r *recorder) call(method string, args ...any) error {
	r.calls = append(r.calls, recorded{method, args})
	if r.during != nil {
		r.during()
	}
	return r.err
}

// filled returns a T with no zero field, the same on every call.
func filled[T any]() T {
	var v T
	n := 0
	fill(reflect.ValueOf(&v).Elem(), &n)
	return v
}

// fill sets v and everything it holds to values that differ from each
// other as far as their types allow.
func fill(v reflect.Value, n *int) {
	*n++
	switch v.Interface().(type) {
	case time.Time:
		v.Set(reflect.ValueOf(time.Unix(int64(*n), 0).UTC()))
		return
	case ports.WriteMode:
		v.Set(reflect.ValueOf(ports.WriteModeLive))
		return
	}
	switch {
	case v.Kind() == reflect.String:
		v.SetString(fmt.Sprintf("v%d", *n))
	case v.Kind() == reflect.Bool:
		v.SetBool(true)
	case v.CanInt():
		v.SetInt(int64(*n))
	case v.CanFloat():
		v.SetFloat(float64(*n))
	case v.CanUint():
		v.SetUint(uint64(*n % 256))
	case v.Kind() == reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), n)
	case v.Kind() == reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0), n)
	case v.Kind() == reflect.Map:
		key, val := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(key, n)
		fill(val, n)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, val)
	case v.Kind() == reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fill(v.Field(i), n)
			}
		}
	default:
		panic(fmt.Sprintf("fill: no value for %s", v.Type()))
	}
}

// portCase is one wrapped port under test.
type portCase struct {
	port  faults.Port
	iface reflect.Type
	// wrap returns the wrapped stub that records into rec.
	wrap func(in *faults.Injector, rec *recorder) any
	// writes tells whether a method writes, by the rule of the port.
	writes func(m reflect.Method) bool
	count  int
}

func portCases() []portCase {
	hasMode := func(m reflect.Method) bool {
		for i := range m.Type.NumIn() {
			if m.Type.In(i) == reflect.TypeFor[ports.WriteMode]() {
				return true
			}
		}
		return false
	}
	return []portCase{{
		port:   faults.PortForge,
		iface:  reflect.TypeFor[ports.Forge](),
		wrap:   func(in *faults.Injector, rec *recorder) any { return in.Forge(&forgeStub{rec}) },
		writes: hasMode,
		count:  11,
	}, {
		port:   faults.PortPusher,
		iface:  reflect.TypeFor[publisher.Pusher](),
		wrap:   func(in *faults.Injector, rec *recorder) any { return in.Pusher(&pusherStub{rec}) },
		writes: hasMode,
		count:  1,
	}, {
		port:  faults.PortStore,
		iface: reflect.TypeFor[daemon.Store](),
		wrap:  func(in *faults.Injector, rec *recorder) any { return in.Store(&storeStub{rec}) },
		writes: func(m reflect.Method) bool {
			return !slices.ContainsFunc([]string{"Get", "List", "Find", "Next", "Pending"}, func(p string) bool {
				return strings.HasPrefix(m.Name, p)
			})
		},
		count: 17,
	}}
}

// eachMethod runs f as a subtest for every method of every port.
func eachMethod(t *testing.T, f func(t *testing.T, pc portCase, m reflect.Method)) {
	for _, pc := range portCases() {
		for i := range pc.iface.NumMethod() {
			m := pc.iface.Method(i)
			t.Run(string(pc.port)+"/"+m.Name, func(t *testing.T) { f(t, pc, m) })
		}
	}
}

// eachWrite is eachMethod for the methods that write.
func eachWrite(t *testing.T, f func(t *testing.T, pc portCase, m reflect.Method)) {
	eachMethod(t, func(t *testing.T, pc portCase, m reflect.Method) {
		if pc.writes(m) {
			f(t, pc, m)
		}
	})
}

// invoke calls method m of port with filled arguments in the given write
// mode and returns the arguments, the results without the error, and the
// error.
func invoke(port any, m reflect.Method, mode ports.WriteMode) (args, results []any, err error) {
	in := make([]reflect.Value, m.Type.NumIn())
	n := 0
	for i := range in {
		in[i] = reflect.New(m.Type.In(i)).Elem()
		switch m.Type.In(i) {
		case reflect.TypeFor[context.Context]():
			type ctxKey struct{}
			in[i].Set(reflect.ValueOf(context.WithValue(context.Background(), ctxKey{}, m.Name)))
		case reflect.TypeFor[ports.WriteMode]():
			in[i].Set(reflect.ValueOf(mode))
		default:
			fill(in[i], &n)
		}
		args = append(args, in[i].Interface())
	}
	call := reflect.ValueOf(port).MethodByName(m.Name)
	var out []reflect.Value
	if m.Type.IsVariadic() {
		out = call.CallSlice(in)
	} else {
		out = call.Call(in)
	}
	last := len(out) - 1
	for _, v := range out[:last] {
		results = append(results, v.Interface())
	}
	err, _ = out[last].Interface().(error)
	return args, results, err
}

// checkResults checks that results are all filled or all zero.
func checkResults(t *testing.T, m reflect.Method, results []any, wantFilled bool) {
	t.Helper()
	for i, got := range results {
		want := reflect.New(m.Type.Out(i)).Elem()
		if wantFilled {
			n := 0
			fill(want, &n)
		}
		if !reflect.DeepEqual(got, want.Interface()) {
			t.Errorf("result %d = %+v, want %+v", i, got, want.Interface())
		}
	}
}

func newInjector(t *testing.T, f faults.Fault) *faults.Injector {
	t.Helper()
	in, err := faults.New(f)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// idle is a valid fault of p that no test reaches.
func idle(p faults.Port) faults.Fault {
	return faults.Fault{Port: p, N: 1000, Kind: faults.KindFail}
}

var errInner = errors.New("inner error")

func kinds() []faults.Kind {
	return []faults.Kind{faults.KindFail, faults.KindLoseAnswer, faults.KindCrashBefore, faults.KindCrashAfter}
}

func TestWrappers_DelegateEveryMethodOnce(t *testing.T) {
	eachMethod(t, func(t *testing.T, pc portCase, m reflect.Method) {
		for _, inner := range []error{nil, errInner} {
			in := newInjector(t, idle(pc.port))
			rec := &recorder{err: inner}
			args, results, err := invoke(pc.wrap(in, rec), m, ports.WriteModeLive)
			if err != inner {
				t.Errorf("error = %v, want %v", err, inner)
			}
			if len(rec.calls) != 1 || rec.calls[0].method != m.Name {
				t.Fatalf("inner calls = %+v, want one %s", rec.calls, m.Name)
			}
			if !reflect.DeepEqual(rec.calls[0].args, args) {
				t.Errorf("inner arguments = %+v, want %+v", rec.calls[0].args, args)
			}
			checkResults(t, m, results, true)
			want := 0
			if inner == nil && pc.writes(m) {
				want = 1
			}
			if got := in.Applied(pc.port, m.Name); got != want {
				t.Errorf("Applied = %d, want %d", got, want)
			}
		}
	})
}

// TestNew_AcceptsExactlyTheWrites compares the write lists of the package
// with the rule: a forge or pusher write has a write mode, a store read is
// named Get, List, Find, Next or Pending.
func TestNew_AcceptsExactlyTheWrites(t *testing.T) {
	for _, pc := range portCases() {
		n := 0
		for i := range pc.iface.NumMethod() {
			m := pc.iface.Method(i)
			_, err := faults.New(faults.Fault{Port: pc.port, Method: m.Name, N: 1, Kind: faults.KindFail})
			if (err == nil) != pc.writes(m) {
				t.Errorf("%s %s: New error = %v, want a write: %v", pc.port, m.Name, err, pc.writes(m))
			}
			if err == nil {
				n++
			}
		}
		if n != pc.count {
			t.Errorf("%s has %d writes, want %d", pc.port, n, pc.count)
		}
	}
}

func TestInjector_EveryKindOnEveryWrite(t *testing.T) {
	eachWrite(t, func(t *testing.T, pc portCase, m reflect.Method) {
		for _, kind := range kinds() {
			t.Run(string(kind), func(t *testing.T) {
				applied, crash := 0, false
				switch kind {
				case faults.KindFail:
				case faults.KindLoseAnswer:
					applied = 1
				case faults.KindCrashBefore:
					crash = true
				case faults.KindCrashAfter:
					applied, crash = 1, true
				}
				f := faults.Fault{Port: pc.port, Method: m.Name, N: 1, Kind: kind}
				in := newInjector(t, f)
				rec := &recorder{}
				// A lock held during the inner call would deadlock here.
				rec.during = func() {
					if in.Fired() {
						t.Error("fired before the inner call returned")
					}
				}
				port := pc.wrap(in, rec)

				var results []any
				var err error
				var got any
				func() {
					defer func() { got = recover() }()
					_, results, err = invoke(port, m, ports.WriteModeLive)
				}()
				if crash {
					if got != (faults.Crash{Fault: f}) {
						t.Errorf("panic value = %+v, want the Crash of the fault", got)
					}
				} else {
					if got != nil {
						t.Fatalf("panic %v, want none", got)
					}
					if !errors.Is(err, faults.ErrInjected) {
						t.Errorf("error = %v, want ErrInjected", err)
					}
					checkResults(t, m, results, false)
				}
				if len(rec.calls) != applied || in.Applied(pc.port, m.Name) != applied {
					t.Errorf("inner calls %d, Applied %d, want %d", len(rec.calls), in.Applied(pc.port, m.Name), applied)
				}
				if !in.Fired() {
					t.Error("not fired")
				}

				// The fault fires once; the next write is delegated.
				rec.during = nil
				if _, results, err = invoke(port, m, ports.WriteModeLive); err != nil {
					t.Errorf("second write: %v", err)
				}
				checkResults(t, m, results, true)
				if len(rec.calls) != applied+1 || in.Applied(pc.port, m.Name) != applied+1 {
					t.Errorf("after the second write: inner calls %d, Applied %d, want %d", len(rec.calls), in.Applied(pc.port, m.Name), applied+1)
				}
			})
		}
	})
}

// TestInjector_FailedInnerWriteDoesNotFire: the fault of a write the inner
// port refused did not happen as described.
func TestInjector_FailedInnerWriteDoesNotFire(t *testing.T) {
	eachWrite(t, func(t *testing.T, pc portCase, m reflect.Method) {
		for _, kind := range []faults.Kind{faults.KindLoseAnswer, faults.KindCrashAfter} {
			in := newInjector(t, faults.Fault{Port: pc.port, Method: m.Name, N: 1, Kind: kind})
			rec := &recorder{err: errInner}
			port := pc.wrap(in, rec)
			if _, _, err := invoke(port, m, ports.WriteModeLive); err != errInner {
				t.Errorf("%s: error = %v, want the inner error", kind, err)
			}
			rec.err = nil
			if _, _, err := invoke(port, m, ports.WriteModeLive); err != nil {
				t.Errorf("%s: second write: %v", kind, err)
			}
			if in.Fired() || len(rec.calls) != 2 || in.Applied(pc.port, m.Name) != 1 {
				t.Errorf("%s: fired %v, inner calls %d, Applied %d; want false, 2, 1", kind, in.Fired(), len(rec.calls), in.Applied(pc.port, m.Name))
			}
		}
	})
}

func TestInjector_WriteThatIsNotLiveIsNotCounted(t *testing.T) {
	eachWrite(t, func(t *testing.T, pc portCase, m reflect.Method) {
		if pc.port == faults.PortStore {
			return // a store write has no mode
		}
		in := newInjector(t, faults.Fault{Port: pc.port, Method: m.Name, N: 1, Kind: faults.KindFail})
		rec := &recorder{}
		port := pc.wrap(in, rec)
		for i, mode := range []ports.WriteMode{ports.WriteModeDryRun, ""} {
			args, results, err := invoke(port, m, mode)
			if err != nil {
				t.Errorf("mode %q: %v", mode, err)
			}
			checkResults(t, m, results, true)
			if len(rec.calls) != i+1 || !reflect.DeepEqual(rec.calls[i].args, args) {
				t.Fatalf("mode %q: inner calls = %+v", mode, rec.calls)
			}
		}
		if in.Fired() || in.Applied(pc.port, m.Name) != 0 {
			t.Errorf("fired %v, Applied %d; want false, 0", in.Fired(), in.Applied(pc.port, m.Name))
		}
		if _, _, err := invoke(port, m, ports.WriteModeLive); !errors.Is(err, faults.ErrInjected) || !in.Fired() {
			t.Errorf("first live write: error %v, fired %v; want the fault", err, in.Fired())
		}
	})
}

// TestInjector_Counting: N counts the writes that match port, method and
// operation; wantHit is the index of the faulted step, -1 for none.
func TestInjector_Counting(t *testing.T) {
	type step func(ctx context.Context, w wrapped) error
	create := func(id string, op model.IntentOperation) step {
		return func(ctx context.Context, w wrapped) error {
			return w.store.CreateIntent(ctx, model.Intent{ID: id, Operation: op})
		}
	}
	resolve := func(id string) step {
		return func(ctx context.Context, w wrapped) error {
			return w.store.ResolveIntent(ctx, id, model.IntentStatusSucceeded, store.IntentOutcome{}, time.Time{})
		}
	}
	event := func(ctx context.Context, w wrapped) error { return w.store.AppendEvent(ctx, model.Event{}) }
	read := func(ctx context.Context, w wrapped) error {
		_, err := w.store.PendingIntents(ctx)
		return err
	}
	closeTask := func(ctx context.Context, w wrapped) error {
		return w.forge.CloseTask(ctx, ports.WriteModeLive, model.TaskSource{}, "")
	}
	rerun := func(ctx context.Context, w wrapped) error {
		return w.forge.RerunChecks(ctx, ports.WriteModeLive, "")
	}
	push := func(ctx context.Context, w wrapped) error {
		return w.pusher.Push(ctx, ports.WriteModeLive, publisher.PushRequest{})
	}
	merge, revert := model.IntentOperationMerge, model.IntentOperationRevert
	cases := []struct {
		name    string
		fault   faults.Fault
		steps   []step
		wantHit int
	}{
		{"by method", faults.Fault{Port: faults.PortForge, Method: "RerunChecks", N: 2},
			[]step{rerun, closeTask, push, event, rerun, rerun}, 4},
		{"every write of the port", faults.Fault{Port: faults.PortForge, N: 3},
			[]step{rerun, push, event, closeTask, rerun, rerun}, 4},
		{"reads are not counted", faults.Fault{Port: faults.PortStore, N: 2},
			[]step{event, read, read, event}, 3},
		{"create by operation", faults.Fault{Port: faults.PortStore, Method: "CreateIntent", Op: merge, N: 2},
			[]step{create("a", merge), create("b", revert), resolve("a"), create("c", merge)}, 3},
		{"resolve by operation", faults.Fault{Port: faults.PortStore, Method: "ResolveIntent", Op: merge, N: 1},
			[]step{create("a", revert), create("b", merge), resolve("a"), resolve("b")}, 3},
		{"resolve of an unknown intent", faults.Fault{Port: faults.PortStore, Method: "ResolveIntent", Op: merge, N: 1},
			[]step{resolve("a")}, -1},
		{"resolve of any operation", faults.Fault{Port: faults.PortStore, Method: "ResolveIntent", N: 2},
			[]step{create("a", revert), resolve("a"), resolve("b")}, 2},
		{"N never reached", faults.Fault{Port: faults.PortPusher, Method: "Push", N: 3},
			[]step{push, push, rerun}, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.fault.Kind = faults.KindFail
			in := newInjector(t, tc.fault)
			w := wrap(in)
			for i, s := range tc.steps {
				err := s(t.Context(), w)
				if hit := errors.Is(err, faults.ErrInjected); hit != (i == tc.wantHit) {
					t.Errorf("step %d: error %v, want the fault at step %d", i, err, tc.wantHit)
				}
				if want := tc.wantHit >= 0 && i >= tc.wantHit; in.Fired() != want {
					t.Errorf("step %d: fired %v, want %v", i, in.Fired(), want)
				}
			}
		})
	}
}

// wrapped is the three ports wrapped by one injector.
type wrapped struct {
	forge  ports.Forge
	pusher publisher.Pusher
	store  daemon.Store
}

func wrap(in *faults.Injector) wrapped {
	return wrapped{in.Forge(&forgeStub{&recorder{}}), in.Pusher(&pusherStub{&recorder{}}), in.Store(&storeStub{&recorder{}})}
}

func TestInjector_AppliedOfAPort(t *testing.T) {
	in := newInjector(t, idle(faults.PortForge))
	w := wrap(in)
	ctx := t.Context()
	for _, err := range []error{
		w.forge.RerunChecks(ctx, ports.WriteModeLive, ""),
		w.forge.CloseTask(ctx, ports.WriteModeLive, model.TaskSource{}, ""),
		w.pusher.Push(ctx, ports.WriteModeLive, publisher.PushRequest{}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for p, want := range map[faults.Port]int{faults.PortForge: 2, faults.PortPusher: 1, faults.PortStore: 0} {
		if got := in.Applied(p, ""); got != want {
			t.Errorf("Applied(%s) = %d, want %d", p, got, want)
		}
	}
}

func TestNew_RefusesAnInvalidFault(t *testing.T) {
	merge := model.IntentOperationMerge
	cases := []struct {
		name  string
		fault faults.Fault
	}{
		{"no port", faults.Fault{N: 1, Kind: faults.KindFail}},
		{"unknown port", faults.Fault{Port: "sandbox", N: 1, Kind: faults.KindFail}},
		{"no kind", faults.Fault{Port: faults.PortForge, N: 1}},
		{"unknown kind", faults.Fault{Port: faults.PortForge, N: 1, Kind: "slow"}},
		{"unknown method", faults.Fault{Port: faults.PortForge, Method: "Nope", N: 1, Kind: faults.KindFail}},
		{"read method", faults.Fault{Port: faults.PortForge, Method: "ReadChecks", N: 1, Kind: faults.KindFail}},
		{"write of another port", faults.Fault{Port: faults.PortForge, Method: "Push", N: 1, Kind: faults.KindFail}},
		{"N zero", faults.Fault{Port: faults.PortForge, Kind: faults.KindFail}},
		{"N negative", faults.Fault{Port: faults.PortForge, N: -1, Kind: faults.KindFail}},
		{"operation on a forge write", faults.Fault{Port: faults.PortForge, Method: "Merge", Op: merge, N: 1, Kind: faults.KindFail}},
		{"operation on another store write", faults.Fault{Port: faults.PortStore, Method: "UpdateTask", Op: merge, N: 1, Kind: faults.KindFail}},
		{"operation without a method", faults.Fault{Port: faults.PortStore, Op: merge, N: 1, Kind: faults.KindFail}},
		{"unknown operation", faults.Fault{Port: faults.PortStore, Method: "CreateIntent", Op: "nope", N: 1, Kind: faults.KindFail}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if in, err := faults.New(tc.fault); err == nil || in != nil {
				t.Errorf("New = %v, %v; want an error", in, err)
			}
		})
	}
}

func TestCatch(t *testing.T) {
	if crashed, err := faults.Catch(func() error { return nil }); crashed || err != nil {
		t.Errorf("no error: %v, %v", crashed, err)
	}
	if crashed, err := faults.Catch(func() error { return errInner }); crashed || err != errInner {
		t.Errorf("error: %v, %v; want the error of run", crashed, err)
	}
	if crashed, err := faults.Catch(func() error { panic(faults.Crash{}) }); !crashed || err != nil {
		t.Errorf("crash: %v, %v; want crashed", crashed, err)
	}
}

func TestCatch_LetsAnotherPanicThrough(t *testing.T) {
	defer func() {
		if r := recover(); r != "other" {
			t.Errorf("panic value = %v, want the other panic", r)
		}
	}()
	_, _ = faults.Catch(func() error { panic("other") }) // the call panics, there is no result
	t.Error("Catch returned")
}
