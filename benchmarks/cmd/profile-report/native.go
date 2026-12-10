package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ironpark/qngg/benchmarks/internal/workload"
	"github.com/ironpark/qngg/profile"
)

const (
	osDarwin      = "darwin"
	osLinux       = "linux"
	samplerSample = "sample"
	samplerPerf   = "perf"
)

// sampler records the native call stacks of a process.
type sampler interface {
	name() string
	// record samples process pid for d and writes its raw output to files
	// named base plus an extension, returning the path of the output parse
	// reads.
	record(ctx context.Context, pid int, d time.Duration, base string) (string, error)
	parse(r io.Reader) ([]profile.NativeStack, error)
}

// findSampler returns the sampler called name ("auto" for the platform's),
// failing if it is not installed.
func findSampler(name string) (sampler, error) {
	if name == "auto" {
		switch runtime.GOOS {
		case osDarwin:
			name = samplerSample
		case osLinux:
			name = samplerPerf
		default:
			return nil, fmt.Errorf("%w on %s: native sampling supports macOS (sample) and Linux (perf)",
				errNoSampler, runtime.GOOS)
		}
	}

	var s sampler

	switch name {
	case samplerSample:
		s = macSampler{}
	case samplerPerf:
		s = perfSampler{}
	default:
		return nil, fmt.Errorf("unknown sampler %q (want auto, sample or perf)", name)
	}

	if _, err := exec.LookPath(s.name()); err != nil {
		hint := ""
		if s.name() == samplerPerf {
			hint = " (install linux-tools / linux-perf, and allow it with sysctl kernel.perf_event_paranoid=1)"
		}

		return nil, fmt.Errorf("%w: %s not found in PATH%s", errNoSampler, s.name(), hint)
	}

	return s, nil
}

// macSampler is macOS's sample command, sampling every millisecond.
type macSampler struct{}

func (macSampler) name() string { return samplerSample }

func (macSampler) record(ctx context.Context, pid int, d time.Duration, base string) (string, error) {
	out := base + ".sample.txt"
	secs := strconv.Itoa(int(math.Ceil(d.Seconds())))

	//nolint:gosec // the output file is ours
	cmd := exec.CommandContext(ctx, samplerSample, strconv.Itoa(pid), secs, "1", "-mayDie", "-file", out)
	if msg, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("sample: %w: %s", err, strings.TrimSpace(string(msg)))
	}

	return out, nil
}

func (macSampler) parse(r io.Reader) ([]profile.NativeStack, error) {
	stacks, err := profile.ParseMacSample(r)
	if err != nil {
		return nil, fmt.Errorf("sample output: %w", err)
	}

	return stacks, nil
}

// perfSampler is Linux's perf, recording call graphs at about 1 kHz.
type perfSampler struct{}

func (perfSampler) name() string { return samplerPerf }

func (perfSampler) record(ctx context.Context, pid int, d time.Duration, base string) (string, error) {
	data := base + ".perf.data"
	secs := strconv.FormatFloat(d.Seconds(), 'f', 3, 64)

	//nolint:gosec // the output file is ours
	rec := exec.CommandContext(ctx, samplerPerf, "record", "-g", "-F", "1000", "-p", strconv.Itoa(pid),
		"-o", data, "--", "sleep", secs)
	if msg, err := rec.CombinedOutput(); err != nil {
		return "", fmt.Errorf("perf record: %w: %s", err, strings.TrimSpace(string(msg)))
	}

	out := base + ".perf.txt"

	f, err := os.Create(out)
	if err != nil {
		return "", fmt.Errorf("perf script output: %w", err)
	}
	defer f.Close()

	script := exec.CommandContext(ctx, samplerPerf, "script", "-i", data)
	script.Stdout = f

	var stderr strings.Builder

	script.Stderr = &stderr

	if err := script.Run(); err != nil {
		return "", fmt.Errorf("perf script: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}

func (perfSampler) parse(r io.Reader) ([]profile.NativeStack, error) {
	stacks, err := profile.ParsePerfScript(r)
	if err != nil {
		return nil, fmt.Errorf("perf script output: %w", err)
	}

	return stacks, nil
}

// nativeResult is the native sampling of a workload.
type nativeResult struct {
	Sampler string
	Run     nativeRun
	Report  *profile.NativeReport
	// Segments is the number of modules in the perf map; Unbound of them
	// are not modules of the runtime's store (compiled, not instantiated).
	Segments int
	Unbound  int
}

// runNative samples name natively and analyzes the samples.
func runNative(ctx context.Context, cfg *config, smp sampler, name string) (*nativeResult, error) {
	cmd, err := startNativeChild(ctx, cfg, name)
	if err != nil {
		return nil, err
	}

	pid := cmd.Process.Pid
	tmpMap := fmt.Sprintf("/tmp/perf-%d.map", pid)

	defer os.Remove(tmpMap)

	base := artifact(cfg.outDir, name, "")
	out, recErr := smp.record(ctx, pid, cfg.nativeDur, base)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		return nil, fmt.Errorf("stop child: %w", err)
	}

	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("child process: %w", err)
	}

	if recErr != nil {
		return nil, recErr
	}

	mapData, err := os.ReadFile(tmpMap)
	if err != nil {
		return nil, fmt.Errorf("perf map: %w", err)
	}

	if err := os.WriteFile(base+extPerfMap, mapData, 0o600); err != nil { //nolint:gosec // -out names the directory
		return nil, fmt.Errorf("copy perf map: %w", err)
	}

	res := &nativeResult{Sampler: smp.name()}
	if err := readJSON(base+extNativeRun, &res.Run); err != nil {
		return nil, err
	}

	pm, err := profile.ParsePerfMap(strings.NewReader(string(mapData)))
	if err != nil {
		return nil, fmt.Errorf("perf map: %w", err)
	}

	res.Segments = len(pm.Segments)
	res.Unbound = pm.Bind(res.Run.Modules)

	f, err := os.Open(out)
	if err != nil {
		return nil, fmt.Errorf("sampler output: %w", err)
	}
	defer f.Close()

	stacks, err := smp.parse(f)
	if err != nil {
		return nil, err
	}

	popts, err := workload.LoadOptions(cfg.symbols)
	if err != nil {
		return nil, fmt.Errorf("symbols: %w", err)
	}

	res.Report = profile.AnalyzeNative(stacks, pm, res.Run.Modules, popts)

	if res.Report.Samples == 0 {
		return nil, errors.New("no sample has wasm on the stack: the sampler could not walk the JIT frames")
	}

	var sb strings.Builder

	fmt.Fprintf(&sb, "%s native samples (%s): %d iterations at %.2f ms/iter while sampling; "+
		"perf map: %d modules, %d not in the store\nstats %s\n\n",
		name, smp.name(), res.Run.Iters, res.Run.MsPerIter, res.Segments, res.Unbound, res.Run.Stats)

	if err := res.Report.WriteText(&sb, cfg.top); err != nil {
		return nil, fmt.Errorf("write native report: %w", err)
	}

	if err := os.WriteFile(base+extNativeText, []byte(sb.String()), 0o600); err != nil {
		return nil, fmt.Errorf("write native report: %w", err)
	}

	if err := writeJSON(base+extNativeSummary, res.Report); err != nil {
		return nil, err
	}

	return res, nil
}
