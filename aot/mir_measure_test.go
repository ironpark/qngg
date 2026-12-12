package aot

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/ironpark/qngg/internal/wasmengine"
	"github.com/ironpark/qngg/profile"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/require"
)

// TestMIRMeasure measures MIR O0 against baseline Tier 1 on Octane and a
// Web Tooling subset (speculation off): the share of executed AOT time
// spent in MIR-compiled functions (sampling profile), interleaved run-time
// ratios, Wasm bytes and compile times. It only runs with
// QNGG_MIR_MEASURE=1 (QNGG_MIR_MEASURE_ROUNDS sets the rounds of the A/B,
// QNGG_MIR_MEASURE_ONLY a comma-separated list of workloads).
// QNGG_MIR_MEASURE_NO_TIER2=1 disables automatic Tier 2 for both runtimes
// and the profiles, so the timed runs compare O0 directly with Tier 1.
func TestMIRMeasure(t *testing.T) {
	if os.Getenv("QNGG_MIR_MEASURE") == "" {
		t.Skip("set QNGG_MIR_MEASURE=1")
	}

	if os.Getenv("QNGG_MIR_MEASURE_NO_TIER2") == "1" {
		mirNoTier2.Store(true)
		defer mirNoTier2.Store(false)
		t.Log("automatic Tier 2 disabled")
	}

	rounds := 15
	if n, err := strconv.Atoi(os.Getenv("QNGG_MIR_MEASURE_ROUNDS")); err == nil {
		rounds = n
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			if w == "NavierStokes" {
				w = "navier-stokes"
			}
			only[w] = true
		}
	}

	defer mirOverride.Store(0)

	type result struct {
		name                string
		cov, covAll         float64
		ratio               float64
		bytesMIR, bytesBase int
		goMIR, goBase       time.Duration
		evalMIR, evalBase   time.Duration
		funcsMIR, funcsAll  int
		instsMIR, instsAll  int
		covSpec             float64
		kinds, kindsSpec    map[string]int
	}

	var results []result

	for _, w := range mirMeasureWorkloads(t) {
		if len(only) > 0 && !only[w.name] {
			continue
		}

		r := result{name: w.name}
		r.cov, r.covAll, r.kinds = mirCoverage(t, w, false)
		r.covSpec, _, r.kindsSpec = mirCoverage(t, w, true)
		r.ratio, r.evalMIR, r.evalBase = mirAB(t, w, rounds)
		r.bytesMIR, r.bytesBase, r.goMIR, r.goBase, r.funcsMIR, r.funcsAll, r.instsMIR, r.instsAll = mirSize(t, w)
		results = append(results, r)

		t.Logf("%-14s cov %5.1f%% (of all %5.1f%%) spec-on cov %5.1f%%  MIR/base time %.3f  funcs %d/%d insts %d/%d"+
			"  wasm %d/%d (%.2fx)  go-compile %v/%v  eval %v/%v",
			r.name, 100*r.cov, 100*r.covAll, 100*r.covSpec, r.ratio, r.funcsMIR, r.funcsAll, r.instsMIR, r.instsAll,
			r.bytesMIR, r.bytesBase, float64(r.bytesMIR)/float64(r.bytesBase), r.goMIR, r.goBase, r.evalMIR, r.evalBase)
		t.Logf("%-14s samples by kind: spec off %v; spec on %v", r.name, r.kinds, r.kindsSpec)
	}

	geo := func(f func(r result) float64) float64 {
		s := 0.0
		for _, r := range results {
			s += math.Log(f(r))
		}

		return math.Exp(s / float64(len(results)))
	}

	if len(results) > 0 {
		t.Logf("geomean MIR/base time %.3f, wasm %.3f, go-compile %.3f, eval %.3f",
			geo(func(r result) float64 { return r.ratio }),
			geo(func(r result) float64 { return float64(r.bytesMIR) / float64(r.bytesBase) }),
			geo(func(r result) float64 { return float64(r.goMIR) / float64(r.goBase) }),
			geo(func(r result) float64 { return float64(r.evalMIR) / float64(r.evalBase) }))
	}

	mirCounters.mu.Lock()
	defer mirCounters.mu.Unlock()

	keys := slices.Sorted(func(yield func(string) bool) {
		for k := range mirCounters.Rejects {
			if !yield(k) {
				return
			}
		}
	})
	for _, k := range keys {
		t.Logf("reject %-45s %d", k, mirCounters.Rejects[k])
	}
}

type mirWorkload struct {
	name, file, src string
	stack           int
	limits          CompileLimits
}

func mirMeasureWorkloads(t *testing.T) []mirWorkload {
	t.Helper()

	dir := filepath.Join("..", "benchmarks")

	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(dir, p))
		require.NoError(t, err)

		return string(b)
	}

	const octaneDriver = `
const __suite = BenchmarkSuite.suites[BenchmarkSuite.suites.length - 1];
BenchmarkSuite.ResetRNG();
for (let i = 0; i < __suite.benchmarks.length; i++) __suite.benchmarks[i].Setup();
function run() { for (let i = 0; i < __suite.benchmarks.length; i++) __suite.benchmarks[i].run(); }
function tearDown() { for (let i = 0; i < __suite.benchmarks.length; i++) __suite.benchmarks[i].TearDown(); }
`

	var ws []mirWorkload

	base := read("octane/base.js")
	for _, s := range []string{"richards", "deltablue", "crypto", "raytrace", "earley-boyer", "regexp", "splay", "navier-stokes"} {
		ws = append(ws, mirWorkload{name: s, file: s + ".js", src: base + "\n" + read("octane/"+s+".js") + "\n" + octaneDriver})
	}

	var expected map[string]string
	require.NoError(t, json.Unmarshal([]byte(read("webtooling/expected.json")), &expected))

	driver := read("webtooling/driver.js")

	for _, s := range []string{"acorn", "babylon", "esprima", "espree", "source-map", "chai", "postcss", "uglify-js"} {
		b, err := os.ReadFile(filepath.Join(dir, "webtooling", "dist", s+".js"))
		if err != nil {
			t.Logf("web tooling %s: %v", s, err)

			continue
		}

		ws = append(ws, mirWorkload{
			name: "wt/" + s, file: s + ".js",
			src:   string(b) + "\nvar __wtbExpected = " + strconv.Quote(expected[s]) + ";\n" + driver,
			stack: 256 << 10,
			limits: CompileLimits{
				MaxBytecodeBytes: 256 << 20, MaxAtoms: 8_000_000, MaxObjects: 1_000_000, MaxInstructions: 32_000_000,
			},
		})
	}

	// QNGG_MIR_MEASURE_FILE adds a workload of one's own: a script
	// defining run().
	if p := os.Getenv("QNGG_MIR_MEASURE_FILE"); p != "" {
		b, err := os.ReadFile(p)
		require.NoError(t, err)

		ws = append(ws, mirWorkload{name: "file", file: filepath.Base(p), src: string(b)})
	}

	return ws
}

// mirLoad evaluates w with MIR on or off, speculation on or off, and
// returns its run function.
func mirLoad(
	t *testing.T, w mirWorkload, mirOn, spec bool, opts ...qngg.Option,
) (*qngg.Runtime, func(), time.Duration) {
	t.Helper()

	if w.stack > 0 {
		opts = append(opts, qngg.WithMaxStackSize(w.stack))
	}

	rt, err := qngg.New(opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	if mirOn {
		mirOverride.Store(1)
	} else {
		mirOverride.Store(-1)
	}

	t0 := time.Now()
	v, b, err := EvalBaseline(context.Background(), rt, w.src, BaselineConfig{
		Filename: w.file, NonStrict: true, DisableSpeculate: !spec, Limits: w.limits,
	})
	evalTime := time.Since(t0)

	require.NoError(t, err)
	v.Free()
	t.Cleanup(func() { _ = b.Close() })

	if mirNoTier2.Load() {
		require.Zero(t, b.Stats().Tier2Functions)
	}

	run, err := rt.Get("run")
	require.NoError(t, err)
	t.Cleanup(run.Free)

	return rt, func() {
		v, err := run.Call(context.Background(), nil)
		require.NoError(t, err)
		v.Free()
	}, evalTime
}

// mirCoverage profiles w under MIR O0 and returns the share of the
// samples with AOT code on the stack whose innermost compiled function MIR
// compiled, the share of all samples, and the AOT samples by module kind
// ("aot" split into "aot/mir" and "aot/baseline").
func mirCoverage(t *testing.T, w mirWorkload, spec bool) (cov, covAll float64, kinds map[string]int) {
	t.Helper()

	labels := map[string]bool{}
	mirCompiled = func(l string) { labels[l] = true }

	rt, run, _ := mirLoad(t, w, true, spec, qngg.WithProfiling())
	mirCompiled = nil

	// Warm up: with speculation, Tier 1.5 compiles (in the background)
	// here; the profile covers only the modules instantiated before it
	// starts.
	warm := 2 * time.Millisecond
	if spec {
		warm = 1500 * time.Millisecond
	}

	for t0 := time.Now(); time.Since(t0) < warm; {
		run()
	}

	p, err := rt.StartProfile(200 * time.Microsecond)
	require.NoError(t, err)

	for t0 := time.Now(); time.Since(t0) < time.Second; {
		run()
	}

	data, err := p.Stop()
	require.NoError(t, err)

	rep, err := profile.Analyze(data, p.Modules(), profile.Options{})
	require.NoError(t, err)

	kinds = map[string]int{}

	var aot int

	for _, f := range rep.JSFuncs {
		if !spec && f.Self > rep.Samples/25 {
			t.Logf("%s hot %s %.1f%%", w.name, f.Name, 100*float64(f.Self)/float64(rep.Samples))
		}
		switch {
		case f.Kind == "":
			kinds["none"] += f.Self // no AOT frame
		case f.Kind == "aot" && labels[f.Name]:
			kinds["aot/mir"] += f.Self
			aot += f.Self
		case f.Kind == "aot":
			kinds["aot/baseline"] += f.Self
			aot += f.Self
		default:
			kinds[f.Kind] += f.Self
			aot += f.Self
		}
	}

	if aot == 0 {
		return 0, 0, kinds
	}

	return float64(kinds["aot/mir"]) / float64(aot), float64(kinds["aot/mir"]) / float64(rep.Samples), kinds
}

// mirAB alternates single runs of w on a MIR and a baseline runtime and
// returns the median of the per-round time ratios MIR/baseline.
func mirAB(t *testing.T, w mirWorkload, rounds int) (ratio float64, evalMIR, evalBase time.Duration) {
	t.Helper()

	_, runMIR, evalMIR := mirLoad(t, w, true, false)
	_, runBase, evalBase := mirLoad(t, w, false, false)

	runMIR()
	runBase()

	ratios := make([]float64, 0, rounds)

	timeIt := func(f func()) time.Duration {
		t0 := time.Now()
		f()

		return time.Since(t0)
	}

	for i := range rounds {
		var dm, db time.Duration

		if i%2 == 0 {
			dm = timeIt(runMIR)
			db = timeIt(runBase)
		} else {
			db = timeIt(runBase)
			dm = timeIt(runMIR)
		}

		ratios = append(ratios, float64(dm)/float64(db))
	}

	t.Logf("%s rounds %.3f", w.name, ratios)
	slices.Sort(ratios)

	return ratios[len(ratios)/2], evalMIR, evalBase
}

// mirSize compiles w's bytecode with and without MIR and returns the Wasm
// sizes and the Go-side compile times (median of 5). Also measure Cranelift
// on those same modules so the sum excludes runtime setup and JS execution.
func mirSize(t *testing.T, w mirWorkload) (bytesMIR, bytesBase int, goMIR, goBase time.Duration, funcsMIR, funcsAll, instsMIR, instsAll int) {
	t.Helper()

	opts := []qngg.Option{}
	if w.stack > 0 {
		opts = append(opts, qngg.WithMaxStackSize(w.stack))
	}

	rt, err := qngg.New(opts...)
	require.NoError(t, err)

	defer func() { _ = rt.Close() }()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	loaded, err := host.Loader().CompileAndLoad(context.Background(), w.file, w.src, 0)
	require.NoError(t, err)

	bc, err := loaded.Bytecode()
	loaded.Free()
	require.NoError(t, err)

	file, err := qjsbc.Decode(bc, qjsbc.Limits(w.limits))
	require.NoError(t, err)

	abi := rtabi.DefaultABI()
	opt := baseline.Options{EnableArrayFastPath: true, EnableICFastPath: true}

	var clBase, clMIR []time.Duration
	compile := func(o baseline.Options) (int, time.Duration) {
		t0 := time.Now()
		out, err := baseline.Compile(file, abi, o)
		el := time.Since(t0)

		require.NoError(t, err)

		t0 = time.Now()
		mod, err := wasmtime.NewModule(host.Engine(), out.Wasm)
		cl := time.Since(t0)
		require.NoError(t, err)
		mod.Close()
		if o.Alt == nil {
			clBase = append(clBase, cl)
		} else {
			clMIR = append(clMIR, cl)
		}
		return len(out.Wasm), el
	}

	mopt := opt
	enableMIRO0(&abi, &mopt)
	alt := mopt.Alt
	var mu sync.Mutex
	mopt.Alt = func(m *wasmmod.Module, f *qjsbc.File, fn *qjsbc.Func, exportName, name string) (wasmmod.Func, uint32, bool) {
		wf, ic, ok := alt(m, f, fn, exportName, name)
		mu.Lock()
		defer mu.Unlock()
		funcsAll++
		instsAll += len(fn.Insts)

		if ok {
			funcsMIR++
			instsMIR += len(fn.Insts)
		}

		return wf, ic, ok
	}

	// Alternate the two compilers and take the medians.
	const n = 5

	var dBase, dMIR []time.Duration

	for i := range n {
		var d time.Duration

		if i%2 == 0 {
			bytesBase, d = compile(opt)
			dBase = append(dBase, d)
			bytesMIR, d = compile(mopt)
			dMIR = append(dMIR, d)
		} else {
			bytesMIR, d = compile(mopt)
			dMIR = append(dMIR, d)
			bytesBase, d = compile(opt)
			dBase = append(dBase, d)
		}
	}

	ratios := make([]float64, n)
	for i := range n {
		ratios[i] = float64(dMIR[i]+clMIR[i]) / float64(dBase[i]+clBase[i])
	}
	slices.Sort(clBase)
	slices.Sort(clMIR)
	t.Logf("%s Cranelift %v/%v Go+CL rounds %.3f", w.name, clMIR[n/2], clBase[n/2], ratios)
	slices.Sort(dBase)
	slices.Sort(dMIR)
	goBase, goMIR = dBase[n/2], dMIR[n/2]
	funcsAll, funcsMIR, instsAll, instsMIR = funcsAll/n, funcsMIR/n, instsAll/n, instsMIR/n

	return bytesMIR, bytesBase, goMIR, goBase, funcsMIR, funcsAll, instsMIR, instsAll
}

// TestMIRMeasureWTCompile measures the M5 compile gate on all 18 raw
// Web Tooling bundles. Each round sums the times for all bundles.
// Alternate the two compilers on each bundle before moving to the next.
func TestMIRMeasureWTCompile(t *testing.T) {
	if os.Getenv("QNGG_MIR_MEASURE") == "" {
		t.Skip("set QNGG_MIR_MEASURE=1")
	}

	rounds := 3
	if n, err := strconv.Atoi(os.Getenv("QNGG_MIR_MEASURE_ROUNDS")); err == nil && n > 0 {
		rounds = n
	}
	type times struct {
		goOnly, total []time.Duration
	}

	newTimes := func() times { return times{make([]time.Duration, rounds), make([]time.Duration, rounds)} }
	base, o0 := newTimes(), newTimes()
	bundles := 0

	for _, cf := range mirtest.LoadCorpus(t) {
		if cf.Group != "webtooling" {
			continue
		}

		bundles++
		abi := rtabi.DefaultABI()
		opt := baseline.Options{EnableArrayFastPath: true, EnableICFastPath: true, EnableSpeculate: os.Getenv("QNGG_MIR_DEFAULT_MEASURE") != ""}
		mopt := opt
		enableMIRO0(&abi, &mopt)
		engine := wasmengine.NewEngine()

		for i := range rounds {
			for j := range 2 {
				opts, dst := opt, &base
				if j != i%2 {
					opts, dst = mopt, &o0
				}

				start := time.Now()
				out, err := baseline.Compile(cf.File, abi, opts)
				dst.goOnly[i] += time.Since(start)
				require.NoError(t, err)
				module, err := wasmtime.NewModule(engine, out.Wasm)
				dst.total[i] += time.Since(start)
				require.NoError(t, err)
				module.Close()
			}
		}

		engine.Close()
	}

	if bundles == 0 {
		t.Skip("no Web Tooling bundles in benchmarks/webtooling/dist")
	}

	for i := range rounds {
		t.Logf("%d bundles, round %d, Go %v/%v, Go+Cranelift %v/%v (%.3fx)", bundles, i+1,
			o0.goOnly[i], base.goOnly[i], o0.total[i], base.total[i], float64(o0.total[i])/float64(base.total[i]))
	}
}

// BenchmarkMIRO0Compile measures Tier 1 module generation from decoded
// bytecode. Set QNGG_MIR_NO_VERIFY=1 to skip test-only verification.
func BenchmarkMIRO0Compile(b *testing.B) {
	corpus := mirtest.LoadCorpus(b)
	abi := rtabi.DefaultABI()
	opt := baseline.Options{EnableArrayFastPath: true, EnableICFastPath: true, EnableSpeculate: true}
	enableMIRO0(&abi, &opt)
	for _, group := range []string{"webtooling", "octane"} {
		var files []*qjsbc.File
		for _, cf := range corpus {
			if cf.Group == group {
				files = append(files, cf.File)
			}
		}
		b.Run(group, func(b *testing.B) {
			if len(files) == 0 {
				b.Skip("no corpus files for " + group)
			}
			b.ReportAllocs()
			for b.Loop() {
				for _, file := range files {
					if _, err := baseline.Compile(file, abi, opt); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
