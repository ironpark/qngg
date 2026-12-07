package unit

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// TestBuilderShapes covers control-flow and call shapes that are easy to
// get wrong in the SSA builder and in the interprocedural inference.
func TestBuilderShapes(t *testing.T) {
	t.Parallel()

	runCases(t, []progCase{
		{
			name: "function body starts with a loop header",
			src: `function halve(x) { do { x = x / 2 } while (x > 1); return x }
			      function count(a, i) { do { a[0] += i; i-- } while (i > 0 && i < 20); return a[0] }`,
			want: map[string]want{"halve": compiled("N", ir.KindNumber), "count": compiled("MN", ir.KindNumber)},
		},
		{
			name: "nested loops with break, continue and labels",
			src: `function f(a, n) {
			        let s = 0;
			        outer: for (let i = 0; i < a.length; i++) {
			          for (let j = 0; j < 4; j++) {
			            if (a[i] > n) continue outer;
			            if (j === 2) break;
			            if (a[i] < -n) break outer;
			            s += a[i] * j;
			          }
			          s++;
			        }
			        return s }`,
			want: map[string]want{"f": compiled("AN", ir.KindNumber)},
		},
		{
			name: "tail calls, self and mutual",
			src: `function loop(n, acc) { if (!(n > 0) || n > 100) return acc; return loop(n - 1, acc + n) }
			      function even(n) { if (!(n >= 0 && n < 100)) return false; return n === 0 ? true : odd(n - 1) }
			      function odd(n) { return n === 0 ? false : even(n - 1) }
			      function via(n) { return loop(n, 0) }`,
			want: map[string]want{
				"loop": compiled("NN", ir.KindNumber), "even": compiled("N", ir.KindBool),
				"odd": compiled("N", ir.KindBool), "via": compiled("N", ir.KindNumber),
			},
		},
		{
			name: "parameter kinds flow through recursion and call chains",
			src: `function sumFrom(a, i) { return i >= a.length ? 0 : a[i] + sumFrom(a, i + 1) }
			      function fill(a, i, v) { if (i < a.length) { a[i] = v; fill(a, i + 1, v) } }
			      function pass(a, b) { return leaf(b, a) }
			      function leaf(x, a) { return a.length + x }
			      function unusedMid(a, u, b) { return a + b }
			      function callsUnused(x) { return unusedMid(x, x, x) }`,
			want: map[string]want{
				"sumFrom": compiled("AN", ir.KindNumber), "fill": compiled("MNN", ir.KindUndef),
				"pass": compiled("AN", ir.KindNumber), "leaf": compiled("NA", ir.KindNumber),
				"unusedMid": compiled("NIN", ir.KindNumber), "callsUnused": compiled("N", ir.KindNumber),
			},
		},
		{
			name: "extra arguments are evaluated and dropped",
			src: `function two(a, b) { return a - b }
			      function extra(a, x) { return two(x, 1, a[0] = 7, x * 2) }`,
			want: map[string]want{"two": compiled("NN", ir.KindNumber), "extra": compiled("MN", ir.KindNumber)},
		},
		{
			name: "call results of every kind",
			src: `function isBig(x) { return x > 10 }
			      function nothing(a) { a[0] = 1 }
			      function useBool(x) { return isBig(x) ? 1 : 2 }
			      function boolArith(x) { return isBig(x) + 1 }
			      function useUndef(a) { return nothing(a) === undefined }
			      function undefArith(a) { return nothing(a) + 1 }
			      function passBool(x) { return isBig(isBig(x)) }`,
			want: map[string]want{
				"isBig": compiled("N", ir.KindBool), "nothing": compiled("M", ir.KindUndef),
				"useBool": compiled("N", ir.KindNumber), "boolArith": compiled("N", ir.KindNumber),
				"useUndef": compiled("M", ir.KindBool), "undefArith": compiled("M", ir.KindNumber),
				"passBool": skipped(SkipTypeConflict),
			},
		},
		{
			name: "conflicting argument kinds across callers",
			src: `function id(x) { return x }
			      function a1(a) { return id(a) }
			      function a2(a) { return id(a) + a.length }
			      function n1(x) { return id(x) + 1 }
			      function len(a) { return a.length }
			      function bad(x) { return len(x + 1) }`,
			want: map[string]want{
				"id": compiled("N", ir.KindNumber), "a1": compiled("N", ir.KindNumber),
				"a2": skipped(SkipTypeConflict),
				"n1": compiled("N", ir.KindNumber), "len": compiled("A", ir.KindNumber),
				"bad": skipped(SkipTypeConflict),
			},
		},
		{
			name: "logical operators and conditional values of one type",
			src: `function a(x, y) { return x || y }
			      function b(x, y) { return x && y }
			      function c(x, y) { return (x > 0 || y > 0) && !(x > y) }
			      function d(x) { const t = x > 0 ? x : -x; return t ? 1 / t : 0 }
			      function e(x, y) { let r = x; if (y > 0) { r = y } else if (y < -1) { r = -y } return r }`,
			want: map[string]want{
				"a": compiled("NN", ir.KindNumber), "b": compiled("NN", ir.KindNumber),
				"c": compiled("NN", ir.KindBool), "d": compiled("N", ir.KindNumber),
				"e": compiled("NN", ir.KindNumber),
			},
		},
		{
			name: "mixed kinds at a merge are a type conflict",
			src: `function a(x) { return x > 0 || x }
			      function b(x) { let r; if (x > 0) r = x; return r }
			      function c(x) { const r = x > 0 ? x : undefined; return r === undefined }`,
			want: map[string]want{
				"a": skipped(SkipTypeConflict), "b": skipped(SkipTypeConflict), "c": skipped(SkipTypeConflict),
			},
		},
		{
			name: "integer coercions and bit tricks",
			src: `function a(x) { return (x | 0) + (x >>> 0) + (x >> 1) + (x << 31) + ~x }
			      function b(x, y) { return (x & y) ^ (x | y) }
			      function c(x) { return x % 1 === 0 }
			      function d(x, y) { return x % y }
			      function e(x) { return -x - -0 + +x }
			      function f(x) { let i = x; i++; ++i; i--; return i++ + ++i }`,
			want: map[string]want{
				"a": compiled("N", ir.KindNumber), "b": compiled("NN", ir.KindNumber),
				"c": compiled("N", ir.KindBool), "d": compiled("NN", ir.KindNumber),
				"e": compiled("N", ir.KindNumber), "f": compiled("N", ir.KindNumber),
			},
		},
		{
			name: "allocation sizes follow ToIndex",
			src: `function mk(n) { return new Float64Array(n).length }
			      function mk8(n) { const t = new Uint8ClampedArray(n); for (let i = 0; i < t.length && i < 8; i++) t[i] = i * 100.5; return t.length ? t[t.length - 1] : -1 }
			      function empty() { return new Int32Array().length }`,
			want: map[string]want{
				"mk": compiled("N", ir.KindNumber), "mk8": compiled("N", ir.KindNumber),
				"empty": compiled("", ir.KindNumber),
			},
		},
	})
}

// loadModes returns the OOB mode of every array load of the function, in
// block order.
func loadModes(f *ir.Func) []ir.OOBMode {
	var modes []ir.OOBMode

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.Op == ir.OpArrayLoad {
				modes = append(modes, v.OOB)
			}
		}
	}

	return modes
}

// TestOOBModes pins the out-of-bounds mode chosen for each load (NEW-1): a
// load may produce NaN inline only when every use coerces it to a number or
// a boolean; anything that could observe undefined needs the bail.
func TestOOBModes(t *testing.T) {
	t.Parallel()

	const nan, bail = ir.OOBNaN, ir.OOBBail

	cases := []struct {
		name string
		src  string
		want []ir.OOBMode
	}{
		{"arithmetic operand", `function f(a, i) { return a[i] + 1 }`, []ir.OOBMode{nan}},
		{"compound update", `function f(a, i) { a[i] += 2; return 0 }`, []ir.OOBMode{nan}},
		{"relational", `function f(a, i) { return a[i] < 3 }`, []ir.OOBMode{nan}},
		{"truthiness", `function f(a, i) { return a[i] ? 1 : 2 }`, []ir.OOBMode{nan}},
		{"math", `function f(a, i) { return Math.sqrt(a[i]) + Math.max(a[i], 1) }`, []ir.OOBMode{nan, nan}},
		{"bit operations", `function f(a, i) { return a[i] | 0 }`, []ir.OOBMode{nan}},
		{"stored into an array", `function f(a, b, i) { b[i] = a[i] }`, []ir.OOBMode{nan}},
		{"allocation length", `function f(a, i) { return new Float64Array(a[i] & 7).length }`, []ir.OOBMode{nan}},
		{"returned", `function f(a, i) { return a[i] }`, []ir.OOBMode{bail}},
		{"strict equality", `function f(a, i) { return a[i] === 1 }`, []ir.OOBMode{bail}},
		{"loose inequality", `function f(a, i) { return a[i] != a[0] }`, []ir.OOBMode{bail, bail}},
		{"compared with undefined", `function f(a, i) { return a[i] === undefined }`, []ir.OOBMode{bail}},
		{"compared with null", `function f(a, i) { return a[i] == null }`, []ir.OOBMode{bail}},
		{"typeof", `function f(a, i) { return typeof a[i] === "number" }`, []ir.OOBMode{bail}},
		{"nullish coalescing", `function f(a, i) { return (a[i] ?? 5) + 1 }`, []ir.OOBMode{bail}},
		{"Number.isNaN", `function f(a, i) { return Number.isNaN(a[i]) }`, []ir.OOBMode{bail}},
		{"Number.isFinite", `function f(a, i) { return Number.isFinite(a[i]) }`, []ir.OOBMode{bail}},
		{"used as an index", `function f(a, i) { return a[a[i]] + 1 }`, []ir.OOBMode{bail, nan}},
		{"stored as an index", `function f(a, i) { a[a[i]] = 1 }`, []ir.OOBMode{bail}},
		{"passed to a function", `function g(x) { return x + 1 } function f(a, i) { return g(a[i]) }`, []ir.OOBMode{bail}},
		{"through a variable", `function f(a, i) { const v = a[i]; return v * 2 }`, []ir.OOBMode{nan}},
		{
			"through a merge to a return",
			`function f(a, i) { let v = 0; if (i > 0) v = a[i]; return v }`,
			[]ir.OOBMode{bail},
		},
		{
			"through a merge to arithmetic",
			`function f(a, i) { let v = 0; if (i > 0) v = a[i]; return v + 1 }`,
			[]ir.OOBMode{bail},
		},
		{
			"through a loop variable compared with undefined",
			`function f(a) { let v = 0; for (let i = 0; i < 3; i++) { if (v === undefined) return -1; v = a[i] } return 1 }`,
			[]ir.OOBMode{bail},
		},
		{
			"one use of two is observable",
			`function f(a, i) { const v = a[i]; return v + 1 > 0 ? v : 0 }`,
			[]ir.OOBMode{bail},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := compileJS(t, tc.src, false, Options{})

			m, ok := p.meta("f")
			if !ok {
				t.Fatalf("f is not compiled: %+v", p.res.Skipped)
			}

			got := loadModes(p.res.Module.Funcs[m.Index])
			if len(got) != len(tc.want) {
				t.Fatalf("load modes %v, want %v\n%s", got, tc.want, p.irText())
			}

			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("load %d has mode %d, want %d\n%s", i, got[i], tc.want[i], p.irText())
				}
			}

			if stats := p.diffAll(); stats.compared+stats.bails == 0 {
				t.Error("the differential run checked nothing")
			}
		})
	}
}
