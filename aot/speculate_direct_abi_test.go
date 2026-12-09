package aot_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func evalInterp(t *testing.T, ctx context.Context, script, filename string) string {
	t.Helper()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, err := rt.Eval(ctx, script, qngg.WithFilename(filename))
	require.NoError(t, err)
	out := v.String()
	v.Free()

	return out
}

func TestDirectABIIntraBatchAritiesAndMissingExtraArgs(t *testing.T) {
	ctx := context.Background()

	// Every callee contains a loop so the small-method inliner rejects it and
	// the call lowers to the lightweight direct Wasm ABI in Tier 1.5 batches.
	const script = `
		function sum0() {
			let s = 0;
			for (let i = 0; i < 3; i++) s += i;
			return s;
		}
		function sum1(a) {
			let s = a === undefined ? 100 : a;
			for (let i = 0; i < 2; i++) s += i;
			return s;
		}
		function sum2(a, b) {
			a = a === undefined ? 10 : a + 1; // mutable arg!
			let s = a + (b === undefined ? 20 : b);
			for (let i = 0; i < 2; i++) s += i;
			return s;
		}
		function sum3(a, b, c) {
			let s = (a || 0) + (b || 0) + (c || 0);
			for (let i = 0; i < 2; i++) s += i;
			return s;
		}
		function sum6(a, b, c, d, e, f) {
			let s = (a || 0) + (b || 0) + (c || 0) + (d || 0) + (e || 0) + (f || 0);
			for (let i = 0; i < 2; i++) s += i;
			return s;
		}
		function mutObjArg(o) {
			let acc = o.v;
			for (let i = 0; i < 2; i++) acc += i;
			o = { v: acc + 5 }; // overwrite RC formal arg
			return o.v;
		}
		let extraSideEffects = 0;
		function sideObj(n) {
			extraSideEffects += n;
			return { tag: "extra-" + n };
		}
		function callStep(i) {
			let total = 0;
			total += sum0();
			total += sum0(sideObj(1), sideObj(2)); // extra RC args with side effects
			total += sum1(i);
			total += sum1(); // missing arg -> undefined
			total += sum2(i, 5);
			total += sum2(i); // missing arg 2
			total += sum2(i, 5, sideObj(3), sideObj(4)); // extra RC args
			total += sum3(1, 2, 3);
			total += sum3(1); // 2 missing args
			total += sum6(1, 2, 3, 4, 5, 6);
			total += sum6(1, 2, 3, 4); // 2 missing args
			total += sum6(1, 2, 3, 4, 5, 6, sideObj(5), sideObj(6)); // extra args (>6)
			total += mutObjArg({ v: i });
			return total;
		}
		function runAll() {
			let total = 0;
			for (let i = 0; i < 30; i++) {
				total += callStep(i);
			}
			return total + ":" + extraSideEffects;
		}
		runAll();
	`

	want := evalInterp(t, ctx, script, "arities.js")

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	// Async coalesced batch (SpeculateThreshold > 16) so all callees land in a
	// shared Tier 1.5 Wasm module and hit fast direct-ABI intra-batch calls.
	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "arities.js",
		SpeculateThreshold: 20,
	})
	require.NoError(t, err)
	got := v.String()
	v.Free()
	assert.Equal(t, want, got)

	// Re-run until the async coalesced batch compiles & installs, then execute
	// again on the installed Tier 1.5 fast-ABI batch.
	runAll, err := rt.Get("runAll")
	require.NoError(t, err)

	deadline := time.Now().Add(2 * time.Second)
	for binding.Stats().SpeculatedFunctions == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)

		res, callErr := runAll.Call(ctx, nil)
		require.NoError(t, callErr)
		res.Free()
	}

	assert.Positive(t, binding.Stats().SpeculatedFunctions)

	// Reset extraSideEffects and verify exact parity on Tier 1.5 fast ABI.
	rst, err := rt.Eval(ctx, `extraSideEffects = 0; runAll();`, qngg.WithFilename("arities_post.js"))
	require.NoError(t, err)
	assert.Equal(t, want, rst.String())
	rst.Free()

	runAll.Free()
	require.NoError(t, binding.Close())
}

func TestDirectABISelfAndMutualRecursion(t *testing.T) {
	ctx := context.Background()

	const script = `
		function fib(n) {
			if (n <= 1) return n;
			return fib(n - 1) + fib(n - 2);
		}
		function ack(m, n) {
			if (m === 0) return n + 1;
			if (n === 0) return ack(m - 1, 1);
			return ack(m - 1, ack(m, n - 1));
		}
		function isEven(n) {
			if (n === 0) return true;
			return isOdd(n - 1);
		}
		function isOdd(n) {
			if (n === 0) return false;
			return isEven(n - 1);
		}
		function run() {
			let acc = 0;
			for (let i = 0; i < 10; i++) {
				acc += fib(14);
				acc += ack(3, 3);
				acc += isEven(40) ? 1 : 0;
				acc += isOdd(41) ? 1 : 0;
			}
			return acc;
		}
		run();
	`

	want := evalInterp(t, ctx, script, "recursion.js")

	for _, thresh := range []uint32{8, 20} {
		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)

		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
			Filename:           "recursion.js",
			SpeculateThreshold: thresh,
		})
		require.NoError(t, err)
		got := v.String()
		v.Free()
		assert.Equal(t, want, got, "initial run threshold=%d", thresh)

		// For async coalesced batches (thresh > 16), let the background worker
		// compile and install the shared batch, then re-execute on Tier 1.5.
		runFn, err := rt.Get("run")
		require.NoError(t, err)

		deadline := time.Now().Add(2 * time.Second)
		for binding.Stats().SpeculatedFunctions == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)

			res, callErr := runFn.Call(ctx, nil)
			require.NoError(t, callErr)
			assert.Equal(t, want, res.String(), "threshold=%d", thresh)
			res.Free()
		}

		// Execute once more after Tier 1.5 batch installation is confirmed.
		res, err := runFn.Call(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, want, res.String(), "post-spec threshold=%d", thresh)
		res.Free()
		runFn.Free()

		st := binding.Stats()
		assert.Positive(t, st.SpeculatedFunctions, "threshold=%d", thresh)

		require.NoError(t, binding.Close())
		rt.Close()
	}
}

func TestDirectABIStackOverflowCatchable(t *testing.T) {
	ctx := context.Background()

	const script = `
		function deepSelf(n) {
			if (n === 0) return 0;
			return deepSelf(n - 1) + 1;
		}
		function ping(n) {
			if (n === 0) return 0;
			return pong(n - 1) + 1;
		}
		function pong(n) {
			if (n === 0) return 0;
			return ping(n - 1) + 1;
		}
		// Warm up both self-recursive and mutually-recursive functions into Tier 1.5.
		let warm = 0;
		for (let i = 0; i < 40; i++) {
			warm += deepSelf(12) + ping(12);
		}
		let err1 = "none";
		try {
			deepSelf(-1);
		} catch (e) {
			err1 = e.name;
		}
		let err2 = "none";
		try {
			ping(-1);
		} catch (e) {
			err2 = e.name;
		}
		// Runtime must remain completely usable after catching stack overflows.
		const after = deepSelf(10) + ping(10);
		[warm, err1, err2, after].join("|");
	`

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "stackoverflow.js",
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	got := v.String()
	v.Free()
	require.NoError(t, binding.Close())

	assert.Equal(t, "960|RangeError|RangeError|20", got)
}

func TestDirectABIErrorStackParity(t *testing.T) {
	ctx := context.Background()

	const script = `
		// Leaf fast-ABI callee (contains loop -> not inlined) throwing via slow path
		// and via explicit new Error().
		function leafSlowThrow(x, y) {
			let acc = 0;
			for (let i = 0; i < 2; i++) acc += i;
			return x + y + acc;
		}
		function leafNewError(flag) {
			let acc = 0;
			for (let i = 0; i < 2; i++) acc += i;
			if (flag) throw new Error("leaf-boom");
			return acc;
		}
		// Unconditional-call chain (eagerFastFrame) and early-return recursion (lazyFrame).
		function midChain(flag) {
			return leafNewError(flag);
		}
		function outerChain(flag) {
			return midChain(flag);
		}
		function recThrow(n) {
			if (n === 0) throw new Error("rec-boom");
			return recThrow(n - 1);
		}
		function runTest() {
			for (let i = 0; i < 40; i++) {
				leafSlowThrow(1, 2);
				outerChain(false);
				try { recThrow(3); } catch (e) {}
			}
			let s1 = "", s2 = "", s3 = "";
			try { leafSlowThrow(1, 2n); } catch (e) { s1 = e.name + "|" + String(e.stack).trim(); }
			try { outerChain(true); } catch (e) { s2 = e.name + "|" + String(e.stack).trim(); }
			try { recThrow(4); } catch (e) { s3 = e.name + "|" + String(e.stack).trim(); }
			return s1 + "\n===\n" + s2 + "\n===\n" + s3;
		}
		runTest();
	`

	want := evalInterp(t, ctx, script, "direct_stack.js")

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "direct_stack.js",
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	got := v.String()
	v.Free()
	require.NoError(t, binding.Close())

	assert.Equal(t, want, got)
	assert.True(t, strings.Contains(got, "leafSlowThrow"))
	assert.True(t, strings.Contains(got, "outerChain") && strings.Contains(got, "midChain") && strings.Contains(got, "leafNewError"))
	assert.True(t, strings.Contains(got, "recThrow"))
}

func TestDirectABIMonkeyPatchAndSpecDeopt(t *testing.T) {
	ctx := context.Background()

	const script = `
		function Node(x, y) {
			this.x = x;
			this.y = y;
		}
		// Loop keeps method out of small-method inliner -> intra-batch fast ABI.
		Node.prototype.compute = function compute(k) {
			let s = this.x + this.y;
			for (let i = 0; i < k; i++) s += i;
			return s;
		};
		function selfRec(n) {
			if (n <= 0) return 0;
			return selfRec(n - 1) + 2;
		}
		function callNode(n, k) {
			return n.compute(k);
		}
		let sideEffectHits = 0;
		function deoptCallee(o) {
			const s = o.x + o.y;
			for (let i = 0; i < 2; i++) sideEffectHits += 0;
			sideEffectHits++;
			return s;
		}
		function callDeopt(o) {
			return deoptCallee(o);
		}
	`

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "monkey.js",
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	eval := func(code string) string {
		t.Helper()

		res, err := rt.Eval(ctx, code, qngg.WithFilename("step.js"))
		require.NoError(t, err)
		s := res.String()
		res.Free()

		return s
	}

	// Warm up into Tier 1.5.
	assert.Equal(t, "1240", eval(`
		const node = new Node(3, 4);
		let total = 0;
		for (let i = 0; i < 40; i++) {
			total += callNode(node, 3) + selfRec(7) + callDeopt(node);
		}
		total;
	`))

	// 1. Monkey-patch prototype method -> guard misses cleanly.
	assert.Equal(t, "99", eval(`
		Node.prototype.compute = function () { return 99; };
		callNode(new Node(3, 4), 3);
	`))

	// 2. Monkey-patch self-recursive global function while holding old reference.
	assert.Equal(t, "102", eval(`
		const origSelf = selfRec;
		selfRec = function (n) { return 100; };
		origSelf(5);
	`))

	// 3. Speculative numeric deopt inside fast-ABI callee: zero double side effects.
	assert.Equal(t, "ab:1", eval(`
		const before = sideEffectHits;
		const out = callDeopt(new Node("a", "b"));
		out + ":" + (sideEffectHits - before);
	`))

	// 4. Delete prototype method -> TypeError cleanly.
	_, err = rt.Eval(ctx, `delete Node.prototype.compute; callNode(new Node(1, 2), 1);`, qngg.WithFilename("del.js"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a function")
}

func TestDirectABINewTargetPreservation(t *testing.T) {
	ctx := context.Background()

	const script = `
		function nonFastReadsNewTarget() {
			return new.target === undefined ? "undef" : "defined";
		}
		function fastLeafHelper(x) {
			let s = x;
			for (let i = 0; i < 2; i++) s += i;
			return s;
		}
		function fastCallerHelper(x) {
			let s = x;
			for (let i = 0; i < 2; i++) s += i;
			return nonFastReadsNewTarget() + ":" + s;
		}
		function MyCtor(x) {
			const a = fastLeafHelper(x);
			const b = fastCallerHelper(x);
			this.res = a + "|" + b + "|" + (new.target === MyCtor);
		}
		let last = "";
		for (let i = 0; i < 40; i++) {
			last = new MyCtor(10).res;
		}
		last;
	`

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "new_target.js",
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	got := v.String()
	v.Free()
	require.NoError(t, binding.Close())

	assert.Equal(t, "11|undef:11|true", got)
}

func TestDirectABIInterruptionInRecursion(t *testing.T) {
	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	const script = `
		function slowFib(n) {
			if (n <= 1) return n;
			return slowFib(n - 1) + slowFib(n - 2);
		}
		// Warm up into Tier 1.5 fast-ABI self-recursion first.
		slowFib(15);
	`

	v, binding, err := aot.EvalBaseline(context.Background(), rt, script, aot.BaselineConfig{
		Filename:           "interrupt_rec.js",
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	slowFib, err := rt.Get("slowFib")
	require.NoError(t, err)
	defer slowFib.Free()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = slowFib.Call(ctx, nil, 45)
	elapsed := time.Since(start)
	require.ErrorIs(t, err, qngg.ErrInterrupted)
	assert.Less(t, elapsed, time.Second, "recursive fast-ABI call must interrupt promptly")
}

func TestDirectABITier1SelfRecursion(t *testing.T) {
	ctx := context.Background()

	const script = `
		function fib(n) {
			if (n <= 1) return n;
			return fib(n - 1) + fib(n - 2);
		}
		const nfeFib = function self(n) {
			if (n <= 1) return n;
			return self(n - 1) + self(n - 2);
		};
		function recThrow(n) {
			if (n === 0) throw new Error("t1-boom");
			return recThrow(n - 1);
		}
		let st = "";
		try { recThrow(4); } catch (e) { st = String(e.stack).trim(); }
		let ovf = "none";
		function inf(n) { return inf(n + 1) + 1; }
		try { inf(0); } catch (e) { ovf = e.name; }
		[fib(16), nfeFib(16), ovf, st.indexOf("recThrow") >= 0].join("|");
	`

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:         "tier1_self.js",
		DisableSpeculate: true,
	})
	require.NoError(t, err)
	got := v.String()
	v.Free()
	require.NoError(t, binding.Close())

	assert.Equal(t, "987|987|RangeError|true", got)
}
