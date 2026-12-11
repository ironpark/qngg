package aot

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/require"
)

// TestMIRDeoptExitCost measures what MIR's deopt exits (per-guard spill
// and a shared exit, codegen/deopt.go) cost in module bytes and Cranelift
// time, on the workloads of TestMIRMeasure: the MIR modules without
// guards, with a type guard (CheckTag, never failing) before every op with
// an IC site and a tagged operand (the density O2 will have at most), and
// before every op with a tagged operand. It only runs with
// QNGG_MIR_MEASURE=1 (QNGG_MIR_MEASURE_ONLY selects workloads).
func TestMIRDeoptExitCost(t *testing.T) {
	if os.Getenv("QNGG_MIR_MEASURE") == "" {
		t.Skip("set QNGG_MIR_MEASURE=1")
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	defer mirGuards.Store(nil)

	variants := []struct {
		name   string
		guards *mir.DeoptStressOptions
	}{
		{"none", nil},
		{"ic", &mir.DeoptStressOptions{CheckTag: mir.TAny, Filter: func(_ *mir.Block, v *mir.Value) bool {
			return v != nil && v.Site >= 0
		}}},
		{"all", &mir.DeoptStressOptions{CheckTag: mir.TAny}},
	}

	type total struct {
		bytes  int
		cl     time.Duration
		guards int
	}

	sums := make([]total, len(variants))

	for _, w := range mirMeasureWorkloads(t) {
		if len(only) > 0 && !only[w.name] {
			continue
		}

		file, eng := mirDeoptMeasureLoad(t, w)

		var line []total

		for i, v := range variants {
			bytes, cl, guards := mirDeoptMeasureCompile(t, file, eng, v.guards)
			line = append(line, total{bytes, cl, guards})
			sums[i].bytes += bytes
			sums[i].cl += cl
			sums[i].guards += guards
		}

		t.Logf("%-14s %s", w.name, mirDeoptCostLine(line[0], line[1:], func(x total) (int, time.Duration, int) {
			return x.bytes, x.cl, x.guards
		}))
	}

	t.Logf("%-14s %s", "total", mirDeoptCostLine(sums[0], sums[1:], func(x total) (int, time.Duration, int) {
		return x.bytes, x.cl, x.guards
	}))
}

func mirDeoptCostLine[T any](base T, vs []T, get func(T) (int, time.Duration, int)) string {
	b0, c0, _ := get(base)
	s := fmt.Sprintf("none %d B %v", b0, c0.Round(time.Millisecond))

	for i, v := range vs {
		b, c, g := get(v)
		s += fmt.Sprintf("  %s: %d guards, bytes %s, Cranelift %s", []string{"ic", "all"}[i], g, pct(b, b0),
			pct(int(c), int(c0)))
	}

	return s
}

func pct(a, b int) string {
	if b == 0 {
		return "n/a"
	}

	return fmt.Sprintf("%+.1f%%", 100*float64(a-b)/float64(b))
}

// mirDeoptMeasureLoad compiles w to bytecode and returns it with an
// engine configured as the runtime's.
func mirDeoptMeasureLoad(t *testing.T, w mirWorkload) (*qjsbc.File, *wasmtime.Engine) {
	t.Helper()

	opts := []qngg.Option{}
	if w.stack > 0 {
		opts = append(opts, qngg.WithMaxStackSize(w.stack))
	}

	rt, err := qngg.New(opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	loaded, err := host.Loader().CompileAndLoad(context.Background(), w.file, w.src, 0)
	require.NoError(t, err)

	bc, err := loaded.Bytecode()
	loaded.Free()
	require.NoError(t, err)

	file, err := qjsbc.Decode(bc, qjsbc.Limits(w.limits))
	require.NoError(t, err)

	return file, host.Engine()
}

// mirDeoptMeasureCompile compiles file with MIR O0 and the guards g and
// returns the module's size, its median Cranelift time and the guards.
func mirDeoptMeasureCompile(
	t *testing.T, file *qjsbc.File, eng *wasmtime.Engine, g *mir.DeoptStressOptions,
) (bytes int, cl time.Duration, guards int) {
	t.Helper()

	mirGuards.Store(g)

	mirCounters.mu.Lock()
	before := mirCounters.Stress.Guards
	mirCounters.mu.Unlock()

	abi := rtabi.DefaultABI()
	opt := baseline.Options{EnableArrayFastPath: true, EnableICFastPath: true}
	opt.Alt = mirAlt(&abi, opt)

	out, err := baseline.Compile(file, abi, opt)
	require.NoError(t, err)

	const n = 3

	var ds []time.Duration

	for range n {
		t0 := time.Now()
		mod, err := wasmtime.NewModule(eng, out.Wasm)
		ds = append(ds, time.Since(t0))

		require.NoError(t, err)
		mod.Close()
	}

	slices.Sort(ds)

	mirCounters.mu.Lock()
	guards = mirCounters.Stress.Guards - before
	mirCounters.mu.Unlock()

	return len(out.Wasm), ds[n/2], guards
}
