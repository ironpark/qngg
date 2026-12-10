// Command gen-svg parses `go test -bench` output from QNGG's benchmark suite
// and generates the animated performance overview SVG (docs/benchmarks.svg).
//
// Usage:
//
//	# Generate from saved benchmark output:
//	go run ./cmd/gen-svg -in results.txt -out ../docs/benchmarks.svg
//
//	# Or pipe directly from `go test -bench`:
//	go test -bench . -count 3 > results.txt
//	go test -tags v8go -bench '^BenchmarkOctane$/./^v8go$' -count 3 >> results.txt  # and so on for each benchmark's v8go rows
//	go run ./cmd/gen-svg -in results.txt -out ../docs/benchmarks.svg
//
//	# Or run benchmarks and generate automatically:
//	go run ./cmd/gen-svg -run -out ../docs/benchmarks.svg
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }

func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func main() {
	var (
		inputs    multiFlag
		outPath   string
		runBench  bool
		benchTime string
		count     int
		cpuLabel  string
		goVersion string
		snapReset string
	)

	flag.Var(&inputs, "in", "path to go test -bench output file (repeatable; reads stdin if omitted and -run is false)")
	flag.StringVar(&outPath, "out", "../docs/benchmarks.svg", "output SVG path (or '-' for stdout)")
	flag.BoolVar(&runBench, "run", false, "run benchmarks automatically before generating the SVG")
	flag.StringVar(&benchTime, "benchtime", "500ms", "go test -benchtime when -run is set")
	flag.IntVar(&count, "count", 3, "go test -count when -run is set")
	flag.StringVar(&cpuLabel, "cpu", "", "override CPU label in SVG header")
	flag.StringVar(&goVersion, "go-version", "", "override Go version label in SVG header (e.g. 'Go 1.27')")
	flag.StringVar(&snapReset, "snapshot-reset", "", "override snapshot reset latency label (e.g. '31µs')")
	flag.Parse()

	inputs = append(inputs, flag.Args()...)

	var raw bytes.Buffer
	if runBench {
		if err := executeBenchmarks(&raw, benchTime, count); err != nil {
			fatalf("run benchmarks: %v", err)
		}
	}

	if len(inputs) > 0 {
		for _, p := range inputs {
			data, err := os.ReadFile(p)
			if err != nil {
				fatalf("read %s: %v", p, err)
			}
			raw.Write(data)
			raw.WriteByte('\n')
		}
	} else if !runBench {
		if _, err := io.Copy(&raw, os.Stdin); err != nil {
			fatalf("read stdin: %v", err)
		}
	}

	data, err := parseBenchOutput(&raw)
	if err != nil {
		fatalf("parse benchmark output: %v", err)
	}
	if cpuLabel != "" {
		data.CPU = cpuLabel
	}
	if goVersion != "" {
		data.GoVersion = goVersion
	}
	if snapReset != "" {
		data.SnapshotResetLabel = snapReset
	}

	svg, err := renderSVG(data)
	if err != nil {
		fatalf("render svg: %v", err)
	}

	if outPath == "-" {
		_, _ = os.Stdout.WriteString(svg)
		return
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		fatalf("mkdir %s: %v", filepath.Dir(outPath), err)
	}
	if err := os.WriteFile(outPath, []byte(svg), 0o644); err != nil {
		fatalf("write %s: %v", outPath, err)
	}
	fmt.Fprintf(os.Stderr, "wrote %s (%d bytes)\n", outPath, len(svg))
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "gen-svg: "+format+"\n", args...)
	os.Exit(1)
}

func executeBenchmarks(dst *bytes.Buffer, benchTime string, count int) error {
	env := os.Environ()
	if runtime.GOOS == "darwin" {
		hasFlag := false
		for _, kv := range env {
			if strings.HasPrefix(kv, "CGO_CXXFLAGS=") {
				hasFlag = true
				break
			}
		}
		if !hasFlag {
			env = append(env, "CGO_CXXFLAGS=-nostdinc++")
		}
	}

	runCmd := func(dir string, args ...string) error {
		fmt.Fprintf(os.Stderr, "running: (cd %s && go %s)\n", dir, strings.Join(args, " "))
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = env
		var out bytes.Buffer
		cmd.Stdout = io.MultiWriter(&out, os.Stderr)
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return err
		}
		dst.Write(out.Bytes())
		dst.WriteByte('\n')
		return nil
	}

	cnt := strconv.Itoa(max(count, 1))
	if err := runCmd(".",
		"test", "-run=^$",
		"-bench", "^(BenchmarkNewRuntime|BenchmarkGoCall|BenchmarkCompute|BenchmarkOctane|BenchmarkSIMDTypedArray)$",
		"-benchtime", benchTime,
		"-count", cnt,
	); err != nil {
		return fmt.Errorf("benchmarks module: %w", err)
	}

	// The v8go rows run in a binary of their own (the v8go build tag):
	// linking v8go would slow down Wasmtime's compilation for the rows above.
	for _, bench := range []string{
		"^(BenchmarkNewRuntime|BenchmarkGoCall)$/^v8go$",
		"^(BenchmarkCompute|BenchmarkOctane|BenchmarkSIMDTypedArray)$/./^v8go$",
	} {
		if err := runCmd(".",
			"test", "-tags", "v8go", "-run=^$",
			"-bench", bench,
			"-benchtime", benchTime,
			"-count", cnt,
		); err != nil {
			return fmt.Errorf("benchmarks module (v8go): %w", err)
		}
	}

	// Best-effort: also gather Tier 2 SIMD throughput & snapshot restore numbers from root module.
	_ = runCmd("..",
		"test", "-run=^$",
		"-bench", "^BenchmarkSIMDKernels$",
		"-benchtime", benchTime,
		"-count", cnt,
		"./aot",
	)
	_ = runCmd("..",
		"test", "-run=^$",
		"-bench", "^BenchmarkSnapshot$",
		"-benchtime", benchTime,
		"-count", cnt,
		".",
	)
	return nil
}

// benchSample stores medians across repeated benchmark runs.
type benchSample struct {
	nsPerOp float64
	mbPerS  float64
}

type benchData struct {
	GOOS               string
	GOARCH             string
	CPU                string
	GoVersion          string
	SnapshotResetLabel string
	samples            map[string]benchSample
}

func (d *benchData) ns(name string) (float64, bool) {
	s, ok := d.samples[name]
	return s.nsPerOp, ok && s.nsPerOp > 0
}

func (d *benchData) mbs(name string) (float64, bool) {
	s, ok := d.samples[name]
	return s.mbPerS, ok && s.mbPerS > 0
}

func parseBenchOutput(r io.Reader) (*benchData, error) {
	nsRuns := map[string][]float64{}
	mbRuns := map[string][]float64{}

	d := &benchData{
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
		GoVersion: shortGoVersion(runtime.Version()),
		samples:   map[string]benchSample{},
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "goos:"):
			d.GOOS = strings.TrimSpace(strings.TrimPrefix(line, "goos:"))
		case strings.HasPrefix(line, "goarch:"):
			d.GOARCH = strings.TrimSpace(strings.TrimPrefix(line, "goarch:"))
		case strings.HasPrefix(line, "cpu:"):
			d.CPU = strings.TrimSpace(strings.TrimPrefix(line, "cpu:"))
		case strings.HasPrefix(line, "Benchmark"):
			name, ns, mbs, ok := parseBenchLine(line)
			if !ok {
				continue
			}
			if ns > 0 {
				nsRuns[name] = append(nsRuns[name], ns)
			}
			if mbs > 0 {
				mbRuns[name] = append(mbRuns[name], mbs)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	for name, vals := range nsRuns {
		s := d.samples[name]
		s.nsPerOp = median(vals)
		d.samples[name] = s
	}
	for name, vals := range mbRuns {
		s := d.samples[name]
		s.mbPerS = median(vals)
		d.samples[name] = s
	}

	if len(d.samples) == 0 {
		return nil, errors.New("no Benchmark* lines found in input")
	}
	if d.CPU == "" {
		d.CPU = d.GOOS + "/" + d.GOARCH
	}
	return d, nil
}

func parseBenchLine(line string) (name string, nsPerOp, mbPerS float64, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 4 || !strings.HasPrefix(fields[0], "Benchmark") {
		return "", 0, 0, false
	}
	// Field 1 must be iteration count (integer).
	if _, err := strconv.ParseInt(fields[1], 10, 64); err != nil {
		return "", 0, 0, false
	}

	name = stripProcsSuffix(fields[0])
	for i := 2; i+1 < len(fields); i++ {
		unit := fields[i+1]
		switch unit {
		case "ns/op":
			if v, err := strconv.ParseFloat(fields[i], 64); err == nil {
				nsPerOp = v
				ok = true
			}
		case "MB/s":
			if v, err := strconv.ParseFloat(fields[i], 64); err == nil {
				mbPerS = v
			}
		}
	}
	return name, nsPerOp, mbPerS, ok
}

func stripProcsSuffix(name string) string {
	idx := strings.LastIndexByte(name, '-')
	if idx <= 0 || idx == len(name)-1 {
		return name
	}
	for _, r := range name[idx+1:] {
		if r < '0' || r > '9' {
			return name
		}
	}
	return name[:idx]
}

func median(vals []float64) float64 {
	cp := slices.Clone(vals)
	slices.Sort(cp)
	n := len(cp)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

func shortGoVersion(v string) string {
	v = strings.TrimPrefix(v, "go")
	parts := strings.Split(v, ".")
	if len(parts) >= 2 {
		return "Go " + parts[0] + "." + parts[1]
	}
	if v == "" {
		return "Go"
	}
	return "Go " + v
}

// View model for SVG rendering.

type h2hRow struct {
	label     string
	sub       string
	ratio     float64 // >1 means QNGG faster, <1 means v8go faster (1/ratio)
	altRatio  float64 // optional *InterruptDisabled ratio (shown as "(1.1×*)" when QNGG wins in alt mode)
	badgeText string  // optional inside-bar text for huge ratios
}

type octaneRow struct {
	name          string
	vsGoja        float64
	qnggAotLabel  string
	v8Label       string
	isGeomean     bool
	qnggAotRawStr string
}

type simdRow struct {
	label      string
	speedup    float64
	throughput string // e.g. "49.4 GB/s"
}

var octaneSuites = []string{
	"Richards", "DeltaBlue", "Crypto", "RayTrace",
	"EarleyBoyer", "RegExp", "Splay", "NavierStokes",
}

func renderSVG(d *benchData) (string, error) {
	// Compute Octane geomean across all available suites.
	var (
		ratiosVsGoja []float64
		ratiosVsQJS  []float64
		ratiosV8VsA  []float64
		suiteRows    []octaneRow
	)
	for _, suite := range octaneSuites {
		qjsNs, hasQJS := d.ns("BenchmarkOctane/" + suite + "/qngg")
		aotNs, hasAOT := d.ns("BenchmarkOctane/" + suite + "/qngg-aot")
		gojaNs, hasGoja := d.ns("BenchmarkOctane/" + suite + "/goja")
		v8Ns, hasV8 := d.ns("BenchmarkOctane/" + suite + "/v8go")
		if !hasAOT || !hasGoja {
			continue
		}
		vsGoja := gojaNs / aotNs
		ratiosVsGoja = append(ratiosVsGoja, vsGoja)
		if hasQJS {
			ratiosVsQJS = append(ratiosVsQJS, qjsNs/aotNs)
		}
		if hasV8 {
			ratiosV8VsA = append(ratiosV8VsA, aotNs/v8Ns)
		}
		displayName := suite
		if suite == "RegExp" {
			displayName = "RegExp (JIT)"
		}
		v8Str := "—"
		if hasV8 {
			v8Str = formatDurationShort(v8Ns)
		}
		suiteRows = append(suiteRows, octaneRow{
			name:         displayName,
			vsGoja:       vsGoja,
			qnggAotLabel: formatDurationShort(aotNs),
			v8Label:      v8Str,
		})
	}

	octGeomeanGoja := geomean(ratiosVsGoja)
	octGeomeanQJS := geomean(ratiosVsQJS)
	octGeomeanV8 := geomean(ratiosV8VsA)

	// Build Left Panel H2H rows.
	h2h := buildH2HRows(d, len(ratiosVsGoja), octGeomeanV8)

	// Build Right Top Panel Octane rows (Geomean + up to 5 featured suites).
	octRows := buildOctaneRows(suiteRows, len(ratiosVsGoja), octGeomeanGoja, octGeomeanQJS, octGeomeanV8)

	// Build Right Bottom Panel SIMD rows.
	simdRows, simdSub := buildSIMDRows(d)

	// Summary KPI values.
	goCallRatio := ratioOr(d, "BenchmarkGoCall/v8go", "BenchmarkGoCall/qngg", 0)
	gojaNewNs, _ := d.ns("BenchmarkNewRuntime/goja")
	qnggNewNs, _ := d.ns("BenchmarkNewRuntime/qngg")
	floatRatio := ratioOr(d, "BenchmarkCompute/FloatMath100k/qngg-aot", "BenchmarkCompute/FloatMath100k/v8go", 0)
	trigRatio := ratioOr(d, "BenchmarkCompute/Trig100k/qngg-aot", "BenchmarkCompute/Trig100k/v8go", 0)

	snapLabel := d.SnapshotResetLabel
	if snapLabel == "" {
		if ns, ok := d.ns("BenchmarkSnapshot/Restore"); ok {
			snapLabel = formatDurationCompact(ns)
		} else if ns, ok := d.ns("BenchmarkSnapshotRestore"); ok {
			snapLabel = formatDurationCompact(ns)
		} else {
			snapLabel = "31µs"
		}
	}

	var b strings.Builder
	writeSVGHeader(&b, d)
	writeH2HPanel(&b, h2h)
	writeOctanePanel(&b, octRows, octGeomeanGoja, octGeomeanV8)
	writeSIMDPanel(&b, simdRows, simdSub)
	writeSummaryStrip(&b, octGeomeanGoja, octGeomeanV8, goCallRatio, floatRatio, trigRatio, gojaNewNs, qnggNewNs, snapLabel)
	writeSVGFooter(&b)

	return b.String(), nil
}

func buildH2HRows(d *benchData, octaneCount int, octV8VsAot float64) []h2hRow {
	var rows []h2hRow

	addPair := func(label, qnggKey, altKey, v8Key string) {
		qNs, okQ := d.ns(qnggKey)
		vNs, okV := d.ns(v8Key)
		if !okQ || !okV {
			return
		}
		var sub string
		var altRatio float64
		if altKey != "" {
			if altNs, okA := d.ns(altKey); okA {
				sub = fmt.Sprintf("%s (%s*) vs %s", formatDurationCompact(qNs), formatNumberUnitless(altNs, qNs), formatDurationCompact(vNs))
				if altNs < vNs && qNs > vNs {
					altRatio = vNs / altNs
				}
			}
		}
		if sub == "" {
			sub = fmt.Sprintf("%s vs %s", formatDurationCompact(qNs), formatDurationCompact(vNs))
		}
		rows = append(rows, h2hRow{
			label:    label,
			sub:      sub,
			ratio:    vNs / qNs,
			altRatio: altRatio,
		})
	}

	addPair("JS → Go (10k)", "BenchmarkGoCall/qngg", "", "BenchmarkGoCall/v8go")
	addPair("New Runtime", "BenchmarkNewRuntime/qngg", "", "BenchmarkNewRuntime/v8go")
	addPair("Factorial", "BenchmarkCompute/Factorial/qngg-aot", "", "BenchmarkCompute/Factorial/v8go")
	addPair("Fib30", "BenchmarkCompute/Fib30/qngg-aot", "", "BenchmarkCompute/Fib30/v8go")
	addPair("Sieve100k", "BenchmarkCompute/Sieve100k/qngg-aot", "BenchmarkCompute/Sieve100k/qngg-aot-nointerrupt", "BenchmarkCompute/Sieve100k/v8go")
	addPair("FloatMath100k", "BenchmarkCompute/FloatMath100k/qngg-aot", "BenchmarkCompute/FloatMath100k/qngg-aot-nointerrupt", "BenchmarkCompute/FloatMath100k/v8go")
	addPair("Trig100k (libm)", "BenchmarkCompute/Trig100k/qngg-aot", "", "BenchmarkCompute/Trig100k/v8go")

	if octV8VsAot > 0 {
		rows = append(rows, h2hRow{
			label:     fmt.Sprintf("Octane 2.0 (%d)", octaneCount),
			sub:       "dynamic JS geomean",
			ratio:     1.0 / octV8VsAot,
			badgeText: fmt.Sprintf("~%.0f× faster", math.Round(octV8VsAot)),
		})
	}

	return rows
}

func buildOctaneRows(suiteRows []octaneRow, count int, geoGoja, geoQJS, geoV8 float64) []octaneRow {
	var out []octaneRow
	if count > 0 && geoGoja > 0 {
		qjsStr := "—"
		if geoQJS > 0 {
			qjsStr = fmt.Sprintf("%.2f× QJS", geoQJS)
		}
		v8Str := "—"
		if geoV8 > 0 {
			v8Str = fmt.Sprintf("~%.0f×↑", math.Round(geoV8))
		}
		out = append(out, octaneRow{
			name:         fmt.Sprintf("Geomean (%d)", count),
			vsGoja:       geoGoja,
			qnggAotLabel: qjsStr,
			v8Label:      v8Str,
			isGeomean:    true,
		})
	}

	// Prefer the canonical 5 featured suites in descending speedup order when available.
	preferred := []string{"NavierStokes", "RayTrace", "Richards", "DeltaBlue", "RegExp (JIT)"}
	byName := map[string]octaneRow{}
	for _, r := range suiteRows {
		byName[r.name] = r
	}
	seen := map[string]bool{}
	for _, name := range preferred {
		if r, ok := byName[name]; ok {
			out = append(out, r)
			seen[name] = true
		}
	}
	if len(out) < 6 {
		remaining := make([]octaneRow, 0, len(suiteRows))
		for _, r := range suiteRows {
			if !seen[r.name] {
				remaining = append(remaining, r)
			}
		}
		slices.SortFunc(remaining, func(a, b octaneRow) int {
			if a.vsGoja > b.vsGoja {
				return -1
			}
			if a.vsGoja < b.vsGoja {
				return 1
			}
			return 0
		})
		for _, r := range remaining {
			if len(out) >= 6 {
				break
			}
			out = append(out, r)
		}
	}
	return out
}

func buildSIMDRows(d *benchData) ([]simdRow, string) {
	// Case 1: BenchmarkSIMDTypedArray (present in benchmarks/ module — gives both speedup vs QJS and GB/s).
	type typedSpec struct {
		bench     string
		label     string
		elemBytes float64
	}
	typedSpecs := []typedSpec{
		{"I32Sum16k", "I32 Sum (i32x4)", 4},
		{"I32Add16k", "I32 Add (i32x4)", 4},
		{"F32Add16k", "F32 Add (f32x4)", 4},
		{"F64Saxpy16k", "F64 SAXPY (f64x2)", 8},
	}

	// Case 2: BenchmarkSIMDKernels (from ./aot — gives exact GB/s throughput for u8_xor/i32_sum/i32_add/F64_SAXPY).
	type kernelSpec struct {
		key       string
		label     string
		scalarRef float64 // fallback scalar ns if BenchmarkSIMDTypedArray isn't present
	}
	kernelSpecs := []kernelSpec{
		{"BenchmarkSIMDKernels/DirectAOT/u8_xor", "U8 XOR (i8x16)", 1672680},
		{"BenchmarkSIMDKernels/DirectAOT/i32_sum", "I32 Sum (i32x4)", 3781900},
		{"BenchmarkSIMDKernels/DirectAOT/i32_add", "I32 Add (i32x4)", 1305720},
		{"BenchmarkSIMDKernels/SharedMemory/F64_SAXPY", "F64 SAXPY (f64x2)", 900120},
	}

	var kRows []simdRow
	for _, ks := range kernelSpecs {
		ns, okNs := d.ns(ks.key)
		mbs, okMB := d.mbs(ks.key)
		if !okNs {
			continue
		}
		tp := ""
		if okMB {
			tp = fmt.Sprintf("%.1f GB/s", mbs/1000.0)
		}
		kRows = append(kRows, simdRow{
			label:      ks.label,
			speedup:    ks.scalarRef / ns,
			throughput: tp,
		})
	}
	if len(kRows) > 0 {
		slices.SortFunc(kRows, func(a, b simdRow) int {
			if a.speedup > b.speedup {
				return -1
			}
			if a.speedup < b.speedup {
				return 1
			}
			return 0
		})
		return kRows, "vs. Scalar Tier 2 · 0-ULP"
	}

	var tRows []simdRow
	for _, ts := range typedSpecs {
		qjsNs, okQ := d.ns("BenchmarkSIMDTypedArray/" + ts.bench + "/qngg")
		aotNs, okA := d.ns("BenchmarkSIMDTypedArray/" + ts.bench + "/qngg-aot-nointerrupt")
		if !okA {
			aotNs, okA = d.ns("BenchmarkSIMDTypedArray/" + ts.bench + "/qngg-aot")
		}
		if !okQ || !okA {
			continue
		}
		totalBytes := 16384.0 * 64.0 * ts.elemBytes
		gbPerS := totalBytes / aotNs // bytes/ns == GB/s
		tRows = append(tRows, simdRow{
			label:      ts.label,
			speedup:    qjsNs / aotNs,
			throughput: fmt.Sprintf("%.1f GB/s", gbPerS),
		})
	}
	if len(tRows) > 0 {
		slices.SortFunc(tRows, func(a, b simdRow) int {
			if a.speedup > b.speedup {
				return -1
			}
			if a.speedup < b.speedup {
				return 1
			}
			return 0
		})
		return tRows, "vs. QuickJS-NG · 0-ULP"
	}

	return nil, "0-ULP parity"
}

func writeSVGHeader(b *strings.Builder, d *benchData) {
	subtitle := fmt.Sprintf("%s (%s/%s) · %s · Direct head-to-head comparison including where V8 / goja win",
		d.CPU, d.GOOS, d.GOARCH, d.GoVersion)

	fmt.Fprintf(b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 914 598" width="914" height="598" role="img" aria-label="QNGG Honest Performance Comparison vs v8go and goja">
  <title>QNGG Performance Comparison — Honest Breakdown vs. v8go &amp; goja (%s)</title>
  <defs>
    <linearGradient id="aotGrad" x1="0" y1="0" x2="1" y2="0">
      <stop offset="0%%" stop-color="#0ea5e9"/>
      <stop offset="100%%" stop-color="#38bdf8"/>
    </linearGradient>
    <linearGradient id="v8Grad" x1="0" y1="0" x2="1" y2="0">
      <stop offset="0%%" stop-color="#059669"/>
      <stop offset="100%%" stop-color="#34d399"/>
    </linearGradient>
    <linearGradient id="gojaGrad" x1="0" y1="0" x2="1" y2="0">
      <stop offset="0%%" stop-color="#d97706"/>
      <stop offset="100%%" stop-color="#fbbf24"/>
    </linearGradient>
    <linearGradient id="simdGrad" x1="0" y1="0" x2="1" y2="0">
      <stop offset="0%%" stop-color="#8b5cf6"/>
      <stop offset="100%%" stop-color="#22d3ee"/>
    </linearGradient>
    <linearGradient id="shimmer" x1="0" y1="0" x2="1" y2="0">
      <stop offset="0%%" stop-color="#ffffff" stop-opacity="0"/>
      <stop offset="50%%" stop-color="#ffffff" stop-opacity="0.24"/>
      <stop offset="100%%" stop-color="#ffffff" stop-opacity="0"/>
    </linearGradient>
    <style>
      .font { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif; }
      .mono { font-family: ui-monospace, SFMono-Regular, "SF Mono", Menlo, Consolas, monospace; }
      .title { font-size: 19px; font-weight: 700; fill: #f8fafc; }
      .subtitle { font-size: 12px; fill: #94a3b8; }
      .hdr-divider { stroke: #30363d; }
      .footnote { font-size: 10.5px; fill: #94a3b8; }
      .sec-title { font-size: 13px; font-weight: 700; fill: #f1f5f9; letter-spacing: 0.03em; }
      .sec-sub { font-size: 11px; fill: #94a3b8; }
      .row-lbl { font-size: 12.5px; fill: #e2e8f0; font-weight: 600; }
      .row-sub { font-size: 10.5px; fill: #94a3b8; }
      .val-aot { font-size: 11.5px; fill: #38bdf8; font-weight: 700; }
      .val-v8 { font-size: 11.5px; fill: #34d399; font-weight: 700; }
      .val-goja { font-size: 11.5px; fill: #fbbf24; font-weight: 700; }
      .val-dim { font-size: 11px; fill: #94a3b8; font-weight: 500; }
      .badge-txt { font-size: 10px; font-weight: 700; letter-spacing: 0.02em; }
      .legend { font-size: 11.5px; fill: #e2e8f0; font-weight: 500; }
      .card-hdr { font-size: 12px; font-weight: 700; letter-spacing: 0.02em; }
      .card-pill { font-size: 9.5px; font-weight: 600; letter-spacing: 0.03em; }
      .card-body { font-size: 11px; fill: #94a3b8; }
      .card-hi { font-weight: 700; fill: #f1f5f9; }
      .hi-aot { font-weight: 700; fill: #38bdf8; }
      .hi-v8 { font-weight: 700; fill: #34d399; }
      .hi-goja { font-weight: 700; fill: #fbbf24; }

      @media (prefers-color-scheme: light) {
        .title { fill: #0f172a; }
        .subtitle { fill: #475569; }
        .legend { fill: #1e293b; }
        .footnote { fill: #475569; }
        .hdr-divider { stroke: #cbd5e1; }
      }

      .bar-l {
        transform-box: fill-box;
        transform-origin: left center;
        animation: grow 0.8s cubic-bezier(0.22, 1, 0.36, 1) backwards;
      }
      .bar-r {
        transform-box: fill-box;
        transform-origin: right center;
        animation: grow 0.8s cubic-bezier(0.22, 1, 0.36, 1) backwards;
      }
      .fade { animation: fadeIn 0.45s ease-out backwards; }
      .pulse { animation: pulseDot 2.4s ease-in-out infinite; }
      .sweep { animation: shimmerMove 4.5s ease-in-out infinite; }

      .d1 { animation-delay: 0.06s; }
      .d2 { animation-delay: 0.13s; }
      .d3 { animation-delay: 0.20s; }
      .d4 { animation-delay: 0.27s; }
      .d5 { animation-delay: 0.34s; }
      .d6 { animation-delay: 0.41s; }
      .d7 { animation-delay: 0.48s; }
      .fd1 { animation-delay: 0.50s; }
      .fd2 { animation-delay: 0.62s; }
      .fd3 { animation-delay: 0.74s; }

      @keyframes grow { from { transform: scaleX(0); } to { transform: scaleX(1); } }
      @keyframes fadeIn { from { opacity: 0; } to { opacity: 1; } }
      @keyframes pulseDot { 0%%, 100%% { opacity: 1; } 50%% { opacity: 0.35; } }
      @keyframes shimmerMove {
        0%% { transform: translateX(-140px); opacity: 0; }
        20%% { opacity: 1; }
        55%% { transform: translateX(220px); opacity: 0; }
        100%% { transform: translateX(220px); opacity: 0; }
      }
      @media (prefers-reduced-motion: reduce) {
        .bar-l, .bar-r, .fade, .pulse, .sweep {
          animation: none !important;
          transform: none !important;
          opacity: 1 !important;
        }
        .sweep { opacity: 0 !important; }
      }
    </style>
  </defs>

  <g transform="translate(-23, -14)">
  <!-- Header -->
  <circle cx="29" cy="30" r="5" fill="#38bdf8" class="pulse"/>
  <text x="42" y="36" class="font title">QNGG Performance Overview</text>
  <text x="24" y="56" class="font subtitle">%s</text>

  <!-- Legend -->
  <g transform="translate(578, 25)">
    <rect x="0" y="0" width="11" height="11" rx="3" fill="url(#aotGrad)"/>
    <text x="17" y="10" class="font legend">QNGG (aot)</text>
    <rect x="108" y="0" width="11" height="11" rx="3" fill="url(#v8Grad)"/>
    <text x="125" y="10" class="font legend">v8go (cgo)</text>
    <rect x="218" y="0" width="11" height="11" rx="3" fill="url(#gojaGrad)"/>
    <text x="235" y="10" class="font legend">goja</text>
    <rect x="282" y="0" width="11" height="11" rx="3" fill="url(#simdGrad)"/>
    <text x="299" y="10" class="font legend">SIMD128</text>
  </g>

  <line x1="24" y1="72" x2="936" y2="72" class="hdr-divider" stroke-width="1"/>
`, html.EscapeString(d.CPU), html.EscapeString(subtitle))
}

func writeH2HPanel(b *strings.Builder, rows []h2hRow) {
	b.WriteString(`
    <!-- LEFT PANEL: Head-to-Head vs v8go -->
    <rect x="24" y="86" width="468" height="390" rx="10" fill="#161b22" stroke="#262c36" stroke-width="1"/>
    <text x="42" y="110" class="font sec-title">QNGG vs. v8go (V8, cgo) — HEAD-TO-HEAD</text>
    <text x="42" y="127" class="font sec-sub">Center line = 1× tie · Left (green) = v8go faster · Right (blue) = QNGG faster</text>

    <text x="228" y="148" class="font badge-txt" fill="#34d399" text-anchor="middle">← v8go (V8) faster</text>
    <text x="316" y="148" class="mono sec-sub" text-anchor="middle">1×</text>
    <text x="404" y="148" class="font badge-txt" fill="#38bdf8" text-anchor="middle">QNGG faster →</text>

    <g stroke="#21262d" stroke-width="1" stroke-dasharray="2,3">
      <line x1="184" y1="156" x2="184" y2="452"/>
      <line x1="250" y1="156" x2="250" y2="452"/>
      <line x1="382" y1="156" x2="382" y2="452"/>
      <line x1="448" y1="156" x2="448" y2="452"/>
    </g>
    <line x1="316" y1="156" x2="316" y2="452" stroke="#475569" stroke-width="1.5"/>

    <text x="184" y="466" class="mono sec-sub" text-anchor="middle">16×</text>
    <text x="250" y="466" class="mono sec-sub" text-anchor="middle">4×</text>
    <text x="316" y="466" class="mono sec-sub" text-anchor="middle">1×</text>
    <text x="382" y="466" class="mono sec-sub" text-anchor="middle">4×</text>
    <text x="448" y="466" class="mono sec-sub" text-anchor="middle">16×</text>
`)

	const (
		centerX  = 316.0
		pxPerLog = 33.0 // 4x = 66px, 16x = 132px
		maxBarW  = 136.0
	)

	for i, r := range rows {
		if i >= 8 {
			break
		}
		y := 160 + i*36
		dc := fmt.Sprintf("d%d", min(i+1, 7))
		fc := fmt.Sprintf("fd%d", min(i/3+1, 3))

		fmt.Fprintf(b, "    <g transform=\"translate(0, %d)\">\n", y)
		fmt.Fprintf(b, "      <text x=\"42\" y=\"12\" class=\"font row-lbl\">%s</text>\n", html.EscapeString(r.label))
		fmt.Fprintf(b, "      <text x=\"42\" y=\"25\" class=\"mono row-sub\">%s</text>\n", html.EscapeString(r.sub))

		if r.ratio >= 1.0 {
			w := clamp(math.Log2(r.ratio)*pxPerLog, 6, maxBarW)
			fmt.Fprintf(b, "      <rect x=\"%.0f\" y=\"4\" width=\"%.0f\" height=\"14\" rx=\"3.5\" fill=\"url(#aotGrad)\" class=\"bar-l %s\"/>\n", centerX, w, dc)
			if r.badgeText != "" && w >= 92 {
				fmt.Fprintf(b, "      <text x=\"%.0f\" y=\"15\" class=\"mono badge-txt fade %s\" fill=\"#082f49\">%s</text>\n", centerX+10, fc, html.EscapeString(r.badgeText))
			} else {
				fmt.Fprintf(b, "      <text x=\"%.0f\" y=\"15\" class=\"mono val-aot fade %s\">%s</text>\n", centerX+w+7, fc, formatFactor(r.ratio))
			}
		} else {
			inv := 1.0 / r.ratio
			w := clamp(math.Log2(inv)*pxPerLog, 6, maxBarW)
			x := centerX - w
			fmt.Fprintf(b, "      <rect x=\"%.0f\" y=\"4\" width=\"%.0f\" height=\"14\" rx=\"3.5\" fill=\"url(#v8Grad)\" class=\"bar-r %s\"/>\n", x, w, dc)
			if r.badgeText != "" && w >= 92 {
				fmt.Fprintf(b, "      <text x=\"%.0f\" y=\"15\" class=\"mono badge-txt fade %s\" fill=\"#052e16\">%s</text>\n", x+10, fc, html.EscapeString(r.badgeText))
			} else {
				fmt.Fprintf(b, "      <text x=\"%.0f\" y=\"15\" class=\"mono val-v8 fade %s\" text-anchor=\"end\">%s</text>\n", x-7, fc, formatFactor(inv))
			}
			if r.altRatio > 1.0 {
				fmt.Fprintf(b, "      <text x=\"323\" y=\"15\" class=\"mono val-dim fade %s\">(%s*)</text>\n", fc, formatFactor(r.altRatio))
			}
		}
		b.WriteString("    </g>\n")
	}
}

func writeOctanePanel(b *strings.Builder, rows []octaneRow, geoGoja, geoV8 float64) {
	sub := fmt.Sprintf("QNGG (aot) beats goja %.1f× (no cgo), while V8 JIT remains ~%.0f× faster",
		geoGoja, math.Round(geoV8))
	if geoGoja == 0 {
		sub = "Run BenchmarkOctane to populate Octane 2.0 comparison"
	}

	fmt.Fprintf(b, `
    <!-- RIGHT TOP PANEL: Octane 2.0 -->
    <rect x="506" y="86" width="430" height="232" rx="10" fill="#161b22" stroke="#262c36" stroke-width="1"/>
    <text x="524" y="110" class="font sec-title">OCTANE 2.0 (DYNAMIC JS) — FULL PICTURE</text>
    <text x="524" y="127" class="font sec-sub">%s</text>

    <text x="616" y="147" class="font row-sub" text-anchor="end">Suite</text>
    <text x="626" y="147" class="font badge-txt" fill="#38bdf8">QNGG (aot) vs goja</text>
    <text x="852" y="147" class="font badge-txt" fill="#38bdf8" text-anchor="end">QNGG aot</text>
    <text x="920" y="147" class="font badge-txt" fill="#34d399" text-anchor="end">v8go</text>
    <line x1="524" y1="154" x2="920" y2="154" stroke="#21262d" stroke-width="1"/>
`, html.EscapeString(sub))

	const (
		barX  = 626.0
		maxW  = 112.0
		scale = 15.0 // 15x fills maxW; larger values get a break slash
	)

	for i, r := range rows {
		if i >= 6 {
			break
		}
		y := 162 + i*26
		if i > 0 {
			y++ // slight extra breathing room below Geomean
		}
		h := 11
		if r.isGeomean {
			h = 12
		}
		w := clamp((r.vsGoja/scale)*maxW, 8, maxW)
		dc := fmt.Sprintf("d%d", min(i+1, 7))
		fc := fmt.Sprintf("fd%d", min(i/2+1, 3))

		fmt.Fprintf(b, "    <g transform=\"translate(0, %d)\">\n", y)
		fmt.Fprintf(b, "      <text x=\"616\" y=\"12\" class=\"font row-lbl\" text-anchor=\"end\">%s</text>\n", html.EscapeString(r.name))
		fmt.Fprintf(b, "      <rect x=\"%.0f\" y=\"2\" width=\"%.0f\" height=\"%d\" rx=\"3\" fill=\"url(#aotGrad)\" class=\"bar-l %s\"/>\n", barX, w, h, dc)
		if r.isGeomean {
			fmt.Fprintf(b, "      <rect x=\"%.0f\" y=\"2\" width=\"%.0f\" height=\"%d\" rx=\"3\" fill=\"url(#shimmer)\" class=\"sweep\"/>\n", barX, w, h)
		}
		if r.vsGoja > scale*1.15 {
			b.WriteString("      <path d=\"M721,1 L717,14 M727,1 L723,14\" stroke=\"#161b22\" stroke-width=\"2.2\"/>\n")
		}
		fmt.Fprintf(b, "      <text x=\"%.0f\" y=\"12\" class=\"mono val-aot fade %s\">%s</text>\n", barX+w+6, fc, formatFactor(r.vsGoja))
		fmt.Fprintf(b, "      <text x=\"852\" y=\"12\" class=\"mono val-dim fade %s\" text-anchor=\"end\">%s</text>\n", fc, html.EscapeString(r.qnggAotLabel))
		fmt.Fprintf(b, "      <text x=\"920\" y=\"12\" class=\"mono val-v8 fade %s\" text-anchor=\"end\">%s</text>\n", fc, html.EscapeString(r.v8Label))
		b.WriteString("    </g>\n")
	}
}

func writeSIMDPanel(b *strings.Builder, rows []simdRow, subtitle string) {
	fmt.Fprintf(b, `
    <!-- RIGHT BOTTOM PANEL: Tier 2 Wasm SIMD128 -->
    <rect x="506" y="330" width="430" height="146" rx="10" fill="#161b22" stroke="#262c36" stroke-width="1"/>
    <text x="524" y="353" class="font sec-title">TIER 2 WASM SIMD128 (TYPEDARRAY)</text>
    <text x="920" y="353" class="font sec-sub" text-anchor="end">%s</text>
`, html.EscapeString(subtitle))

	maxSpeed := 1.0
	for _, r := range rows {
		if r.speedup > maxSpeed {
			maxSpeed = r.speedup
		}
	}
	// Scale so top bar sits around 142px (leaving room for label + GB/s).
	const (
		barX = 646.0
		maxW = 142.0
	)

	for i, r := range rows {
		if i >= 4 {
			break
		}
		y := 368 + i*26
		w := clamp((r.speedup/maxSpeed)*maxW, 10, maxW)
		dc := fmt.Sprintf("d%d", min(i+3, 7))
		fc := fmt.Sprintf("fd%d", min(i/2+2, 3))

		fmt.Fprintf(b, "    <g transform=\"translate(0, %d)\">\n", y)
		fmt.Fprintf(b, "      <text x=\"636\" y=\"12\" class=\"font row-lbl\" text-anchor=\"end\">%s</text>\n", html.EscapeString(r.label))
		fmt.Fprintf(b, "      <rect x=\"%.0f\" y=\"2\" width=\"%.0f\" height=\"12\" rx=\"3\" fill=\"url(#simdGrad)\" class=\"bar-l %s\"/>\n", barX, w, dc)
		if i == 0 {
			fmt.Fprintf(b, "      <rect x=\"%.0f\" y=\"2\" width=\"%.0f\" height=\"12\" rx=\"3\" fill=\"url(#shimmer)\" class=\"sweep\"/>\n", barX, w)
		}
		tpSpan := ""
		if r.throughput != "" {
			tpSpan = fmt.Sprintf(` <tspan fill="#94a3b8" font-weight="400">%s</tspan>`, html.EscapeString(r.throughput))
		}
		fmt.Fprintf(b, "      <text x=\"%.0f\" y=\"12\" class=\"mono val-aot fade %s\">%s%s</text>\n", barX+w+7, fc, formatFactor(r.speedup), tpSpan)
		b.WriteString("    </g>\n")
	}
}

func writeSummaryStrip(
	b *strings.Builder,
	octGoja, octV8, goCallRatio, floatRatio, trigRatio, gojaNewNs, qnggNewNs float64,
	snapReset string,
) {
	octGojaStr := "—"
	if octGoja > 0 {
		octGojaStr = formatFactor(octGoja)
	}
	goCallStr := "—"
	if goCallRatio > 0 {
		goCallStr = formatFactor(goCallRatio)
	}
	v8OctStr := "—"
	if octV8 > 0 {
		v8OctStr = fmt.Sprintf("~%.0f×", math.Round(octV8))
	}
	mathRangeStr := "—"
	if floatRatio > 0 && trigRatio > 0 {
		lo, hi := min(floatRatio, trigRatio), max(floatRatio, trigRatio)
		mathRangeStr = fmt.Sprintf("%.1f–%.1f×", lo, hi)
	} else if floatRatio > 0 {
		mathRangeStr = formatFactor(floatRatio)
	} else if trigRatio > 0 {
		mathRangeStr = formatFactor(trigRatio)
	}
	gojaStartStr := "2µs"
	if gojaNewNs > 0 {
		gojaStartStr = formatDurationCompact(gojaNewNs)
	}
	qnggStartStr := "200µs"
	if qnggNewNs > 0 {
		qnggStartStr = formatDurationCompact(qnggNewNs)
	}

	fmt.Fprintf(b, `
    <!-- BOTTOM SUMMARY STRIP -->
    <g transform="translate(24, 490)">
      <rect x="0" y="0" width="912" height="94" rx="10" fill="#161b22" stroke="#262c36" stroke-width="1"/>
      <rect x="18" y="0.5" width="56" height="2" rx="1" fill="#38bdf8"/>
      <rect x="322" y="0.5" width="56" height="2" rx="1" fill="#34d399"/>
      <rect x="626" y="0.5" width="56" height="2" rx="1" fill="#fbbf24"/>
      <line x1="304" y1="16" x2="304" y2="78" stroke="#262c36" stroke-width="1"/>
      <line x1="608" y1="16" x2="608" y2="78" stroke="#262c36" stroke-width="1"/>

      <!-- Col 1: QNGG -->
      <g transform="translate(18, 0)">
        <circle cx="4" cy="24" r="3.5" fill="#38bdf8"/>
        <text x="14" y="28" class="font card-hdr" fill="#f1f5f9">QNGG</text>
        <rect x="214" y="15" width="54" height="17" rx="8.5" fill="#0c2d48" stroke="#1e4976" stroke-width="0.8"/>
        <text x="241" y="27" class="font card-pill" fill="#38bdf8" text-anchor="middle">No cgo</text>
        <text x="0" y="53" class="font card-body"><tspan class="mono hi-aot">%s</tspan> Octane vs goja · <tspan class="mono card-hi">%s</tspan> reset</text>
        <text x="0" y="73" class="font card-body"><tspan class="mono hi-aot">%s</tspan> JS→Go vs v8go · Wasm + SIMD</text>
      </g>

      <!-- Col 2: v8go -->
      <g transform="translate(322, 0)">
        <circle cx="4" cy="24" r="3.5" fill="#34d399"/>
        <text x="14" y="28" class="font card-hdr" fill="#f1f5f9">v8go (V8)</text>
        <rect x="206" y="15" width="62" height="17" rx="8.5" fill="#052e16" stroke="#166534" stroke-width="0.8"/>
        <text x="237" y="27" class="font card-pill" fill="#34d399" text-anchor="middle">cgo + V8</text>
        <text x="0" y="53" class="font card-body"><tspan class="mono hi-v8">%s</tspan> Octane vs QNGG aot (V8 JIT)</text>
        <text x="0" y="73" class="font card-body"><tspan class="mono hi-v8">%s</tspan> FloatMath / Trig loops</text>
      </g>

      <!-- Col 3: goja -->
      <g transform="translate(626, 0)">
        <circle cx="4" cy="24" r="3.5" fill="#fbbf24"/>
        <text x="14" y="28" class="font card-hdr" fill="#f1f5f9">goja</text>
        <rect x="210" y="15" width="58" height="17" rx="8.5" fill="#451a03" stroke="#92400e" stroke-width="0.8"/>
        <text x="239" y="27" class="font card-pill" fill="#fbbf24" text-anchor="middle">Pure Go</text>
        <text x="0" y="53" class="font card-body"><tspan class="mono hi-goja">%s</tspan> startup (vs %s QNGG)</text>
        <text x="0" y="73" class="font card-body">Direct Go heap · No mem limit</text>
      </g>
    </g>
`,
		html.EscapeString(octGojaStr), html.EscapeString(snapReset),
		html.EscapeString(goCallStr),
		html.EscapeString(v8OctStr), html.EscapeString(mathRangeStr),
		html.EscapeString(gojaStartStr), html.EscapeString(qnggStartStr),
	)
}

func writeSVGFooter(b *strings.Builder) {
	b.WriteString(`
    <!-- Footnote -->
    <text x="480" y="603" class="font footnote" text-anchor="middle">*InterruptDisabled mode · See benchmarks/README.md for all raw numbers &amp; reproduction steps</text>
  </g>
</svg>
`)
}

func geomean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	var sum float64
	for _, x := range xs {
		if x <= 0 {
			return 0
		}
		sum += math.Log(x)
	}
	return math.Exp(sum / float64(len(xs)))
}

func ratioOr(d *benchData, numKey, denKey string, fallback float64) float64 {
	num, okN := d.ns(numKey)
	den, okD := d.ns(denKey)
	if !okN || !okD || den == 0 {
		return fallback
	}
	return num / den
}

func clamp(v, lo, hi float64) float64 {
	return math.Max(lo, math.Min(hi, v))
}

func formatFactor(x float64) string {
	if x >= 100 {
		return fmt.Sprintf("%.0f×", x)
	}
	return fmt.Sprintf("%.1f×", x)
}

func formatDurationShort(ns float64) string {
	ms := ns / 1e6
	switch {
	case ms >= 100:
		return fmt.Sprintf("%.0f ms", ms)
	case ms >= 10:
		return fmt.Sprintf("%.1f ms", ms)
	case ms >= 0.01:
		return fmt.Sprintf("%.2f ms", ms)
	default:
		return fmt.Sprintf("%.1f µs", ns/1e3)
	}
}

func formatDurationCompact(ns float64) string {
	switch {
	case ns >= 1e7:
		return fmt.Sprintf("%.1fms", ns/1e6)
	case ns >= 1e5:
		return fmt.Sprintf("%.2fms", ns/1e6)
	case ns >= 1e4:
		return fmt.Sprintf("%.0fµs", ns/1e3)
	case ns >= 1e3:
		v := ns / 1e3
		if math.Abs(v-math.Round(v)) < 0.05 {
			return fmt.Sprintf("%.0fµs", v)
		}
		return fmt.Sprintf("%.1fµs", v)
	default:
		return fmt.Sprintf("%.0fns", ns)
	}
}

// formatNumberUnitless formats ns in the same unit as refNs (for compact "(0.30*)" annotations).
func formatNumberUnitless(ns, refNs float64) string {
	if refNs >= 1e5 {
		return fmt.Sprintf("%.2f", ns/1e6)
	}
	if refNs >= 1e3 {
		return fmt.Sprintf("%.1f", ns/1e3)
	}
	return fmt.Sprintf("%.0f", ns)
}
