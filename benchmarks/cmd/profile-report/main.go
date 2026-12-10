// Command profile-report profiles benchmark workloads running under AOT and
// writes one Markdown report, report.md, with the raw artifacts next to it.
// Run it through scripts/profile-report.sh; docs/profiling.md tells how to
// read the report.
//
//	profile-report [flags] [workload-regexp]
//
// For every workload of the set (-set, default the Octane 2.0 suites) whose
// name matches the regexp, it runs, each in a fresh process:
//
//   - a guest profile: Wasmtime's guest profiler samples the runtime's wasm
//     call stack (qngg.WithProfiling);
//   - native sampling: the workload runs in a loop on a runtime writing a
//     perf map (qngg.WithPerfMap) while macOS's sample or Linux's perf
//     records the process; the samples are resolved with the perf map, the
//     runtime's modules and qjs.symbols, and categorized like guest profiles;
//   - an overhead measurement of profiling support.
//
// Native sampling needs sample (macOS) or perf (Linux); profile-report fails
// up front if it is missing, unless -no-native skips it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ironpark/qngg/benchmarks/internal/workload"
)

type config struct {
	set        string
	filter     string
	outDir     string
	symbols    string
	top        int
	sampler    string
	noGuest    bool
	noNative   bool
	noOverhead bool

	warmup    time.Duration
	warmupMax time.Duration
	interval  time.Duration
	guestDur  time.Duration
	nativeDur time.Duration
	overDur   time.Duration

	// child runs one phase for one workload; set by the parent process.
	child string
	name  string
}

func (c *config) run(d time.Duration) workload.RunConfig {
	return workload.RunConfig{Warmup: c.warmup, WarmupMax: c.warmupMax, Duration: d, Interval: c.interval}
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("profile-report: ")

	var cfg config

	flag.StringVar(&cfg.set, "set", "octane", "workload set: "+strings.Join(workload.SetNames(), ", "))
	flag.StringVar(&cfg.outDir, "out", "", "output directory (default profile-reports/<date>-<time>)")
	flag.StringVar(&cfg.symbols, "symbols", "",
		"qjs.symbols file (default: internal/qjswasm/qjs.symbols of the enclosing qngg checkout)")
	flag.IntVar(&cfg.top, "top", 15, "number of functions per table")
	flag.StringVar(&cfg.sampler, "sampler", "auto", "native sampler: auto, sample (macOS) or perf (Linux)")
	flag.BoolVar(&cfg.noGuest, "no-guest", false, "skip guest profiles")
	flag.BoolVar(&cfg.noNative, "no-native", false, "skip native sampling")
	flag.BoolVar(&cfg.noOverhead, "no-overhead", false, "skip overhead measurements")
	flag.DurationVar(&cfg.warmup, "warmup", 2*time.Second, "minimum warm-up time")
	flag.DurationVar(&cfg.warmupMax, "warmup-max", 30*time.Second, "maximum warm-up time")
	flag.DurationVar(&cfg.interval, "interval", time.Millisecond, "guest profiler sampling interval")
	flag.DurationVar(&cfg.guestDur, "guest-duration", 5*time.Second, "how long to take each guest profile")
	flag.DurationVar(&cfg.nativeDur, "native-duration", 5*time.Second, "how long to sample each workload natively")
	flag.DurationVar(&cfg.overDur, "overhead-duration", 3*time.Second, "how long to time each overhead configuration")
	flag.StringVar(&cfg.child, "child", "", "internal: run one phase (guest, native, overhead) for -name")
	flag.StringVar(&cfg.name, "name", "", "internal: workload name for -child")

	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: profile-report [flags] [workload-regexp]\n\n")
		flag.PrintDefaults()
	}

	flag.Parse()

	if flag.NArg() > 1 {
		flag.Usage()
		os.Exit(2)
	}

	cfg.filter = flag.Arg(0)

	ctx := context.Background()

	if cfg.child != "" {
		if err := runChild(ctx, &cfg); err != nil {
			log.Fatalf("%s %s: %v", cfg.child, cfg.name, err)
		}

		return
	}

	if err := runParent(ctx, &cfg); err != nil {
		log.Fatal(err)
	}
}

func runParent(ctx context.Context, cfg *config) error {
	re, err := regexp.Compile(cfg.filter)
	if err != nil {
		return fmt.Errorf("workload regexp: %w", err)
	}

	workloads, err := workload.Select(cfg.set, re)
	if err != nil {
		return fmt.Errorf("select workloads: %w", err)
	}

	var smp sampler

	if !cfg.noNative {
		if smp, err = findSampler(cfg.sampler); err != nil {
			return fmt.Errorf("%w\n(pass -no-native to skip native sampling)", err)
		}
	}

	if cfg.symbols, err = workload.FindSymbols(cfg.symbols); err != nil {
		return fmt.Errorf("symbols: %w", err)
	}

	if cfg.symbols == "" {
		log.Print("warning: qjs.symbols not found: qjs functions stay unsymbolized (see -symbols)")
	}

	if cfg.outDir == "" {
		cfg.outDir = filepath.Join("profile-reports", time.Now().Format("20060102-150405"))
	}

	if cfg.outDir, err = filepath.Abs(cfg.outDir); err != nil {
		return fmt.Errorf("output directory: %w", err)
	}

	if err := os.MkdirAll(cfg.outDir, 0o750); err != nil {
		return fmt.Errorf("output directory: %w", err)
	}

	rep := &report{cfg: cfg, started: time.Now(), machine: machineInfo(), args: os.Args[1:]}
	if smp != nil {
		rep.sampler = smp.name()
	}

	rep.loadStart = loadAverage()

	for _, w := range workloads {
		rep.suites = append(rep.suites, runWorkload(ctx, cfg, smp, w))
	}

	rep.loadEnd = loadAverage()
	rep.finished = time.Now()

	path := filepath.Join(cfg.outDir, "report.md")
	if err := os.WriteFile(path, []byte(rep.markdown()), 0o600); err != nil {
		return fmt.Errorf("write report: %w", err)
	}

	fmt.Fprintln(os.Stdout, path)

	var failed []string

	for _, s := range rep.suites {
		if len(s.Errors) > 0 {
			failed = append(failed, s.Name)
		}
	}

	if len(failed) > 0 {
		return fmt.Errorf("phases failed for %s; see %s", strings.Join(failed, ", "), path)
	}

	return nil
}

// runWorkload runs the phases of w, each in a child process.
func runWorkload(ctx context.Context, cfg *config, smp sampler, w workload.Workload) *suiteResult {
	res := &suiteResult{Name: w.Name}
	fail := func(phase string, err error) {
		log.Printf("%s: %s: %v", w.Name, phase, err)
		res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", phase, err))
	}

	if !cfg.noGuest {
		log.Printf("%s: guest profile", w.Name)

		if err := runChildProcess(ctx, cfg, "guest", w.Name); err != nil {
			fail("guest profile", err)
		} else if res.Guest, err = readGuest(cfg.outDir, w.Name); err != nil {
			fail("guest profile", err)
		}
	}

	if smp != nil {
		log.Printf("%s: native sampling with %s", w.Name, smp.name())

		var err error
		if res.Native, err = runNative(ctx, cfg, smp, w.Name); err != nil {
			fail("native sampling", err)
		}
	}

	if !cfg.noOverhead {
		log.Printf("%s: overhead", w.Name)

		if err := runChildProcess(ctx, cfg, "overhead", w.Name); err != nil {
			fail("overhead", err)
		} else if res.Overhead, err = readOverhead(cfg.outDir, w.Name); err != nil {
			fail("overhead", err)
		}
	}

	return res
}

// errNoSampler tells that no native sampler is available.
var errNoSampler = errors.New("no native sampler")
