package aot_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/stretchr/testify/require"
)

// TestDeoptStressE3Report prints the E3 measurements of docs/mir-plan.md
// (sizes and counts, no timings) for the Octane suites and the Web Tooling
// bundles: what the deopt stress sites cost, how many values they spill, and
// which boundaries they leave out. It also prints the SHA-256 of the default
// Tier 1 module of each input, to compare with other compiler revisions.
// Set QNGG_E3_REPORT=1 to run it (the Web Tooling bundles must be built).
func TestDeoptStressE3Report(t *testing.T) {
	if os.Getenv("QNGG_E3_REPORT") == "" {
		t.Skip("set QNGG_E3_REPORT=1")
	}

	type input struct{ name, src string }

	var inputs []input

	octaneDir := filepath.Join("..", "benchmarks", "octane")
	base, err := os.ReadFile(filepath.Join(octaneDir, "base.js"))
	require.NoError(t, err)

	for _, f := range []string{
		"richards.js", "deltablue.js", "crypto.js", "raytrace.js", "earley-boyer.js",
		"regexp.js", "splay.js", "navier-stokes.js",
	} {
		b, err := os.ReadFile(filepath.Join(octaneDir, f))
		require.NoError(t, err)

		inputs = append(inputs, input{"octane/" + f, string(base) + "\n" + string(b)})
	}

	wtDir := filepath.Join("..", "benchmarks", "webtooling", "dist")
	wt, _ := filepath.Glob(filepath.Join(wtDir, "*.js"))
	slices.Sort(wt)

	for _, f := range wt {
		b, err := os.ReadFile(f)
		require.NoError(t, err)

		inputs = append(inputs, input{"webtooling/" + filepath.Base(f), string(b)})
	}

	rt, err := qngg.New()
	require.NoError(t, err)

	defer rt.Close()

	tier1 := baseline.Options{EnableArrayFastPath: true, EnableICFastPath: true, EnableSpeculate: true}
	stress := tier1
	stress.DeoptStress = true

	var (
		all       baseline.DeoptStressReport
		defBytes  int
		strBytes  int
		defFuncs  int
		strFuncs  int
		lostFuncs = map[string]int{}
	)

	for _, in := range inputs {
		prog, err := rt.Compile(in.src, qngg.WithFilename(filepath.Base(in.name)), qngg.WithNonStrict())
		require.NoError(t, err, in.name)

		file, err := qjsbc.Decode(prog.Bytes(), qjsbc.Limits{
			MaxBytecodeBytes: 1 << 30, MaxAtoms: 1 << 24, MaxObjects: 1 << 24, MaxFunctions: 1 << 20, MaxInstructions: 1 << 28,
		})
		require.NoError(t, err, in.name)

		def, err := baseline.Compile(file, rtabi.DefaultABI(), tier1)
		require.NoError(t, err, in.name)

		st, err := baseline.Compile(file, rtabi.DefaultABI(), stress)
		require.NoError(t, err, in.name)

		r := st.DeoptStress
		sum := sha256.Sum256(def.Wasm)

		t.Logf("%-28s default sha256=%s", in.name, hex.EncodeToString(sum[:]))
		t.Logf("%-28s funcs %d -> %d, module %d -> %d bytes (+%.1f%%), sites %d/%d boundaries, states %d, "+
			"check %d spill %d exit %d bytes",
			in.name, len(def.Funcs), len(st.Funcs), len(def.Wasm), len(st.Wasm),
			100*float64(len(st.Wasm)-len(def.Wasm))/float64(len(def.Wasm)),
			r.Sites, r.Boundaries, r.States, r.CheckBytes, r.SpillBytes, r.ExitBytes)

		compiled := map[int]bool{}
		for _, f := range st.Funcs {
			compiled[f.PreorderIndex] = true
		}

		for _, f := range def.Funcs {
			if !compiled[f.PreorderIndex] {
				reason := "?"

				for _, s := range st.Skipped {
					if s.PreorderIndex == f.PreorderIndex {
						reason = s.Reason
						if i := strings.Index(reason, ":"); i > 0 {
							reason = reason[:i]
						}
					}
				}

				lostFuncs[reason]++
			}
		}

		defBytes += len(def.Wasm)
		strBytes += len(st.Wasm)
		defFuncs += len(def.Funcs)
		strFuncs += len(st.Funcs)

		mergeDeoptReport(&all, r)
	}

	t.Logf("TOTAL: funcs %d -> %d (lost under stress: %v), module %d -> %d bytes (+%.1f%%)",
		defFuncs, strFuncs, lostFuncs, defBytes, strBytes, 100*float64(strBytes-defBytes)/float64(defBytes))
	t.Logf("TOTAL: bodies %d (fast-ABI %d, dispatcher %d), boundaries %d, sites %d (%.2f%%), excluded %v",
		all.Funcs, all.FastABIFuncs, all.DispatcherFuncs, all.Boundaries, all.Sites,
		100*float64(all.Sites)/float64(all.Boundaries), all.Excluded)
	t.Logf("TOTAL: states %d (%.2f per site), check %d bytes (%.1f/site), spill %d bytes (%.1f/site), exits %d bytes (%.1f/body)",
		all.States, float64(all.States)/float64(all.Sites),
		all.CheckBytes, float64(all.CheckBytes)/float64(all.Sites),
		all.SpillBytes, float64(all.SpillBytes)/float64(all.Sites),
		all.ExitBytes, float64(all.ExitBytes)/float64(all.Funcs))
	t.Logf("live slots per site, all args+vars+stack: %s", histogram(all.LiveSlots))
	t.Logf("live slots per site, with bytecode liveness: %s", histogram(all.LiveSlotsLiveness))
	t.Logf("captured variables per site (moved from var_refs): %s", histogram(all.CapturedSlots))
}

func mergeDeoptReport(dst, src *baseline.DeoptStressReport) {
	dst.Funcs += src.Funcs
	dst.FastABIFuncs += src.FastABIFuncs
	dst.DispatcherFuncs += src.DispatcherFuncs
	dst.Boundaries += src.Boundaries
	dst.Sites += src.Sites
	dst.States += src.States
	dst.CheckBytes += src.CheckBytes
	dst.SpillBytes += src.SpillBytes
	dst.ExitBytes += src.ExitBytes
	dst.LiveSlots = append(dst.LiveSlots, src.LiveSlots...)
	dst.LiveSlotsLiveness = append(dst.LiveSlotsLiveness, src.LiveSlotsLiveness...)
	dst.CapturedSlots = append(dst.CapturedSlots, src.CapturedSlots...)

	if dst.Excluded == nil {
		dst.Excluded = map[string]int{}
	}

	for k, v := range src.Excluded {
		dst.Excluded[k] += v
	}
}

// histogram summarizes v: mean, percentiles, and counts in power-of-two
// buckets.
func histogram(v []int) string {
	if len(v) == 0 {
		return "none"
	}

	s := slices.Clone(v)
	sort.Ints(s)

	total := 0
	for _, x := range s {
		total += x
	}

	pct := func(p float64) int { return s[min(len(s)-1, int(p*float64(len(s))))] }

	buckets := map[int]int{}

	for _, x := range s {
		b := 0
		for (1 << b) <= x {
			b++
		}

		buckets[b]++
	}

	var parts []string

	for _, b := range slices.Sorted(maps.Keys(buckets)) {
		label := "0"
		if b > 0 {
			label = fmt.Sprintf("%d-%d", 1<<(b-1), (1<<b)-1)
		}

		parts = append(parts, fmt.Sprintf("%s:%.1f%%", label, 100*float64(buckets[b])/float64(len(s))))
	}

	return fmt.Sprintf("n=%d mean=%.1f p50=%d p90=%d p99=%d max=%d [%s]",
		len(s), float64(total)/float64(len(s)), pct(0.5), pct(0.9), pct(0.99), s[len(s)-1], strings.Join(parts, " "))
}
