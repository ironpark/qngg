package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/benchmarks/internal/workload"
)

// Artifacts of a workload in the output directory, by suffix.
const (
	extGuestProfile  = ".guest.json"     // Firefox Profiler format, symbolized
	extGuestText     = ".guest.txt"      // text tables
	extGuestSummary  = ".guest-run.json" // guestSummary
	extNativeRun     = ".native-run.json"
	extNativeText    = ".native.txt"
	extNativeSummary = ".native.json" // profile.NativeReport
	extPerfMap       = ".perf.map"
	extOverhead      = ".overhead.json"
	readyLine        = "ready"
)

func artifact(dir, name, ext string) string { return filepath.Join(dir, name+ext) }

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", filepath.Base(path), err)
	}

	if err := os.WriteFile(path, data, 0o600); err != nil { //nolint:gosec // -out names the directory
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}

	return nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}

	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("decode %s: %w", filepath.Base(path), err)
	}

	return nil
}

// childArgs returns the arguments running phase for name in a child process.
func childArgs(cfg *config, phase, name string) []string {
	return []string{
		"-child", phase, "-name", name, "-set", cfg.set, "-out", cfg.outDir, "-symbols", cfg.symbols,
		"-top", strconv.Itoa(cfg.top),
		"-warmup", cfg.warmup.String(), "-warmup-max", cfg.warmupMax.String(), "-interval", cfg.interval.String(),
		"-guest-duration", cfg.guestDur.String(), "-native-duration", cfg.nativeDur.String(),
		"-overhead-duration", cfg.overDur.String(),
	}
}

func childCommand(ctx context.Context, cfg *config, phase, name string) (*exec.Cmd, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find executable: %w", err)
	}

	cmd := exec.CommandContext(ctx, self, childArgs(cfg, phase, name)...)
	cmd.Stderr = os.Stderr

	return cmd, nil
}

// runChildProcess runs phase for name in a child process and waits for it.
func runChildProcess(ctx context.Context, cfg *config, phase, name string) error {
	cmd, err := childCommand(ctx, cfg, phase, name)
	if err != nil {
		return err
	}

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("child process: %w", err)
	}

	return nil
}

// runChild runs the phase the parent asked for.
func runChild(ctx context.Context, cfg *config) error {
	w, err := workload.Find(cfg.set, cfg.name)
	if err != nil {
		return fmt.Errorf("find workload: %w", err)
	}

	switch cfg.child {
	case "guest":
		return childGuest(ctx, cfg, w)
	case "native":
		return childNative(ctx, cfg, w)
	case "overhead":
		res, err := workload.Overhead(ctx, w, cfg.run(cfg.overDur))
		if err != nil {
			return fmt.Errorf("overhead: %w", err)
		}

		return writeJSON(artifact(cfg.outDir, w.Name, extOverhead), res)
	default:
		return fmt.Errorf("unknown phase %q", cfg.child)
	}
}

// guestSummary is a guest profile without the profile itself.
type guestSummary = workload.GuestResult

func childGuest(ctx context.Context, cfg *config, w workload.Workload) error {
	popts, err := workload.LoadOptions(cfg.symbols)
	if err != nil {
		return fmt.Errorf("symbols: %w", err)
	}

	res, err := workload.Guest(ctx, w, cfg.run(cfg.guestDur), popts)
	if err != nil {
		return fmt.Errorf("guest profile: %w", err)
	}

	if err := os.WriteFile(artifact(cfg.outDir, w.Name, extGuestProfile), res.Profile, 0o600); err != nil {
		return fmt.Errorf("write guest profile: %w", err)
	}

	var sb strings.Builder

	fmt.Fprintf(&sb, "%s guest profile: warm-up %d iterations; %d iterations profiled (%.2f ms/iter); "+
		"%d samples; %d modules covered, %d not covered\nstats %s\n\n",
		w.Name, res.Warm, res.Iters, res.MsPerIter, res.Samples, len(res.Modules), res.Uncovered, res.Stats)

	if err := res.Report.WriteText(&sb, cfg.top); err != nil {
		return fmt.Errorf("write guest report: %w", err)
	}

	if err := os.WriteFile(artifact(cfg.outDir, w.Name, extGuestText), []byte(sb.String()), 0o600); err != nil {
		return fmt.Errorf("write guest report: %w", err)
	}

	return writeJSON(artifact(cfg.outDir, w.Name, extGuestSummary), res)
}

func readGuest(dir, name string) (*guestSummary, error) {
	var g guestSummary
	if err := readJSON(artifact(dir, name, extGuestSummary), &g); err != nil {
		return nil, err
	}

	return &g, nil
}

func readOverhead(dir, name string) (*workload.OverheadResult, error) {
	var o workload.OverheadResult
	if err := readJSON(artifact(dir, name, extOverhead), &o); err != nil {
		return nil, err
	}

	return &o, nil
}

// nativeRun is what the native child reports about its run.
type nativeRun struct {
	Warm      int
	Iters     int
	MsPerIter float64
	Stats     string
	Modules   []qngg.ProfileModule
}

// childNative warms w up on a runtime writing a perf map, prints readyLine,
// and runs w until it gets SIGTERM (or for long past the sampling time, in
// case the parent died); then it verifies the results and writes nativeRun,
// with the modules of the runtime's store. Waiting for a signal, unlike
// reading stdin, keeps a thread from showing up busy in the samples.
func childNative(ctx context.Context, cfg *config, w workload.Workload) error {
	s, err := w.Start(ctx, qngg.WithPerfMap())
	if err != nil {
		return fmt.Errorf("start: %w", err)
	}
	defer s.Close()

	warm, err := workload.WarmUp(ctx, s, cfg.warmup, cfg.warmupMax)
	if err != nil {
		return fmt.Errorf("warm-up: %w", err)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)

	stop := make(chan struct{})

	go func() {
		select {
		case <-sig:
		case <-time.After(4*cfg.nativeDur + 2*time.Minute):
		}

		close(stop)
	}()

	if _, err := fmt.Fprintln(os.Stdout, readyLine); err != nil {
		return fmt.Errorf("signal ready: %w", err)
	}

	n, elapsed, err := workload.RunUntil(ctx, s, stop)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}

	if err := s.Verify(ctx); err != nil {
		return fmt.Errorf("verify: %w", err)
	}

	return writeJSON(artifact(cfg.outDir, w.Name, extNativeRun), nativeRun{
		Warm: warm, Iters: n, MsPerIter: workload.MsPerIter(n, elapsed), Stats: s.Stats(),
		Modules: s.Runtime().ProfileModules(),
	})
}

// startNativeChild starts the native child for name and waits until it is
// warm. SIGTERM stops it.
func startNativeChild(ctx context.Context, cfg *config, name string) (*exec.Cmd, error) {
	cmd, err := childCommand(ctx, cfg, "native", name)
	if err != nil {
		return nil, err
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("child stdout: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start child: %w", err)
	}

	ready := make(chan error, 1)

	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if sc.Text() == readyLine {
				ready <- nil

				_, _ = io.Copy(io.Discard, stdout)

				return
			}
		}

		ready <- errors.New("child exited before warming up")
	}()

	select {
	case err = <-ready:
	case <-time.After(cfg.warmupMax + 2*time.Minute):
		err = errors.New("child did not warm up in time")
	}

	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		return nil, err
	}

	return cmd, nil
}
