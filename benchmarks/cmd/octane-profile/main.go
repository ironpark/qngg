// Command octane-profile profiles the Octane 2.0 suites running under AOT
// (aot.EvalBaseline) with qngg's guest profiler. For a full report, with
// native samples and overhead, use scripts/profile-report.sh instead.
//
// For every selected suite it warms the suite up until its AOT code settles,
// profiles it for a while, checks the suite's results with tearDown, writes
// <suite>.json (open it at https://profiler.firefox.com) and <suite>.txt to
// the output directory, and prints the category breakdown and the top
// functions.
//
//	go run ./cmd/octane-profile -suite 'Richards|DeltaBlue' -duration 5s
//
// With -overhead it instead times the suites on a plain runtime, with
// WithPerfMap, with WithProfiling, and while sampling.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ironpark/qngg/benchmarks/internal/workload"
	"github.com/ironpark/qngg/profile"
)

func main() {
	var (
		cfg      workload.RunConfig
		filter   = flag.String("suite", "", "regexp selecting the suites to run (default all)")
		overhead = flag.Bool("overhead", false, "time the suites with and without profiling instead of profiling them")
		outDir   = flag.String("out", "octane-profiles", "output directory")
		top      = flag.Int("top", 15, "number of functions to print")
		symbols  = flag.String("symbols", "",
			"qjs.symbols file (default: internal/qjswasm/qjs.symbols of the enclosing qngg checkout)")
	)

	flag.DurationVar(&cfg.Interval, "interval", time.Millisecond, "sampling interval")
	flag.DurationVar(&cfg.Duration, "duration", 5*time.Second, "how long to profile each suite")
	flag.DurationVar(&cfg.Warmup, "warmup", 2*time.Second, "minimum warm-up time")
	flag.DurationVar(&cfg.WarmupMax, "warmup-max", 30*time.Second, "maximum warm-up time")
	flag.Parse()

	re, err := regexp.Compile(*filter)
	if err != nil {
		log.Fatalf("-suite: %v", err)
	}

	suites, err := workload.Select("octane", re)
	if err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()

	if *overhead {
		for _, s := range suites {
			res, err := workload.Overhead(ctx, s, cfg)
			if err != nil {
				log.Fatalf("%s: %v", s.Name, err)
			}

			printOverhead(s.Name, cfg.Interval, res)
		}

		return
	}

	path, err := workload.FindSymbols(*symbols)
	if err != nil {
		log.Fatal(err)
	}

	if path == "" {
		log.Print("qjs.symbols not found: qjs functions stay unsymbolized")
	}

	popts, err := workload.LoadOptions(path)
	if err != nil {
		log.Fatal(err)
	}

	if err := os.MkdirAll(*outDir, 0o750); err != nil {
		log.Fatal(err)
	}

	for _, s := range suites {
		if err := profileSuite(ctx, s, cfg, popts, *outDir, *top); err != nil {
			log.Fatalf("%s: %v", s.Name, err)
		}
	}
}

func profileSuite(
	ctx context.Context, s workload.Workload, cfg workload.RunConfig, popts profile.Options, outDir string, top int,
) error {
	res, err := workload.Guest(ctx, s, cfg, popts)
	if err != nil {
		return fmt.Errorf("guest profile: %w", err)
	}

	base := filepath.Join(outDir, s.Name)
	if err := os.WriteFile(base+".json", res.Profile, 0o600); err != nil {
		return fmt.Errorf("write profile: %w", err)
	}

	f, err := os.Create(base + ".txt")
	if err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	defer f.Close()

	header := fmt.Sprintf("== %s: warm-up %d iterations; profiled %d iterations (%.2f ms/iter); "+
		"%d modules covered, %d not covered; stats %s\n",
		s.Name, res.Warm, res.Iters, res.MsPerIter, len(res.Modules), res.Uncovered, res.Stats)

	for _, w := range []io.Writer{os.Stdout, f} {
		if _, err := fmt.Fprint(w, header); err != nil {
			return fmt.Errorf("write report: %w", err)
		}

		if err := res.Report.WriteText(w, top); err != nil {
			return fmt.Errorf("write report: %w", err)
		}

		if _, err := fmt.Fprintln(w); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}

	return nil
}

func printOverhead(name string, interval time.Duration, res *workload.OverheadResult) {
	base := res.MsPerIter[workload.OverheadPlain]

	var line strings.Builder

	fmt.Fprintf(&line, "%-12s %s %.2f ms/iter", name, workload.OverheadPlain, base)

	for _, c := range res.Configs[1:] {
		label := c
		if c == workload.OverheadSampling {
			label = fmt.Sprintf("sampling every %v", interval)
		}

		ms := res.MsPerIter[c]
		fmt.Fprintf(&line, " | %s %.2f ms (%+.1f%%)", label, ms, 100*(ms/base-1))
	}

	fmt.Fprintln(os.Stdout, line.String())
}
