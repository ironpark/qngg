package aot_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deoptStressCorpusTests are the tests TestDeoptStressCorpus runs in deopt
// stress mode: the parity, fuzz seed, leak, tier-up, snapshot and
// interruption tests that do not assert speculation or Tier 2, plus the mixes
// below.
var deoptStressCorpusTests = []string{
	"TestBaselineQuickJSSuites",
	"TestBaselineTestdataParity",
	"TestBaselineOctaneParityAndGCLeak",
	"FuzzBaselineDifferential",
	"TestTieredOctaneRichardsParity",
	"TestTieredSnapshotRestoreSafety",
	"TestTieredInterruption",
	"TestTieredCacheHitAcrossRuntimes",
	"TestDirectABIInterruptionInRecursion",
	"TestBaselineLoopVerInterruptParity",
	"TestBindInterrupt",
	"TestDeoptStressCorpusMix",
	"TestDeoptStressCorpusEntryInterrupt",
}

// deoptStressCorpusSeeds are the fixed QNGG_AOT_DEOPT_STRESS settings.
var deoptStressCorpusSeeds = []string{"1:0.01", "2:0.002", "3:0.02", "4:0.0005"}

// deoptStressCategories are the counters each seed's run must make non-zero.
// entry_interrupt comes from TestDeoptStressCorpusEntryInterrupt's forced
// interrupts only: the counters of runtimes interrupted by their context
// cannot be read back.
var deoptStressCategories = []string{
	"varrefs", "varref_shared", "gosub", "ctor_before_super", "ctor_after_super",
	"for_of", "for_in", "try", "catch_handler", "entry_interrupt", "exception", "nested",
	"fast_abi", "mapped_args", "direct",
}

// deoptStressMIRCategories are the counters of MIR exits (mir_*) each
// seed's run must make non-zero with QNGG_AOT_MIR=o0: baseline's categories
// but fast_abi (MIR compiles no fast-ABI bodies) and mapped_args (MIR
// rejects functions with a mapped arguments object; baseline compiles them,
// with stress sites), plus deopts at the function's entry state, where the
// spill holds the captured variables' values.
var deoptStressMIRCategories = []string{
	"mir_varrefs", "mir_varref_shared", "mir_gosub", "mir_ctor_before_super", "mir_ctor_after_super",
	"mir_for_of", "mir_for_in", "mir_try", "mir_catch_handler", "mir_entry_interrupt", "mir_exception",
	"mir_nested", "mir_direct", "mir_entry_state",
}

// TestDeoptStressCorpus runs deoptStressCorpusTests in deopt stress mode, in
// a child process per seed, and checks every deopt category occurred. With
// QNGG_AOT_MIR=o0 (inherited by the children) the code is MIR's, and the
// categories are checked for MIR's exits.
func TestDeoptStressCorpus(t *testing.T) {
	if _, _, ok := aot.ActiveDeoptStress(); ok {
		t.Skip("already in deopt stress mode")
	}

	if testing.Short() {
		t.Skip("slow")
	}

	if raceEnabled {
		t.Skip("slow under the race detector")
	}

	if runtime.GOOS == "windows" {
		// EarleyBoyer's deep recursion overflows the stack there when
		// every guard deopts (the run without stress passes).
		t.Skip("deopt stress overflows EarleyBoyer's stack on Windows")
	}

	t.Parallel()

	runPattern := "^(" + strings.Join(deoptStressCorpusTests, "|") + ")$"
	total := map[string]uint64{}

	for _, seed := range deoptStressCorpusSeeds {
		statsFile := filepath.Join(t.TempDir(), "stats.txt")

		cmd := exec.Command(os.Args[0], "-test.run", runPattern, "-test.count=1", "-test.timeout=30m")
		cmd.Env = append(os.Environ(),
			"QNGG_AOT_DEOPT_STRESS="+seed,
			aot.DeoptStressStatsFileEnv+"="+statsFile,
		)

		out, err := cmd.CombinedOutput()
		if err != nil {
			tail := string(out)
			if len(tail) > 8192 {
				tail = tail[len(tail)-8192:]
			}

			t.Errorf("seed %s: %v\n%s", seed, err, tail)

			continue
		}

		stats := readDeoptStressStats(t, statsFile)
		t.Logf("seed %s: %s", seed, formatDeoptStats(stats))
		addDeoptStats(total, stats)

		categories := deoptStressCategories
		if aot.MIRO0Enabled() {
			categories = deoptStressMIRCategories
		}

		for _, c := range categories {
			assert.NotZero(t, stats[c], "seed %s: no deopt of category %s", seed, c)
		}
	}

	t.Logf("total: %s", formatDeoptStats(total))
}

// TestMIRTypeGuardCorpus runs deoptStressCorpusTests with MIR O0 code
// that has a type guard admitting only int32 values before every op with
// a tagged operand (aot.MIRGuardsEnv "int32"), so that CheckTag's exits
// are taken wherever an operand is not an int32: the tests' results and
// leak checks must hold.
func TestMIRTypeGuardCorpus(t *testing.T) {
	stats := runMIRGuardCorpus(t, "int32", "1:0") // the counters only: no stress deopts

	// A guard fails at the first op with an operand that is not an int32,
	// mostly near the start of the call, so the deopts at states deep in
	// loops, finally blocks or handlers that the stress mode reaches are
	// rare here.
	for _, c := range []string{
		"mir_resumes", "mir_direct", "mir_nested", "mir_varrefs", "mir_entry_state", "mir_ctor_before_super", "mir_try",
	} {
		assert.NotZero(t, stats[c], "no deopt of category %s", c)
	}
}

// TestMIRTermDeoptCorpus runs deoptStressCorpusTests in deopt stress mode
// with MIR O0 code whose stress guards branch to blocks ending in
// TermDeopt (aot.MIRGuardsEnv "term"), so that TermDeopt's exits are
// taken.
func TestMIRTermDeoptCorpus(t *testing.T) {
	stats := runMIRGuardCorpus(t, "term", deoptStressCorpusSeeds[0])

	for _, c := range deoptStressMIRCategories {
		assert.NotZero(t, stats[c], "no deopt of category %s", c)
	}
}

// runMIRGuardCorpus runs deoptStressCorpusTests in a child process with
// MIR O0, the deopt stress setting stress and the MIR guards guards
// (aot.MIRGuardsEnv), and returns the deopt counters.
func runMIRGuardCorpus(t *testing.T, guards, stress string) map[string]uint64 {
	t.Helper()

	if _, _, ok := aot.ActiveDeoptStress(); ok {
		t.Skip("already in deopt stress mode")
	}

	if testing.Short() {
		t.Skip("slow")
	}

	if raceEnabled {
		t.Skip("slow under the race detector")
	}

	if runtime.GOOS == "windows" {
		// EarleyBoyer's deep recursion overflows the stack there when
		// every guard deopts (the run without stress passes).
		t.Skip("deopt stress overflows EarleyBoyer's stack on Windows")
	}

	t.Parallel()

	statsFile := filepath.Join(t.TempDir(), "stats.txt")
	runPattern := "^(" + strings.Join(deoptStressCorpusTests, "|") + ")$"

	cmd := exec.Command(os.Args[0], "-test.run", runPattern, "-test.count=1", "-test.timeout=30m")
	cmd.Env = append(os.Environ(),
		"QNGG_AOT_MIR=o0",
		"QNGG_AOT_DEOPT_STRESS="+stress,
		aot.MIRGuardsEnv+"="+guards,
		aot.DeoptStressStatsFileEnv+"="+statsFile,
	)

	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := string(out)
		if len(tail) > 8192 {
			tail = tail[len(tail)-8192:]
		}

		t.Fatalf("%v\n%s", err, tail)
	}

	stats := readDeoptStressStats(t, statsFile)
	t.Logf("%s", formatDeoptStats(stats))

	return stats
}

func readDeoptStressStats(t *testing.T, path string) map[string]uint64 {
	t.Helper()

	f, err := os.Open(path)
	require.NoError(t, err)

	defer f.Close()

	names := aot.DeoptStressStatNames()
	stats := map[string]uint64{"runtimes": 0}
	sc := bufio.NewScanner(f)

	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		require.Len(t, fields, len(names))

		for i, s := range fields {
			v, err := strconv.ParseUint(s, 10, 64)
			require.NoError(t, err)

			stats[names[i]] += v
		}

		stats["runtimes"]++
	}

	require.NoError(t, sc.Err())

	return stats
}

func formatDeoptStats(stats map[string]uint64) string {
	var b strings.Builder

	for _, name := range append([]string{"runtimes"}, aot.DeoptStressStatNames()...) {
		fmt.Fprintf(&b, " %s=%d", name, stats[name])
	}

	return strings.TrimSpace(b.String())
}

// deoptStressMixScript exercises every deopt category in a loop.
const deoptStressMixScript = `
class Base { constructor(v) { this.v = v; } get twice() { return this.v * 2; } }
class Derived extends Base {
	constructor(v) { const w = v + 1; super(w); this.w = w + this.v; }
	get twice() { return super.twice + 1; }
}
function mapped(a, b) { arguments[0] = b; return a + arguments.length; }
function* gen(n) { for (let i = 0; i < n; i++) yield i; }
function thrower(i) { const m = "t" + i; if (i % 2) throw new RangeError(m); return m.length; }
function work(i) {
	let acc = 0;
	const bump = (k) => { acc += k; return acc; };
	for (const v of gen(3)) bump(v);
	for (const k in { a: 1, b: 2 }) acc += k.length;
	try {
		if (i % 3 === 0) throw new Error("e" + i);
		acc += new Derived(i).twice;
		acc += thrower(i);
	} catch (e) {
		acc += e.message.length;
	} finally {
		acc += mapped(i, 2);
	}
	return bump(1);
}
function rec(n) { return n === 0 ? 0 : work(n) + rec(n - 1); }
let out = 0;
for (let i = 0; i < 300; i++) out = (out + rec(i % 7)) % 1000003;
out
`

// TestDeoptStressCorpusMix runs deoptStressMixScript in deopt stress mode
// (QNGG_AOT_DEOPT_STRESS, under TestDeoptStressCorpus) with several seeds
// derived from the mode's, against the interpreter.
func TestDeoptStressCorpusMix(t *testing.T) {
	seed, rate, ok := aot.ActiveDeoptStress()
	if !ok {
		t.Skip("deopt stress mode off")
	}

	want := deoptInterpRun(t, deoptStressMixScript, sloppy)

	for i := range uint64(8) {
		got, _ := deoptStressRun(t, deoptStressMixScript, sloppy, seed*1000+i, max(rate, 0.001), 0, 0)
		require.Equal(t, want, got, "seed %d", seed*1000+i)
	}
}

// TestDeoptStressCorpusEntryInterrupt runs deoptStressMixScript in deopt
// stress mode with the first resume polling an interrupt before it enters
// its frame: the script fails with the interrupt, and leaks nothing.
func TestDeoptStressCorpusEntryInterrupt(t *testing.T) {
	seed, rate, ok := aot.ActiveDeoptStress()
	if !ok {
		t.Skip("deopt stress mode off")
	}

	for i := range uint64(4) {
		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)

		require.NoError(t, aot.ConfigureDeoptStress(rt, seed*1000+i, max(rate, 0.001), 0, aot.DeoptStressKnobEntryInterrupt))

		_, binding, err := aot.EvalBaseline(context.Background(), rt, deoptStressMixScript, sloppy)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "interrupted")

		if binding != nil {
			require.NoError(t, binding.Close())
		}

		require.NoError(t, rt.Close())
	}
}
