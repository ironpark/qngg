package aot

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bindSrc is the script most Bind tests bind: one small function per
// behavior under test.
const bindSrc = `
function add(a, b) { return a + b; }
function isPos(x) { return x > 0; }
function store(a, v) { a[0] = v; }
function ignore2(a, b) { return a * 2; }
function hyp(a, b) { return Math.sqrt(a * a + b * b); }
function finite(x) { return Number.isFinite(x); }
function sq(x) { return x * x; }
function sqPlus(x) { return sq(x) + 1; }
function sum(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s; }
function scale(a, k) { for (let i = 0; i < a.length; i++) a[i] *= k; return a.length; }
function shift(a, b) { for (let i = 0; i < a.length; i++) a[i] = b[i] + 1; return a.length; }
function at(a, i) { return a[i]; }
function isUndef(a, i) { return a[i] === undefined; }
function setAt(a, i, v) { a[i] = v; return a[0]; }
function incThen(a, i) { a[0] = a[0] + 1; return a[i]; }
function mk(n) { const t = new Float64Array(n); return t.length; }
function fillThenMk(a, n) { a[0] = 99; const t = new Float64Array(n); return t.length; }
function bytes(n) { const t = new Uint8Array(n); t[0] = 300; return t[0] + t.length; }
function tdz(a) { if (a > 0) { return x + 1; } let x = a; return x; }
function rec(n) { return n <= 0 ? 0 : 1 + rec(n - 1); }
function big(n) { const t = new Float64Array(n); t[n - 1] = 5; return t[n - 1]; }
function fact(n) { return n <= 1 ? 1 : n * fact(n - 1); }
function viaThis() { return typeof this; }
function nargs() { return arguments.length; }
`

// bindCompiled are the functions of bindSrc that Bind installs; the other
// two use this and arguments, which only QuickJS implements.
var bindCompiled = []string{
	"add", "isPos", "store", "ignore2", "hyp", "finite", "sq", "sqPlus", "sum", "scale", "shift", "at",
	"isUndef", "setAt", "incThen", "mk", "fillThenMk", "bytes", "tdz", "rec", "big", "fact",
}

func newBindRuntime(t testing.TB) *qngg.Runtime {
	t.Helper()

	return newBindRuntimeStack(t, oracleStackBytes)
}

// deepStackBytes is the QuickJS stack limit of the tests that recurse until
// QuickJS refuses: with a larger one this build of QuickJS overruns its
// WebAssembly stack before it notices (an issue of the runtime, not of aot).
const deepStackBytes = 32 << 10

func newBindRuntimeStack(t testing.TB, stack int) *qngg.Runtime {
	t.Helper()

	rt, err := qngg.New(qngg.WithMaxStackSize(stack))
	require.NoError(t, err)

	t.Cleanup(func() { _ = rt.Close() })

	return rt
}

func evalJS(t testing.TB, rt *qngg.Runtime, src string) {
	t.Helper()

	v, err := rt.Eval(context.Background(), src, qngg.WithFilename("test.js"))
	require.NoError(t, err, "evaluate %s", src)
	v.Free()
}

func evalString(t testing.TB, rt *qngg.Runtime, src string) string {
	t.Helper()

	s, err := rt.EvalAs[string](context.Background(), "String("+src+")", qngg.WithFilename("test.js"))
	require.NoError(t, err, "evaluate %s", src)

	return s
}

// bindVia says how the tests bind a script.
type bindVia int

const (
	viaLoad bindVia = iota // aot.Load
	viaBind                // Compile, Eval, Module.Bind
)

func (v bindVia) String() string {
	if v == viaLoad {
		return "Load"
	}

	return "Bind"
}

// bindScript evaluates src in a new runtime and binds it.
func bindScript(t testing.TB, via bindVia, src string, cfg Config, bc BindConfig) (*qngg.Runtime, *Module, *Binding) {
	t.Helper()

	return bindScriptIn(t, newBindRuntime(t), via, src, cfg, bc)
}

// bindScriptIn is bindScript for a runtime the caller created.
func bindScriptIn(
	t testing.TB, rt *qngg.Runtime, via bindVia, src string, cfg Config, bc BindConfig,
) (*qngg.Runtime, *Module, *Binding) {
	t.Helper()

	var (
		mod *Module
		b   *Binding
		err error
	)

	if via == viaLoad {
		mod, b, err = Load(context.Background(), rt, "bound.js", src, cfg, bc)
		require.NoError(t, err)
	} else {
		mod, err = Compile(rt, "bound.js", src, cfg)
		require.NoError(t, err)

		evalJS(t, rt, src)

		b, err = mod.Bind(rt, bc)
		require.NoError(t, err)
	}

	t.Cleanup(func() {
		require.NoError(t, b.Close())
		require.NoError(t, mod.Close())
	})

	return rt, mod, b
}

// prepareObserve creates what observeCall needs while the builtins are
// still what they were: the setup of a case may replace them.
func prepareObserve(t testing.TB, rt *qngg.Runtime) {
	t.Helper()

	evalJS(t, rt, `globalThis.__out = new Float64Array(1); globalThis.__str = Object.prototype.toString;`)
}

// observeCall evaluates the call expression in rt and observes its result
// and, afterwards, the watch expressions: the bytes of a TypedArray, the
// string conversion of anything else. A result that is not a number, a
// boolean or undefined is observed as "<typeof>:<value>" (a string longer
// than 1 KiB as "string:#<length>").
func observeCall(t testing.TB, rt *qngg.Runtime, call string, watch []string) Observation {
	t.Helper()

	obs, err := observeCallCtx(context.Background(), t, rt, call, watch)
	require.NoError(t, err, "call %s", call)

	return obs
}

// observeCallCtx is observeCall under ctx, for generated code: instead of
// failing the test it returns the error of a call that escaped the
// try/catch around it (an uncatchable exception, or the interruption by
// ctx).
func observeCallCtx(ctx context.Context, t testing.TB, rt *qngg.Runtime, call string, watch []string) (Observation, error) {
	t.Helper()

	typ, err := rt.EvalAs[string](ctx, `(function () {
	let t;
	try {
		const r = (`+call+`);
		t = typeof r;
		if (t === "number") __out[0] = r;
		else if (t === "boolean") __out[0] = r ? 1 : 0;
		else if (t === "object" || t === "function") t += ":" + Reflect.apply(__str, r, []);
		else if (t !== "undefined") { const s = String(r); t += ":" + (s.length > 1024 ? "#" + s.length : s); }
	} catch (e) {
		t = "throw:" + ((e && e.name) || typeof e);
	}
	globalThis.__watch = [`+strings.Join(watch, ", ")+`];
	return t;
})()`, qngg.WithFilename("observe.js"),
	)
	if err != nil {
		return Observation{}, err
	}

	obs := Observation{Type: typ}

	out, err := rt.Get("__out")
	require.NoError(t, err)

	defer out.Free()

	var raw [8]byte

	_, err = out.ReadTypedArrayBytes(raw[:])
	require.NoError(t, err)

	switch typ {
	case "number":
		obs.NumBits = numBits(math.Float64frombits(binary.LittleEndian.Uint64(raw[:])))
	case "boolean":
		obs.Bool = binary.LittleEndian.Uint64(raw[:]) != 0
	}

	watched, err := rt.Get("__watch")
	require.NoError(t, err)

	defer watched.Free()

	for i := range watch {
		v, err := watched.Index(uint32(i))
		require.NoError(t, err)

		info, ok := v.TypedArrayInfo()
		if !ok {
			obs.ArrayBits = append(obs.ArrayBits, []byte("value:"+v.String()))
			v.Free()

			continue
		}

		img := make([]byte, info.ByteLen)

		_, err = v.ReadTypedArrayBytes(img)
		require.NoError(t, err)
		v.Free()

		if info.Kind == qngg.TypedArrayFloat64 {
			img = floatsToBytes(bytesToFloats(img)) // every NaN is one NaN
		}

		obs.ArrayBits = append(obs.ArrayBits, append([]byte(info.Kind.String()+":"), img...))
	}

	return obs, nil
}

// bindCase is one call observed on plain QuickJS and on a bound runtime.
type bindCase struct {
	name  string
	src   string   // bindSrc if empty
	setup string   // evaluated after binding, before the call
	call  string   // the call expression
	watch []string // expressions observed after the call
	// stats are the counters of the Binding after the call.
	stats BindStats
	cfg   Config
	bind  BindConfig
	stack int // QuickJS stack limit; oracleStackBytes if zero
}

func native(n uint64) BindStats  { return BindStats{NativeCalls: n} }
func decline(n uint64) BindStats { return BindStats{GuardDeclines: n} }
func deopt(n uint64) BindStats   { return BindStats{DeoptBailouts: n} }

// ObserveQuickJSCall observes the call of c on plain QuickJS.
func ObserveQuickJSCall(t testing.TB, c *bindCase) Observation {
	t.Helper()

	rt := newBindRuntimeStack(t, c.stackBytes())
	defer func() { require.NoError(t, rt.Close()) }()

	evalJS(t, rt, c.source())
	prepareObserve(t, rt)

	if c.setup != "" {
		evalJS(t, rt, c.setup)
	}

	return observeCall(t, rt, c.call, c.watch)
}

// ObserveBound observes the call of c in a runtime the script is bound in,
// and returns the counters of the Binding.
func ObserveBound(t testing.TB, via bindVia, c *bindCase) (Observation, BindStats) {
	t.Helper()

	rt, _, b := bindScriptIn(t, newBindRuntimeStack(t, c.stackBytes()), via, c.source(), c.cfg, c.bind)
	prepareObserve(t, rt)

	if c.setup != "" {
		evalJS(t, rt, c.setup)
	}

	obs := observeCall(t, rt, c.call, c.watch)

	return obs, b.Stats()
}

func (c *bindCase) stackBytes() int {
	if c.stack != 0 {
		return c.stack
	}

	return oracleStackBytes
}

func (c *bindCase) source() string {
	if c.src != "" {
		return c.src
	}

	return bindSrc
}

// runBindCases checks the transparency invariant, ObserveBound ==
// ObserveQuickJS, for every case and both ways of binding, and that each
// call took the path it is meant to exercise.
func runBindCases(t *testing.T, cases []bindCase) {
	t.Helper()

	for i := range cases {
		c := &cases[i]

		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			want := ObserveQuickJSCall(t, c)

			for _, via := range []bindVia{viaLoad, viaBind} {
				got, stats := ObserveBound(t, via, c)

				requireSameObservation(t, want, got, fmt.Sprintf("%s (%s): %s", c.name, via, c.call))
				assert.Equal(t, c.stats, stats, "%s (%s): %s took another path", c.name, via, c.call)
			}
		})
	}
}

func TestBindInstallsEveryCompiledDeclaration(t *testing.T) {
	t.Parallel()

	for _, via := range []bindVia{viaLoad, viaBind} {
		rt, mod, b := bindScript(t, via, bindSrc+"\nconst lex = function (x) { return x + 1; };\n", Config{}, BindConfig{})

		assert.Equal(t, bindCompiled, b.BoundFunctions())

		// A const-bound function is compiled but cannot be replaced.
		_, ok := mod.Lookup("lex")
		assert.True(t, ok, "lex is compiled")
		assert.Equal(t, "3", evalString(t, rt, "lex(2)"))
		assert.Equal(t, BindStats{}, b.Stats())

		names := b.BoundFunctions()
		names[0] = "changed"
		assert.Equal(t, bindCompiled, b.BoundFunctions(), "BoundFunctions returns a copy")
	}
}

// TestBindTypeBoundary is P0-1: a bound function is the original function
// for every caller, whatever it is called with.
func TestBindTypeBoundary(t *testing.T) {
	t.Parallel()

	runBindCases(t, []bindCase{
		{name: "numbers", call: `add(1, 2)`, stats: native(1)},
		{name: "string argument concatenates", call: `add("1", 2)`, stats: decline(1)},
		{name: "missing argument", call: `add(1)`, stats: decline(1)},
		{name: "no arguments", call: `add()`, stats: decline(1)},
		{name: "extra arguments are ignored", call: `add(1, 2, 3)`, stats: native(1)},
		{name: "NaN and Infinity are numbers", call: `add(NaN, Infinity)`, stats: native(1)},
		{name: "infinities cancel to NaN", call: `add(Infinity, -Infinity)`, stats: native(1)},
		{name: "negative zero survives", call: `add(-0, -0)`, stats: native(1)},
		{name: "boolean result", call: `isPos(3)`, stats: native(1)},
		{name: "boolean result false", call: `isPos(NaN)`, stats: native(1)},
		{name: "boolean argument", call: `add(true, 1)`, stats: decline(1)},
		{name: "null argument", call: `add(null, 1)`, stats: decline(1)},
		{name: "undefined argument", call: `add(undefined, 1)`, stats: decline(1)},
		{name: "bigint arguments", call: `add(1n, 2n)`, stats: decline(1)},
		{name: "mixed bigint throws", call: `add(1n, 2)`, stats: decline(1)},
		{name: "symbol argument throws", call: `add(Symbol(), 2)`, stats: decline(1)},
		{
			name:  "valueOf runs exactly as often",
			setup: `globalThis.n = 0; const o = { valueOf() { n++; return 5; } };`,
			call:  `add(o, 1)`, watch: []string{`n`}, stats: decline(1),
		},
		{
			name:  "undefined result",
			setup: `const x = new Float64Array(2);`,
			call:  `store(x, 4)`, watch: []string{`x`}, stats: native(1),
		},
		{name: "ignored parameter missing", call: `ignore2(4)`, stats: native(1)},
		{name: "ignored parameter of any type", call: `ignore2(4, "s")`, stats: native(1)},
		{name: "ignored parameter does not hide a bad one", call: `ignore2("4", 1)`, stats: decline(1)},
		{name: "constructor call", call: `new add(1, 2)`, stats: decline(1)},
		{name: "constructed object is an instance", call: `new add(1, 2) instanceof add`, stats: decline(1)},
		{
			name:  "constructed object has the prototype",
			setup: `add.prototype.tag = function () { return 7; };`,
			call:  `new add(1, 2).tag()`, stats: decline(1),
		},
		{name: "Reflect.construct with another new.target", call: `Reflect.construct(add, [1, 2], isPos) instanceof isPos`, stats: decline(1)},
		{name: "length", call: `add.length`},
		{name: "length of one", call: `sum.length`},
		{name: "length counts ignored parameters", call: `ignore2.length`},
		{name: "name", call: `add.name`},
		{name: "typeof", call: `typeof add`},
		{name: "this is ignored", call: `add.call({ x: 1 }, 1, 2)`, stats: native(1)},
		{name: "apply", call: `add.apply(null, [1, 2])`, stats: native(1)},
		{name: "Reflect.apply with a primitive this", call: `Reflect.apply(add, 5, [1, "x"])`, stats: decline(1)},
		{name: "bind", call: `add.bind(null, 40)(2)`, stats: native(1)},
		{name: "function using this is not bound", call: `viaThis.call(5)`},
		{name: "function using arguments is not bound", call: `nargs(1, 2, 3)`},
		{name: "recursion runs compiled", call: `fact(20)`, stats: native(1)},
		{name: "callee of a compiled function", call: `sqPlus(3)`, stats: native(1)},
		{name: "Number builtin", call: `finite(1 / 0)`, stats: native(1)},
		{name: "Math builtin", call: `hyp(3, 4)`, stats: native(1)},
		{name: "as a callback", call: `[1, 2, 3].map(sq).join()`, stats: native(3)},
		{name: "as a reducer gets extra arguments", call: `[1, 2, 3].reduce(add)`, stats: native(2)},
		{name: "as a sort comparator", call: `[3, 1, 2].sort(add).join()`, stats: native(3)},
	})
}

// TestBindArrays is P2-7 and P0-7: what is a Float64Array is decided by the
// object itself, and views alias inside compiled code as they do outside.
func TestBindArrays(t *testing.T) {
	t.Parallel()

	const x4 = `const x = new Float64Array([5, 1, 1, 1]); const y = new Float64Array([10, 20, 30, 40]);`

	runBindCases(t, []bindCase{
		{name: "read", setup: x4, call: `sum(x)`, watch: []string{`x`}, stats: native(1)},
		{name: "write", setup: x4, call: `scale(x, 2)`, watch: []string{`x`}, stats: native(1)},
		{name: "write NaN and -0", setup: x4, call: `scale(x, -0) + scale(y, NaN)`, watch: []string{`x`, `y`}, stats: native(2)},
		{name: "subarray", setup: x4, call: `scale(x.subarray(1, 3), 10)`, watch: []string{`x`}, stats: native(1)},
		{name: "view at an offset", setup: x4, call: `scale(new Float64Array(x.buffer, 16), 10)`, watch: []string{`x`}, stats: native(1)},
		{name: "two buffers", setup: x4, call: `shift(x, y)`, watch: []string{`x`, `y`}, stats: native(1)},
		{name: "same array twice", setup: x4, call: `shift(x, x)`, watch: []string{`x`}, stats: native(1)},
		{name: "two views of the same bytes", setup: x4, call: `shift(x, new Float64Array(x.buffer))`, watch: []string{`x`}, stats: native(1)},
		{
			// a[i] = b[i] + 1 with a one element ahead of b: every store
			// is read by the next iteration.
			name: "overlapping subarrays, writes feed reads", setup: x4,
			call: `shift(x.subarray(1), x.subarray(0, 3))`, watch: []string{`x`}, stats: native(1),
		},
		{
			name: "overlapping subarrays, reads ahead of writes", setup: x4,
			call: `shift(x.subarray(0, 3), x.subarray(1))`, watch: []string{`x`}, stats: native(1),
		},
		{
			name: "view inside a larger view", setup: x4,
			call: `shift(x, x.subarray(1, 3))`, watch: []string{`x`}, stats: native(1),
		},
		{
			name: "larger view second", setup: x4,
			call: `shift(x.subarray(2, 3), x)`, watch: []string{`x`}, stats: native(1),
		},
		{
			name: "touching views of one buffer", setup: x4,
			call: `shift(x.subarray(0, 2), x.subarray(2))`, watch: []string{`x`}, stats: native(1),
		},
		{name: "empty array", call: `sum(new Float64Array(0))`, stats: native(1)},
		{name: "empty subarray is not written", setup: x4, call: `scale(x.subarray(2, 2), 3)`, watch: []string{`x`}, stats: native(1)},
		{
			name: "empty and full views", setup: x4,
			call: `shift(x, x.subarray(4))`, watch: []string{`x`}, stats: native(1),
		},
		{
			name: "length-tracking view of a resizable buffer",
			setup: `const rab = new ArrayBuffer(32, { maxByteLength: 64 }); const lt = new Float64Array(rab);
				lt.set([1, 2, 3, 4]); rab.resize(48); lt[5] = 6;`,
			call: `scale(lt, 2)`, watch: []string{`lt`}, stats: native(1),
		},
		{
			name: "length-tracking view after shrinking",
			setup: `const rab = new ArrayBuffer(32, { maxByteLength: 64 }); const lt = new Float64Array(rab, 8);
				lt.set([1, 2, 3]); rab.resize(24);`,
			call: `sum(lt)`, watch: []string{`lt`}, stats: native(1),
		},
		{
			name: "fixed view a resizable buffer no longer covers",
			setup: `const rab = new ArrayBuffer(32, { maxByteLength: 64 }); const fx = new Float64Array(rab, 0, 4);
				fx.set([1, 2, 3, 4]); rab.resize(16);`,
			call: `sum(fx)`, stats: decline(1),
		},
		{
			name:  "detached buffer",
			setup: `const buf = new ArrayBuffer(32); const dx = new Float64Array(buf); dx[0] = 3; buf.transfer();`,
			call:  `sum(dx)`, stats: decline(1),
		},
		{
			name:  "detached buffer, write",
			setup: `const buf = new ArrayBuffer(32); const dx = new Float64Array(buf); buf.transfer();`,
			call:  `scale(dx, 2)`, stats: decline(1),
		},
		{name: "Uint8Array", call: `sum(new Uint8Array([1, 2, 3]))`, stats: decline(1)},
		{name: "Float32Array", call: `sum(new Float32Array([1.5, 2.5]))`, stats: decline(1)},
		{name: "BigInt64Array throws", call: `sum(new BigInt64Array([1n, 2n]))`, stats: decline(1)},
		{name: "plain Array", call: `sum([1, 2, 3])`, stats: decline(1)},
		{name: "plain Array is written", setup: `const p = [1, 2, 3];`, call: `scale(p, 2)`, watch: []string{`p.join()`}, stats: decline(1)},
		{name: "string", call: `sum("123")`, stats: decline(1)},
		{name: "null throws", call: `sum(null)`, stats: decline(1)},
		{name: "missing array throws", call: `sum()`, stats: decline(1)},
		{name: "number where an array is expected", call: `sum(5)`, stats: decline(1)},
		{name: "array where a number is expected", setup: x4, call: `scale(x, x)`, watch: []string{`x`}, stats: decline(1)},
		{name: "DataView", call: `sum(new DataView(new ArrayBuffer(16)))`, stats: decline(1)},
		{name: "ArrayBuffer", call: `sum(new ArrayBuffer(16))`, stats: decline(1)},
		{
			// The log of traps is the same: the guard never touched it.
			name: "Proxy of a Float64Array",
			setup: `globalThis.traps = [];
				const px = new Proxy(new Float64Array([1, 2]), {
					get(t, k) { traps.push("get " + String(k)); return Reflect.get(t, k, t); },
					getPrototypeOf(t) { traps.push("getPrototypeOf"); return Reflect.getPrototypeOf(t); },
					getOwnPropertyDescriptor(t, k) { traps.push("gopd " + String(k)); return Reflect.getOwnPropertyDescriptor(t, k); },
					has(t, k) { traps.push("has " + String(k)); return Reflect.has(t, k); },
				});`,
			call: `sum(px)`, watch: []string{`traps.join()`}, stats: decline(1),
		},
		{
			name:  "object claiming to be a Float64Array",
			call:  `sum({ length: 2, 0: 5, 1: 6, constructor: { name: "Float64Array" }, [Symbol.toStringTag]: "Float64Array" })`,
			stats: decline(1),
		},
		{name: "object inheriting from Float64Array.prototype throws", call: `sum(Object.create(Float64Array.prototype))`, stats: decline(1)},
		{
			name:  "own length property",
			setup: `const sl = new Float64Array([1, 2, 3]); Object.defineProperty(sl, "length", { value: 1 });`,
			call:  `sum(sl)`, stats: decline(1),
		},
		{
			name: "own length accessor is called as often",
			setup: `globalThis.n = 0; const sl = new Float64Array([1, 2, 3]);
				Object.defineProperty(sl, "length", { get() { n++; return 2; } });`,
			call: `sum(sl)`, watch: []string{`n`}, stats: decline(1),
		},
		{
			name: "length defined on Float64Array.prototype",
			setup: `const x = new Float64Array([1, 2, 3]);
				Object.defineProperty(Float64Array.prototype, "length", { value: 1, configurable: true });`,
			call: `sum(x)`, stats: decline(1),
		},
		{
			name: "length accessor of TypedArray replaced",
			setup: `const x = new Float64Array([1, 2, 3]);
				Object.defineProperty(Object.getPrototypeOf(Float64Array.prototype), "length", { get() { return 2; }, configurable: true });`,
			call: `sum(x)`, stats: decline(1),
		},
		{
			name: "length accessor of TypedArray deleted",
			setup: `const x = new Float64Array([1, 2, 3]);
				delete Object.getPrototypeOf(Float64Array.prototype).length;`,
			call: `sum(x)`, stats: decline(1),
		},
		{
			name:  "length replaced, array allocated by the function",
			setup: `Object.defineProperty(Object.getPrototypeOf(Float64Array.prototype), "length", { get() { return 2; }, configurable: true });`,
			call:  `mk(5)`, stats: decline(1),
		},
		{
			name:  "length defined on Uint8Array.prototype, array allocated by the function",
			setup: `Object.defineProperty(Uint8Array.prototype, "length", { value: 1, configurable: true });`,
			call:  `bytes(5)`, stats: decline(1),
		},
		{name: "array of another kind allocated by the function", call: `bytes(5)`, stats: native(1)},
		{
			name:  "subclass overriding length",
			setup: `class Short extends Float64Array { get length() { return 1; } }`,
			call:  `sum(new Short([1, 2, 3]))`, stats: decline(1),
		},
		{name: "plain subclass", setup: `class Sub extends Float64Array {}`, call: `sum(new Sub([1, 2, 3]))`, stats: decline(1)},
		{
			name:  "prototype removed",
			setup: `const x = new Float64Array([1, 2, 3]); Object.setPrototypeOf(x, null);`,
			call:  `sum(x)`, stats: decline(1),
		},
		{
			name:  "array from another realm's shape: prototype swapped",
			setup: `const x = new Float64Array([1, 2, 3]); Object.setPrototypeOf(x, Uint8Array.prototype);`,
			call:  `sum(x)`, stats: decline(1),
		},
		{
			name:  "frozen empty array",
			setup: `const fz = Object.freeze(new Float64Array(0));`,
			call:  `sum(fz)`, stats: native(1),
		},
	})
}

// TestBindTemporalDeadZoneOfDependency: while the script declaring a global
// again has not reached the declaration, the name cannot be read; the
// original function is the one that throws.
func TestBindTemporalDeadZoneOfDependency(t *testing.T) {
	t.Parallel()

	const script = `globalThis.r = "none"; try { r = hyp(3, 4); } catch (e) { r = e.name; }
		let Math = { sqrt() { return 9; } };`

	plain := newBindRuntime(t)
	evalJS(t, plain, bindSrc)
	evalJS(t, plain, script)

	want := evalString(t, plain, `[r, hyp(3, 4)]`)
	require.Equal(t, "ReferenceError,9", want)

	for _, via := range []bindVia{viaLoad, viaBind} {
		rt, _, b := bindScript(t, via, bindSrc, Config{}, BindConfig{})

		evalJS(t, rt, script)
		assert.Equal(t, want, evalString(t, rt, `[r, hyp(3, 4)]`))
		assert.Equal(t, decline(2), b.Stats())
	}
}

// TestBindImmutableBuffer: a read-only parameter accepts a view of an
// immutable buffer; a Mutated one leaves it to QuickJS.
func TestBindImmutableBuffer(t *testing.T) {
	t.Parallel()

	probe := newBindRuntime(t)
	if evalString(t, probe, `typeof ArrayBuffer.prototype.transferToImmutable`) != "function" {
		t.Skip("this QuickJS-NG build has no ArrayBuffer.prototype.transferToImmutable")
	}

	const imm = `const imm = new Float64Array(new Float64Array([1, 2, 3]).buffer.transferToImmutable());
		const y = new Float64Array([7, 8, 9]);`

	runBindCases(t, []bindCase{
		{name: "read", setup: imm, call: `sum(imm)`, watch: []string{`imm`}, stats: native(1)},
		{name: "write", setup: imm, call: `scale(imm, 2)`, watch: []string{`imm`}, stats: decline(1)},
		{name: "read next to a written array", setup: imm, call: `shift(y, imm)`, watch: []string{`imm`, `y`}, stats: native(1)},
		{name: "written from a mutable array", setup: imm, call: `shift(imm, y)`, watch: []string{`imm`, `y`}, stats: decline(1)},
		{name: "store through setAt", setup: imm, call: `setAt(imm, 0, 5)`, watch: []string{`imm`}, stats: decline(1)},
	})
}

// TestBindDeopt is NEW-1 and P2-9: when compiled code cannot produce what
// QuickJS would (undefined from an out-of-bounds read, an exception), the
// call is run again by the original function, and compiled code has written
// nothing by then.
func TestBindDeopt(t *testing.T) {
	t.Parallel()

	const x4 = `const x = new Float64Array([1, 2, 3, 4]);`

	small := BindConfig{Instance: InstanceConfig{MaxMemoryBytes: 64 << 10}}

	runBindCases(t, []bindCase{
		{name: "in bounds", setup: x4, call: `at(x, 1)`, stats: native(1)},
		{name: "out of bounds read is undefined", setup: x4, call: `at(x, 5)`, stats: deopt(1)},
		{name: "negative index", setup: x4, call: `at(x, -1)`, stats: deopt(1)},
		{name: "fractional index", setup: x4, call: `at(x, 1.5)`, stats: deopt(1)},
		{name: "index Infinity", setup: x4, call: `at(x, Infinity)`, stats: deopt(1)},
		{name: "index -0", setup: x4, call: `at(x, -0)`, stats: native(1)},
		{name: "index 2^32", setup: x4, call: `at(x, 4294967296)`, stats: deopt(1)},
		{name: "out of bounds compared with undefined", setup: x4, call: `isUndef(x, 5)`, stats: deopt(1)},
		{name: "in bounds compared with undefined", setup: x4, call: `isUndef(x, 0)`, stats: native(1)},
		{
			// QuickJS-NG keeps "NaN" as an ordinary property of a typed
			// array; compiled code leaves every NaN index to it.
			name: "read at NaN finds the property", setup: x4 + ` x["NaN"] = 42;`,
			call: `at(x, NaN)`, watch: []string{`x`, `x["NaN"]`}, stats: deopt(1),
		},
		{name: "read at NaN without the property", setup: x4, call: `at(x, NaN)`, stats: deopt(1)},
		{
			name: "write at NaN", setup: x4,
			call: `setAt(x, NaN, 7)`, watch: []string{`x`, `x["NaN"]`}, stats: deopt(1),
		},
		{
			name: "write at NaN over the property", setup: x4 + ` x["NaN"] = 42;`,
			call: `setAt(x, NaN, 7)`, watch: []string{`x`, `x["NaN"]`}, stats: deopt(1),
		},
		{name: "out of bounds write is dropped", setup: x4, call: `setAt(x, 9, 7)`, watch: []string{`x`}, stats: native(1)},
		{
			// Had the compiled code committed before it gave up, x[0]
			// would be incremented twice.
			name: "nothing is written before a deopt", setup: x4,
			call: `incThen(x, 9)`, watch: []string{`x`}, stats: deopt(1),
		},
		{name: "write then in-bounds read", setup: x4, call: `incThen(x, 0)`, watch: []string{`x`}, stats: native(1)},
		{name: "allocation", call: `mk(3)`, stats: native(1)},
		{name: "negative length is a RangeError", call: `mk(-1)`, stats: deopt(1)},
		{name: "fractional length is truncated", call: `mk(1.5)`, stats: native(1)},
		{name: "huge length is a RangeError", call: `mk(1e300)`, stats: deopt(1)},
		{name: "NaN length is zero", call: `mk(NaN)`, stats: native(1)},
		{
			name: "store before a RangeError happens once", setup: x4,
			call: `fillThenMk(x, -1)`, watch: []string{`x`}, stats: deopt(1),
		},
		{name: "temporal dead zone is a ReferenceError", call: `tdz(1)`, stats: deopt(1)},
		{name: "after the dead zone", call: `tdz(0)`, stats: native(1)},
		{
			name: "allocation over the memory limit runs on QuickJS",
			call: `big(100000)`, bind: small, stats: deopt(1),
		},
		{
			name: "argument over the memory limit runs on QuickJS", bind: small,
			setup: `const huge = new Float64Array(100000); huge[99999] = 3;`,
			call:  `scale(huge, 2) + huge[99999]`, stats: deopt(1),
		},
		{
			name: "argument within the memory limit", bind: small,
			setup: `const some = new Float64Array(1000); some[999] = 3;`,
			call:  `scale(some, 2) + some[999]`, stats: native(1),
		},
	})
}

// TestBindStackOverflow: recursion deeper than the compiled code's stack is
// finished (here: refused, with the same RangeError) by QuickJS.
func TestBindStackOverflow(t *testing.T) {
	t.Parallel()

	c := &bindCase{call: `rec(20000)`, cfg: Config{MaxWasmStackBytes: 128 << 10}, stack: deepStackBytes}
	want := ObserveQuickJSCall(t, c)
	require.Equal(t, "throw:RangeError", want.Type)

	for _, via := range []bindVia{viaLoad, viaBind} {
		got, stats := ObserveBound(t, via, c)
		requireSameObservation(t, want, got, via.String())

		assert.Zero(t, stats.NativeCalls)
		assert.Zero(t, stats.GuardDeclines)
		assert.NotZero(t, stats.DeoptBailouts)
	}

	// A depth the compiled code's stack holds runs compiled.
	c = &bindCase{call: `rec(50)`, cfg: Config{MaxWasmStackBytes: 128 << 10}, stack: deepStackBytes}
	want = ObserveQuickJSCall(t, c)
	require.Equal(t, "number", want.Type)

	got, stats := ObserveBound(t, viaLoad, c)
	requireSameObservation(t, want, got, c.call)
	assert.Equal(t, native(1), stats)
}

// TestBindGuards is P2-8: compiled code was specialized against bindings
// JavaScript can change; when one changed, the call goes to QuickJS, and
// finding that out runs no JavaScript.
func TestBindGuards(t *testing.T) {
	t.Parallel()

	trusted := BindConfig{TrustedBindings: true}

	runBindCases(t, []bindCase{
		{name: "callee reassigned", setup: `sq = function (x) { return 100; };`, call: `sqPlus(3)`, stats: decline(1)},
		{name: "callee reassigned and put back", setup: `const w = sq; sq = function (x) { return 100; }; sq = w;`, call: `sqPlus(3)`, stats: native(1)},
		{name: "callee replaced by a non-function", setup: `sq = 5;`, call: `sqPlus(3)`, stats: decline(1)},
		{name: "recursive function reassigned", setup: `const f = fact; fact = function (n) { return 2; };`, call: `f(5)`, stats: decline(1)},
		{name: "the function itself reassigned", setup: `add = function () { return "mine"; };`, call: `add(1, 2)`},
		{name: "Math.sqrt replaced", setup: `Math.sqrt = function () { return 7; };`, call: `hyp(3, 4)`, stats: decline(1)},
		{name: "Math.sqrt put back", setup: `const s = Math.sqrt; Math.sqrt = function () { return 7; }; Math.sqrt = s;`, call: `hyp(3, 4)`, stats: native(1)},
		{name: "Math.sqrt deleted", setup: `delete Math.sqrt;`, call: `hyp(3, 4)`, stats: decline(1)},
		{
			// The getter runs once, for the original function's own read.
			name: "Math.sqrt made an accessor",
			setup: `globalThis.n = 0; const s = Math.sqrt;
				Object.defineProperty(Math, "sqrt", { get() { n++; return s; }, configurable: true });`,
			call: `hyp(3, 4)`, watch: []string{`n`}, stats: decline(1),
		},
		{
			name:  "Math.sqrt made a setter-only accessor",
			setup: `Object.defineProperty(Math, "sqrt", { set(v) {}, configurable: true });`,
			call:  `hyp(3, 4)`, stats: decline(1),
		},
		{name: "another Math method replaced", setup: `Math.cbrt = function () { return 7; };`, call: `hyp(3, 4)`, stats: native(1)},
		{name: "Math replaced", setup: `Math = { sqrt() { return 9; } };`, call: `hyp(3, 4)`, stats: decline(1)},
		{
			name:  "Math replaced by a copy",
			setup: `const m = Math; Math = Object.create(m);`,
			call:  `hyp(3, 4)`, stats: decline(1),
		},
		{name: "Math deleted", setup: `delete globalThis.Math;`, call: `hyp(3, 4)`, stats: decline(1)},
		{
			name: "Math made an accessor",
			setup: `globalThis.n = 0; const m = Math;
				Object.defineProperty(globalThis, "Math", { get() { n++; return m; }, configurable: true });`,
			call: `hyp(3, 4)`, watch: []string{`n`}, stats: decline(1),
		},
		{name: "Number.isFinite replaced", setup: `Number.isFinite = function () { return "no"; };`, call: `finite(1)`, stats: decline(1)},
		{name: "Number replaced", setup: `Number = { isFinite() { return 3; } };`, call: `finite(1)`, stats: decline(1)},
		{
			name: "Number.isFinite made an accessor",
			setup: `globalThis.n = 0; const f = Number.isFinite;
				Object.defineProperty(Number, "isFinite", { get() { n++; return f; }, configurable: true });`,
			call: `finite(1)`, watch: []string{`n`}, stats: decline(1),
		},
		{name: "Float64Array replaced", setup: `Float64Array = Uint8Array;`, call: `mk(3)`, stats: decline(1)},
		{name: "Float64Array replaced by a function", setup: `Float64Array = function (n) { return { length: 77 }; };`, call: `mk(3)`, stats: decline(1)},
		{
			name: "Float64Array made an accessor",
			setup: `globalThis.n = 0; const c = Float64Array;
				Object.defineProperty(globalThis, "Float64Array", { get() { n++; return c; }, configurable: true });`,
			call: `mk(3)`, watch: []string{`n`}, stats: decline(1),
		},
		{name: "Float64Array deleted", setup: `delete globalThis.Float64Array;`, call: `mk(3)`, stats: decline(1)},
		{
			// An array argument does not read the global Float64Array.
			name: "Float64Array replaced, array argument", setup: `const x = new Float64Array([1, 2]); Float64Array = Uint8Array;`,
			call: `sum(x)`, stats: native(1),
		},
		{name: "Uint8Array replaced", setup: `Uint8Array = Float64Array;`, call: `bytes(5)`, stats: decline(1)},
		{name: "Reflect.apply replaced does not reach the wrapper", setup: `Reflect.apply = function () { return "hijacked"; };`, call: `add("1", 2)`, stats: decline(1)},
		{name: "Function.prototype.apply replaced does not reach the wrapper", setup: `Function.prototype.apply = function () { return "hijacked"; };`, call: `add("1", 2)`, stats: decline(1)},
		{name: "Reflect.construct replaced does not reach the wrapper", setup: `Reflect.construct = function () { return 5; };`, call: `new add(1, 2) instanceof add`, stats: decline(1)},
		{
			name:  "Object.prototype polluted",
			setup: `Object.prototype.get = function () { return 1; }; Object.prototype.value = 5; Object.prototype.writable = false;`,
			call:  `add(1, 2) + hyp(3, 4)`, stats: native(2),
		},
		{name: "unrelated global does not matter", setup: `globalThis.sqrt = 1;`, call: `hyp(3, 4)`, stats: native(1)},

		// A later script may declare a configurable global again; the
		// functions then mean the declaration.
		{name: "Math declared with let", setup: `let Math = { sqrt() { return 9; } };`, call: `hyp(3, 4)`, stats: decline(1)},
		{name: "Math declared with const", setup: `const Math = { sqrt() { return 9; } };`, call: `hyp(3, 4)`, stats: decline(1)},
		{name: "Math declared with class", setup: `class Math { static sqrt() { return 9; } }`, call: `hyp(3, 4)`, stats: decline(1)},
		{name: "Number declared with let", setup: `let Number = { isFinite() { return "no"; } };`, call: `finite(1)`, stats: decline(1)},
		{name: "Float64Array declared with let", setup: `let Float64Array = Uint8Array;`, call: `mk(3)`, stats: decline(1)},
		{name: "Uint8Array declared with let", setup: `let Uint8Array = function () { return { length: 7 }; };`, call: `bytes(5)`, stats: decline(1)},
		{
			name:  "Float64Array declared with let, array argument",
			setup: `const x = new globalThis.Float64Array([1, 2]); let Float64Array = Uint8Array;`, call: `sum(x)`, stats: native(1),
		},
		{name: "let of the same value", setup: `let Math = globalThis.Math;`, call: `hyp(3, 4)`, stats: native(1)},

		// TrustedBindings: the arguments are still checked.
		{name: "trusted: numbers", bind: trusted, call: `hyp(3, 4)`, stats: native(1)},
		{name: "trusted: string argument", bind: trusted, call: `add("1", 2)`, stats: decline(1)},
		{name: "trusted: plain Array", bind: trusted, call: `sum([1, 2, 3])`, stats: decline(1)},
		{
			name: "trusted: own length property", bind: trusted,
			setup: `const sl = new Float64Array([1, 2, 3]); Object.defineProperty(sl, "length", { value: 1 });`,
			call:  `sum(sl)`, stats: decline(1),
		},
		{name: "trusted: deopt", bind: trusted, call: `mk(-1)`, stats: deopt(1)},
	})
}

// TestBindTrustedSkipsDependencyChecks: with TrustedBindings the promise is
// taken at its word, so breaking it shows.
func TestBindTrustedSkipsDependencyChecks(t *testing.T) {
	t.Parallel()

	for _, via := range []bindVia{viaLoad, viaBind} {
		rt, _, b := bindScript(t, via, bindSrc, Config{}, BindConfig{TrustedBindings: true})

		evalJS(t, rt, `Math.sqrt = function () { return 7; }; sq = function () { return 100; };`)

		assert.Equal(t, "5", evalString(t, rt, `hyp(3, 4)`), "compiled code keeps the builtin sqrt")
		assert.Equal(t, "10", evalString(t, rt, `sqPlus(3)`), "compiled code keeps the compiled sq")
		assert.Equal(t, native(2), b.Stats())

		// Without the promise the same calls follow the script.
		rt2, _, b2 := bindScript(t, via, bindSrc, Config{}, BindConfig{})

		evalJS(t, rt2, `Math.sqrt = function () { return 7; }; sq = function () { return 100; };`)

		assert.Equal(t, "7", evalString(t, rt2, `hyp(3, 4)`))
		assert.Equal(t, "101", evalString(t, rt2, `sqPlus(3)`))
		assert.Equal(t, decline(2), b2.Stats())
	}
}

// TestLoadCapturesBuiltinsBeforeTheScript: a script that replaces a builtin
// its own functions use cannot be bound, because the compiled code calls
// the real one; Bind on its own has no way to tell and takes the runtime as
// it finds it.
func TestLoadCapturesBuiltinsBeforeTheScript(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	for _, tc := range []struct {
		name, patch, call, want string
		// culprit is what Load refuses to bind for. It is empty where the
		// compiler itself sees the assignment and leaves the functions
		// using the global to QuickJS.
		culprit string
	}{
		{"Math.sqrt", `Math.sqrt = function () { return 7; };`, `hyp(3, 4)`, "7", "Math.sqrt"},
		{"Math.sqrt by defineProperty", `Object.defineProperty(Math, "sqrt", { value: function () { return 7; } });`, `hyp(3, 4)`, "7", "Math.sqrt"},
		{"Math through an alias", `globalThis["Ma" + "th"] = { sqrt() { return 9; } };`, `hyp(3, 4)`, "9", "Math"},
		{"Math", `Math = { sqrt() { return 9; } };`, `hyp(3, 4)`, "9", ""},
		{"Number.isFinite", `Number.isFinite = function () { return "no"; };`, `finite(1)`, "no", "Number.isFinite"},
		{"Float64Array", `Float64Array = function () { return { length: 77 }; };`, `mk(3)`, "77", ""},
		{
			"Float64Array through an alias", `globalThis["Float64" + "Array"] = function () { return { length: 77 }; };`,
			`mk(3)`, "77", "Float64Array",
		},
		{
			"TypedArray length", `Object.defineProperty(Object.getPrototypeOf(Float64Array.prototype), "length", { get() { return 2; }, configurable: true });`,
			`sum(new Float64Array(5))`, "0", "Float64Array",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rt := newBindRuntime(t)

			mod, b, err := Load(ctx, rt, "patched.js", tc.patch+bindSrc, Config{})

			if tc.culprit == "" {
				require.NoError(t, err)

				defer mod.Close()
				defer b.Close()

				// The patched function is not compiled, the others are.
				assert.Equal(t, tc.want, evalString(t, rt, tc.call))
				assert.Equal(t, "3", evalString(t, rt, `add(1, 2)`))
				assert.Equal(t, native(1), b.Stats())

				return
			}

			require.Nil(t, mod)
			require.Nil(t, b)

			be, ok := errors.AsType[*BindError](err)
			require.True(t, ok, "got %v", err)
			assert.Equal(t, tc.culprit, be.Name)

			// The script ran, unbound, and behaves as written.
			assert.Equal(t, tc.want, evalString(t, rt, tc.call))
			assert.Equal(t, "3", evalString(t, rt, `add(1, 2)`))

			// Nothing is left behind: the runtime can be bound.
			mod2, err := Compile(rt, "other.js", `function other(a) { return a + 1; }`, Config{})
			require.NoError(t, err)

			defer mod2.Close()

			evalJS(t, rt, `function other(a) { return a + 1; }`)

			b2, err := mod2.Bind(rt)
			require.NoError(t, err)
			assert.Equal(t, "2", evalString(t, rt, `other(1)`))
			assert.Equal(t, native(1), b2.Stats())
			require.NoError(t, b2.Close())
		})
	}

	// A script may replace what its compiled functions do not use.
	rt := newBindRuntime(t)

	mod, b, err := Load(ctx, rt, "patched.js", `Math.cbrt = function () { return 7; };`+bindSrc, Config{})
	require.NoError(t, err)

	defer mod.Close()
	defer b.Close()

	assert.Equal(t, "5", evalString(t, rt, `hyp(3, 4)`))
	assert.Equal(t, native(1), b.Stats())
}

func TestLoadErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rt := newBindRuntime(t)

	_, _, err := Load(ctx, nil, "a.js", bindSrc, Config{})
	require.Error(t, err)

	_, _, err = Load(ctx, rt, "a.js", bindSrc, Config{}, BindConfig{}, BindConfig{})
	require.Error(t, err)

	_, _, err = Load(ctx, rt, "m.js", `export function f(a) { return a; }`, Config{AsModule: true})
	require.ErrorIs(t, err, ErrESModuleBind)

	_, _, err = Load(ctx, rt, "syntax.js", `function (`, Config{})
	require.Error(t, err)

	// A script that throws has still run up to there; nothing is bound.
	_, _, err = Load(ctx, rt, "throws.js", `function early(a) { return a + 1; } throw new RangeError("stop");`, Config{})
	require.Error(t, err)

	qerr, ok := errors.AsType[*qngg.Error](err)
	require.True(t, ok, "got %v", err)
	assert.Equal(t, "RangeError", qerr.Name)

	_, _, err = Load(ctx, rt, "bad.js", bindSrc, Config{}, BindConfig{Instance: InstanceConfig{MaxMemoryBytes: 1}})
	require.Error(t, err)
	assert.Equal(t, "3", evalString(t, rt, `add(1, 2)`), "the script ran")

	// None of the failures left a Binding behind.
	mod, b, err := Load(ctx, rt, "ok.js", `function fine(a) { return a + 1; }`, Config{})
	require.NoError(t, err)

	defer mod.Close()
	defer b.Close()

	assert.Equal(t, []string{"fine"}, b.BoundFunctions())

	_, _, err = Load(ctx, rt, "again.js", `function second(a) { return a + 2; }`, Config{})
	require.ErrorIs(t, err, ErrAlreadyBound)
	assert.Equal(t, "undefined", evalString(t, rt, `typeof second`), "an already bound runtime is refused before the script runs")
}

// TestBindClose: Close gives the globals back, turns captured wrappers into
// the original function and leaves what the script changed alone.
func TestBindClose(t *testing.T) {
	t.Parallel()

	rt := newBindRuntime(t)

	mod, err := Compile(rt, "bound.js", bindSrc, Config{})
	require.NoError(t, err)

	defer mod.Close()

	evalJS(t, rt, bindSrc)
	evalJS(t, rt, `globalThis.orig = { add, sq, sum, hyp };`)

	b, err := mod.Bind(rt)
	require.NoError(t, err)

	assert.Equal(t, "false", evalString(t, rt, `add === orig.add`))
	assert.Equal(t, "true,false", evalString(t, rt, `[add.prototype === orig.add.prototype, Object.hasOwn(globalThis, "orig") && add === orig.sq]`))

	// The script keeps a wrapper, reassigns one global and deletes nothing.
	evalJS(t, rt, `globalThis.kept = add; globalThis.mine = function (x) { return -x; }; sq = mine;`)

	assert.Equal(t, "3", evalString(t, rt, `kept(1, 2)`))
	assert.Equal(t, native(1), b.Stats())

	require.NoError(t, b.Close())
	require.NoError(t, b.Close(), "Close is idempotent")

	assert.Equal(t, "true,true,true", evalString(t, rt, `[add === orig.add, sum === orig.sum, hyp === orig.hyp]`))
	assert.Equal(t, "true", evalString(t, rt, `sq === mine`), "a global the script reassigned keeps its value")

	// The captured wrapper is the original function now.
	assert.Equal(t, "3", evalString(t, rt, `kept(1, 2)`))
	assert.Equal(t, "12", evalString(t, rt, `kept("1", 2)`))
	assert.Equal(t, "true", evalString(t, rt, `new kept(1, 2) instanceof orig.add`))
	assert.Equal(t, native(1), b.Stats(), "a closed Binding counts nothing")
	assert.Equal(t, bindCompiled, b.BoundFunctions())

	// The descriptor is what a function declaration has.
	assert.Equal(t, `{"writable":true,"enumerable":true,"configurable":false}`,
		evalString(t, rt, `JSON.stringify(Object.getOwnPropertyDescriptor(globalThis, "add"))`))

	// The runtime holds no Go function any more, although the script
	// still holds a wrapper: it can be snapshotted, and bound again.

	_, err = rt.Snapshot()
	require.NoError(t, err)

	b2, err := mod.Bind(rt)
	require.NoError(t, err)
	assert.Equal(t, "3", evalString(t, rt, `add(1, 2)`))
	assert.Equal(t, native(1), b2.Stats())
	require.NoError(t, b2.Close())
}

// TestBindDescriptor: binding changes the value of the global and nothing
// else about it.
func TestBindDescriptor(t *testing.T) {
	t.Parallel()

	rt, _, _ := bindScript(t, viaLoad, bindSrc, Config{}, BindConfig{})

	assert.Equal(t, `{"writable":true,"enumerable":true,"configurable":false}`,
		evalString(t, rt, `JSON.stringify(Object.getOwnPropertyDescriptor(globalThis, "add"))`))
	assert.Equal(t, `{"value":"add","writable":false,"enumerable":false,"configurable":true}`,
		evalString(t, rt, `JSON.stringify(Object.getOwnPropertyDescriptor(add, "name"))`))
	assert.Equal(t, `{"value":2,"writable":false,"enumerable":false,"configurable":true}`,
		evalString(t, rt, `JSON.stringify(Object.getOwnPropertyDescriptor(add, "length"))`))

	// Nothing else is added to the global object.
	plain := newBindRuntime(t)
	evalJS(t, plain, bindSrc)

	const keys = `Reflect.ownKeys(globalThis).map(String).sort().join()`
	assert.Equal(t, evalString(t, plain, keys), evalString(t, rt, keys))
}

// TestBindPreflight is the first half of P1-7: a runtime that is not what
// the compiled code assumes is refused before anything changes.
func TestBindPreflight(t *testing.T) {
	t.Parallel()

	const src = `
const K = 3;
function first(a) { return a + K; }
function second(a) { return Math.sqrt(a); }
function third(a) { return first(a) + 1; }
`

	for _, tc := range []struct {
		name    string
		eval    string // instead of src
		spoil   string // evaluated between the script and Bind
		culprit string
	}{
		{name: "not writable", spoil: `Object.defineProperty(globalThis, "second", { writable: false });`, culprit: "second"},
		{name: "not a function", spoil: `second = 5;`, culprit: "second"},
		{name: "another function", spoil: `second = function (a, b, c) { return 0; };`, culprit: "second"},
		{
			name: "never defined",
			eval: `const K = 3; function first(a) { return a + K; } function third(a) { return first(a) + 1; }`, culprit: "second",
		},
		{
			name: "accessor",
			eval: `const K = 3; function first(a) { return a + K; } function third(a) { return first(a) + 1; }
				globalThis.n = 0;
				Object.defineProperty(globalThis, "second", { get() { n++; return function (a) { return 1; }; }, configurable: true });`,
			culprit: "second",
		},
		{
			name: "constant with another value",
			eval: `const K = 4; function first(a) { return a + K; } function second(a) { return Math.sqrt(a); }
				function third(a) { return first(a) + 1; }`,
			culprit: "K",
		},
		{
			name: "constant missing",
			eval: `function first(a) { return a + 3; } function second(a) { return Math.sqrt(a); }
				function third(a) { return first(a) + 1; }`,
			culprit: "K",
		},
		{
			name: "constant is a global accessor",
			eval: `function first(a) { return a + 3; } function second(a) { return Math.sqrt(a); }
				function third(a) { return first(a) + 1; }
				globalThis.n = 0; Object.defineProperty(globalThis, "K", { get() { n++; return 3; }, configurable: true });`,
			culprit: "K",
		},
		{
			name:    "Math.sqrt is an accessor",
			spoil:   `globalThis.n = 0; const s = Math.sqrt; Object.defineProperty(Math, "sqrt", { get() { n++; return s; }, configurable: true });`,
			culprit: "Math.sqrt",
		},
		{name: "Math.sqrt deleted", spoil: `delete Math.sqrt;`, culprit: "Math.sqrt"},
		{name: "Math declared with let", spoil: `let Math = { sqrt() { return 9; } };`, culprit: "Math"},
		{
			name:    "Math is an accessor",
			spoil:   `globalThis.n = 0; const m = Math; Object.defineProperty(globalThis, "Math", { get() { n++; return m; }, configurable: true });`,
			culprit: "Math",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rt := newBindRuntime(t)

			mod, err := Compile(rt, "pre.js", src, Config{})
			require.NoError(t, err)

			defer mod.Close()

			require.Len(t, mod.Functions(), 3, "skipped: %+v", mod.Skipped())

			if tc.eval != "" {
				evalJS(t, rt, tc.eval)
			} else {
				evalJS(t, rt, src)
			}

			if tc.spoil != "" {
				evalJS(t, rt, tc.spoil)
			}

			evalJS(t, rt, `globalThis.before = { first, third }; globalThis.n = globalThis.n || 0;`)

			b, err := mod.Bind(rt)
			require.Nil(t, b)

			be, ok := errors.AsType[*BindError](err)
			require.True(t, ok, "got %v", err)
			assert.Equal(t, tc.culprit, be.Name, "%v", err)
			assert.NotEmpty(t, be.Detail)

			assert.Equal(t, "true,true", evalString(t, rt, `[first === before.first, third === before.third]`), "nothing was installed")
			assert.Equal(t, "0", evalString(t, rt, `n`), "no getter ran")

			// The runtime is not marked as bound.
			mod2, err := Compile(rt, "other.js", `function other(a) { return a + 1; }`, Config{})
			require.NoError(t, err)

			defer mod2.Close()

			evalJS(t, rt, `function other(a) { return a + 1; }`)

			b2, err := mod2.Bind(rt)
			require.NoError(t, err)
			require.NoError(t, b2.Close())
		})
	}
}

// TestBindConstants: a folded constant that holds lets the module bind, for
// every value Object.is tells apart.
func TestBindConstants(t *testing.T) {
	t.Parallel()

	const src = `
const NZ = -0;
const TINY = 5e-324;
const HUGE = 1.7976931348623157e308;
function nz(a) { return a * NZ; }
function tiny(a) { return a + TINY; }
function huge(a) { return a + HUGE; }
`

	runBindCases(t, []bindCase{
		{name: "negative zero", src: src, call: `nz(1)`, stats: native(1)},
		{name: "smallest number", src: src, call: `tiny(0)`, stats: native(1)},
		{name: "largest number overflows", src: src, call: `huge(1e308)`, stats: native(1)},
	})

	// -0 is not 0.
	rt := newBindRuntime(t)

	mod, err := Compile(rt, "c.js", `const NZ = -0; function nz(a) { return a * NZ; }`, Config{})
	require.NoError(t, err)

	defer mod.Close()

	if len(mod.Functions()) != 1 {
		t.Skipf("nz is not compiled: %+v", mod.Skipped())
	}

	evalJS(t, rt, `const NZ = 0; function nz(a) { return a * NZ; }`)

	_, err = mod.Bind(rt)

	be, ok := errors.AsType[*BindError](err)
	require.True(t, ok, "got %v", err)
	assert.Equal(t, "NZ", be.Name)
}

// TestBindRollback is the second half of P1-7: an installation that fails
// half-way is undone completely.
func TestBindRollback(t *testing.T) {
	t.Parallel()

	const src = `
function f0(a) { return a + 0; }
function f1(a) { return a + 1; }
function f2(a) { return a + 2; }
function f3(a) { return a + 3; }
`

	for _, tc := range []struct {
		name  string
		at    int
		spoil string
		// rebind says that the runtime is unchanged enough to bind again.
		rebind bool
	}{
		{name: "made non-writable", at: 2, spoil: `Object.defineProperty(globalThis, "f2", { writable: false });`},
		{name: "first one made non-writable", at: 0, spoil: `Object.defineProperty(globalThis, "f0", { writable: false });`},
		{name: "last one reassigned", at: 3, spoil: `globalThis.keep = f3; f3 = function (a) { return -1; };`},
		{name: "hook throws", at: 1, spoil: `throw new Error("no");`},
		{name: "an installed wrapper was reassigned meanwhile", at: 2, spoil: `globalThis.user = function (a) { return 9; }; f0 = user; f2 = 5;`},
		{name: "nothing wrong", at: 2, spoil: ``, rebind: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			rt := newBindRuntime(t)

			mod, err := Compile(rt, "roll.js", src, Config{})
			require.NoError(t, err)

			defer mod.Close()

			evalJS(t, rt, src)
			evalJS(t, rt, `globalThis.before = [f0, f1, f2, f3];`)

			var seen []int

			hook := func(k int) {
				seen = append(seen, k)

				if k != tc.at || tc.spoil == "" {
					return
				}

				// The wrappers before k are installed at this point.
				installed, err := rt.EvalAs[string](ctx, `String(before.map((f, i) => globalThis["f" + i] !== f))`, qngg.WithFilename("probe.js"))
				if err != nil {
					panic(err)
				}

				want := make([]string, 4)
				for i := range want {
					want[i] = strconv.FormatBool(i < k)
				}

				if installed != strings.Join(want, ",") {
					panic("installed before the failure: " + installed)
				}

				v, err := rt.Eval(ctx, tc.spoil, qngg.WithFilename("spoil.js"))
				if err != nil {
					panic(err)
				}

				v.Free()
			}

			b, err := mod.bindHooked(rt, BindConfig{}, hook)

			if tc.spoil == "" {
				require.NoError(t, err)
				assert.Equal(t, []int{0, 1, 2, 3}, seen)
				require.NoError(t, b.Close())
				assert.Equal(t, "true,true,true,true", evalString(t, rt, `before.map((f, i) => globalThis["f" + i] === f)`))

				return
			}

			require.Nil(t, b)

			be, ok := errors.AsType[*BindError](err)
			require.True(t, ok, "got %v", err)
			assert.Equal(t, "f"+strconv.Itoa(tc.at), be.Name, "%v", err)

			// Every wrapper installed before the failure is gone again,
			// and what the spoiler changed is what it changed to.
			switch tc.name {
			case "last one reassigned":
				assert.Equal(t, "true,true,true,false", evalString(t, rt, `before.map((f, i) => globalThis["f" + i] === f)`))
				assert.Equal(t, "-1", evalString(t, rt, `f3(1)`))
			case "an installed wrapper was reassigned meanwhile":
				assert.Equal(t, "false,true,false,true", evalString(t, rt, `before.map((f, i) => globalThis["f" + i] === f)`))
				assert.Equal(t, "true,5", evalString(t, rt, `[f0 === user, f2]`))
			default:
				assert.Equal(t, "true,true,true,true", evalString(t, rt, `before.map((f, i) => globalThis["f" + i] === f)`))
			}

			assert.Equal(t, "2", evalString(t, rt, `f1(1)`))

			// A failed Bind leaves no Binding: another module binds.
			mod2, err := Compile(rt, "other.js", `function other(a) { return a + 1; }`, Config{})
			require.NoError(t, err)

			defer mod2.Close()

			evalJS(t, rt, `function other(a) { return a + 1; }`)

			b2, err := mod2.Bind(rt)
			require.NoError(t, err)
			require.NoError(t, b2.Close())
		})
	}
}

func TestBindErrors(t *testing.T) {
	t.Parallel()

	rt := newBindRuntime(t)

	mod, err := Compile(rt, "bound.js", bindSrc, Config{})
	require.NoError(t, err)

	evalJS(t, rt, bindSrc)

	_, err = mod.Bind(nil)
	require.Error(t, err)

	_, err = mod.Bind(rt, BindConfig{}, BindConfig{})
	require.Error(t, err)

	_, err = mod.Bind(rt, BindConfig{Instance: InstanceConfig{MaxMemoryBytes: 1}})
	require.Error(t, err)

	// ErrAlreadyBound: one Binding per runtime, of any module.
	b, err := mod.Bind(rt)
	require.NoError(t, err)

	_, err = mod.Bind(rt)
	require.ErrorIs(t, err, ErrAlreadyBound)

	other, err := Compile(rt, "other.js", `function other(a) { return a + 1; }`, Config{})
	require.NoError(t, err)

	defer other.Close()

	evalJS(t, rt, `function other(a) { return a + 1; }`)

	_, err = other.Bind(rt)
	require.ErrorIs(t, err, ErrAlreadyBound)
	assert.Equal(t, "3", evalString(t, rt, `add(1, 2)`))
	assert.Equal(t, native(1), b.Stats(), "the refused Bind did not disturb the Binding")

	require.NoError(t, b.Close())

	b2, err := other.Bind(rt)
	require.NoError(t, err)
	require.NoError(t, b2.Close())

	// ErrESModuleBind.
	esm, err := Compile(rt, "m.js", `export function f(a) { return a + 1; }`, Config{AsModule: true})
	require.NoError(t, err)

	defer esm.Close()

	_, err = esm.Bind(rt)
	require.ErrorIs(t, err, ErrESModuleBind)

	// ErrClosed.
	require.NoError(t, mod.Close())

	_, err = mod.Bind(rt)
	require.ErrorIs(t, err, ErrClosed)

	// A closed runtime.
	rt2 := newBindRuntime(t)
	require.NoError(t, rt2.Close())

	_, err = other.Bind(rt2)
	require.Error(t, err)
}

// TestBindNothingCompiled: a module without bindable functions binds to
// nothing, and still occupies the runtime until closed.
func TestBindNothingCompiled(t *testing.T) {
	t.Parallel()

	for _, src := range []string{
		`function s(a) { return "" + a; }`,
		`const only = function (a) { return a + 1; };`,
	} {
		rt, _, b := bindScript(t, viaLoad, src, Config{}, BindConfig{})

		assert.Empty(t, b.BoundFunctions())
		assert.Equal(t, BindStats{}, b.Stats())

		_, _, err := Load(context.Background(), rt, "again.js", `function g(a) { return a; }`, Config{})
		require.ErrorIs(t, err, ErrAlreadyBound)
	}
}

// TestBindRuntimeGoesAway: a Binding outlives its runtime without harm.
func TestBindRuntimeGoesAway(t *testing.T) {
	t.Parallel()

	rt, _, b := bindScript(t, viaLoad, bindSrc, Config{}, BindConfig{})

	assert.Equal(t, "127", evalString(t, rt, `add("1", 2) + add(3, 4)`))
	require.NoError(t, rt.Close())

	// What the wrappers counted since Stats was last called went with
	// the runtime; what the native side counted did not.
	assert.Equal(t, native(1), b.Stats())
	require.NoError(t, b.Close())
	require.NoError(t, b.Close())
}

// TestBindDroppedWithoutClose: a Binding nobody closes gives its Instance,
// and with it its reference to the Module's code, back once the runtime is
// gone.
func TestBindDroppedWithoutClose(t *testing.T) {
	rt, err := qngg.New(qngg.WithMaxStackSize(oracleStackBytes))
	require.NoError(t, err)

	mod, err := Compile(rt, "bound.js", bindSrc, Config{})
	require.NoError(t, err)

	defer mod.Close()

	refs := func() int {
		mod.mu.Lock()
		defer mod.mu.Unlock()

		return mod.refs
	}

	base := refs()

	func() {
		evalJS(t, rt, bindSrc)

		b, err := mod.Bind(rt)
		require.NoError(t, err)
		assert.Equal(t, "3", evalString(t, rt, `add(1, 2)`))
		assert.Equal(t, native(1), b.Stats())
		assert.Equal(t, base+1, refs())
	}()

	require.NoError(t, rt.Close())

	rt = nil

	require.Eventually(t, func() bool {
		runtime.GC()

		return refs() == base
	}, 10*time.Second, 10*time.Millisecond, "the Instance of a dropped Binding is closed by the collector")
}

// TestBindInterrupt: a context that ends while compiled code runs
// interrupts the runtime as it would interrupt JavaScript. The original
// function does not get to run the call a second time, which the test sees
// from the outside: the wrappers reach the original through the
// Reflect.apply of the time of Bind, here one that counts in Go.
func TestBindInterrupt(t *testing.T) {
	t.Parallel()

	const src = `
function spin(a, n) { a[0] = 1; let s = 0; for (let i = 0; i < n; i++) s += i % 7; return s; }
function quick(a) { return a + 1; }
`

	for _, rc := range []struct {
		name   string
		opts   []qngg.Option
		via    bindVia
		strict bool
	}{
		{name: "Load", via: viaLoad},
		{name: "Bind", via: viaBind},
		// Epoch interruption: the runtime notices when it next runs, which
		// may be a few instructions into the original function.
		{name: "StrictInterruption", opts: []qngg.Option{qngg.WithInterruption(qngg.InterruptStrict)}, via: viaBind, strict: true},
	} {
		t.Run(rc.name, func(t *testing.T) {
			t.Parallel()

			opts := append([]qngg.Option{qngg.WithMaxStackSize(oracleStackBytes)}, rc.opts...)

			rt, err := qngg.New(opts...)
			require.NoError(t, err)

			t.Cleanup(func() { _ = rt.Close() })

			fallbacks := 0

			require.NoError(t, rt.SetFunc("mark", func(*qngg.FunctionCall) (*qngg.Value, error) {
				fallbacks++

				return nil, nil
			}))
			evalJS(t, rt, `{ const real = Reflect.apply; Reflect.apply = function (f, t, a) { mark(); return real(f, t, a); }; }`)

			_, mod, b := bindScriptIn(t, rt, rc.via, src, Config{}, BindConfig{})

			evalJS(t, rt, `const x = new Float64Array(2);`)

			// The counter sees every call handed to an original function.
			fallbacks = 0

			assert.Equal(t, "11", evalString(t, rt, `quick("1")`))
			require.Equal(t, 1, fallbacks)
			require.Equal(t, decline(1), b.Stats())

			fallbacks = 0

			x, err := rt.Eval(context.Background(), `x`, qngg.WithFilename("x.js"))
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			start := time.Now()

			_, err = rt.Eval(ctx, `spin(x, 1e15)`, qngg.WithFilename("spin.js"))

			cancel()

			require.ErrorIs(t, err, qngg.ErrInterrupted)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Less(t, time.Since(start), 10*time.Second)

			if !rc.strict {
				assert.Zero(t, fallbacks, "the original function was started after the interruption")
			}

			// An interrupted call is neither a completed call nor a deopt.
			assert.Equal(t, decline(1), b.Stats())

			// QuickJS documents an interrupted runtime as unusable, and
			// so is a bound one. Its memory was not written.
			_, err = rt.Eval(context.Background(), `1`, qngg.WithFilename("after.js"))
			require.ErrorIs(t, err, qngg.ErrInterrupted)

			var img [16]byte

			if _, err := x.ReadTypedArrayBytes(img[:]); err == nil && !rc.strict {
				assert.Equal(t, [16]byte{}, img, "an interrupted call writes nothing")
			}

			x.Free()

			require.NoError(t, b.Close())
			require.NoError(t, rt.Close())

			// The Module is untouched: it binds to the next runtime.
			rt2 := newBindRuntime(t)
			evalJS(t, rt2, src)

			b2, err := mod.Bind(rt2)
			require.NoError(t, err)
			assert.Equal(t, "2", evalString(t, rt2, `quick(1)`))
			assert.Equal(t, native(1), b2.Stats())
			require.NoError(t, b2.Close())
		})
	}
}

// TestBindInterruptedBeforeCall: a context that is already done when a
// bound function is called stops the runtime before the call.
func TestBindInterruptedBeforeCall(t *testing.T) {
	t.Parallel()

	rt, _, b := bindScript(t, viaLoad, `function quick(a) { return a + 1; }`, Config{}, BindConfig{})

	ctx, cancel := context.WithCancel(context.Background())

	require.NoError(t, rt.SetFunc("stop", func(*qngg.FunctionCall) (*qngg.Value, error) {
		cancel()

		return nil, nil
	}))

	_, err := rt.Eval(ctx, `globalThis.reached = 0; stop(); reached = quick(1); reached = 99;`, qngg.WithFilename("stop.js"))
	require.ErrorIs(t, err, qngg.ErrInterrupted)
	assert.Equal(t, BindStats{}, b.Stats())
}

// TestBindWithoutInterruption: a runtime created with DisableInterruption
// runs JavaScript to the end whatever happens to the context, and so it
// runs a bound function: the compiled code stops, and QuickJS computes the
// call.
func TestBindWithoutInterruption(t *testing.T) {
	t.Parallel()

	const (
		src = `
function spin(a, n) { a[0] = a[0] + 1; let s = 0; for (let i = 0; i < n; i++) s += i % 7; return s; }
function quick(a) { return a + 1; }
`
		setup = `const x = new Float64Array(2);`
		call  = `String([spin(x, 3e7), x[0], quick(1)])`
	)

	plain, err := qngg.New(qngg.WithMaxStackSize(oracleStackBytes), qngg.WithInterruption(qngg.InterruptDisabled))
	require.NoError(t, err)

	defer plain.Close()

	evalJS(t, plain, src+setup)

	want := evalString(t, plain, call)

	rt, err := qngg.New(qngg.WithMaxStackSize(oracleStackBytes), qngg.WithInterruption(qngg.InterruptDisabled))
	require.NoError(t, err)

	t.Cleanup(func() { _ = rt.Close() })

	_, _, b := bindScriptIn(t, rt, viaLoad, src, Config{}, BindConfig{})

	evalJS(t, rt, setup)

	// The context ends while spin runs compiled (or, on a slow machine,
	// after it): either way the result is QuickJS's, x[0] was incremented
	// once and nothing is thrown. The timer starts inside the evaluation,
	// which refuses to start with a context that is done.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, rt.SetFunc("arm", func(*qngg.FunctionCall) (*qngg.Value, error) {
		time.AfterFunc(5*time.Millisecond, cancel)

		return nil, nil
	}))

	got, err := rt.EvalAs[string](ctx, `arm(); `+call, qngg.WithFilename("spin.js"))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	// A context cancelled from inside: every later bound call of that
	// evaluation is computed by QuickJS, without an exception.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	require.NoError(t, rt.SetFunc("stop", func(*qngg.FunctionCall) (*qngg.Value, error) {
		cancel2()

		return nil, nil
	}))

	before := b.Stats()

	got, err = rt.EvalAs[string](ctx2, `String([quick(1), (stop(), quick(2)), quick(3)])`, qngg.WithFilename("stop.js"))
	require.NoError(t, err)
	assert.Equal(t, "2,3,4", got)

	after := b.Stats()
	assert.Equal(t, before.NativeCalls+1, after.NativeCalls, "only the call before the cancellation ran compiled")
	assert.Equal(t, before.DeoptBailouts, after.DeoptBailouts)
	assert.Equal(t, before.GuardDeclines, after.GuardDeclines)

	// The next evaluation, with a live context, runs compiled again.
	assert.Equal(t, "6", evalString(t, rt, `quick(5)`))
	assert.Equal(t, after.NativeCalls+1, b.Stats().NativeCalls)
}

// TestBindConcurrentRuntimes is the race half of P1-7: one Module, many
// runtimes binding it at once, each with an Instance of its own.
func TestBindConcurrentRuntimes(t *testing.T) {
	t.Parallel()

	mod := compileSource(t, bindSrc, Config{})

	const (
		workers = 8
		rounds  = 3
	)

	var wg sync.WaitGroup

	errs := make(chan error, workers)

	for w := range workers {

		wg.Go(func() {

			errs <- func() error {
				for round := range rounds {
					rt, err := qngg.New(qngg.WithMaxStackSize(oracleStackBytes))
					if err != nil {
						return err
					}

					v, err := rt.Eval(context.Background(), bindSrc, qngg.WithFilename("bound.js"))
					if err != nil {
						return err
					}

					v.Free()

					b, err := mod.Bind(rt)
					if err != nil {
						return err
					}

					got, err := rt.EvalAs[string](context.Background(), fmt.Sprintf(`
						const x = new Float64Array([%d, 2, 3]);
						let s = 0;
						for (let i = 0; i < 200; i++) s += add(i, %d) + sum(x) + scale(x, 1) + fact(5) + (at(x, 7) === undefined ? 1 : 0);
						String(s)`, w, round), qngg.WithFilename("use.js"),
					)
					if err != nil {
						return err
					}

					want := 0
					for i := range 200 {
						want += i + round + (w + 5) + 3 + 120 + 1
					}

					if got != strconv.Itoa(want) {
						return fmt.Errorf("worker %d round %d: got %s, want %d", w, round, got, want)
					}

					if st := b.Stats(); st.NativeCalls != 800 || st.DeoptBailouts != 200 || st.GuardDeclines != 0 {
						return fmt.Errorf("worker %d round %d: %+v", w, round, st)
					}

					if err := b.Close(); err != nil {
						return err
					}

					if err := rt.Close(); err != nil {
						return err
					}
				}

				return nil
			}()
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
}

// TestBindPool is the qngg.Pool pattern: the snapshot is taken before any
// Bind, one Module is shared, and the pool's setup binds every runtime it
// creates or resets.
func TestBindPool(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base := newBindRuntime(t)

	mod, err := Compile(base, "bound.js", bindSrc, Config{})
	require.NoError(t, err)

	// The subtests run in parallel, after this function has returned.
	t.Cleanup(func() { require.NoError(t, mod.Close()) })

	evalJS(t, base, bindSrc)

	snap, err := base.Snapshot()
	require.NoError(t, err)

	// A bound runtime holds Go functions and cannot be snapshotted.
	held, err := mod.Bind(base)
	require.NoError(t, err)

	_, err = base.Snapshot()
	require.Error(t, err)
	require.NoError(t, held.Close())

	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprintf("reset=%t", reset), func(t *testing.T) {
			var (
				mu       sync.Mutex
				bound    = map[*qngg.Runtime]*Binding{}
				all      []*Binding
				setups   int
				baseRefs = moduleRefs(mod)
			)

			setup := func(rt *qngg.Runtime) error {
				b, err := mod.Bind(rt)
				if err != nil {
					return err
				}

				mu.Lock()
				defer mu.Unlock()

				bound[rt] = b
				all = append(all, b)
				setups++

				return nil
			}

			opts := []qngg.PoolOption{
				qngg.WithRuntimeOptions(qngg.WithSnapshot(snap), qngg.WithMaxStackSize(oracleStackBytes)),
				qngg.WithSetup(setup),
			}
			if reset {
				opts = append(opts, qngg.WithSnapshotReset())
			}

			pool, err := qngg.NewPool(2, opts...)
			require.NoError(t, err)

			const (
				workers = 4
				rounds  = 6
			)

			var wg sync.WaitGroup

			for w := range workers {

				wg.Go(func() {

					for range rounds {
						err := pool.Do(ctx, func(ctx context.Context, rt *qngg.Runtime) error {
							mu.Lock()
							b := bound[rt]
							mu.Unlock()

							before := b.Stats()

							got, err := rt.EvalAs[string](ctx, fmt.Sprintf(
								`globalThis.leak = (globalThis.leak || 0) + 1; String([add(%d, 1), sum(new Float64Array([1, 2])), add("a", 1), leak])`, w), qngg.WithFilename("use.js"),
							)
							if err != nil {
								return err
							}

							// With a reset every Do starts from the snapshot.
							if reset && !strings.HasSuffix(got, ",1") {
								return fmt.Errorf("state leaked across a reset: %s", got)
							}

							if !strings.HasPrefix(got, fmt.Sprintf("%d,3,a1,", w+1)) {
								return fmt.Errorf("got %s", got)
							}

							after := b.Stats()
							if after.NativeCalls-before.NativeCalls != 2 || after.GuardDeclines-before.GuardDeclines != 1 {
								return fmt.Errorf("calls did not go through the Binding: %+v -> %+v", before, after)
							}

							return nil
						})
						assert.NoError(t, err)
					}
				})
			}

			wg.Wait()

			require.NoError(t, pool.Close())

			mu.Lock()
			defer mu.Unlock()

			if reset {
				assert.Greater(t, setups, 2, "setup binds again after every reset")
			} else {
				assert.LessOrEqual(t, setups, workers)
			}

			var total BindStats

			for _, b := range all {
				st := b.Stats()
				total.NativeCalls += st.NativeCalls
				total.GuardDeclines += st.GuardDeclines
				total.DeoptBailouts += st.DeoptBailouts

				// Closing a Binding whose runtime was reset or closed
				// only releases it.
				require.NoError(t, b.Close())
			}

			assert.Equal(t, BindStats{NativeCalls: 2 * workers * rounds, GuardDeclines: workers * rounds}, total)
			assert.Equal(t, baseRefs, moduleRefs(mod), "every Instance was given back")
		})
	}
}

func moduleRefs(m *Module) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.refs
}

// TestBindRestore: Runtime.Restore throws the JavaScript side of a Binding
// away; the Binding notices, never touches the new heap, and the runtime
// can be bound again.
func TestBindRestore(t *testing.T) {
	t.Parallel()

	rt := newBindRuntime(t)

	mod, err := Compile(rt, "bound.js", bindSrc, Config{})
	require.NoError(t, err)

	defer mod.Close()

	evalJS(t, rt, bindSrc)

	snap, err := rt.Snapshot()
	require.NoError(t, err)

	base := moduleRefs(mod)

	b1, err := mod.Bind(rt)
	require.NoError(t, err)
	assert.Equal(t, "3", evalString(t, rt, `add(1, 2) + add("", "")`))
	assert.Equal(t, base+1, moduleRefs(mod))

	require.NoError(t, rt.Restore(snap))

	// The restored runtime has the original functions and no Binding.
	assert.Equal(t, "3", evalString(t, rt, `add(1, 2)`))
	assert.Equal(t, BindStats{NativeCalls: 1, GuardDeclines: 0}, b1.Stats(), "counters as last read; the new heap is not consulted")

	b2, err := mod.Bind(rt)
	require.NoError(t, err, "a Binding left behind by Restore does not block the runtime")
	assert.Equal(t, base+1, moduleRefs(mod), "the stale Binding's Instance was closed")

	assert.Equal(t, "3", evalString(t, rt, `add(1, 2)`))
	assert.Equal(t, native(1), b2.Stats())

	require.NoError(t, b1.Close(), "closing the stale Binding does not disturb the new one")
	assert.Equal(t, "5", evalString(t, rt, `add(2, 3)`))
	assert.Equal(t, native(2), b2.Stats())

	_, err = mod.Bind(rt)
	require.ErrorIs(t, err, ErrAlreadyBound)

	// Restore with a live Binding, then Close it: nothing of the new heap
	// is touched.
	require.NoError(t, rt.Restore(snap))
	evalJS(t, rt, `globalThis.marker = add;`)
	require.NoError(t, b2.Close())
	assert.Equal(t, "true,3", evalString(t, rt, `[marker === add, add(1, 2)]`))
	assert.Equal(t, base, moduleRefs(mod))
}

// boundaryValues are the numbers the sweep calls every function with.
var boundaryValues = []float64{
	0, math.Copysign(0, -1), 1, -1, 0.5, -0.5, 0.49999999999999994, 1.5, 2.5, -2.5, 3, 7, 1e-7,
	2147483647, 2147483648, -2147483649, 4294967295, 4294967296, 1 << 52, 1<<53 + 2, 1e20, 1e22, -1e308,
	math.MaxFloat64, math.SmallestNonzeroFloat64, math.Inf(1), math.Inf(-1), math.NaN(), math.Pi, -math.E,
}

const sweepSrc = `
function s_add(a, b) { return a + b; }
function s_sub(a, b) { return a - b; }
function s_mul(a, b) { return a * b; }
function s_div(a, b) { return a / b; }
function s_mod(a, b) { return a % b; }
function s_pow(a, b) { return a ** b; }
function s_mpow(a, b) { return Math.pow(a, b); }
function s_bits(a, b) { return ((a | 0) ^ (b >>> 0)) + (a << b) + (a >> b) + (a >>> b) + (a & b); }
function s_round(a, b) { return Math.round(a) + Math.floor(b) + Math.ceil(a) + Math.trunc(b); }
function s_minmax(a, b) { return Math.min(a, b) + Math.max(a, b) * 2 + Math.abs(a) + Math.sign(b); }
function s_sqrt(a, b) { return Math.sqrt(a) + Math.hypot(a, b) + Math.cbrt(b); }
function s_trig(a, b) { return Math.sin(a) + Math.cos(b) + Math.tan(a) + Math.atan2(a, b); }
function s_atrig(a, b) { return Math.asin(a) + Math.acos(b) + Math.atan(a); }
function s_exp(a, b) { return Math.exp(a) + Math.log(b) + Math.log2(a) + Math.log10(b); }
function s_fround(a, b) { return Math.fround(a) + Math.imul(a, b) + Math.clz32(b); }
function s_lt(a, b) { return a < b; }
function s_eq(a, b) { return a === b; }
function s_ne(a, b) { return a != b; }
function s_nan(a, b) { return Number.isNaN(a) || Number.isFinite(b); }
function s_cond(a, b) { return a ? b : -b; }
function s_void(a, b) { }
`

// TestBindNumericSweep calls every function of sweepSrc with every pair of
// boundary values, bound and unbound, and compares each result bit for bit:
// transcendental functions and ** included.
func TestBindNumericSweep(t *testing.T) {
	t.Parallel()

	const driver = `
globalThis.sweep = function (vals, bits, types) {
	const fns = Object.keys(globalThis).filter((k) => k.startsWith("s_")).sort().map((k) => globalThis[k]);
	const out = new Float64Array(bits.buffer);
	let k = 0;
	for (const f of fns) for (let i = 0; i < vals.length; i++) for (let j = 0; j < vals.length; j++) {
		const r = f(vals[i], vals[j]);
		const t = typeof r;
		types[k] = t === "number" ? 1 : t === "boolean" ? 2 : t === "undefined" ? 3 : 4;
		out[k] = t === "number" ? r : t === "boolean" ? (r ? 1 : 0) : 0;
		// Every NaN is one NaN; everything else is compared exactly.
		if (r !== r) out[k] = NaN;
		k++;
	}
	return fns.length;
};
`

	run := func(rt *qngg.Runtime) (int, []byte, []byte) {
		evalJS(t, rt, driver)

		n := len(boundaryValues) * len(boundaryValues) * 32

		evalJS(t, rt, fmt.Sprintf(`globalThis.vals = new Float64Array(%d); globalThis.bits = new Uint8Array(%d); globalThis.types = new Uint8Array(%d);`,
			len(boundaryValues), n*8, n))

		vals, err := rt.Get("vals")
		require.NoError(t, err)

		defer vals.Free()

		raw := make([]byte, len(boundaryValues)*8)
		for i, v := range boundaryValues {
			binary.LittleEndian.PutUint64(raw[i*8:], math.Float64bits(v))
		}

		require.NoError(t, vals.WriteTypedArrayBytes(raw))

		fns, err := rt.EvalAs[int](context.Background(), `sweep(vals, bits, types)`, qngg.WithFilename("sweep.js"))
		require.NoError(t, err)

		read := func(name string) []byte {
			v, err := rt.Get(name)
			require.NoError(t, err)

			defer v.Free()

			img := make([]byte, n*8)

			got, err := v.ReadTypedArrayBytes(img)
			require.NoError(t, err)

			return img[:got]
		}

		return fns, read("bits"), read("types")
	}

	plain := newBindRuntime(t)
	evalJS(t, plain, sweepSrc)

	fns, wantBits, wantTypes := run(plain)
	require.Equal(t, 21, fns)

	calls := uint64(fns * len(boundaryValues) * len(boundaryValues))

	for _, cfg := range []Config{{}, {StrictTranscendentals: true}} {
		rt, mod, b := bindScript(t, viaLoad, sweepSrc, cfg, BindConfig{})

		if !cfg.StrictTranscendentals {
			require.Len(t, b.BoundFunctions(), fns, "skipped: %+v", mod.Skipped())
		}

		_, gotBits, gotTypes := run(rt)

		st := b.Stats()
		assert.Zero(t, st.GuardDeclines)
		assert.Zero(t, st.DeoptBailouts)
		assert.Equal(t, calls/uint64(fns)*uint64(len(b.BoundFunctions())), st.NativeCalls)

		require.Equal(t, wantTypes, gotTypes, "result types")

		if string(wantBits) == string(gotBits) {
			continue
		}

		names := make([]string, 0, fns)
		for line := range strings.SplitSeq(sweepSrc, "\n") {
			if rest, ok := strings.CutPrefix(line, "function "); ok {
				names = append(names, rest[:strings.Index(rest, "(")])
			}
		}

		// The driver calls the functions in sorted order.
		sortStrings(names)

		for k := 0; k < len(wantBits)/8; k++ {
			w, g := binary.LittleEndian.Uint64(wantBits[k*8:]), binary.LittleEndian.Uint64(gotBits[k*8:])
			if w == g {
				continue
			}

			per := len(boundaryValues) * len(boundaryValues)
			if k/per >= len(names) {
				break
			}

			i, j := k%per/len(boundaryValues), k%per%len(boundaryValues)
			t.Errorf("%s(%v, %v): QuickJS %v (%#x), bound %v (%#x)", names[k/per], boundaryValues[i], boundaryValues[j],
				math.Float64frombits(w), w, math.Float64frombits(g), g)
		}
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

// TestBindThreeWay: the three observers of a call (QuickJS, a direct call
// and a bound call) agree on the functions and arguments the direct-call
// oracle uses, arrays included.
func TestBindThreeWay(t *testing.T) {
	t.Parallel()

	mod := compileSource(t, bindSrc, Config{})
	in := instantiate(t, mod)

	x := []float64{5, 1, 1, 1, math.Copysign(0, -1), math.Inf(1)}

	for _, tc := range []struct {
		fn   string
		args func() []Arg
		js   string // the same arguments in JavaScript, over the array x
	}{
		{"add", func() []Arg { return []Arg{Num(0.1), Num(0.2)} }, `0.1, 0.2`},
		{"hyp", func() []Arg { return []Arg{Num(1e200), Num(1e200)} }, `1e200, 1e200`},
		{"sum", func() []Arg { return []Arg{Float64s(clone(x))} }, `x`},
		{"scale", func() []Arg { return []Arg{Float64s(clone(x)), Num(-0.5)} }, `x, -0.5`},
		{"shift", func() []Arg { s := clone(x); return []Arg{Float64s(s[1:]), Float64s(s[:5])} }, `x.subarray(1), x.subarray(0, 5)`},
		{"shift", func() []Arg { s := clone(x); return []Arg{Float64s(s), Float64s(s)} }, `x, x`},
		{"setAt", func() []Arg { return []Arg{Float64s(clone(x)), Num(2), Num(math.NaN())} }, `x, 2, NaN`},
		{"mk", func() []Arg { return []Arg{Num(7)} }, `7`},
	} {
		prog := oracleSource{src: bindSrc, expr: tc.fn}

		want := ObserveQuickJS(t, prog, tc.args())
		direct := ObserveDirect(t, mustFunc(t, in, tc.fn), tc.args())
		requireSameObservation(t, want, direct, "direct "+tc.fn+"("+tc.js+")")

		rt, _, b := bindScript(t, viaLoad, bindSrc, Config{}, BindConfig{})
		evalJS(t, rt, `const x = new Float64Array([5, 1, 1, 1, -0, Infinity]);`)
		prepareObserve(t, rt)

		bound := observeCall(t, rt, tc.fn+"("+tc.js+")", nil)
		assert.Equal(t, native(1), b.Stats())

		// The direct-call oracle reports one image per array argument;
		// here the result and its type are what is compared, the arrays
		// being covered by TestBindArrays.
		want.ArrayBits = nil
		requireSameObservation(t, want, bound, "bound "+tc.fn+"("+tc.js+")")
	}
}

func clone(s []float64) []float64 { return append([]float64(nil), s...) }

// TestBindSourceGeneration: names from the bytecode never become code.
func TestBindSourceGeneration(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]bool{
		"K": true, "_x1": true, "$": true, "π": true, "": false, "1a": false, "a b": false, "a;b": false,
		"a.b": false, "a(": false, "a\n": false, "a`": false, "a\\u0041": false, "a-b": false, "a\u2028": false,
	} {
		assert.Equal(t, want, isIdentifier(name), "%q", name)
	}

	assert.Equal(t, `G.add`, member("G", "add"))
	assert.Equal(t, `G["a b"]`, member("G", "a b"))
	assert.Equal(t, `G["π"]`, member("G", "π"))
	assert.Equal(t, `G["\"];evil()//"]`, member("G", `"];evil()//`))
	assert.Equal(t, `G["\u2028"]`, member("G", "\u2028"))

	for v, want := range map[float64]string{
		0: "0", 1.5: "1.5", math.Inf(1): "inf", math.Inf(-1): "-inf", 1e21: "1e+21", 5e-324: "5e-324",
	} {
		assert.Equal(t, want, constText(v))
	}

	assert.Equal(t, "-0", constText(math.Copysign(0, -1)))
	assert.Equal(t, "nan", constText(math.NaN()))

	// Function names that are not plain identifiers bind like any other.
	const src = "function π(a) { return a * 2; }\nfunction $_(a) { return π(a) + 1; }\n"

	rt, _, b := bindScript(t, viaLoad, src, Config{}, BindConfig{})

	assert.Equal(t, []string{"π", "$_"}, b.BoundFunctions())
	assert.Equal(t, "9", evalString(t, rt, `$_(4)`))
	assert.Equal(t, native(1), b.Stats())

	evalJS(t, rt, `π = function () { return 0; };`)
	assert.Equal(t, "1", evalString(t, rt, `$_(4)`))
	assert.Equal(t, BindStats{NativeCalls: 1, GuardDeclines: 1}, b.Stats())
}

// TestBindDeclarationCannotBeShadowed: a function declaration makes a
// property that is not configurable, which no later script can declare
// again. That is why the guard of a callee may read it without checking
// what its name means.
func TestBindDeclarationCannotBeShadowed(t *testing.T) {
	t.Parallel()

	rt, _, b := bindScript(t, viaLoad, bindSrc, Config{}, BindConfig{})

	for _, decl := range []string{`let sq = 1;`, `const sq = 1;`, `class sq {}`} {
		_, err := rt.Eval(context.Background(), decl, qngg.WithFilename("redeclare.js"))

		qerr, ok := errors.AsType[*qngg.Error](err)
		require.True(t, ok, "%s: got %v", decl, err)
		assert.Equal(t, "SyntaxError", qerr.Name, decl)
	}

	assert.Equal(t, "10", evalString(t, rt, `sqPlus(3)`))
	assert.Equal(t, native(1), b.Stats())
}

// TestBindConfigurableGlobal: a compiled function whose global is a
// configurable property (not what a declaration creates, but what a runtime
// may hold) is guarded as carefully as a builtin.
func TestBindConfigurableGlobal(t *testing.T) {
	t.Parallel()

	const src = `
function sq(x) { return x * x; }
function sqPlus(x) { return sq(x) + 1; }
`

	rt := newBindRuntime(t)

	mod, err := Compile(rt, "cfg.js", src, Config{})
	require.NoError(t, err)

	defer mod.Close()

	// The same functions, defined as configurable properties.
	evalJS(t, rt, `globalThis.sq = function sq(x) { return x * x; }; globalThis.sqPlus = function sqPlus(x) { return sq(x) + 1; };`)

	b, err := mod.Bind(rt)
	require.NoError(t, err)

	defer b.Close()

	assert.Equal(t, "10", evalString(t, rt, `sqPlus(3)`))
	assert.Equal(t, native(1), b.Stats())

	evalJS(t, rt, `globalThis.n = 0; const w = sq;
		Object.defineProperty(globalThis, "sq", { get() { n++; return w; }, configurable: true });`)

	assert.Equal(t, "10,1", evalString(t, rt, `[sqPlus(3), n]`), "the getter ran once, for the original function")
	assert.Equal(t, BindStats{NativeCalls: 2, GuardDeclines: 1}, b.Stats(), "sqPlus declined; the sq it then called ran compiled")

	evalJS(t, rt, `delete globalThis.sq;`)
	assert.Equal(t, "ReferenceError", evalString(t, rt, `(() => { try { return sqPlus(3); } catch (e) { return e.name; } })()`))

	// A configurable global can be declared again, and sqPlus then means
	// the declaration.
	evalJS(t, rt, `globalThis.sq = w;`)
	assert.Equal(t, "10", evalString(t, rt, `sqPlus(3)`))
	assert.Equal(t, uint64(3), b.Stats().NativeCalls)

	evalJS(t, rt, `let sq = function () { return 100; };`)
	assert.Equal(t, "101", evalString(t, rt, `sqPlus(3)`))
	assert.Equal(t, uint64(3), b.Stats().NativeCalls)

	// Close restores what is still a wrapper.
	require.NoError(t, b.Close())
	assert.Equal(t, "true,function", evalString(t, rt, `[globalThis.sq !== w, typeof sqPlus]`))
	assert.Equal(t, "9", evalString(t, rt, `globalThis.sq(3)`))
}
