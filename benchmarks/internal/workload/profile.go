package workload

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/profile"
)

// RunConfig configures how long workloads run.
type RunConfig struct {
	Warmup    time.Duration // minimum warm-up time
	WarmupMax time.Duration // maximum warm-up time
	Duration  time.Duration // measured time
	Interval  time.Duration // guest profiler sampling interval
}

// GuestResult is a guest profile of a workload (qngg.Runtime.StartProfile).
type GuestResult struct {
	Warm      int     // warm-up iterations
	Iters     int     // profiled iterations
	MsPerIter float64 // while profiling
	Samples   int
	Uncovered int // modules the profile does not cover
	Stats     string
	Modules   []qngg.ProfileModule
	Report    *profile.Report
	// Profile is the profile in the Firefox Profiler format, symbolized.
	Profile []byte `json:"-"`
}

// Guest warms w up on a runtime created with qngg.WithProfiling, profiles it
// for cfg.Duration, and verifies its results.
func Guest(ctx context.Context, w Workload, cfg RunConfig, popts profile.Options) (*GuestResult, error) {
	s, err := w.Start(ctx, qngg.WithProfiling())
	if err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	defer s.Close()

	res := &GuestResult{}

	if res.Warm, err = WarmUp(ctx, s, cfg.Warmup, cfg.WarmupMax); err != nil {
		return nil, fmt.Errorf("warm-up: %w", err)
	}

	p, err := s.Runtime().StartProfile(cfg.Interval)
	if err != nil {
		return nil, fmt.Errorf("start profile: %w", err)
	}

	iters, elapsed, runErr := RunFor(ctx, s, cfg.Duration)

	data, err := p.Stop()
	if err != nil {
		return nil, fmt.Errorf("stop profile: %w", err)
	}

	if runErr != nil {
		return nil, runErr
	}

	if err := s.Verify(ctx); err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}

	res.Iters, res.MsPerIter = iters, MsPerIter(iters, elapsed)
	res.Samples, res.Uncovered, res.Stats = p.Samples(), p.Uncovered(), s.Stats()
	res.Modules = p.Modules()

	if res.Report, err = profile.Analyze(data, res.Modules, popts); err != nil {
		return nil, fmt.Errorf("analyze: %w", err)
	}

	if res.Profile, err = profile.Symbolize(data, res.Modules, popts); err != nil {
		return nil, fmt.Errorf("symbolize: %w", err)
	}

	return res, nil
}

// Overhead configurations, in the order Overhead measures them.
const (
	OverheadPlain     = "plain"
	OverheadPerfMap   = "WithPerfMap"
	OverheadProfiling = "WithProfiling"
	OverheadSampling  = "sampling"
)

// OverheadResult is the time per iteration of a workload by configuration.
type OverheadResult struct {
	Configs   []string
	MsPerIter map[string]float64
}

// Overhead times iterations of w on a plain runtime, on one writing a perf
// map, on one with profiling support, and on that one while sampling, each
// warmed up first.
func Overhead(ctx context.Context, w Workload, cfg RunConfig) (*OverheadResult, error) {
	configs := []struct {
		name   string
		opts   []qngg.Option
		sample bool
	}{
		{name: OverheadPlain},
		{name: OverheadPerfMap, opts: []qngg.Option{qngg.WithPerfMap()}},
		{name: OverheadProfiling, opts: []qngg.Option{qngg.WithProfiling()}},
		{name: OverheadSampling, opts: []qngg.Option{qngg.WithProfiling()}, sample: true},
	}

	res := &OverheadResult{MsPerIter: map[string]float64{}}

	for _, c := range configs {
		ms, err := timeIterations(ctx, w, cfg, c.opts, c.sample)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}

		res.Configs = append(res.Configs, c.name)
		res.MsPerIter[c.name] = ms
	}

	return res, nil
}

func timeIterations(ctx context.Context, w Workload, cfg RunConfig, opts []qngg.Option, sample bool) (float64, error) {
	s, err := w.Start(ctx, opts...)
	if err != nil {
		return 0, fmt.Errorf("start: %w", err)
	}
	defer s.Close()

	if _, err := WarmUp(ctx, s, cfg.Warmup, cfg.WarmupMax); err != nil {
		return 0, fmt.Errorf("warm-up: %w", err)
	}

	var p *qngg.Profile

	if sample {
		if p, err = s.Runtime().StartProfile(cfg.Interval); err != nil {
			return 0, fmt.Errorf("start profile: %w", err)
		}
	}

	n, elapsed, err := RunFor(ctx, s, cfg.Duration)

	if p != nil {
		if _, serr := p.Stop(); serr != nil && err == nil {
			err = fmt.Errorf("stop profile: %w", serr)
		}
	}

	if err != nil {
		return 0, err
	}

	if err := s.Verify(ctx); err != nil {
		return 0, fmt.Errorf("verify: %w", err)
	}

	return MsPerIter(n, elapsed), nil
}

// FindSymbols returns path, or if it is empty the qjs.symbols of the qngg
// checkout enclosing the working directory (internal/qjswasm/qjs.symbols in
// it or a parent), or "" if there is none.
func FindSymbols(path string) (string, error) {
	if path != "" {
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("qjs symbols: %w", err)
		}

		abs, err := filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("qjs symbols: %w", err)
		}

		return abs, nil
	}

	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("find qjs.symbols: %w", err)
	}

	for {
		p := filepath.Join(dir, "internal", "qjswasm", "qjs.symbols")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("find qjs.symbols: %w", err)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}

		dir = parent
	}
}

// LoadOptions returns profile options with the qjs symbols at path, which
// may be "" for none.
func LoadOptions(path string) (profile.Options, error) {
	if path == "" {
		return profile.Options{}, nil
	}

	syms, err := profile.LoadSymbols(path)
	if err != nil {
		return profile.Options{}, fmt.Errorf("load qjs symbols: %w", err)
	}

	return profile.Options{QJSSymbols: syms}, nil
}
