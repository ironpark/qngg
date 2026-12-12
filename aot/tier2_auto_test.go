package aot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/unit"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tier2TypedArraySrc = `
function f64_saxpy(k, x, y) {
	const n = x.length < y.length ? x.length : y.length;
	for (let i = 0; i < n; i++) y[i] = k * x[i] + y[i];
	return n;
}

function f64_add(a, b, c) {
	const n = a.length;
	for (let i = 0; i < n; i++) c[i] = a[i] + b[i];
	return n;
}

function f64_sum(arr) {
	let s = 0;
	for (let i = 0; i < arr.length; i++) s += arr[i];
	return s;
}

function f64_dot(a, b) {
	const n = a.length < b.length ? a.length : b.length;
	let s = 0;
	for (let i = 0; i < n; i++) s += a[i] * b[i];
	return s;
}

function runKernels() {
	// Include odd tail length (131) to exercise SIMD128 main loop + scalar tail
	// and 4x unroll main loop + scalar tail.
	const n = 131;
	const a = new Float64Array(n);
	const b = new Float64Array(n);
	const c = new Float64Array(n);
	for (let i = 0; i < n; i++) {
		a[i] = (i - 65) * 0.375;
		b[i] = (i + 1) * 1.125;
	}
	let acc = 0;
	for (let r = 0; r < 12; r++) {
		f64_add(a, b, c);
		f64_saxpy(0.25, a, b);
		acc += f64_sum(c);
		acc += f64_dot(a, b);
	}
	return acc;
}
runKernels();
`

func TestTier2AutoTypedArraySIMDAndUnroll(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Reference bit-exact result on plain QuickJS interpreter.
	rtRef, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	want, err := rtRef.EvalAs[float64](ctx, tier2TypedArraySrc, qngg.WithFilename("ref.js"))
	require.NoError(t, err)
	require.NoError(t, rtRef.Close())

	t.Run("EvalBaseline", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := EvalBaseline(ctx, rt, tier2TypedArraySrc, BaselineConfig{Filename: "t2_base.js"})
		require.NoError(t, err)
		got := v.Float64()
		v.Free()

		assert.Equal(t, math.Float64bits(want), math.Float64bits(got), "EvalBaseline Tier 2 SIMD must be bit-exact")
		assert.GreaterOrEqual(t, b.Stats().Tier2Functions, 4, "expected saxpy, add, sum, dot to promote to Tier 2")
		assert.GreaterOrEqual(t, b.Stats().CompiledFunctions, 5)

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)
		require.NoError(t, b.Close())
		assert.Equal(t, 0, host.Table().Allocated())
	})

	t.Run("EnableTierUp", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 4})
		require.NoError(t, err)

		got, err := rt.EvalAs[float64](ctx, tier2TypedArraySrc, qngg.WithFilename("t2_tiered.js"))
		require.NoError(t, err)
		assert.Equal(t, math.Float64bits(want), math.Float64bits(got), "EnableTierUp Tier 2 SIMD must be bit-exact")

		st := ctrl.Stats()
		assert.GreaterOrEqual(t, st.Tier2Functions, 4, "expected hot TypedArray kernels to promote to Tier 2")
		assert.GreaterOrEqual(t, st.CompiledFunctions, 4)

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)
		require.NoError(t, ctrl.Close())
		assert.Equal(t, 0, host.Table().Allocated())
	})

	t.Run("WithAOT", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(
			qngg.WithLeakCheck(),
			WithAOT(WithThreshold(4)),
		)
		require.NoError(t, err)

		got, err := rt.EvalAs[float64](ctx, tier2TypedArraySrc, qngg.WithFilename("t2_withaot.js"))
		require.NoError(t, err)
		assert.Equal(t, math.Float64bits(want), math.Float64bits(got))
		require.NoError(t, rt.Close())
	})
}

const tier2TrigSrc = `
function trigLoop(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) {
		s += Math.sin(i * 0.001) * Math.cos(i * 0.002) + Math.pow(i * 0.001, 1.5) + Math.log(i);
	}
	return s;
}

function trigOne(x) {
	return Math.sin(x) + Math.cos(x) + Math.tan(x * 0.25) + Math.exp(x * 0.1) + Math.log(x + 2);
}

let total = 0;
for (let r = 0; r < 8; r++) {
	total += trigLoop(500) + trigOne(r * 0.15 + 0.1);
}
total;
`

func TestTier2AutoFastMathAndExactBitIdentical(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rtRef, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	want, err := rtRef.EvalAs[float64](ctx, tier2TrigSrc, qngg.WithFilename("trig_ref.js"))
	require.NoError(t, err)
	require.NoError(t, rtRef.Close())

	t.Run("EvalBaseline_Exact_0ULP", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := EvalBaseline(ctx, rt, tier2TrigSrc, BaselineConfig{Filename: "trig_exact.js", FastMath: false})
		require.NoError(t, err)
		got := v.Float64()
		v.Free()

		assert.Equal(t, math.Float64bits(want), math.Float64bits(got), "default FastMath=false must be 0-ULP bit-identical")
		assert.Equal(t, 1, b.Stats().Tier2Functions, "expected trigLoop to promote to exact Tier 2")
		require.NoError(t, b.Close())
	})

	t.Run("EvalBaseline_FastMath", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := EvalBaseline(ctx, rt, tier2TrigSrc, BaselineConfig{Filename: "trig_fast.js", FastMath: true})
		require.NoError(t, err)
		got := v.Float64()
		v.Free()

		assert.InDelta(t, want, got, math.Abs(want)*1e-11, "FastMath result must stay within 1e-11 relative error")
		assert.Equal(t, 2, b.Stats().Tier2Functions, "expected both trigLoop and trigOne to promote under FastMath=true")
		require.NoError(t, b.Close())
	})

	t.Run("EnableTierUp_Exact_0ULP", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 3, FastMath: false})
		require.NoError(t, err)

		got, err := rt.EvalAs[float64](ctx, tier2TrigSrc, qngg.WithFilename("tiered_exact.js"))
		require.NoError(t, err)
		assert.Equal(t, math.Float64bits(want), math.Float64bits(got), "tiered FastMath=false must be 0-ULP bit-identical")
		assert.Equal(t, 1, ctrl.Stats().Tier2Functions)
		require.NoError(t, ctrl.Close())
	})

	t.Run("EnableTierUp_FastMath", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 3, FastMath: true})
		require.NoError(t, err)

		got, err := rt.EvalAs[float64](ctx, tier2TrigSrc, qngg.WithFilename("tiered_fast.js"))
		require.NoError(t, err)
		assert.InDelta(t, want, got, math.Abs(want)*1e-11)
		assert.Equal(t, 2, ctrl.Stats().Tier2Functions)
		require.NoError(t, ctrl.Close())
	})

	t.Run("WithAOT_WithFastMath", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(
			qngg.WithLeakCheck(),
			WithAOT(WithThreshold(3), WithFastMath()),
		)
		require.NoError(t, err)

		got, err := rt.EvalAs[float64](ctx, tier2TrigSrc, qngg.WithFilename("withaot_fast.js"))
		require.NoError(t, err)
		assert.InDelta(t, want, got, math.Abs(want)*1e-11)
		require.NoError(t, rt.Close())
	})

	t.Run("BindShared_FastMath", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		mod, binding, err := Load(ctx, rt, "bind_fast.js", `
			function trigLoop(n) {
				let s = 0;
				for (let i = 1; i <= n; i++) {
					s += Math.sin(i * 0.001) * Math.cos(i * 0.002) + Math.pow(i * 0.001, 1.5) + Math.log(i);
				}
				return s;
			}
		`, Config{FastMath: true}, BindConfig{TrustedBindings: true, SharedMemory: true})
		require.NoError(t, err)
		defer func() { require.NoError(t, mod.Close()) }()
		defer func() { require.NoError(t, binding.Close()) }()

		assert.Nil(t, binding.inst, "expected pure shared-memory Tier 2 binding")

		got, err := rt.EvalAs[float64](ctx, `trigLoop(500)`, qngg.WithFilename("call.js"))
		require.NoError(t, err)
		assert.Greater(t, got, 2000.0)
		assert.Equal(t, uint64(1), binding.Stats().NativeCalls)
	})
}

func TestTier2AutoGuardMissAndAliasingFallback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		function saxpy(k, x, y) {
			const n = x.length < y.length ? x.length : y.length;
			for (let i = 0; i < n; i++) y[i] = k * x[i] + y[i];
			return n;
		}
		function sumN(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += i;
			return s;
		}
		function firstOrZero(a) {
			let s = 0;
			for (let i = 0; i < 1; i++) s = a[i];
			return s;
		}

		// Warm up past tier-up threshold with valid Float64Array / numeric calls.
		const wx = new Float64Array([1, 2, 3, 4, 5, 6]);
		const wy = new Float64Array([0, 0, 0, 0, 0, 0]);
		for (let i = 0; i < 10; i++) {
			saxpy(1, wx, wy);
			sumN(10);
			firstOrZero(wx);
		}

		const results = [];

		// 1. Non-numeric string argument -> guard miss fallback.
		const y1 = new Float64Array([10, 20, 30, 40]);
		const x1 = new Float64Array([1, 2, 3, 4]);
		results.push(saxpy("2", x1, y1), Array.from(y1));
		results.push(sumN("6"));

		// 2. Side-effecting valueOf() object -> must execute valueOf() exactly once!
		let voCalls = 0;
		const voObj = { valueOf() { voCalls++; return 5; } };
		results.push(sumN(voObj), voCalls);

		// 3. Wrong TypedArray types & regular Array -> guard miss fallback.
		const i32a = new Int32Array([1, 2, 3, 4]);
		const i32b = new Int32Array([10, 20, 30, 40]);
		results.push(saxpy(3, i32a, i32b), Array.from(i32b));

		const f32a = new Float32Array([1, 2, 3, 4]);
		const f32b = new Float32Array([5, 6, 7, 8]);
		results.push(saxpy(2, f32a, f32b), Array.from(f32b));

		const plainA = [1, 2, 3];
		const plainB = [4, 5, 6];
		results.push(saxpy(10, plainA, plainB), plainB);

		// 4. Detached ArrayBuffer -> guard miss fallback (length 0).
		const dab = new ArrayBuffer(32);
		const dview = new Float64Array(dab);
		dab.transfer();
		results.push(saxpy(2, dview, y1), firstOrZero(dview) === undefined);

		// 5. Resizable ArrayBuffer -> guard miss fallback.
		const rab = new ArrayBuffer(24, { maxByteLength: 64 });
		const rview = new Float64Array(rab);
		rview.set([1, 2, 3]);
		results.push(saxpy(2, rview, rview), Array.from(rview));

		// 6. Aliased overlapping Float64Array subarrays -> SIMD alias guard falls
		//    back to exact sequential scalar loop (sub2[i] writes into sub1[i+1]!).
		const backing = new Float64Array([1, 2, 3, 4, 5, 6, 7, 8]);
		const sub1 = backing.subarray(1, 7); // [2, 3, 4, 5, 6, 7]
		const sub2 = backing.subarray(2, 8); // [3, 4, 5, 6, 7, 8]
		saxpy(10, sub1, sub2);
		results.push(Array.from(backing));

		// 7. Missing args, extra args, constructor call, and OOB read.
		results.push(sumN());
		results.push(sumN(6, "ignored", {}));
		results.push(typeof (new sumN(5)));
		results.push(firstOrZero(new Float64Array(0)) === undefined);

		// 8. Normal native calls after all guard misses still work cleanly.
		const okX = new Float64Array([1, 2, 3, 4, 5]);
		const okY = new Float64Array([10, 20, 30, 40, 50]);
		saxpy(2, okX, okY);
		results.push(Array.from(okY), sumN(11));

		JSON.stringify(results);
	`

	rtRef, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	want, err := rtRef.EvalAs[string](ctx, script, qngg.WithFilename("guard_ref.js"))
	require.NoError(t, err)
	require.NoError(t, rtRef.Close())

	t.Run("EvalBaseline", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := EvalBaseline(ctx, rt, script, BaselineConfig{Filename: "guard_base.js"})
		require.NoError(t, err)
		got := v.String()
		v.Free()

		assert.Equal(t, want, got)
		assert.GreaterOrEqual(t, b.Stats().Tier2Functions, 3)
		require.NoError(t, b.Close())
	})

	t.Run("EnableTierUp", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 4})
		require.NoError(t, err)

		got, err := rt.EvalAs[string](ctx, script, qngg.WithFilename("guard_tiered.js"))
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.GreaterOrEqual(t, ctrl.Stats().Tier2Functions, 3)
		require.NoError(t, ctrl.Close())
	})
}

// tier2ClosureReadSrc exercises Tier 2 promotion of closures that only read
// numeric captured variables: values are reloaded from var_refs on every
// entry (outer mutation between calls), non-number captures decline to the
// interpreter, a captured-variable write keeps a closure off Tier 2, and an
// uninitialized (TDZ) capture throws from the interpreter.
const tier2ClosureReadSrc = `
function makeKernels(scale, n) {
	let bias = 0.5;
	function axpb(x, y) {
		for (let i = 0; i < n; i++) y[i] = scale * x[i] + bias;
		return n;
	}
	function sumTo(k) {
		let s = 0;
		for (let i = 0; i < k; i++) s += i * scale + bias;
		return s;
	}
	function accumulate(arr) {
		for (let i = 0; i < arr.length; i++) bias += arr[i];
		return bias;
	}
	return {
		axpb, sumTo, accumulate,
		setBias(b) { bias = b; },
		setScale(s) { scale = s; },
	};
}

function makeTDZ() {
	function early(n) {
		let s = 0;
		for (let i = 0; i < n; i++) s += late;
		return s;
	}
	let r;
	try { r = early(3); } catch (e) { r = e.name; }
	let late = 2;
	return [r, early(3)];
}

const out = [];
const k = makeKernels(2, 8);
const x = new Float64Array(8), y = new Float64Array(8);
for (let i = 0; i < 8; i++) x[i] = i + 1;
for (let r = 0; r < 20; r++) {
	k.axpb(x, y);
	out.push(y[7], k.sumTo(10));
}

// The enclosing scope mutates captured variables between calls.
k.setBias(1.25);
k.axpb(x, y);
out.push(Array.from(y), k.sumTo(10));

// A closure writes a captured variable read by the promoted ones.
out.push(k.accumulate(new Float64Array([1, 2])), k.sumTo(5));

// Non-number captures decline to the interpreter.
k.setScale("3");
k.axpb(x, y);
out.push(Array.from(y), k.sumTo(4));
k.setBias("!");
out.push(k.sumTo(3));
k.setScale(undefined);
out.push(k.sumTo(2));

// Numbers again: back on Tier 2.
k.setScale(4);
k.setBias(-0.5);
k.axpb(x, y);
out.push(Array.from(y), k.sumTo(6));

// A second closure instance sees its own captured values.
const k2 = makeKernels(0.5, 4);
k2.axpb(x, y);
out.push(Array.from(y), k2.sumTo(7), k.sumTo(7));

out.push(makeTDZ());
JSON.stringify(out);
`

func TestTier2AutoClosureReads(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rtRef, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	want, err := rtRef.EvalAs[string](ctx, tier2ClosureReadSrc, qngg.WithFilename("closure_ref.js"))
	require.NoError(t, err)
	require.NoError(t, rtRef.Close())
	require.Contains(t, want, "ReferenceError")

	t.Run("Candidates", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()

		prog, err := rt.Compile(tier2ClosureReadSrc, qngg.WithFilename("closure_cands.js"))
		require.NoError(t, err)

		file, err := qjsbc.Decode(prog.Bytes(), qjsbc.Limits{})
		require.NoError(t, err)

		cands := collectTier2Candidates(file, tier2AutoOptions{})
		names := make([]string, 0, len(cands))

		for _, c := range cands {
			names = append(names, c.debug)
		}

		assert.Subset(t, names, []string{"axpb", "sumTo", "early"})
		assert.NotContains(t, names, "accumulate", "a closure writing a captured variable must be pre-filtered")

		synth, byBindName := buildTier2SynthFile(file, cands)
		res, err := unit.Compile(synth, unit.Options{CaptureReads: true})
		require.NoError(t, err)

		selected := func(evidence bool) map[string][]int {
			specs, candByIdx := selectTier2Specs(res, byBindName, tier2SelectOptions{typedArrayEvidence: evidence})
			got := make(map[string][]int, len(specs))

			for _, s := range specs {
				got[candByIdx[s.FuncIndex].debug] = s.Captures
			}

			return got
		}

		withTA := selected(true)
		assert.Len(t, withTA["axpb"], 3, "axpb reads scale, n and bias")
		assert.Len(t, withTA["sumTo"], 2, "sumTo reads scale and bias")
		assert.Len(t, withTA["early"], 1, "early reads late")

		// Without Float64Array evidence a closure with array parameters stays
		// on Baseline (a guard miss would decline to the interpreter).
		noTA := selected(false)
		assert.NotContains(t, noTA, "axpb")
		assert.Contains(t, noTA, "sumTo")
		assert.Contains(t, noTA, "early")
	})

	t.Run("EvalBaseline", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := EvalBaseline(ctx, rt, tier2ClosureReadSrc, BaselineConfig{Filename: "closure_base.js"})
		require.NoError(t, err)
		got := v.String()
		v.Free()

		assert.Equal(t, want, got)
		assert.Equal(t, 3, b.Stats().Tier2Functions, "expected axpb, sumTo and early on Tier 2")

		// The guards really ran the Tier 2 bodies with the captured values
		// (>= 20 axpb + 20 sumTo warm-up calls), and declined on the
		// non-number and TDZ captures (axpb and sumTo with scale "3", sumTo
		// with bias "!" and scale undefined, early before late is set).
		native, declines, _ := b.tier2Counters()
		assert.GreaterOrEqual(t, native, uint64(40))
		assert.GreaterOrEqual(t, declines, uint64(5))
		require.NoError(t, b.Close())
	})

	t.Run("EnableTierUp", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 4})
		require.NoError(t, err)

		got, err := rt.EvalAs[string](ctx, tier2ClosureReadSrc, qngg.WithFilename("closure_tiered.js"))
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.GreaterOrEqual(t, ctrl.Stats().Tier2Functions, 1, "expected the hot sumTo closure on Tier 2")
		require.NoError(t, ctrl.Close())
	})
}

// tier2Counters reads the shared Tier 2 module's guard counters.
func (b *BaselineBinding) tier2Counters() (native, declines, deopts uint64) {
	if b.tier2Inst == nil {
		return 0, 0, 0
	}

	st := b.host.Store()

	return readSharedCounter(st, b.tier2Inst, wasmgen.SharedExportNativeCalls),
		readSharedCounter(st, b.tier2Inst, wasmgen.SharedExportGuardDeclines),
		readSharedCounter(st, b.tier2Inst, wasmgen.SharedExportDeoptBailouts)
}

func TestTier2AutoCacheKeySeparationAndCorruption(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cache := newMemBaselineCache()

	// 1. Verify FastMath=false and FastMath=true never collide in EvalBaseline.
	runBase := func(fastMath bool) (float64, BaselineStats) {
		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := EvalBaseline(ctx, rt, tier2TrigSrc, BaselineConfig{
			Filename: "cache_sep.js",
			Cache:    cache,
			FastMath: fastMath,
		})
		require.NoError(t, err)
		got := v.Float64()
		v.Free()
		st := b.Stats()
		require.NoError(t, b.Close())

		return got, st
	}

	gotExact1, stExact1 := runBase(false)
	assert.False(t, stExact1.CacheHit)
	assert.Equal(t, 1, stExact1.Tier2Functions)

	gotExact2, stExact2 := runBase(false)
	assert.True(t, stExact2.CacheHit)
	assert.Equal(t, math.Float64bits(gotExact1), math.Float64bits(gotExact2))

	gotFast1, stFast1 := runBase(true)
	assert.False(t, stFast1.CacheHit, "FastMath=true must not collide with FastMath=false cache entry")
	assert.Equal(t, 2, stFast1.Tier2Functions)

	gotFast2, stFast2 := runBase(true)
	assert.True(t, stFast2.CacheHit)
	assert.Equal(t, math.Float64bits(gotFast1), math.Float64bits(gotFast2))

	// 2. Verify FastMath=false and FastMath=true never collide in EnableTierUp.
	tieredCache := newMemBaselineCache()
	runTiered := func(fastMath bool) TieredStats {
		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		ctrl, err := EnableTierUp(rt, TieredConfig{
			Threshold: 3,
			Cache:     tieredCache,
			FastMath:  fastMath,
		})
		require.NoError(t, err)

		_, err = rt.EvalAs[float64](ctx, tier2TrigSrc, qngg.WithFilename("tiered_cache_sep.js"))
		require.NoError(t, err)
		st := ctrl.Stats()
		require.NoError(t, ctrl.Close())

		return st
	}

	tsExact1 := runTiered(false)
	assert.Equal(t, 0, tsExact1.CacheHits)
	assert.Equal(t, 1, tsExact1.Tier2Functions)

	tsExact2 := runTiered(false)
	assert.Equal(t, tsExact1.TierUpEvents, tsExact2.CacheHits)
	assert.Equal(t, 1, tsExact2.Tier2Functions)

	tsFast1 := runTiered(true)
	assert.Equal(t, 0, tsFast1.CacheHits, "tiered FastMath=true must not hit FastMath=false cache")
	assert.Equal(t, 2, tsFast1.Tier2Functions)

	tsFast2 := runTiered(true)
	assert.Equal(t, tsFast1.TierUpEvents, tsFast2.CacheHits)
	assert.Equal(t, 2, tsFast2.Tier2Functions)

	// 3. Corrupt all QT21 entries in cache and verify graceful recovery + error reporting.
	corrupted := 0

	cache.mu.Lock()
	for k, v := range cache.m {
		if len(v) >= len(tier2SharedArtifactMagic) && string(v[:len(tier2SharedArtifactMagic)]) == tier2SharedArtifactMagic {
			cache.m[k] = []byte("QT21\x80bad")
			corrupted++
		}
	}
	cache.mu.Unlock()
	require.Positive(t, corrupted)
	_ = cache.takeErrors()

	gotHealed, stHealed := runBase(true)
	assert.False(t, stHealed.CacheHit)
	assert.Equal(t, math.Float64bits(gotFast1), math.Float64bits(gotHealed))
	errs := cache.takeErrors()
	require.NotEmpty(t, errs)
	assert.ErrorIs(t, errs[0], errCacheArtifact)

	_, stHealed2 := runBase(true)
	assert.True(t, stHealed2.CacheHit)
	assert.Empty(t, cache.takeErrors())

	// 4. Unit-test tier2SharedCacheKey dimensions directly.
	abi := aotbridge.ABIOffsets{Version: 1, FieldCount: 99, Hash: 0xfeedfacecafebeef}
	baseOpt := tier2AutoOptions{}
	baseKey := tier2SharedCacheKey(abi, "prof-a", []byte{1, 2, 3}, baseOpt)

	assert.Equal(t, baseKey, tier2SharedCacheKey(abi, "prof-a", []byte{1, 2, 3}, baseOpt))
	assert.NotEqual(t, baseKey, tier2SharedCacheKey(abi, "prof-a", []byte{1, 2, 3}, tier2AutoOptions{fastMath: true}))
	assert.NotEqual(t, baseKey, tier2SharedCacheKey(abi, "prof-a", []byte{1, 2, 3}, tier2AutoOptions{detached: true}))
	assert.NotEqual(t, baseKey, tier2SharedCacheKey(abi, "prof-a", []byte{1, 2, 3}, tier2AutoOptions{disableInterrupts: true}))
	assert.NotEqual(t, baseKey, tier2SharedCacheKey(abi, "prof-a", []byte{1, 2, 3}, tier2AutoOptions{disableStackCheck: true}))
	assert.NotEqual(t, baseKey, tier2SharedCacheKey(abi, "prof-a", []byte{1, 2, 3}, tier2AutoOptions{skipPreorder: map[int]bool{1: true}}))
	assert.NotEqual(t, baseKey, tier2SharedCacheKey(abi, "prof-b", []byte{1, 2, 3}, baseOpt))
	assert.NotEqual(t, baseKey, tier2SharedCacheKey(aotbridge.ABIOffsets{Version: 1, FieldCount: 99, Hash: 1}, "prof-a", []byte{1, 2, 3}, baseOpt))
}

func TestTier2AutoInterruptionAndSnapshotRestore(t *testing.T) {
	t.Parallel()

	for _, strict := range []bool{false, true} {
		modeName := "fast"
		mode := qngg.InterruptDefault

		if strict {
			modeName = "strict"
			mode = qngg.InterruptStrict
		}

		t.Run("Interrupt_EvalBaseline_"+modeName, func(t *testing.T) {
			t.Parallel()

			rt, err := qngg.New(qngg.WithInterruption(mode), qngg.WithLeakCheck())
			require.NoError(t, err)
			defer func() { require.NoError(t, rt.Close()) }()

			v, b, err := EvalBaseline(context.Background(), rt, `
				function spinSum(n) {
					let s = 0;
					for (let i = 0; i < n; i++) s += i;
					return s;
				}
				spinSum(10);
			`, BaselineConfig{Filename: "spin_t2.js"})
			require.NoError(t, err)
			assert.Equal(t, int64(45), v.Int64())
			v.Free()
			assert.Equal(t, 1, b.Stats().Tier2Functions)
			defer func() { require.NoError(t, b.Close()) }()

			tctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()

			_, err = rt.Eval(tctx, `spinSum(1e15);`, qngg.WithFilename("timeout.js"))
			require.ErrorIs(t, err, qngg.ErrInterrupted)
		})

		t.Run("Interrupt_EnableTierUp_"+modeName, func(t *testing.T) {
			t.Parallel()

			rt, err := qngg.New(qngg.WithInterruption(mode), qngg.WithLeakCheck())
			require.NoError(t, err)
			defer func() { require.NoError(t, rt.Close()) }()

			ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 3})
			require.NoError(t, err)
			defer func() { require.NoError(t, ctrl.Close()) }()

			got, err := rt.EvalAs[int64](context.Background(), `
				function spinSum(n) {
					let s = 0;
					for (let i = 0; i < n; i++) s += i;
					return s;
				}
				spinSum(1) + spinSum(2) + spinSum(3) + spinSum(4);
			`, qngg.WithFilename("warm_spin.js"))
			require.NoError(t, err)
			assert.Equal(t, int64(10), got)
			assert.Equal(t, 1, ctrl.Stats().Tier2Functions)

			tctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()

			_, err = rt.Eval(tctx, `spinSum(1e15);`, qngg.WithFilename("timeout_tiered.js"))
			require.ErrorIs(t, err, qngg.ErrInterrupted)
		})
	}

	t.Run("SnapshotRestoreSafety", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := EvalBaseline(ctx, rt, `
			function f64_sum(arr) {
				let s = 0;
				for (let i = 0; i < arr.length; i++) s += arr[i];
				return s;
			}
			globalThis.f64_sum = f64_sum;
			f64_sum(new Float64Array([1, 2, 3, 4]));
		`, BaselineConfig{Filename: "snap_t2.js"})
		require.NoError(t, err)
		assert.Equal(t, 10.0, v.Float64())
		v.Free()
		assert.Equal(t, 1, b.Stats().Tier2Functions)

		snap, err := rt.Snapshot()
		require.NoError(t, err)

		// Closing stale binding after Snapshot is safe and idempotent.
		require.NoError(t, b.Close())
		require.NoError(t, b.Close())

		// Restore into fresh runtime with WithAOT and re-promote f64_sum to Tier 2.
		rt2, err := snap.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt2.Close()) }()

		ctrl2, err := EnableTierUp(rt2, TieredConfig{Threshold: 3})
		require.NoError(t, err)

		got2, err := rt2.EvalAs[float64](ctx, `
			const a = new Float64Array([10, 20, 30, 40]);
			let total = 0;
			for (let i = 0; i < 6; i++) total += f64_sum(a);
			total;
		`, qngg.WithFilename("snap_run.js"))
		require.NoError(t, err)
		assert.Equal(t, 600.0, got2)
		assert.Equal(t, 1, ctrl2.Stats().Tier2Functions)
		require.NoError(t, ctrl2.Close())

		// In-place Restore on original runtime also works cleanly.
		require.NoError(t, rt.Restore(snap))
		gotBase, err := rt.EvalAs[float64](ctx, `f64_sum(new Float64Array([5, 6]))`, qngg.WithFilename("after_restore.js"))
		require.NoError(t, err)
		assert.Equal(t, 11.0, gotBase)
	})
}

func BenchmarkTier2AutoSIMD(b *testing.B) {
	ctx := context.Background()

	const (
		n    = 16384
		reps = 64
	)

	const src = `
		function f64_saxpy(k, x, y, reps) {
			const n = x.length < y.length ? x.length : y.length;
			for (let r = 0; r < reps; r++) {
				for (let i = 0; i < n; i++) y[i] = k * x[i] + y[i];
			}
			return n;
		}
		function f64_add(a, b, c, reps) {
			const n = a.length < b.length ? a.length : b.length;
			const m = n < c.length ? n : c.length;
			for (let r = 0; r < reps; r++) {
				for (let i = 0; i < m; i++) c[i] = a[i] + b[i];
			}
			return m;
		}
		globalThis.__x = new Float64Array(16384);
		globalThis.__y = new Float64Array(16384);
		globalThis.__z = new Float64Array(16384);
		for (let i = 0; i < 16384; i++) { __x[i] = 1.0001; __y[i] = 0.5; __z[i] = 0; }
	`

	benchMode := func(b *testing.B, modeName string, setup func(*testing.B) (*qngg.Runtime, func())) {
		b.Run(modeName, func(b *testing.B) {
			rt, cleanup := setup(b)
			defer cleanup()

			for _, kernel := range []struct {
				name string
				call string
			}{
				{"F64_SAXPY", "f64_saxpy(1.00001, __x, __y, 64)"},
				{"F64_Add", "f64_add(__x, __y, __z, 64)"},
			} {
				fn, err := rt.Eval(ctx, "() => "+kernel.call, qngg.WithFilename(kernel.name+".js"))
				if err != nil {
					b.Fatal(err)
				}
				defer fn.Free()

				// Warm up past tier-up threshold before timing.
				for range 6 {
					r, err := fn.Call(ctx, nil)
					if err != nil {
						b.Fatal(err)
					}
					r.Free()
				}

				b.Run(kernel.name, func(b *testing.B) {
					b.SetBytes(int64(n * reps * 8))

					for b.Loop() {
						r, err := fn.Call(ctx, nil)
						if err != nil {
							b.Fatal(err)
						}
						r.Free()
					}
				})
			}
		})
	}

	benchMode(b, "Interpreter", func(b *testing.B) (*qngg.Runtime, func()) {
		rt, err := qngg.New(qngg.WithInterruption(qngg.InterruptDisabled))
		if err != nil {
			b.Fatal(err)
		}

		v, err := rt.Eval(ctx, src, qngg.WithFilename("simd.js"))
		if err != nil {
			_ = rt.Close()
			b.Fatal(err)
		}
		v.Free()

		return rt, func() { _ = rt.Close() }
	})

	benchMode(b, "EvalBaseline_AutoTier2", func(b *testing.B) (*qngg.Runtime, func()) {
		rt, err := qngg.New(qngg.WithInterruption(qngg.InterruptDisabled))
		if err != nil {
			b.Fatal(err)
		}

		v, binding, err := EvalBaseline(ctx, rt, src, BaselineConfig{
			Filename:          "simd.js",
			DisableInterrupts: true,
		})
		if err != nil {
			_ = rt.Close()
			b.Fatal(err)
		}
		v.Free()

		if binding.Stats().Tier2Functions < 2 {
			_ = binding.Close()
			_ = rt.Close()
			b.Fatalf("expected >= 2 Tier 2 functions, got %d", binding.Stats().Tier2Functions)
		}

		return rt, func() { _ = binding.Close(); _ = rt.Close() }
	})

	benchMode(b, "WithAOT_AutoTier2", func(b *testing.B) (*qngg.Runtime, func()) {
		rt, err := qngg.New(
			qngg.WithInterruption(qngg.InterruptDisabled),
			WithAOT(WithThreshold(3), WithDisableInterrupts()),
		)
		if err != nil {
			b.Fatal(err)
		}

		v, err := rt.Eval(ctx, src, qngg.WithFilename("simd.js"))
		if err != nil {
			_ = rt.Close()
			b.Fatal(err)
		}
		v.Free()

		return rt, func() { _ = rt.Close() }
	})
}

func BenchmarkTier2AutoFastMath(b *testing.B) {
	ctx := context.Background()

	const trig100k = `
		function trig100k(n) {
			let s = 0;
			for (let i = 1; i <= n; i++) {
				s += Math.sin(i * 0.001) * Math.cos(i * 0.002) + Math.pow(i * 0.001, 1.5) + Math.log(i);
			}
			return s;
		}
	`

	runBench := func(b *testing.B, name string, setup func(*testing.B) (*qngg.Runtime, func())) {
		b.Run(name, func(b *testing.B) {
			rt, cleanup := setup(b)
			defer cleanup()

			fn, err := rt.Eval(ctx, `() => trig100k(100000)`, qngg.WithFilename("run_trig.js"))
			if err != nil {
				b.Fatal(err)
			}
			defer fn.Free()

			// Warm up past tier-up threshold.
			warmFn, err := rt.Eval(ctx, `() => trig100k(10)`, qngg.WithFilename("warm_trig.js"))
			if err != nil {
				b.Fatal(err)
			}
			for range 6 {
				r, err := warmFn.Call(ctx, nil)
				if err != nil {
					b.Fatal(err)
				}
				r.Free()
			}
			warmFn.Free()

			b.ResetTimer()

			for b.Loop() {
				r, err := fn.Call(ctx, nil)
				if err != nil {
					b.Fatal(err)
				}
				r.Free()
			}
		})
	}

	runBench(b, "Interpreter", func(b *testing.B) (*qngg.Runtime, func()) {
		rt, err := qngg.New(qngg.WithInterruption(qngg.InterruptDisabled))
		if err != nil {
			b.Fatal(err)
		}

		v, err := rt.Eval(ctx, trig100k, qngg.WithFilename("trig.js"))
		if err != nil {
			_ = rt.Close()
			b.Fatal(err)
		}
		v.Free()

		return rt, func() { _ = rt.Close() }
	})

	runBench(b, "EvalBaseline_Exact", func(b *testing.B) (*qngg.Runtime, func()) {
		rt, err := qngg.New(qngg.WithInterruption(qngg.InterruptDisabled))
		if err != nil {
			b.Fatal(err)
		}

		v, binding, err := EvalBaseline(ctx, rt, trig100k, BaselineConfig{
			Filename:          "trig.js",
			DisableInterrupts: true,
			FastMath:          false,
		})
		if err != nil {
			_ = rt.Close()
			b.Fatal(err)
		}
		v.Free()

		return rt, func() { _ = binding.Close(); _ = rt.Close() }
	})

	runBench(b, "EvalBaseline_FastMath", func(b *testing.B) (*qngg.Runtime, func()) {
		rt, err := qngg.New(qngg.WithInterruption(qngg.InterruptDisabled))
		if err != nil {
			b.Fatal(err)
		}

		v, binding, err := EvalBaseline(ctx, rt, trig100k, BaselineConfig{
			Filename:          "trig.js",
			DisableInterrupts: true,
			FastMath:          true,
		})
		if err != nil {
			_ = rt.Close()
			b.Fatal(err)
		}
		v.Free()

		return rt, func() { _ = binding.Close(); _ = rt.Close() }
	})

	runBench(b, "WithAOT_FastMath", func(b *testing.B) (*qngg.Runtime, func()) {
		rt, err := qngg.New(
			qngg.WithInterruption(qngg.InterruptDisabled),
			WithAOT(WithThreshold(3), WithDisableInterrupts(), WithFastMath()),
		)
		if err != nil {
			b.Fatal(err)
		}

		v, err := rt.Eval(ctx, trig100k, qngg.WithFilename("trig.js"))
		if err != nil {
			_ = rt.Close()
			b.Fatal(err)
		}
		v.Free()

		return rt, func() { _ = rt.Close() }
	})
}

// TestTier2CompilerVersionMatchesCodegenFingerprint ensures shared-memory
// Tier 2 Wasm emission changes prompt a tier2CompilerVersion bump so disk
// caches never serve stale native code.
func TestTier2CompilerVersionMatchesCodegenFingerprint(t *testing.T) {
	t.Parallel()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	abiOffsets, err := host.ABIOffsets()
	require.NoError(t, err)

	prog, err := rt.Compile(tier2TypedArraySrc, qngg.WithFilename("t2_fingerprint.js"))
	require.NoError(t, err)

	file, err := qjsbc.Decode(prog.Bytes(), qjsbc.Limits{})
	require.NoError(t, err)

	opt := tier2AutoOptions{fastMath: true}
	cands := collectTier2Candidates(file, opt)
	require.NotEmpty(t, cands)

	synth, byBindName := buildTier2SynthFile(file, cands)
	res, err := unit.Compile(synth, unit.Options{})
	require.NoError(t, err)

	// The EvalBaseline configuration: plain Array variants and Tier 1
	// fallback.
	module, plainIdx := addPlainArrayVariants(res.Module)
	specs, _ := selectTier2Specs(res, byBindName, tier2SelectOptions{
		fastMath: opt.fastMath, typedArrayEvidence: true, plainIdx: plainIdx,
	})
	require.NotEmpty(t, specs)
	require.True(t, slices.ContainsFunc(specs, func(s wasmgen.SharedFuncSpec) bool { return s.HasPlain }))

	out, err := wasmgen.EmitShared(module, sharedABIFromOffsets(abiOffsets), wasmgen.SharedConfig{
		FastMath: true,
		Funcs:    specs,
	})
	require.NoError(t, err)
	require.NotEmpty(t, out.Wasm)

	mirOut, err := wasmgen.EmitKernels(res.Module, plainIdx, sharedABIFromOffsets(abiOffsets), wasmgen.SharedConfig{
		FastMath: true,
		Funcs:    specs,
	})
	require.NoError(t, err)
	require.Equal(t, out, mirOut, "MIR lowering must preserve the shared artifact, including ERGs and SIMD tails")

	sum := sha256.Sum256(out.Wasm)
	gotDigest := hex.EncodeToString(sum[:])

	const (
		wantVersion = "tier2-shared-v3"
		wantDigest  = "a15dade12d396a57d301e8feba4a9efa7515353bfc4c8959e3bada5ab7deac58"
	)

	assert.Equal(t, wantVersion, tier2CompilerVersion,
		"tier2CompilerVersion changed; update wantVersion and wantDigest together")
	assert.Equal(t, wantDigest, gotDigest,
		"Tier 2 shared-memory Wasm codegen changed without bumping tier2CompilerVersion (%s); bump tier2CompilerVersion and update wantDigest to %s",
		tier2CompilerVersion, gotDigest)
}
