// Package workload runs benchmark workloads for the profiling tools: each set
// (such as the Octane 2.0 suites) lists named workloads, which start a
// runtime, run one iteration at a time and verify their results.
//
// To profile another set, add a function listing its workloads to Sets.
package workload

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/ironpark/qngg"
)

// Workload is a benchmark that can be run repeatedly in a runtime.
type Workload struct {
	Set  string
	Name string
	// Start creates a runtime with opts and loads the workload into it.
	Start func(ctx context.Context, opts ...qngg.Option) (Session, error)
}

// Session is a workload loaded into a runtime.
type Session interface {
	Runtime() *qngg.Runtime
	// Iterate runs one iteration of the workload.
	Iterate(ctx context.Context) error
	// Verify checks the results of the iterations run so far.
	Verify(ctx context.Context) error
	// Stats describes how the workload was compiled, for reports; it may be
	// empty.
	Stats() string
	Close()
}

// Sets lists the workload sets by name.
var Sets = map[string]func() []Workload{
	"octane":     Octane,
	"webtooling": WebTooling,
}

// SetNames returns the names of Sets, sorted.
func SetNames() []string {
	names := make([]string, 0, len(Sets))
	for name := range Sets {
		names = append(names, name)
	}

	slices.Sort(names)

	return names
}

// Select returns the workloads of set whose names match re, in the set's
// order.
func Select(set string, re *regexp.Regexp) ([]Workload, error) {
	list, ok := Sets[set]
	if !ok {
		return nil, fmt.Errorf("workload: unknown set %q (have %v)", set, SetNames())
	}

	var out []Workload

	for _, w := range list() {
		if re.MatchString(w.Name) {
			out = append(out, w)
		}
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("workload: no workload of set %s matches %q", set, re)
	}

	return out, nil
}

// Find returns the workload of set called name.
func Find(set, name string) (Workload, error) {
	ws, err := Select(set, regexp.MustCompile("^"+regexp.QuoteMeta(name)+"$"))
	if err != nil {
		return Workload{}, err
	}

	return ws[0], nil
}

// WarmUp iterates for at least minTime, then until the number of modules in
// the runtime's store (with qngg.WithProfiling or qngg.WithPerfMap) has not
// changed for 3 iterations, which tells that tier-up and speculation have
// settled, or until maxTime. It returns the number of iterations.
func WarmUp(ctx context.Context, s Session, minTime, maxTime time.Duration) (int, error) {
	start := time.Now()
	stable, last, n := 0, -1, 0

	for ; time.Since(start) < maxTime; n++ {
		if err := s.Iterate(ctx); err != nil {
			return n, fmt.Errorf("iterate: %w", err)
		}

		count := s.Runtime().ProfileModuleCount()
		if count == last {
			stable++
		} else {
			stable, last = 0, count
		}

		if time.Since(start) >= minTime && stable >= 3 {
			return n + 1, nil
		}
	}

	return n, nil
}

// RunFor iterates until d has passed (at least once) and returns the number
// of iterations and the time they took.
func RunFor(ctx context.Context, s Session, d time.Duration) (int, time.Duration, error) {
	n := 0
	start := time.Now()

	for ; n == 0 || time.Since(start) < d; n++ {
		if err := s.Iterate(ctx); err != nil {
			return n, time.Since(start), fmt.Errorf("iterate: %w", err)
		}
	}

	return n, time.Since(start), nil
}

// RunUntil iterates until stop is closed (at least once) and returns the
// number of iterations and the time they took.
func RunUntil(ctx context.Context, s Session, stop <-chan struct{}) (int, time.Duration, error) {
	n := 0
	start := time.Now()

	for {
		if err := s.Iterate(ctx); err != nil {
			return n, time.Since(start), fmt.Errorf("iterate: %w", err)
		}

		n++

		select {
		case <-stop:
			return n, time.Since(start), nil
		default:
		}
	}
}

// MsPerIter returns the milliseconds per iteration of n iterations taking d.
func MsPerIter(n int, d time.Duration) float64 {
	if n == 0 {
		return 0
	}

	return float64(d.Microseconds()) / 1000 / float64(n)
}
