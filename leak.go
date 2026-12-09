package qngg

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
)

// Leak checking: with Config.LeakCheck, or the QNGG_LEAKCHECK environment
// variable, a runtime records where each value it hands out was created, so
// that the values never freed can be reported with their origin.

// LeakCheckEnv names an environment variable that turns on
// Config.LeakCheck for every runtime when set to a non-empty value other
// than "0", such as when running tests: QNGG_LEAKCHECK=1 go test ./...
const LeakCheckEnv = "QNGG_LEAKCHECK"

// ErrLeakedValues is returned by Close, with leak checking on, when values
// were not freed. The error is a *LeakError.
var ErrLeakedValues = errors.New("values were not freed")

// maxLeakFrames bounds the stack recorded for each value.
const maxLeakFrames = 32

// leakTracker records the owned values of a runtime that are not freed yet.
// Like the runtime, it is used from one goroutine at a time.
type leakTracker struct {
	live map[*Value][]uintptr // value -> program counters where it was created
}

func newLeakTracker(config runtimeConfig) *leakTracker {
	if !config.leakCheck {
		if env := os.Getenv(LeakCheckEnv); env == "" || env == "0" {
			return nil
		}
	}

	return &leakTracker{live: map[*Value][]uintptr{}}
}

// track records that v was created by the caller of the runtime function
// calling track.
func (t *leakTracker) track(v *Value) {
	pcs := make([]uintptr, maxLeakFrames)
	// Skip runtime.Callers, track and newValue.
	t.live[v] = pcs[:runtime.Callers(3, pcs)]
}

func (t *leakTracker) untrack(v *Value) {
	delete(t.live, v)
}

// UnfreedValue describes a value that was not freed, as reported with leak
// checking on.
type UnfreedValue struct {
	// Type is the value's type, as Value.Type returns it, or empty if it
	// could not be determined because the runtime was interrupted.
	Type string
	// Origin is the first frame outside of this package where the value was
	// created, as "function (file:line)".
	Origin string
	// Stack is the call stack where the value was created.
	Stack string
}

// UnfreedValues returns the values of the runtime that were created and
// not freed yet, sorted by origin, or nil when leak checking is off. Values
// the runtime owns, such as Global, and values handed over to JavaScript
// are not included.
func (r *Runtime) UnfreedValues() []UnfreedValue {
	if r.leaks == nil {
		return nil
	}

	unfreed := make([]UnfreedValue, 0, len(r.leaks.live))
	for v, pcs := range r.leaks.live {
		origin, stack := describeStack(pcs)
		unfreed = append(unfreed, UnfreedValue{Type: r.leakedType(v), Origin: origin, Stack: stack})
	}

	slices.SortFunc(unfreed, func(a, b UnfreedValue) int {
		return strings.Compare(a.Origin+a.Type, b.Origin+b.Type)
	})

	return unfreed
}

// leakedType returns the type of v, without calling into wasm if the
// runtime cannot run it anymore.
func (r *Runtime) leakedType(v *Value) (typ string) {
	if r.interruptErr() != nil {
		return ""
	}

	defer func() {
		if recover() != nil {
			typ = ""
		}
	}()

	return v.Type()
}

// LeakError reports the values that were not freed when a runtime was
// closed with leak checking on.
type LeakError struct {
	Values []UnfreedValue
}

func (e *LeakError) Error() string {
	type site struct{ typ, origin string }

	counts := map[site]int{}

	var sites []site

	for _, v := range e.Values {
		s := site{v.Type, v.Origin}
		if counts[s] == 0 {
			sites = append(sites, s)
		}

		counts[s]++
	}

	var b strings.Builder

	if len(e.Values) == 1 {
		b.WriteString("1 value was not freed")
	} else {
		fmt.Fprintf(&b, "%d %s", len(e.Values), ErrLeakedValues)
	}

	for _, s := range sites {
		typ := s.typ
		if typ == "" {
			typ = "value"
		}

		fmt.Fprintf(&b, "\n\t%d × %s created at %s", counts[s], typ, s.origin)
	}

	return b.String()
}

func (e *LeakError) Unwrap() error { return ErrLeakedValues }

// leakError returns a *LeakError for the unfreed values, or nil.
func (r *Runtime) leakError() error {
	if values := r.UnfreedValues(); len(values) > 0 {
		return &LeakError{Values: values}
	}

	return nil
}

// packagePrefix is the prefix of the functions of this package.
const packagePrefix = "github.com/ironpark/qngg."

// describeStack formats a recorded stack, and returns its first frame
// outside of this package, tests of the package excepted.
func describeStack(pcs []uintptr) (origin, stack string) {
	var b strings.Builder

	frames := runtime.CallersFrames(pcs)
	for {
		frame, more := frames.Next()
		fmt.Fprintf(&b, "%s\n\t%s:%d\n", frame.Function, frame.File, frame.Line)

		inPackage := strings.HasPrefix(frame.Function, packagePrefix) &&
			!strings.HasSuffix(frame.File, "_test.go")
		if origin == "" && !inPackage {
			origin = fmt.Sprintf("%s (%s:%d)", frame.Function, frame.File, frame.Line)
		}

		if !more {
			break
		}
	}

	return origin, b.String()
}
