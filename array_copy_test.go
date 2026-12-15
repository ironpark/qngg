package qngg

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestArraySliceConcat(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	for _, tc := range []struct{ name, body string }{
		{"dense", `
			let obj = {x: 2}, a = [1, obj, "s", 4n];
			let b = a.slice(-99, 99), c = a.slice(-3, -1).concat([4n], [obj]);
			a.fill(null);
			return b.length === 4 && b[1] === obj && c[0] === obj &&
				c[1] === "s" && c[2] === 4n && c[3] === obj &&
				b.slice(10).length === 0 && b.slice(3, 2).length === 0;
		`},
		{"holes", `
			let a = [1,,3];
			a.length = 4;
			let b = a.slice(), c = [0].concat(a, [5]);
			return b.length === 4 && !(1 in b) && !(3 in b) &&
				c.length === 6 && !(2 in c) && !(4 in c) && c[5] === 5;
		`},
		{"prototype", `
			let a = [1], hits = 0;
			a.length = 2;
			Object.setPrototypeOf(a, {__proto__: Array.prototype, get 1() { return ++hits }});
			return a.slice()[1] === 1 && a.concat([3])[1] === 2;
		`},
		{"species", `
			class A extends Array {}
			let a = new A(1, 2);
			if (!(a.slice() instanceof A && a.concat() instanceof A)) return false;
			let target = [9,9,9], calls = [];
			Object.defineProperty(A, Symbol.species, {value: function(n) {
				calls.push(n);
				return target;
			}});
			return a.slice(1) === target && target.length === 1 && target[0] === 2 &&
				a.concat([3]) === target && target.join() === "1,2,3" && calls.join() === "1,0";
		`},
		{"nonextensible species result", `
			let a = [1, 2], failed = 0;
			a.constructor = { [Symbol.species]: function(n) {
				return Object.preventExtensions(new Array(n));
			}};
			try { a.slice() } catch (e) { if (e instanceof TypeError) failed++ }
			try { a.concat() } catch (e) { if (e instanceof TypeError) failed++ }
			return failed === 2;
		`},
		{"observable lookups", `
			let a = [1,2];
			a.constructor = {get [Symbol.species]() { a.pop(); return Array }};
			let b = a.slice();
			let c = [3,4];
			Object.defineProperty(c, Symbol.isConcatSpreadable, {get() { c[0] = 5; return true }});
			let d = [6];
			d[Symbol.isConcatSpreadable] = false;
			let e = [1].concat(c, d);
			return b.length === 2 && !(1 in b) && e[1] === 5 && e[3] === d;
		`},
		{"proxy", `
			let hits = 0, p = new Proxy([1,2], {
				has(t,k) { hits++; return k !== "0" },
				get(t,k) { return k === "1" ? 42 : t[k] }
			});
			let b = p.slice(), c = [1].concat(p);
			return !(0 in b) && b[1] === 42 && !(1 in c) && c[2] === 42 && hits === 4;
		`},
		{"frozen", `
			let a = Object.freeze([1, 2]), b = a.slice(), c = a.concat(a);
			b[0] = c[2] = 7;
			return a[0] === 1 && b[0] === 7 && c.join() === "1,2,7,2";
		`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := rt.EvalAs[bool](t.Context(), "(() => {"+tc.body+"})()")
			require.NoError(t, err)
			require.True(t, ok)
		})
	}

	// Fail after copying references, then check that repeated failures
	// release both the partial arrays and their elements.
	failCopies := func() int64 {
		t.Helper()
		n, err := rt.EvalAs[int](t.Context(), `(() => {
			let n = 0;
			for (let i = 0; i < 100; i++) {
				let a = [{}], b = [{}, 0];
				Object.defineProperty(b, 1, { get() { throw i } });
				try { a.concat(b) } catch (e) { if (e === i) n++ }
				try { b.slice() } catch (e) { if (e === i) n++ }
			}
			return n;
		})()`)
		require.NoError(t, err)
		require.Equal(t, 200, n)
		rt.GC()
		return rt.MemoryUsage().ObjectCount
	}
	require.Equal(t, failCopies(), failCopies())
}
