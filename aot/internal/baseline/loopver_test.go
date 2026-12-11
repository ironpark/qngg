package baseline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func compileJSFuncForLoopVerTest(t *testing.T, src, funcName string, spec *SpecFeedback) *funcCompiler {
	t.Helper()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	bc, err := rt.Compile(src, qngg.WithFilename("loopver_test.js"))
	require.NoError(t, err)

	file, err := qjsbc.Decode(bc.Bytes(), qjsbc.Limits{})
	require.NoError(t, err)

	for preIdx, fn := range file.Funcs() {
		if funcDebugName(file, fn, preIdx) != funcName {
			continue
		}

		cfg, err := buildCFG(fn)
		require.NoError(t, err)

		fc := &funcCompiler{
			mod: &wasmModule{},
			cfg: cfg,
			fn:  cfg.fn,
			abi: new(rtabi.DefaultABI()),
			opt: Options{EnableArrayFastPath: true, EnableICFastPath: true},
			c:   &wasmmod.Code{},
		}
		fc.argVarRef = make(map[int]int)
		fc.locVarRef = make(map[int]int)
		fc.spec = spec
		fc.analyzePrologueNeeds()

		return fc
	}

	t.Fatalf("function %q not found in compiled script", funcName)

	return nil
}

func TestLoopVersioningAnalysis_DenseAndTypedArrayAndObj(t *testing.T) {
	t.Parallel()

	src := `
function sumArr(a) {
	let s = 0;
	for (let i = 0; i < a.length; i++) {
		s += a[i];
	}
	return s;
}

function linSolveLike(x, x0, a, invC, width) {
	let lastX = x[0];
	let cur = 1, last = 0, next = 2;
	for (let i = 1; i <= width; i++) {
		lastX = x[cur] = (x0[cur] + a * (lastX + x[++cur] + x[++last] + x[++next])) * invC;
	}
	return lastX;
}

function am3Like(i, x, w, j, c, n) {
	var this_array = this.array;
	var w_array = w.array;
	var xl = x & 0x3fff, xh = x >> 14;
	while (--n >= 0) {
		var l = this_array[i] & 0x3fff;
		var h = this_array[i++] >> 14;
		var m = xh * l + h * xl;
		l = xl * l + ((m & 0x3fff) << 14) + w_array[j] + c;
		c = (l >> 28) + (m >> 14) + xh * h;
		w_array[j++] = l & 0xfffffff;
	}
	return c;
}

function withCall(a) {
	let s = 0;
	for (let i = 0; i < a.length; i++) {
		s += Math.abs(a[i]);
	}
	return s;
}

function objPropLoop(obj, n) {
	let s = 0;
	for (let i = 0; i < n; i++) {
		s += obj.x + obj.y;
	}
	return s;
}
`

	fcSum := compileJSFuncForLoopVerTest(t, src, "sumArr", nil)
	require.Len(t, fcSum.versionedLoops, 1)
	for _, lp := range fcSum.versionedLoops {
		assert.True(t, lp.specUnbox, "sumArr loop should use speculative unboxing")
		assert.False(t, lp.specI32, "sumArr loop should not speculate i32 without bitwise signal")
		assert.True(t, lp.coarsenInt, "sumArr loop should coarsen interrupt counter")
		assert.True(t, lp.wantTAVersion, "sumArr loop should emit TypedArray fast version")
		require.NotNil(t, lp.bce, "sumArr loop should have BCE plan")
		assert.Len(t, lp.bce.bceInsts, 1, "sumArr a[i] should be BCE-proven")
		assert.Len(t, lp.arrays, 1)
		assert.True(t, lp.arrays[0].hasGet)
		assert.True(t, lp.arrays[0].hasLen)
	}

	fcLin := compileJSFuncForLoopVerTest(t, src, "linSolveLike", nil)
	require.Len(t, fcLin.versionedLoops, 1)
	for _, lp := range fcLin.versionedLoops {
		assert.True(t, lp.specUnbox, "linSolveLike loop should use speculative unboxing")
		assert.False(t, lp.specI32, "linSolveLike loop should stay f64")
		assert.True(t, lp.coarsenInt, "linSolveLike loop should coarsen interrupt counter")
		require.NotNil(t, lp.bce, "linSolveLike loop should have BCE plan")
		assert.Len(t, lp.bce.bceInsts, 5, "all 5 linSolveLike array accesses should be BCE-proven")
		assert.Len(t, lp.arrays, 2)
	}

	fcAm3 := compileJSFuncForLoopVerTest(t, src, "am3Like", nil)
	require.Len(t, fcAm3.versionedLoops, 1)
	for _, lp := range fcAm3.versionedLoops {
		assert.True(t, lp.specUnbox, "am3Like loop should use speculative unboxing")
		assert.True(t, lp.specI32, "am3Like loop should use speculative i32 unboxing")
		assert.True(t, lp.coarsenInt, "am3Like loop should coarsen interrupt counter")
		require.NotNil(t, lp.bce, "am3Like loop should have BCE plan")
		assert.Len(t, lp.bce.bceInsts, 4, "all 4 am3Like array accesses should be BCE-proven")
		assert.Len(t, lp.bce.noOvfStepInsts, 3, "all 3 am3Like IV steps should be BCE-proven overflow-free")
		assert.Len(t, lp.arrays, 2)
		assert.Len(t, lp.promotedArgMap, 4, "i, j, c, n should be promoted to unboxed i32")
		for _, pIdx := range lp.promotedArgMap {
			assert.True(t, lp.promoted[pIdx].isI32, "promoted arg in am3Like should be i32")
		}
	}

	fcCall := compileJSFuncForLoopVerTest(t, src, "withCall", nil)
	assert.Empty(t, fcCall.versionedLoops, "loop with call must not be versioned")

	// Tier 1 hoisted object property loop.
	fcObj := compileJSFuncForLoopVerTest(t, src, "objPropLoop", nil)
	require.Len(t, fcObj.versionedLoops, 1)
	for _, lp := range fcObj.versionedLoops {
		assert.Len(t, lp.objs, 1)
		assert.Len(t, lp.objs[0].sites, 2, "obj.x and obj.y should share one hoistedObj guard")
	}

	// Tier 1.5 hoisted monomorphic object property loop with ValHint -> specUnbox!
	fb := &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: 77, SlotOffset: 0, ValHint: rtabi.ValHintInt},
			1: {ShapeID: 77, SlotOffset: 8, ValHint: rtabi.ValHintFloat64},
		},
	}
	fcObjSpec := compileJSFuncForLoopVerTest(t, src, "objPropLoop", fb)
	require.Len(t, fcObjSpec.versionedLoops, 1)
	for _, lp := range fcObjSpec.versionedLoops {
		assert.True(t, lp.specUnbox, "Tier 1.5 monomorphic numeric objPropLoop should use specUnbox")
		require.Len(t, lp.objs, 1)
		assert.Equal(t, uint32(77), lp.objs[0].shapeID)
	}
}

func TestLoopVersioningOctaneInspection(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"navier-stokes.js", "crypto.js"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "benchmarks", "octane", name))
		if err != nil {
			t.Skipf("octane file %s not found: %v", name, err)
		}

		rt, err := qngg.New()
		require.NoError(t, err)

		bc, err := rt.Compile(string(data), qngg.WithFilename(name))
		require.NoError(t, err)
		require.NoError(t, rt.Close())

		file, err := qjsbc.Decode(bc.Bytes(), qjsbc.Limits{})
		require.NoError(t, err)

		versionedCount := 0
		specUnboxCount := 0

		for preIdx, fn := range file.Funcs() {
			if reason, _ := unsupportedReason(fn); reason != "" {
				continue
			}

			cfg, err := buildCFG(fn)
			if err != nil {
				continue
			}

			fc := &funcCompiler{
				mod: &wasmModule{},
				cfg: cfg,
				fn:  cfg.fn,
				abi: new(rtabi.DefaultABI()),
				opt: Options{EnableArrayFastPath: true, EnableICFastPath: true},
				c:   &wasmmod.Code{},
			}
			fc.argVarRef = make(map[int]int)
			fc.locVarRef = make(map[int]int)
			fc.analyzePrologueNeeds()

			for _, lp := range fc.versionedLoops {
				versionedCount++
				if lp.specUnbox {
					specUnboxCount++
				}

				t.Logf("%s func=%s header=%d specUnbox=%v arrays=%d objs=%d numSrc=%d promoted=%d",
					name, funcDebugName(file, fn, preIdx), lp.header, lp.specUnbox,
					len(lp.arrays), len(lp.objs), len(lp.numSources), len(lp.promoted))
			}
		}

		assert.Greater(t, versionedCount, 0, "%s should have versioned loops", name)
		assert.Greater(t, specUnboxCount, 0, "%s should have specUnbox loops", name)
	}
}

func TestLoopVersioningParityAndBailouts(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "dense_array_numeric_and_midloop_string_bailout",
			body: `
				function sum(a) {
					let s = 0;
					for (let i = 0; i < a.length; i++) s += a[i];
					return s;
				}
				const nums = [1, 2.5, 3, 4.5, -2, 0];
				const mixed = [1, 2, "oops", 4, 5];
				const withObj = [10, 20, { valueOf() { return 7; } }, 3];
				const withUndef = [1, undefined, 2];
				return JSON.stringify([sum(nums), sum(mixed), sum(withObj), String(sum(withUndef)), sum([])]);
			`,
		},
		{
			name: "dense_array_midloop_oob_and_rollback_no_double_inc",
			body: `
				function step(x, x0, n) {
					let cur = 0;
					let acc = 1;
					for (let i = 0; i < n; i++) {
						acc = x[cur] = x0[cur] + x[++cur] + acc;
					}
					return [acc, cur, x[0], x[1], x[2], x[3], x.length];
				}
				// Normal in-bounds run.
				const a1 = [1, 2, 3, 4, 5];
				const b1 = [10, 20, 30, 40, 50];
				const r1 = step(a1, b1, 4);
				// Mid-loop OOB at i=2: cur must not double-increment on bailout!
				const a2 = [1, 2, 3];
				const b2 = [10, 20, 30];
				const r2 = step(a2, b2, 3);
				// Mid-loop string element at b3[2]: must rollback ++cur cleanly!
				const a3 = [1, 2, 3, 4];
				const b3 = [10, 20, "hi", 40];
				const r3 = step(a3, b3, 3);
				return JSON.stringify([r1, r2, r3]);
			`,
		},
		{
			name: "dense_array_aliasing_same_array",
			body: `
				function prefix(a, b) {
					for (let i = 1; i < a.length; i++) {
						a[i] = a[i] + b[i - 1];
					}
					return a;
				}
				const arr = [1, 2, 3, 4, 5];
				prefix(arr, arr);
				return JSON.stringify(arr);
			`,
		},
		{
			name: "dense_array_overwrite_rc_elements_no_leak",
			body: `
				function overwriteWithNums(a) {
					for (let i = 0; i < a.length; i++) {
						a[i] = i * 2.5;
					}
					return a[a.length - 1];
				}
				const a = [];
				for (let i = 0; i < 64; i++) a.push({ s: "str_" + i, n: i });
				const last = overwriteWithNums(a);
				return JSON.stringify([last, a[0], a[63]]);
			`,
		},
		{
			name: "all_typed_arrays_read_write_length_and_edge_cases",
			body: `
				function sumTA(a) {
					let s = 0;
					for (let i = 0; i < a.length; i++) s += a[i];
					return s;
				}
				function scaleTA(a, k) {
					for (let i = 0; i < a.length; i++) a[i] = a[i] * k + 1;
					return sumTA(a);
				}
				const f64 = new Float64Array([1.5, -2.5, 3.25, 4.75]);
				const f32 = new Float32Array([1.5, 2.5, -3.5, 4.5]);
				const i32 = new Int32Array([-100, 0, 50, 100000]);
				const u32 = new Uint32Array([0, 1, 0x80000000, 0xffffffff]);
				const i16 = new Int16Array([-32000, -1, 0, 32000]);
				const u16 = new Uint16Array([0, 100, 65535]);
				const i8  = new Int8Array([-128, -1, 0, 127]);
				const u8  = new Uint8Array([0, 128, 255]);
				const u8c = new Uint8ClampedArray([0, 128, 255]);
				const out = [
					scaleTA(f64, 2.0),
					scaleTA(f32, 0.5),
					scaleTA(i32, 3),
					sumTA(u32),
					scaleTA(i16, 2),
					scaleTA(u16, 2),
					scaleTA(i8, 2),
					scaleTA(u8, 2),
					scaleTA(u8c, 2),
				];
				// Test Uint8ClampedArray fractional round-to-even bailout parity.
				const cl = new Uint8ClampedArray([0, 0, 0, 0]);
				const vals = [0.5, 1.5, 2.5, 255.9];
				function copyTo(dst, src) {
					for (let i = 0; i < dst.length; i++) dst[i] = src[i];
				}
				copyTo(cl, vals);
				out.push(Array.from(cl));
				return JSON.stringify(out);
			`,
		},
		{
			name: "level1_multi_write_and_getter_mutation_soundness",
			body: `
				function twoWrites(a, b, n) {
					for (let i = 0; i < n; i++) {
						a[i] = a[i] + 1;
						b[i] = b[i] + 2;
					}
					return [a.length, b.length, a[n - 1], b[n - 1]];
				}
				const a = [1, 2, 3, 4];
				const b = [10, 20, 30, 40];
				const r1 = twoWrites(a, b, 4);
				// Adversarial prototype getter on out-of-bounds index mutates a!
				Object.defineProperty(Array.prototype, 4, {
					configurable: true,
					get() { a.length = 1; return 99; }
				});
				let r2;
				try {
					r2 = twoWrites(a, b, 6);
				} finally {
					delete Array.prototype[4];
				}
				return JSON.stringify([r1, r2]);
			`,
		},
		{
			name: "hoisted_object_properties_and_shape_transition",
			body: `
				function accObj(o, n) {
					let s = 0;
					for (let i = 0; i < n; i++) {
						s += o.x + o.y;
					}
					return s;
				}
				const o1 = { x: 3, y: 4 };
				const o2 = { y: 10, x: 20 }; // different shape!
				const o3 = { x: "a", y: "b" }; // non-numeric!
				const r1 = accObj(o1, 10);
				const r2 = accObj(o1, 10); // IC warmed -> hits hoisted fast path
				const r3 = accObj(o2, 5);  // shape mismatch -> fallback
				const r4 = accObj(o3, 3);  // string concat -> fallback
				return JSON.stringify([r1, r2, r3, r4]);
			`,
		},
		{
			name: "loop_exit_break_return_and_zero_iterations",
			body: `
				function findBreak(a, limit) {
					let s = 0;
					for (let i = 0; i < a.length; i++) {
						s += a[i];
						if (s > limit) break;
					}
					return s;
				}
				function earlyReturn(a, target) {
					let s = 0;
					for (let i = 0; i < a.length; i++) {
						s += a[i];
						if (a[i] === target) return s;
					}
					return -1;
				}
				function zeroIter(a) {
					let z;
					for (let i = 0; i < 0; i++) {
						z = a[i];
					}
					return String(z);
				}
				return JSON.stringify([
					findBreak([1, 2, 3, 4, 5], 5),
					findBreak([1, 2, 3], 100),
					earlyReturn([10, 20, 30, 40], 30),
					earlyReturn([10, 20, 30], 99),
					zeroIter([1, 2, 3]),
				]);
			`,
		},
		{
			name: "closure_varref_hoisting_and_outer_update",
			body: `
				function makeRunner() {
					var width = 10;
					var scale = 2.5;
					function run(a) {
						let s = 0;
						for (let i = 0; i < width; i++) {
							s += a[i] * scale;
						}
						return s;
					}
					return {
						run,
						setWidth(w) { width = w; },
						setScale(k) { scale = k; },
					};
				}
				const runner = makeRunner();
				const a = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10];
				const r1 = runner.run(a);
				runner.setWidth(5);
				runner.setScale(10);
				const r2 = runner.run(a);
				runner.setScale("x"); // non-numeric -> pre-loop guard fails cleanly
				const r3 = runner.run(a);
				return JSON.stringify([r1, r2, String(r3)]);
			`,
		},
		{
			name: "am3_mutated_args_dense_and_sparse",
			body: `
				function am3(i, x, w, j, c, n) {
					var this_array = this.array;
					var w_array = w.array;
					var xl = x & 0x3fff, xh = x >> 14;
					while (--n >= 0) {
						var l = this_array[i] & 0x3fff;
						var h = this_array[i++] >> 14;
						var m = xh * l + h * xl;
						l = xl * l + ((m & 0x3fff) << 14) + w_array[j] + c;
						c = (l >> 28) + (m >> 14) + xh * h;
						w_array[j++] = l & 0xfffffff;
					}
					return c;
				}
				const a = { array: [123456, 789012, 345678, 901234] };
				const wDense = { array: [1, 2, 3, 4, 5, 6] };
				const c1 = am3.call(a, 0, 99991, wDense, 1, 7, 4);
				const wSparse = { array: [] };
				for (let k = 5; k >= 0; k--) wSparse.array[k] = k + 1;
				const c2 = am3.call(a, 0, 99991, wSparse, 1, 7, 4);
				return JSON.stringify([c1, wDense.array, c2, wSparse.array]);
			`,
		},
		{
			name: "compound_assign_dup2_array_elements",
			body: `
				function addFields(x, s, dt, n) {
					for (let i = 0; i < n; i++) x[i] += dt * s[i];
					return x;
				}
				const x = [1.5, 2.5, 3.5, 4.5];
				const s = [10, 20, 30, 40];
				const f = new Float64Array([1.5, 2.5, 3.5, 4.5]);
				const sf = new Float64Array([10, 20, 30, 40]);
				addFields(x, s, 0.1, 4);
				addFields(f, sf, 0.1, 4);
				return JSON.stringify([x, Array.from(f)]);
			`,
		},
		{
			name: "i32_counter_overflow_and_underflow_bailout",
			body: `
				function incOverflow(a, start) {
					let cur = start | 0;
					let s = 0;
					for (let i = 0; i < 3; i++) {
						s += a[0];
						++cur;
					}
					return [s, cur];
				}
				function decUnderflow(a, start) {
					let cur = start | 0;
					let s = 0;
					for (let i = 0; i < 3; i++) {
						s += a[0];
						--cur;
					}
					return [s, cur];
				}
				const a = [10, 20];
				return JSON.stringify([
					incOverflow(a, 0x7ffffffe),
					decUnderflow(a, -0x7fffffff),
				]);
			`,
		},
		{
			name: "bigint64_typed_array_and_frozen_sealed_fallback",
			body: `
				function sumAny(a) {
					let s = 0;
					for (let i = 0; i < a.length; i++) s += Number(a[i]);
					return s;
				}
				function writeAny(a) {
					for (let i = 0; i < a.length; i++) a[i] = i + 1;
					return a[0];
				}
				const bi = new BigInt64Array([1n, 2n, 3n, 4n]);
				const fr = Object.freeze([10, 20, 30]);
				let frErr = "";
				try { writeAny(fr); } catch (e) { frErr = e.name; }
				const sl = Object.seal([10, 20, 30]);
				const slRes = writeAny(sl);
				return JSON.stringify([sumAny(bi), fr[0], frErr, slRes, sl[2]]);
			`,
		},
		{
			name: "sequential_and_nested_loops_and_non_strict_this",
			body: `
				function sequential(a) {
					let s1 = 0, s2 = 0, s3 = 0;
					for (let i = 0; i < a.length; i++) s1 += a[i];
					for (let i = 0; i < a.length; i++) s2 += a[i] * 2;
					for (let i = 0; i < a.length; i++) s3 += a[i] * 3;
					return s1 + s2 + s3;
				}
				function nested(a, rows, cols) {
					let total = 0;
					for (let r = 0; r < rows; r++) {
						let base = r * cols;
						for (let c = 0; c < cols; c++) {
							total += a[base + c];
						}
					}
					return total;
				}
				function sumThis(n) {
					let s = 0;
					for (let i = 0; i < n; i++) s += this[i];
					return s;
				}
				const arr = [1, 2, 3, 4, 5, 6];
				return JSON.stringify([
					sequential(arr),
					nested(arr, 2, 3),
					sumThis.call(arr, 6),
					String(sumThis.call("123", 3)),
				]);
			`,
		},
		{
			name: "topropkey2_null_receiver_and_float_key_bailout",
			body: `
				function bump(a, k) {
					for (let i = 0; i < 2; i++) a[k] += 1;
					return a[k];
				}
				const a = [10, 20];
				const r1 = bump(a, 1);
				let errName = "";
				try { bump(null, 0); } catch (e) { errName = e.name; }
				const o = { "1.5": 5 };
				const r2 = bump(o, 1.5);
				return JSON.stringify([r1, errName, r2]);
			`,
		},
		{
			name: "borrowed_slot_bailout_after_rc_temp_no_double_free",
			body: `
				function copyWithBail(dst, src, n) {
					let tmp = "heap_str_" + n + "_" + (n * 7);
					let tmp2 = "another_" + tmp;
					for (let i = 0; i < n; i++) {
						dst[i] = src[i];
					}
					return tmp + ":" + tmp2.length + ":" + dst[n - 1];
				}
				const out = [];
				for (let k = 0; k < 10; k++) {
					const dst = [0, 0, 0, 0];
					const src = [1, 2, "bail_" + k, 4];
					out.push(copyWithBail(dst, src, 4));
					const dst2 = [0, 0, 0, 0];
					const src2 = [1, 2];
					out.push(copyWithBail(dst2, src2, 4));
				}
				return JSON.stringify(out);
			`,
		},
		{
			name: "level1_global_getter_and_valueof_shrink_and_detach",
			body: `
				// Repro 2a: global getter shrinks array mid-loop.
				let arrG = [10, 20, 30, 40];
				Object.defineProperty(globalThis, '__lv_g__', {
					configurable: true,
					get() { arrG.length = 0; return 1; }
				});
				function readWithGlobalGetter(a) {
					let s = 0;
					for (let i = 0; i < 4; i++) {
						let t = __lv_g__;
						s += (a[i] || 0) + t;
					}
					return s;
				}
				let rGlobal;
				try {
					rGlobal = readWithGlobalGetter(arrG);
				} finally {
					delete globalThis.__lv_g__;
				}

				// Repro 2b: Level 1 multi-write loop where valueOf shrinks dense array mid-loop.
				function twoWritesValueOf(a, b, n) {
					for (let i = 0; i < n; i++) {
						a[i] = a[i] + 1;
						b[i] = b[i] + 2;
					}
					return [a.length, b.length, a[0], b[0], a[2], b[2]];
				}
				const va = [1, { valueOf() { va.length = 0; vb.length = 0; return 5; } }, 3, 4];
				const vb = [10, 20, 30, 40];
				const rValOf = twoWritesValueOf(va, vb, 4);

				// Repro 2c: Level 1 valueOf detaches TypedArray buffer via transfer() mid-loop.
				let rDetach = "no-transfer";
				if (typeof ArrayBuffer.prototype.transfer === "function") {
					const ab = new ArrayBuffer(32);
					const ta = new Float64Array(ab);
					ta[0] = 1; ta[1] = 2; ta[2] = 3; ta[3] = 4;
					const bomb = { valueOf() { ab.transfer(); return 10; } };
					function writeWithDetach(t, x) {
						for (let i = 0; i < 4; i++) {
							t[i] = t[i] + (i === 1 ? x : 1);
							t[i] = t[i] + 1;
						}
						return [t.length, t[0], t[2]];
					}
					rDetach = writeWithDetach(ta, bomb);
				}

				return JSON.stringify([rGlobal, rValOf, rDetach]);
			`,
		},
		{
			name: "invvarref_typedarray_reassigned_to_obj_or_other_ta_midloop",
			body: `
				function makeReassignTest(targetVal) {
					var ta = new Float64Array([1.5, 2.5, 3.5, 4.5]);
					var bomb = { valueOf() { ta = targetVal; return 10; } };
					function run(x) {
						for (let i = 0; i < 4; i++) {
							ta[i] = ta[i] + (i === 1 ? x : 1);
							ta[i] = ta[i] + 1;
						}
						return [ta[0], ta[1], ta[2], ta[3]];
					}
					return run(bomb);
				}
				const rObj = makeReassignTest({ 0: 100, 1: 200, 2: 300, 3: 400 });
				const rI32 = makeReassignTest(new Int32Array([7, 8, 9, 10]));
				return JSON.stringify([rObj, rI32]);
			`,
		},
		{
			name: "tdz_dead_out_put_loc_check_preserves_reference_error",
			body: `
				function tdzLoop(a) {
					for (let i = 0; i < a.length; i++) {
						x = a[i];
					}
					let x = 1;
					return x;
				}
				let errName = "";
				try {
					tdzLoop([1, 2, 3]);
				} catch (e) {
					errName = e.name;
				}
				return errName;
			`,
		},
		{
			name: "spec_i32_overflow_negzero_and_shr_bailouts",
			body: `
				function bitAdd(a, init) {
					let acc = init | 0;
					for (let i = 0; i < a.length; i++) {
						acc = acc + (a[i] & 0x7fffffff);
					}
					return acc;
				}
				function bitSub(a, init) {
					let acc = init | 0;
					for (let i = 0; i < a.length; i++) {
						acc = acc - (a[i] & 0x7fffffff);
					}
					return acc;
				}
				function bitMul(a, b) {
					let last = 0;
					for (let i = 0; i < a.length; i++) {
						let x = a[i] | 0;
						let y = b[i] | 0;
						last = x * y;
					}
					return [last, Object.is(last, -0)];
				}
				function bitNeg(a) {
					let last = 0;
					for (let i = 0; i < a.length; i++) {
						let x = a[i] | 0;
						last = -x;
					}
					return [last, Object.is(last, -0)];
				}
				function bitShr(a, shift) {
					let s = 0;
					for (let i = 0; i < a.length; i++) {
						let v = (a[i] & -1) >>> shift;
						s = s + v;
					}
					return s;
				}
				return JSON.stringify([
					bitAdd([1, 2, 3], 0x7ffffffe),
					bitSub([1, 2, 3], -0x7ffffffe),
					bitMul([100000, 2], [100000, 3]),
					bitMul([2, 100000], [3, 100000]),
					bitMul([2, -1], [3, 0]),
					bitMul([2, 0], [3, -5]),
					bitMul([2, -0x80000000], [3, -1]),
					bitNeg([5, 0]),
					bitNeg([5, -0x80000000]),
					bitShr([1, -1, 2], 0),
					bitShr([0x1000, 0x2000], 4),
				]);
			`,
		},
		{
			name: "spec_i32_am3_edge_cases_float_nan_oob_alias_typedarrays",
			body: `
				function am3(i, x, w, j, c, n) {
					var this_array = this.array;
					var w_array = w.array;
					var xl = x & 0x3fff, xh = x >> 14;
					while (--n >= 0) {
						var l = this_array[i] & 0x3fff;
						var h = this_array[i++] >> 14;
						var m = xh * l + h * xl;
						l = xl * l + ((m & 0x3fff) << 14) + w_array[j] + c;
						c = (l >> 28) + (m >> 14) + xh * h;
						w_array[j++] = l & 0xfffffff;
					}
					return c;
				}
				// 1. Float/NaN/string/undefined elements mid-loop.
				const aFloat = { array: [100, 200.5, 300, 400] };
				const w1 = { array: [1, 2, 3, 4] };
				const cFloat = am3.call(aFloat, 0, 12345, w1, 0, 0, 4);
				const aNaN = { array: [100, NaN, 300] };
				const w2 = { array: [1, 2, 3] };
				const cNaN = am3.call(aNaN, 0, 12345, w2, 0, 0, 3);
				const aStr = { array: [100, "200", 300] };
				const w3 = { array: [1, 2, 3] };
				const cStr = am3.call(aStr, 0, 12345, w3, 0, 0, 3);
				// 2. OOB, zero/negative n, INT32_MIN underflow.
				const aSmall = { array: [11, 22] };
				const w4 = { array: [1, 2, 3, 4] };
				const cOob = am3.call(aSmall, 0, 12345, w4, 0, 0, 4);
				const cZero = am3.call(aSmall, 0, 12345, w4, 0, 77, 0);
				const cNeg = am3.call(aSmall, 0, 12345, w4, 0, 88, -5);
				const cMin = am3.call(aSmall, 0, 12345, w4, 0, 99, -0x80000000);
				// 3. Aliased this.array === w.array.
				const shared = [12345, 67890, 11111, 22222];
				const cAlias = am3.call({ array: shared }, 0, 54321, { array: shared }, 0, 3, 4);
				// 4. TypedArrays (Int32Array, Uint32Array with high bit, Float64Array).
				const taI32 = new Int32Array([1000, 2000, 3000, 4000]);
				const twI32 = new Int32Array([1, 2, 3, 4]);
				const cI32 = am3.call({ array: taI32 }, 0, 77777, { array: twI32 }, 0, 5, 4);
				const taU32 = new Uint32Array([1000, 0x80000001, 3000, 4000]);
				const twU32 = new Uint32Array([1, 2, 3, 4]);
				const cU32 = am3.call({ array: taU32 }, 0, 77777, { array: twU32 }, 0, 5, 4);
				const taF64 = new Float64Array([1000, 2000.5, 3000, 4000]);
				const twF64 = new Float64Array([1, 2, 3, 4]);
				const cF64 = am3.call({ array: taF64 }, 0, 77777, { array: twF64 }, 0, 5, 4);
				return JSON.stringify([
					cFloat, w1.array,
					String(cNaN), w2.array.map(String),
					cStr, w3.array,
					cOob, w4.array, cZero, cNeg, cMin,
					cAlias, shared,
					cI32, Array.from(twI32),
					cU32, Array.from(twU32),
					cF64, Array.from(twF64),
				]);
			`,
		},
		{
			name: "countdown_fill_preextend_and_adversarial_edge_cases",
			body: `
				function zeroFill(r, n) {
					var i = n;
					while (--i >= 0) r[i] = 0;
					return r;
				}
				function revCopy(src, dst, t) {
					for (var i = t - 1; i >= 0; --i) dst[i] = src[i];
					return dst;
				}
				// 1. Fresh empty arrays filled backwards stay dense and exact.
				const z1 = zeroFill([], 40);
				const zZero = zeroFill([], 0);
				const zNeg = zeroFill([], -3);
				// 2. Reverse copy with non-number elements mid-loop (bailout must overwrite all slots).
				const mixedSrc = [1, "mid", { k: 9 }, undefined, 5];
				const mixedDst = revCopy(mixedSrc, [], 5);
				// 3. Aliased revCopy (dst === src).
				const aliasArr = [10, 20, 30, 40];
				revCopy(aliasArr, aliasArr, 4);
				// 4. Frozen and non-writable length arrays must preserve exact errors/semantics.
				const fr = Object.freeze([]);
				let frErr = "";
				try { zeroFill(fr, 3); } catch (e) { frErr = e.name; }
				const nw = [];
				Object.defineProperty(nw, "length", { writable: false, value: 0 });
				let nwErr = "";
				try { zeroFill(nw, 3); } catch (e) { nwErr = e.name; }
				// 5. Prototype setter on Array.prototype must still fire!
				const setterHits = [];
				Object.defineProperty(Array.prototype, 2, {
					configurable: true,
					set(v) { setterHits.push(v); }
				});
				let protoArr;
				try {
					protoArr = zeroFill([], 4);
				} finally {
					delete Array.prototype[2];
				}
				// 6. BCE dense overwrite of refcounted strings/objects (no RC leak).
				const rcArr = [];
				for (let k = 0; k < 32; k++) rcArr.push({ s: "obj_" + k });
				zeroFill(rcArr, 32);
				return JSON.stringify([
					z1.length, z1[0], z1[39],
					zZero.length, zNeg.length,
					mixedDst, aliasArr,
					frErr, fr.length,
					nwErr, nw.length,
					setterHits, protoArr.length, 2 in protoArr,
					rcArr[0], rcArr[31],
				]);
			`,
		},
		{
			name: "spec_i32_range_proof_negzero_signed_shift_overflow_and_self_alias",
			body: `
				function am3(i, x, w, j, c, n) {
					var this_array = this.array;
					var w_array = w.array;
					var xl = x & 0x3fff, xh = x >> 14;
					while (--n >= 0) {
						var l = this_array[i] & 0x3fff;
						var h = this_array[i++] >> 14;
						var m = xh * l + h * xl;
						l = xl * l + ((m & 0x3fff) << 14) + w_array[j] + c;
						c = (l >> 28) + (m >> 14) + xh * h;
						w_array[j++] = l & 0xfffffff;
					}
					return c;
				}
				function am2(i, x, w, j, c, n) {
					var this_array = this.array;
					var w_array = w.array;
					var xl = x & 0x7fff, xh = x >> 15;
					while (--n >= 0) {
						var l = this_array[i] & 0x7fff;
						var h = this_array[i++] >> 15;
						var m = xh * l + h * xl;
						l = xl * l + ((m & 0x7fff) << 15) + w_array[j] + (c & 0x3fffffff);
						c = (l >>> 30) + (m >>> 15) + xh * h + (c >>> 30);
						w_array[j++] = l & 0x3fffffff;
					}
					return c;
				}
				function mulNegZeroCheck(a, x) {
					var xl = x & 0x3fff, xh = x >> 14;
					var last = 0;
					for (var i = 0; i < a.length; i++) {
						var l = a[i] & 0x3fff;
						var h = a[i] >> 14;
						// xh * l has noOvf + mulBNonNeg; h * xl has noOvf + mulBNonNeg.
						var p1 = xh * l;
						var p2 = h * xl;
						last = (i === 0) ? p1 : p2;
					}
					return [last, Object.is(last, -0)];
				}
				function shiftOverflowEdge(a) {
					var s = 0;
					for (var i = 0; i < a.length; i++) {
						// (a[i] & 0x3ffff) << 14 wraps bit 31 -> must NOT falsely prove non-negative!
						var v = (a[i] & 0x3ffff) << 14;
						s = (s + v) | 0;
					}
					return s;
				}
				function negRangeEdge(a) {
					var out = [];
					var last = 0;
					for (var i = 0; i < a.length; i++) {
						var m = a[i] & 0x3fff;
						var negM = -m; // [0, 16383] -> can produce -0 when m === 0!
						last = negM;
					}
					return [last, Object.is(last, -0)];
				}
				function preLoopBranchClobber(a, x, cond) {
					var xl = x & 0x3fff;
					if (cond) xl = x; // must invalidate preheader [0, 16383] proof!
					var last = 0;
					for (var i = 0; i < a.length; i++) {
						var l = a[i] & 0x3fff;
						last = xl * l;
					}
					return [last, Object.is(last, -0)];
				}
				// Self-aliasing am3(0, x, a, 0, 0, n) where this === w!
				const selfA = { array: [1234567, 2345678, 3456789, 4567890] };
				const cSelf = am3.call(selfA, 0, 9876543, selfA, 0, 0, 4);
				// Negative x & limbs (tests -0 bailout and signed shift negative inputs).
				const negA = { array: [-1, -16384, -0x7fffffff, 0] };
				const negW = { array: [1, 2, 3, 4] };
				const cNegX = am3.call(negA, 0, -16384, negW, 0, 0, 4);
				// Overflow bailout in am3 (large x & c).
				const bigA = { array: [0x7fffffff, 0x7fffffff] };
				const bigW = { array: [0x7fffffff, 0x7fffffff] };
				const cBig = am3.call(bigA, 0, 0x7fffffff, bigW, 0, 0x7fffffff, 2);
				// am2 with >>> 30, >>> 15.
				const a2 = { array: [0x3fffffff, 0x12345678, 0x2abcdef0, 17] };
				const w2 = { array: [1, 2, 3, 4] };
				const c2 = am2.call(a2, 0, 0x2fffffff, w2, 0, 5, 4);
				return JSON.stringify([
					cSelf, selfA.array,
					cNegX, negW.array,
					cBig, bigW.array,
					c2, w2.array,
					mulNegZeroCheck([0], -16384),
					mulNegZeroCheck([1, -16384], 0),
					shiftOverflowEdge([0x20000, 0x3ffff, 1]),
					negRangeEdge([5, 0]),
					preLoopBranchClobber([0x3fff], 0x400000, true),
					preLoopBranchClobber([0], -5, true),
				]);
			`,
		},
		{
			name: "multi_array_no_alias_bce_prescan_and_self_alias_parity",
			body: `
				function linSolve2Like(x, x0, y, y0, a, invC, width) {
					var currentRow = 1, lastRow = 0, nextRow = 2;
					var lastX = x[0], lastY = y[0];
					for (var i = 1; i <= width; i++) {
						lastX = x[currentRow] = (x0[currentRow] + a * (lastX + x[currentRow] + x[lastRow] + x[nextRow])) * invC;
						lastY = y[currentRow] = (y0[currentRow] + a * (lastY + y[++currentRow] + y[++lastRow] + y[++nextRow])) * invC;
					}
					return [lastX, lastY, x[width], y[width]];
				}
				function project2Like(u, v, p, wScale, hScale, width) {
					var currentPos = 0, nextPos = 1, prevPos = 0, nextRow = 2, prevRow = 0;
					for (var i = 1; i <= width; i++) {
						u[++currentPos] -= wScale * (p[++nextPos] - p[++prevPos]);
						v[currentPos]   -= hScale * (p[++nextRow] - p[++prevRow]);
					}
					return [u[1], u[width], v[1], v[width]];
				}
				function lShiftLike(src, dst, t, ds, bs, cbs, bm) {
					var c = 0;
					for (var i = t - 1; i >= 0; --i) {
						dst[i + ds + 1] = (src[i] >> cbs) | c;
						c = (src[i] & bm) << bs;
					}
					return c;
				}
				// 1. Distinct dense arrays.
				const x1 = [1, 2, 3, 4, 5, 6, 7], x01 = [0.5, 1, 1.5, 2, 2.5, 3, 3.5];
				const y1 = [2, 3, 4, 5, 6, 7, 8], y01 = [1, 0.5, 1, 0.5, 1, 0.5, 1];
				const rDistinct = linSolve2Like(x1, x01, y1, y01, 0.25, 0.5, 4);
				// 2. Self-aliased arrays (x === y, x0 === y0): must hit no-alias guard -> fallback parity!
				const aliasXY = [1, 2, 3, 4, 5, 6, 7], aliasX0 = [0.5, 1, 1.5, 2, 2.5, 3, 3.5];
				const rAlias = linSolve2Like(aliasXY, aliasX0, aliasXY, aliasX0, 0.25, 0.5, 4);
				// 3. Mid-range non-numeric in y -> pre-scan bails cleanly before mutating x!
				const xBad = [1, 2, 3, 4, 5, 6, 7], yBad = [1, 2, 3, "oops", 5, 6, 7];
				const rBad = linSolve2Like(xBad, x01, yBad, y01, 0.25, 0.5, 4);
				// 4. project2Like distinct, aliased (u === v), and Float64Array / Uint8ClampedArray.
				const u1 = [10, 20, 30, 40, 50, 60], v1 = [5, 15, 25, 35, 45, 55], p1 = [1, 2, 4, 8, 16, 32, 64, 128];
				const rp1 = project2Like(u1, v1, p1, 0.5, 0.25, 4);
				const uvAlias = [10, 20, 30, 40, 50, 60];
				const rpAlias = project2Like(uvAlias, uvAlias, p1, 0.5, 0.25, 4);
				const uTA = new Float64Array([10, 20, 30, 40, 50, 60]);
				const vTA = new Float64Array([5, 15, 25, 35, 45, 55]);
				const pTA = new Float64Array([1, 2, 4, 8, 16, 32, 64, 128]);
				const rpTA = project2Like(uTA, vTA, pTA, 0.5, 0.25, 4);
				// 5. lShiftLike distinct vs self-aliased (src === dst, ds = 0) vs non-i32 element.
				const lsSrc = [0x12345, 0x23456, 0x34567, 0x45678];
				const lsDst = [0, 0, 0, 0, 0];
				const ls1 = lShiftLike(lsSrc, lsDst, 4, 0, 4, 24, 0xffffff);
				const lsAlias = [0x12345, 0x23456, 0x34567, 0x45678, 0];
				const ls2 = lShiftLike(lsAlias, lsAlias, 4, 0, 4, 24, 0xffffff);
				const lsMix = [0x12345, "7", 0x34567, 0x45678];
				const lsDst2 = [0, 0, 0, 0, 0];
				const ls3 = lShiftLike(lsMix, lsDst2, 4, 0, 4, 24, 0xffffff);
				return JSON.stringify([
					rDistinct, rAlias, String(rBad[1]), xBad,
					rp1, rpAlias, rpTA,
					ls1, lsDst, ls2, lsAlias, ls3, lsDst2,
				]);
			`,
		},
		{
			name: "store_sinking_bnpclamp_early_return_bailout_nonwritable_setter_alias",
			body: `
				function bnpClamp() {
					var this_array = this.array;
					var c = this.s & 0xfffffff;
					while (this.t > 0 && this_array[this.t - 1] == c) --this.t;
				}
				function clampStrict() {
					"use strict";
					var this_array = this.array;
					var c = this.s & 0xfffffff;
					while (this.t > 0 && this_array[this.t - 1] == c) --this.t;
				}
				function earlyReturnSunk(arr) {
					while (this.t > 0) {
						--this.t;
						if (arr[this.t] === 7) return this.t;
					}
					return -1;
				}
				function sumIntoObj(o, a) {
					for (var i = 0; i < a.length; i++) {
						o.sum = o.sum + a[i];
					}
					return o.sum;
				}
				function aliasedObjs(a, b, n) {
					for (var i = 0; i < n; i++) {
						a.t = a.t + b.t;
					}
					return a.t;
				}
				// Warm up Tier 1 PutField IC on first call, then exercise fast sunk path.
				const b1 = { array: [1, 2, 0, 0, 0], t: 5, s: 0 };
				bnpClamp.call(b1);
				const b2 = { array: [9, 0, 0, 0, 0, 0], t: 6, s: 0 };
				bnpClamp.call(b2);
				const bZero = { array: [0, 0], t: 0, s: 0 };
				bnpClamp.call(bZero);
				// Mid-loop bailout: element "0" is a string (== 0 in JS!) -> must flush & finish in fallback.
				const bMidBail = { array: [5, 0, "0", 0, 0], t: 5, s: 0 };
				bnpClamp.call(bMidBail);
				// Early return must flush updated this.t before returning.
				const er1 = { t: 5 };
				const erRet1 = earlyReturnSunk.call(er1, [1, 7, 3, 4, 5]);
				const er2 = { t: 5 };
				const erRet2 = earlyReturnSunk.call(er2, [1, 2, 7, 4, 5]);
				// Non-writable property in strict mode MUST throw TypeError!
				const warmS = { array: [1, 0, 0], t: 3, s: 0 };
				clampStrict.call(warmS);
				const nw = { array: [1, 0, 0], s: 0 };
				Object.defineProperty(nw, "t", { value: 3, writable: false, configurable: true });
				let nwErr = "";
				try { clampStrict.call(nw); } catch (e) { nwErr = e.name; }
				// Accessor getter/setter MUST fire on every iteration!
				const accLog = [];
				const accObj = {
					array: [5, 0, 0, 0],
					s: 0,
					_t: 4,
					get t() { accLog.push("g" + this._t); return this._t; },
					set t(v) { accLog.push("s" + v); this._t = v; },
				};
				bnpClamp.call(accObj);
				// Prototype property must not mutate prototype!
				const proto = { t: 3 };
				const child = Object.create(proto);
				child.array = [9, 0, 0];
				child.s = 0;
				bnpClamp.call(child);
				// RC string initial property must bail cleanly without leak or corruption.
				const rcObj = { array: [0, 0, 0], t: "3", s: 0 };
				bnpClamp.call(rcObj);
				// f64 sunk field with floats, -0, and mid-loop string bailout.
				const sObj1 = { sum: 0.5 };
				sumIntoObj(sObj1, [1.25, 2.25, 3.5]);
				const sObj2 = { sum: 0.5 };
				sumIntoObj(sObj2, [1.25, 2.25, 3.5]);
				const sObj3 = { sum: 1 };
				sumIntoObj(sObj3, [2, "x", 3]);
				// Aliased objects (a === b): hits objAliasPairs guard -> fallback exact parity!
				const ao1 = { t: 1 }, ao2 = { t: 2 };
				const ar1 = aliasedObjs(ao1, ao2, 5);
				const aoSelf = { t: 1 };
				const arSelf = aliasedObjs(aoSelf, aoSelf, 5);
				return JSON.stringify([
					b1.t, b2.t, bZero.t, bMidBail.t,
					erRet1, er1.t, erRet2, er2.t,
					warmS.t, nwErr, nw.t,
					accObj._t, accLog,
					proto.t, child.t,
					rcObj.t,
					sObj1.sum, sObj2.sum, sObj3.sum,
					ar1, ao1.t, arSelf, aoSelf.t,
				]);
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertArrayFastPathParity(t, tc.name, tc.body)
		})
	}
}

func TestLoopVersioningSpeculativeObjectParity(t *testing.T) {
	t.Parallel()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	src := `(function run() {
		function sumObj(o, n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += o.x + o.y;
			return s;
		}
		const a = { x: 3, y: 4.5 };
		let total = 0;
		for (let k = 0; k < 50; k++) total += sumObj(a, 100);
		return total;
	})`

	ctx := context.Background()
	fnVal, err := rt.Eval(ctx, src, qngg.WithFilename("spec_obj.js"))
	require.NoError(t, err)
	defer fnVal.Free()

	res, err := fnVal.Call(ctx, nil)
	require.NoError(t, err)
	defer res.Free()

	assert.Equal(t, "37500", res.String())
}

func TestLoopVersioningI32RangeProofAnalysis(t *testing.T) {
	t.Parallel()

	src := `
function am3(i, x, w, j, c, n) {
	var this_array = this.array;
	var w_array = w.array;
	var xl = x & 0x3fff, xh = x >> 14;
	while (--n >= 0) {
		var l = this_array[i] & 0x3fff;
		var h = this_array[i++] >> 14;
		var m = xh * l + h * xl;
		l = xl * l + ((m & 0x3fff) << 14) + w_array[j] + c;
		c = (l >> 28) + (m >> 14) + xh * h;
		w_array[j++] = l & 0xfffffff;
	}
	return c;
}

function am2(i, x, w, j, c, n) {
	var this_array = this.array;
	var w_array = w.array;
	var xl = x & 0x7fff, xh = x >> 15;
	while (--n >= 0) {
		var l = this_array[i] & 0x7fff;
		var h = this_array[i++] >> 15;
		var m = xh * l + h * xl;
		l = xl * l + ((m & 0x7fff) << 15) + w_array[j] + (c & 0x3fffffff);
		c = (l >>> 30) + (m >>> 15) + xh * h + (c >>> 30);
		w_array[j++] = l & 0x3fffffff;
	}
	return c;
}

function preLoopClobber(a, x, cond) {
	var xl = x & 0x3fff;
	if (cond) xl = x;
	var last = 0;
	for (var i = 0; i < a.length; i++) {
		var l = a[i] & 0x3fff;
		last = xl * l;
	}
	return last;
}
`

	fcAm3 := compileJSFuncForLoopVerTest(t, src, "am3", nil)
	require.Len(t, fcAm3.versionedLoops, 1)

	for _, lp := range fcAm3.versionedLoops {
		require.True(t, lp.specI32)
		require.NotEmpty(t, lp.i32Proof)

		bareMuls, noOvfMuls, bareAdds := 0, 0, 0
		for instIdx, p := range lp.i32Proof {
			switch fcAm3.cfg.insts[instIdx].inst.Op {
			case qjsbc.OpMul:
				if p&(i32ProofNoOvf|i32ProofNoNegZero) == (i32ProofNoOvf | i32ProofNoNegZero) {
					bareMuls++
				}

				if p&i32ProofNoOvf != 0 {
					noOvfMuls++
				}
			case qjsbc.OpAdd:
				if p&i32ProofNoOvf != 0 {
					bareAdds++
				}
			}
		}

		assert.GreaterOrEqual(t, bareMuls, 1, "am3 xl * l should be proven bare i32.mul (no ovf, no -0)")
		assert.GreaterOrEqual(t, noOvfMuls, 3, "am3 xl*l, xh*l, h*xl should be proven overflow-free")
		assert.GreaterOrEqual(t, bareAdds, 2, "am3 xl*l+((m&0x3fff)<<14) and (l>>28)+(m>>14) should be bare i32.add")
	}

	fcAm2 := compileJSFuncForLoopVerTest(t, src, "am2", nil)
	require.Len(t, fcAm2.versionedLoops, 1)

	for _, lp := range fcAm2.versionedLoops {
		require.True(t, lp.specI32)

		shrProven := 0
		for instIdx, p := range lp.i32Proof {
			if fcAm2.cfg.insts[instIdx].inst.Op == qjsbc.OpShr && p&i32ProofShrNonNeg != 0 {
				shrProven++
			}
		}

		assert.Equal(t, 3, shrProven, "am2 l>>>30, m>>>15, c>>>30 should all be proven non-negative")
	}

	fcClob := compileJSFuncForLoopVerTest(t, src, "preLoopClobber", nil)
	require.Len(t, fcClob.versionedLoops, 1)

	for _, lp := range fcClob.versionedLoops {
		require.True(t, lp.specI32)

		for instIdx, p := range lp.i32Proof {
			if fcClob.cfg.insts[instIdx].inst.Op == qjsbc.OpMul {
				assert.Zero(t, p&i32ProofNoOvf, "clobbered preheader local must not be proven overflow-free")
				assert.Zero(t, p&i32ProofNoNegZero, "clobbered preheader local must not be proven -0-free")
			}
		}
	}
}

func TestLoopVersioningMultiArrayNoAliasAndStoreSinkingAnalysis(t *testing.T) {
	t.Parallel()

	src := `
function linSolve2Like(x, x0, y, y0, a, invC, width) {
	var currentRow = 1, lastRow = 0, nextRow = 2;
	var lastX = x[0], lastY = y[0];
	for (var i = 1; i <= width; i++) {
		lastX = x[currentRow] = (x0[currentRow] + a * (lastX + x[currentRow] + x[lastRow] + x[nextRow])) * invC;
		lastY = y[currentRow] = (y0[currentRow] + a * (lastY + y[++currentRow] + y[++lastRow] + y[++nextRow])) * invC;
	}
	return lastX + lastY;
}

function bnpClamp() {
	var this_array = this.array;
	var c = this.s & 0xfffffff;
	while (this.t > 0 && this_array[this.t - 1] == c) --this.t;
}

function twoObjSunk(a, b, n) {
	for (var i = 0; i < n; i++) {
		a.t = a.t + b.x;
	}
	return a.t;
}

function nonInvPutField(arr) {
	for (var i = 0; i < arr.length; i++) {
		arr[i].t = 0;
	}
}
`

	fcLin2 := compileJSFuncForLoopVerTest(t, src, "linSolve2Like", nil)
	require.Len(t, fcLin2.versionedLoops, 1)

	for _, lp := range fcLin2.versionedLoops {
		assert.True(t, lp.specUnbox)
		assert.True(t, lp.hasPostMutOps)
		assert.True(t, lp.hasPostMutPut)
		assert.True(t, lp.hasPrescanArr())
		assert.NotEmpty(t, lp.aliasPairs)
		require.NotNil(t, lp.bce)
		assert.Len(t, lp.bce.bceInsts, 10)
	}

	fcClamp := compileJSFuncForLoopVerTest(t, src, "bnpClamp", nil)
	require.Len(t, fcClamp.versionedLoops, 1)

	for _, lp := range fcClamp.versionedLoops {
		assert.True(t, lp.specUnbox)
		require.Len(t, lp.sunkFields, 1)
		assert.True(t, lp.sunkFields[0].isI32, "bnpClamp --this.t should promote this.t to i32")
	}

	fbTwo := &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: 55, SlotOffset: 0, ValHint: rtabi.ValHintInt},
			1: {ShapeID: 55, SlotOffset: 8, ValHint: rtabi.ValHintInt},
			2: {ShapeID: 55, SlotOffset: 0, ValHint: rtabi.ValHintInt},
		},
	}
	fcTwo := compileJSFuncForLoopVerTest(t, src, "twoObjSunk", fbTwo)
	require.Len(t, fcTwo.versionedLoops, 1)

	for _, lp := range fcTwo.versionedLoops {
		assert.True(t, lp.specUnbox)
		require.Len(t, lp.sunkFields, 1)
		assert.Len(t, lp.objAliasPairs, 1, "two hoisted objects with sunk field must emit non-aliasing guard")
	}

	fcNonInv := compileJSFuncForLoopVerTest(t, src, "nonInvPutField", nil)
	assert.Empty(t, fcNonInv.versionedLoops, "OpPutField on non-invariant receiver must not be versioned")
}

func TestLoopVersioningInlinedCallEligibility(t *testing.T) {
	t.Parallel()

	src := `
function pureDbl(v) {
	return v + v;
}
function mutBump(o) {
	o.x = 1;
	return 0;
}
function loopWithPure(a) {
	var s = 0;
	for (var i = 0; i < a.length; i++) {
		var v = a[i];
		s += pureDbl(v);
	}
	return s;
}
function loopWithMut(a, o) {
	let s = 0;
	for (let i = 0; i < a.length; i++) {
		s += mutBump(o) + a[i];
	}
	return s;
}
`
	rt, err := qngg.New()
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	bc, err := rt.Compile(src, qngg.WithFilename("loopver_inline.js"))
	require.NoError(t, err)

	file, err := qjsbc.Decode(bc.Bytes(), qjsbc.Limits{})
	require.NoError(t, err)

	funcs := make(map[string]*qjsbc.Func)
	for preIdx, fn := range file.Funcs() {
		funcs[funcDebugName(file, fn, preIdx)] = fn
	}

	buildWithInline := func(callerName, calleeName string, calleeFB *SpecFeedback) *funcCompiler {
		callerCFG, err := buildCFG(funcs[callerName])
		require.NoError(t, err)

		callIdx, lookupIdx := -1, -1
		for i, ci := range callerCFG.insts {
			if ci.inst.Op == qjsbc.OpGetVar || ci.inst.Op == qjsbc.OpGetVarUndef {
				lookupIdx = i
			} else if ci.inst.Op == qjsbc.OpCall && lookupIdx >= 0 {
				callIdx = i

				break
			}
		}

		require.Greater(t, callIdx, 0)
		require.GreaterOrEqual(t, lookupIdx, 0)

		spec := &SpecFeedback{
			Inlines: map[int][]SpecInlineTarget{
				callIdx: {
					{
						Kind:           InlineGlobalFunc,
						CallInstIdx:    callIdx,
						LookupInstIdx:  lookupIdx,
						ShapeID:        11,
						SlotOffset:     0,
						ProtoEpoch:     1,
						HolderPtr:      1,
						ExpectedFunc:   0xFFFF000012345678,
						CalleeBC:       0x1000,
						Callee:         funcs[calleeName],
						CalleeFeedback: calleeFB,
					},
				},
			},
			ProtoEpoch: 1,
		}

		fc := &funcCompiler{
			mod: &wasmModule{},
			cfg: callerCFG,
			fn:  callerCFG.fn,
			abi: new(rtabi.DefaultABI()),
			opt: Options{EnableArrayFastPath: true, EnableICFastPath: true},
			c:   &wasmmod.Code{},
		}
		fc.argVarRef = make(map[int]int)
		fc.locVarRef = make(map[int]int)
		fc.spec = spec
		fc.specInlines, fc.skipInlineLookup = prepareSpecInlinesWithABI(callerCFG, spec, fc.abi)
		fc.analyzePrologueNeeds()

		return fc
	}

	fcPure := buildWithInline("loopWithPure", "pureDbl", nil)
	require.Len(t, fcPure.versionedLoops, 1, "pure loop-free specInline should allow Level 1 loopver")

	for _, lp := range fcPure.versionedLoops {
		assert.True(t, lp.hasInlinedCall)
		assert.False(t, lp.specUnbox, "inlined-call loop must stay Level 1 (not specUnbox)")
	}

	mutFB := &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: 22, SlotOffset: 0, HolderPtr: 0},
		},
	}
	fcMut := buildWithInline("loopWithMut", "mutBump", mutFB)
	assert.Empty(t, fcMut.versionedLoops, "mutating specInline must not be admitted into loopver")
}
