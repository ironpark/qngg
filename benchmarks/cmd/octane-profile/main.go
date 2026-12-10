// Command octane-profile profiles the Octane 2.0 suites running under AOT
// (aot.EvalBaseline) with qngg's sampling profiler.
//
// For every selected suite it warms the suite up until its AOT code settles,
// profiles it for a while, checks the suite's results with tearDown, writes
// <suite>.json (open it at https://profiler.firefox.com) and <suite>.txt to
// the output directory, and prints the category breakdown and the top
// functions.
//
//	go run ./cmd/octane-profile -suite 'Richards|DeltaBlue' -duration 5s
//
// With -overhead it instead times the suites without profiling support, with
// it, and while sampling.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/benchmarks/octane"
	"github.com/ironpark/qngg/profile"
)

type options struct {
	interval  time.Duration
	duration  time.Duration
	warmup    time.Duration
	warmupMax time.Duration
	outDir    string
	top       int
	symbols   string
}

func main() {
	var (
		opts     options
		filter   = flag.String("suite", "", "regexp selecting the suites to run (default all)")
		overhead = flag.Bool("overhead", false, "time the suites with and without profiling instead of profiling them")
	)

	flag.DurationVar(&opts.interval, "interval", time.Millisecond, "sampling interval")
	flag.DurationVar(&opts.duration, "duration", 5*time.Second, "how long to profile each suite")
	flag.DurationVar(&opts.warmup, "warmup", 2*time.Second, "minimum warm-up time")
	flag.DurationVar(&opts.warmupMax, "warmup-max", 30*time.Second, "maximum warm-up time")
	flag.StringVar(&opts.outDir, "out", "octane-profiles", "output directory")
	flag.IntVar(&opts.top, "top", 15, "number of functions to print")
	flag.StringVar(&opts.symbols, "symbols", "",
		"qjs.symbols file (default: internal/qjswasm/qjs.symbols of the enclosing qngg checkout)")
	flag.Parse()

	re, err := regexp.Compile(*filter)
	if err != nil {
		log.Fatalf("-suite: %v", err)
	}

	var suites []octane.Suite

	for _, s := range octane.Suites() {
		if re.MatchString(s.Name) {
			suites = append(suites, s)
		}
	}

	if len(suites) == 0 {
		log.Fatalf("no suite matches %q", *filter)
	}

	if *overhead {
		for _, s := range suites {
			if err := measureOverhead(s, opts); err != nil {
				log.Fatalf("%s: %v", s.Name, err)
			}
		}

		return
	}

	popts, err := loadSymbols(opts.symbols)
	if err != nil {
		log.Fatal(err)
	}

	if err := os.MkdirAll(opts.outDir, 0o750); err != nil {
		log.Fatal(err)
	}

	for _, s := range suites {
		if err := profileSuite(s, opts, popts); err != nil {
			log.Fatalf("%s: %v", s.Name, err)
		}
	}
}

// loadSymbols reads the qjs symbol map at path, or looks for
// internal/qjswasm/qjs.symbols in the working directory and its parents.
func loadSymbols(path string) (profile.Options, error) {
	if path == "" {
		dir, err := os.Getwd()
		if err != nil {
			return profile.Options{}, fmt.Errorf("find qjs.symbols: %w", err)
		}

		for {
			p := filepath.Join(dir, "internal", "qjswasm", "qjs.symbols")
			if _, err := os.Stat(p); err == nil {
				path = p

				break
			}

			parent := filepath.Dir(dir)
			if parent == dir {
				log.Print("qjs.symbols not found: qjs functions stay unsymbolized")

				return profile.Options{}, nil
			}

			dir = parent
		}
	}

	syms, err := profile.LoadSymbols(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return profile.Options{}, fmt.Errorf("-symbols: %w", err)
		}

		return profile.Options{}, fmt.Errorf("load qjs.symbols: %w", err)
	}

	return profile.Options{QJSSymbols: syms}, nil
}

// suiteRuntime is a runtime with a suite evaluated under AOT.
type suiteRuntime struct {
	rt       *qngg.Runtime
	binding  *aot.BaselineBinding
	run      *qngg.Value
	tearDown *qngg.Value
}

func newSuiteRuntime(ctx context.Context, s octane.Suite, opts ...qngg.Option) (*suiteRuntime, error) {
	rt, err := qngg.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("new runtime: %w", err)
	}

	sr := &suiteRuntime{rt: rt}

	v, binding, err := aot.EvalBaseline(ctx, rt, s.Source, aot.BaselineConfig{Filename: s.Name + ".js", NonStrict: true})
	if err != nil {
		sr.close()

		return nil, fmt.Errorf("eval: %w", err)
	}

	v.Free()

	sr.binding = binding

	if sr.run, err = rt.Get("run"); err != nil {
		sr.close()

		return nil, fmt.Errorf("get run: %w", err)
	}

	if sr.tearDown, err = rt.Get("tearDown"); err != nil {
		sr.close()

		return nil, fmt.Errorf("get tearDown: %w", err)
	}

	return sr, nil
}

func (sr *suiteRuntime) iterate(ctx context.Context) error {
	v, err := sr.run.Call(ctx, nil)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}

	v.Free()

	return nil
}

// runFor iterates until d has passed (at least once) and returns the number
// of iterations.
func (sr *suiteRuntime) runFor(ctx context.Context, d time.Duration) (int, error) {
	n := 0

	for start := time.Now(); n == 0 || time.Since(start) < d; n++ {
		if err := sr.iterate(ctx); err != nil {
			return n, err
		}
	}

	return n, nil
}

func (sr *suiteRuntime) verify(ctx context.Context) error {
	v, err := sr.tearDown.Call(ctx, nil)
	if err != nil {
		return fmt.Errorf("tearDown: %w", err)
	}

	v.Free()

	return nil
}

func (sr *suiteRuntime) close() {
	for _, v := range []*qngg.Value{sr.run, sr.tearDown} {
		if v != nil {
			v.Free()
		}
	}

	if sr.binding != nil {
		_ = sr.binding.Close()
	}

	_ = sr.rt.Close()
}

// warmUp iterates for at least min, then until the number of modules in the
// runtime's store has not changed for 3 iterations, or until max.
func (sr *suiteRuntime) warmUp(ctx context.Context, minTime, maxTime time.Duration) (int, error) {
	start := time.Now()
	stable, last, n := 0, -1, 0

	for ; time.Since(start) < maxTime; n++ {
		if err := sr.iterate(ctx); err != nil {
			return n, err
		}

		count := sr.rt.ProfileModuleCount()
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

func profileSuite(s octane.Suite, opts options, popts profile.Options) error {
	ctx := context.Background()

	sr, err := newSuiteRuntime(ctx, s, qngg.WithProfiling())
	if err != nil {
		return err
	}
	defer sr.close()

	warm, err := sr.warmUp(ctx, opts.warmup, opts.warmupMax)
	if err != nil {
		return fmt.Errorf("warm-up: %w", err)
	}

	p, err := sr.rt.StartProfile(opts.interval)
	if err != nil {
		return fmt.Errorf("start profile: %w", err)
	}

	start := time.Now()
	iters, runErr := sr.runFor(ctx, opts.duration)
	elapsed := time.Since(start)

	data, err := p.Stop()
	if err != nil {
		return fmt.Errorf("stop profile: %w", err)
	}

	if runErr != nil {
		return runErr
	}

	if err := sr.verify(ctx); err != nil {
		return err
	}

	mods := p.Modules()

	rep, err := profile.Analyze(data, mods, popts)
	if err != nil {
		return fmt.Errorf("analyze: %w", err)
	}

	symbolized, err := profile.Symbolize(data, mods, popts)
	if err != nil {
		return fmt.Errorf("symbolize: %w", err)
	}

	base := filepath.Join(opts.outDir, s.Name)
	if err := os.WriteFile(base+".json", symbolized, 0o600); err != nil {
		return fmt.Errorf("write profile: %w", err)
	}

	f, err := os.Create(base + ".txt")
	if err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	defer f.Close()

	header := fmt.Sprintf("== %s: warm-up %d iterations; profiled %d iterations in %v (%.2f ms/iter); "+
		"%d modules covered, %d not covered; stats %+v\n",
		s.Name, warm, iters, elapsed.Round(time.Millisecond),
		float64(elapsed.Microseconds())/1000/float64(iters), len(mods), p.Uncovered(), sr.binding.Stats())

	for _, w := range []io.Writer{os.Stdout, f} {
		if _, err := fmt.Fprint(w, header); err != nil {
			return fmt.Errorf("write report: %w", err)
		}

		if err := rep.WriteText(w, opts.top); err != nil {
			return fmt.Errorf("write report: %w", err)
		}

		fmt.Fprintln(w)
	}

	return nil
}

// measureOverhead times iterations of s on a plain runtime, on a runtime with
// profiling support, and on that runtime while sampling.
func measureOverhead(s octane.Suite, opts options) error {
	ctx := context.Background()

	timeRuns := func(sr *suiteRuntime, sample bool) (float64, error) {
		if _, err := sr.warmUp(ctx, opts.warmup, opts.warmupMax); err != nil {
			return 0, err
		}

		var p *qngg.Profile

		if sample {
			var err error
			if p, err = sr.rt.StartProfile(opts.interval); err != nil {
				return 0, fmt.Errorf("start profile: %w", err)
			}
		}

		start := time.Now()
		n, err := sr.runFor(ctx, opts.duration)
		elapsed := time.Since(start)

		if p != nil {
			if _, serr := p.Stop(); serr != nil && err == nil {
				err = serr
			}
		}

		if err != nil {
			return 0, err
		}

		return float64(elapsed.Microseconds()) / 1000 / float64(n), sr.verify(ctx)
	}

	configs := []struct {
		name    string
		opts    []qngg.Option
		sample  bool
		perIter float64
	}{
		{name: "plain"},
		{name: "WithProfiling", opts: []qngg.Option{qngg.WithProfiling()}},
		{name: "sampling", opts: []qngg.Option{qngg.WithProfiling()}, sample: true},
	}

	for i := range configs {
		c := &configs[i]

		sr, err := newSuiteRuntime(ctx, s, c.opts...)
		if err != nil {
			return err
		}

		c.perIter, err = timeRuns(sr, c.sample)
		sr.close()

		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
	}

	base := configs[0].perIter
	fmt.Fprintf(os.Stdout,
		"%-12s plain %.2f ms/iter | WithProfiling %.2f ms (%+.1f%%) | sampling every %v %.2f ms (%+.1f%%)\n",
		s.Name, base,
		configs[1].perIter, 100*(configs[1].perIter/base-1),
		opts.interval, configs[2].perIter, 100*(configs[2].perIter/base-1))

	return nil
}
