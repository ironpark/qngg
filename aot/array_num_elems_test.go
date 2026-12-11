package aot_test

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/require"
)

// numElemsProbe reads the element kind of fast arrays (JSObject.aot_num_elems,
// "every element in [0, count) is a number") straight from linear memory.
type numElemsProbe struct {
	t    *testing.T
	host aotbridge.Host
	abi  aotbridge.ABIOffsets
}

func newNumElemsProbe(t *testing.T, rt *qngg.Runtime) *numElemsProbe {
	t.Helper()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)
	abi, err := host.ABIOffsets()
	require.NoError(t, err)
	require.NotZero(t, abi.ObjNumElemsMask, "qjs.wasm must export the aot_num_elems bit")

	return &numElemsProbe{t: t, host: host, abi: abi}
}

type numElemsState struct {
	array   bool // JS_CLASS_ARRAY
	fast    bool // fast_array
	bit     bool // aot_num_elems
	numeric bool // every element in [0, count) is a number
	count   uint32
}

func (p *numElemsProbe) read(addr, n uint32) []byte {
	b, err := p.host.Memory().Read(addr, n)
	require.NoError(p.t, err)

	return b
}

func (p *numElemsProbe) state(v *qngg.Value) numElemsState {
	p.t.Helper()

	vi, ok := p.host.Binder().(aotbridge.ValueInspector)
	require.True(p.t, ok, "Binder must implement ValueInspector")

	bits, err := vi.ValueBits(v)
	require.NoError(p.t, err)
	require.Equal(p.t, uint64(0xffffffff), bits>>32, "not an object")

	obj := uint32(bits)
	cls := binary.LittleEndian.Uint16(p.read(obj+p.abi.ObjClassID, 2))

	var st numElemsState

	st.array = uint32(cls) == p.abi.ClassArray
	st.fast = uint32(p.read(obj+p.abi.ObjFastArrayOff, 1)[0])&p.abi.ObjFastArrayMask != 0
	st.bit = uint32(p.read(obj+p.abi.ObjNumElemsOff, 1)[0])&p.abi.ObjNumElemsMask != 0

	if !st.array || !st.fast {
		return st
	}

	st.count = binary.LittleEndian.Uint32(p.read(obj+p.abi.ObjArrayCount, 4))
	st.numeric = true

	if st.count == 0 {
		return st
	}

	values := binary.LittleEndian.Uint32(p.read(obj+p.abi.ObjArrayValues, 4))
	raw := p.read(values, st.count*8)

	for i := range st.count {
		w := binary.LittleEndian.Uint64(raw[i*8:])
		isInt := w < 1<<32
		isFloat := w+(9<<32) >= 17<<32

		if !isInt && !isFloat {
			st.numeric = false

			break
		}
	}

	return st
}

// numElemsCasesJS builds `cases`: name -> [array, expectation]. "num" arrays
// must keep the bit (it is never lost on number-only paths); every other
// array is only checked for soundness (a fast array with the bit holds only
// numbers). The hot functions run compiled under EvalBaseline (Tier 1 inline
// stores, the append and push helpers, versioned-loop stores and inlined
// method stores) before they store a non-number.
const numElemsCasesJS = `
var cases = {};
const mk = () => [1, 2.5, -0, NaN, 2 ** 40, -7];

function put(a, i, v) { a[i] = v; }
function app(a, v) { a[a.length] = v; }
function psh(a, v) { a.push(v); }
// The loops read o.n so that they have IC sites (and speculate) and stay out
// of Tier 2.
function copy(dst, src, o) { for (let i = 0; i < o.n; i++) dst[i] = src[i]; }
function fillNum(dst, o) { for (let i = 0; i < o.n; i++) dst[i] = i * 0.5; }
function fillAny(dst, o, v) { for (let i = 0; i < o.n; i++) dst[i] = v; }
class Box {
	constructor(a) { this.a = a; }
	set(i, v) { this.a[i] = v; }
}
function boxSet(b, i, v) { b.set(i, v); }

// Warm up every hot path so it compiles (and speculates) with values of any
// type, on throwaway arrays, so later stores of objects and strings stay in
// compiled code instead of deoptimizing.
const mix = r => [r, "s" + r, r * 0.5, {}, null][r % 5];
for (let r = 0; r < 300; r++) {
	const a = mk();
	put(a, r % 6, mix(r));
	a.pop();
	app(a, mix(r + 1));
	a.pop();
	psh(a, mix(r + 2));
	copy(mk(), [mix(r), 1, 2, 3, 4, 5], { n: 6 });
	fillNum(mk(), { n: 6 });
	fillAny(mk(), { n: 6 }, mix(r + 3));
	boxSet(new Box(mk()), 1, mix(r + 4));
}

function add(name, arr, expect) { cases[name] = [arr, expect]; }

// Stores from compiled code run first, straight from the top level (calls
// from compiled callers may enter Tier 1 directly instead of the speculated
// code): prototype changes below (classes, setPrototypeOf) bump the
// prototype epoch, which deoptimizes speculated code.
{ const a = mk(); put(a, 1, "x"); add("mut_compiledPut", a, "any"); }
{ const a = mk(); put(a, 1, 0.25); add("mut_compiledPutNum", a, "num"); }
{ const a = mk(); a.pop(); app(a, "x"); add("mut_compiledAppend", a, "any"); }
{ const a = mk(); a.pop(); app(a, 7); add("mut_compiledAppendNum", a, "num"); }
{ const a = mk(); a.pop(); psh(a, {}); add("mut_compiledPush", a, "any"); }
{ const a = mk(); a.pop(); psh(a, 8); add("mut_compiledPushNum", a, "num"); }
{ const a = mk(); copy(a, [1, "x", 3, 4, 5, 6], { n: 6 }); add("mut_compiledLoop", a, "any"); }
{ const a = mk(); fillAny(a, { n: 6 }, "x"); add("mut_compiledLoopAny", a, "any"); }
{ const a = mk(); copy(a, [1, 2, 3, 4, 5, 6], { n: 6 }); add("mut_compiledLoopNum", a, "num"); }
{ const a = mk(); fillNum(a, { n: 6 }); add("mut_compiledFill", a, "num"); }
{ const a = mk(); boxSet(new Box(a), 1, "x"); add("mut_compiledMethod", a, "any"); }
{ const a = mk(); boxSet(new Box(a), 1, 4.5); add("mut_compiledMethodNum", a, "num"); }

add("literal", mk(), "num");
add("empty", [], "num");
add("newArrayLen", new Array(8), "num");
add("newArrayElems", new Array(1, 2, 3), "num");
add("newArrayMixed", new Array(1, "x"), "mixed");
add("arrayOf", Array.of(1, 2.5), "num");
add("arrayOfMixed", Array.of(1, "x"), "mixed");
add("arrayFrom", Array.from([1, 2]), "num");
add("arrayFromLen", Array.from({ length: 3 }), "mixed");
add("arrayFromMap", Array.from({ length: 3 }, (_, i) => i), "num");
add("literalMixed", [1, "x", 3], "mixed");
add("literalHole", [1, , 3], "any");
add("spread", [...mk(), 4], "num");
add("spreadMixed", [...mk(), "x"], "mixed");
add("rest", (function (...r) { return r; })(1, 2), "num");
add("restMixed", (function (...r) { return r; })(1, {}), "mixed");
add("concat", mk().concat([7]), "any");
add("concatMixed", mk().concat(["x"]), "mixed");
add("slice", mk().slice(1), "any");
add("map", mk().map(x => x * 2), "any");
add("mapMixed", mk().map(x => "" + x), "mixed");
add("filter", mk().filter(x => x > 0), "any");
add("with", mk().with(0, 9), "num");
add("withMixed", mk().with(0, "x"), "mixed");
add("toReversed", mk().toReversed(), "num");
add("toReversedMixed", [1, "x"].toReversed(), "mixed");
add("toSpliced", mk().toSpliced(1, 1, 5, 6), "num");
add("toSplicedMixed", mk().toSpliced(1, 0, "x"), "mixed");
add("toSorted", mk().toSorted(), "num");
add("toSortedMixed", [3, "x", 1].toSorted(), "mixed");
add("split", "a,b".split(","), "mixed");
add("match", /(a)(b)?/.exec("ac"), "mixed");
add("matchAll", "abab".match(/a/g), "mixed");
add("keys", Object.keys({ a: 1 }), "mixed");
add("entries", Object.entries({ a: 1 }), "mixed");
add("json", JSON.parse("[1, 2.5]"), "num");
add("jsonMixed", JSON.parse("[1, \"x\"]"), "mixed");
add("template", ((s) => s)` + "`a${1}b`" + `, "mixed");
add("subclass", (() => { class A extends Array {} const a = A.from([1, 2]); a[0] = "x"; return a; })(), "mixed");

const muts = {
	putStr: a => { a[1] = "x"; },
	putObj: a => { a[0] = {}; },
	putUndef: a => { a[2] = undefined; },
	putNull: a => { a[2] = null; },
	putBool: a => { a[2] = true; },
	putBigInt: a => { a[2] = 1n; },
	putSym: a => { a[2] = Symbol("s"); },
	putFunc: a => { a[2] = () => 1; },
	putNum: a => { a[0] = -0; a[1] = NaN; a[2] = 1.5; a[3] = 2 ** 53; a[4] = -1; },
	appendStr: a => { a[a.length] = "x"; },
	appendNum: a => { a[a.length] = 0.5; },
	pushStr: a => { a.push(1, "x"); },
	pushNum: a => { a.push(1, 2.5); },
	unshiftStr: a => { a.unshift("x"); },
	unshiftNum: a => { a.unshift(-1); },
	spliceStr: a => { a.splice(1, 0, "x"); },
	spliceNum: a => { a.splice(1, 2, 8, 9); },
	fillStr: a => { a.fill("x", 2); },
	fillNum: a => { a.fill(4); },
	copyWithin: a => { a.copyWithin(0, 3); },
	reverse: a => { a.reverse(); },
	sort: a => { a.sort(); },
	sortStr: a => { a.push("x"); a.sort(); },
	shift: a => { a.shift(); },
	pop: a => { a.pop(); },
	lengthShrink: a => { a.length = 2; },
	lengthGrow: a => { a.length = 20; },
	lengthGrowAppend: a => { a.length = 20; a[a.length] = 1; },
	hole: a => { a[10] = 1; },
	deleteElem: a => { delete a[1]; },
	deleteLast: a => { delete a[a.length - 1]; },
	freeze: a => { Object.freeze(a); },
	seal: a => { Object.seal(a); },
	preventExtensions: a => { Object.preventExtensions(a); a[0] = 3; },
	defineStr: a => { Object.defineProperty(a, 1, { value: "x" }); },
	defineNum: a => { Object.defineProperty(a, 1, { value: 4 }); },
	defineAppendStr: a => { Object.defineProperty(a, a.length, { value: "x", writable: true, enumerable: true, configurable: true }); },
	defineGetter: a => { Object.defineProperty(a, 0, { get() { return 1; } }); },
	defineReadonly: a => { Object.defineProperty(a, 0, { value: 1, writable: false }); },
	reflectSet: a => { Reflect.set(a, 1, "x"); },
	reflectDefine: a => { Reflect.defineProperty(a, 1, { value: "x" }); },
	assign: a => { Object.assign(a, { 1: "x" }); },
	setPrototype: a => { Object.setPrototypeOf(a, { __proto__: Array.prototype }); a[1] = "x"; },
};
const numMuts = new Set(["putNum", "appendNum", "pushNum", "unshiftNum", "spliceNum", "fillNum",
	"copyWithin", "reverse", "sort", "shift", "pop", "lengthShrink", "lengthGrow",
	"preventExtensions", "defineNum"]);
for (const name in muts) {
	const a = mk();
	muts[name](a);
	add("mut_" + name, a, numMuts.has(name) ? "num" : "any");
}

// A non-number that is overwritten again: the bit stays clear (it is never
// set back by stores) but the array is sound.
{
	const a = mk();
	a[0] = "x";
	a[0] = 1;
	add("overwritten", a, "any");
}
`

func checkNumElemsCases(t *testing.T, rt *qngg.Runtime, label string) {
	t.Helper()

	p := newNumElemsProbe(t, rt)

	cases, err := rt.Get("cases")
	require.NoError(t, err)
	defer cases.Free()

	names, err := cases.Keys()
	require.NoError(t, err)
	require.Greater(t, len(names), 90)

	for _, name := range names {
		entry, err := cases.Get(name)
		require.NoError(t, err)

		arr, err := entry.Index(0)
		require.NoError(t, err)

		expect, err := entry.IndexAs[string](1)
		require.NoError(t, err)

		st := p.state(arr)
		require.True(t, st.array, "%s %s: not an Array", label, name)

		if st.fast && st.bit {
			require.True(t, st.numeric, "%s %s: aot_num_elems set on an array holding a non-number", label, name)
		}

		switch expect {
		case "num":
			require.True(t, st.fast && st.bit, "%s %s: number-only array lost aot_num_elems (fast=%v)", label, name, st.fast)
		case "mixed":
			require.False(t, st.fast && st.numeric, "%s %s: case should hold a non-number", label, name)
		}

		arr.Free()
		entry.Free()
	}
}

func TestArrayNumElemsBit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("Interpreter", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		v, err := rt.Eval(ctx, numElemsCasesJS, qngg.WithFilename("num_elems.js"))
		require.NoError(t, err)
		v.Free()

		checkNumElemsCases(t, rt, "interp")
	})

	t.Run("Baseline", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := aot.EvalBaseline(ctx, rt, numElemsCasesJS, aot.BaselineConfig{
			Filename:           "num_elems_aot.js",
			SpeculateThreshold: 8,
			SyncSpeculate:      true,
		})
		require.NoError(t, err)
		v.Free()
		defer func() { require.NoError(t, b.Close()) }()

		require.Positive(t, b.Stats().SpeculatedFunctions)
		checkNumElemsCases(t, rt, "aot")
	})

	t.Run("GoHost", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		p := newNumElemsProbe(t, rt)

		nums, err := rt.NewArrayOf(1, 2.5, int64(3))
		require.NoError(t, err)
		defer nums.Free()
		require.True(t, p.state(nums).bit, "NewArrayOf with numbers")

		mixed, err := rt.NewArrayOf(1, "x")
		require.NoError(t, err)
		defer mixed.Free()
		require.False(t, p.state(mixed).bit, "NewArrayOf with a string")

		require.NoError(t, nums.SetIndex(1, "s"))
		require.False(t, p.state(nums).bit, "SetIndex with a string")

		conv, err := rt.ToValue([]any{1.5, 2})
		require.NoError(t, err)
		defer conv.Free()
		require.True(t, p.state(conv).bit, "ToValue([]any of numbers)")

		convMixed, err := rt.ToValue([]any{1.5, nil})
		require.NoError(t, err)
		defer convMixed.Free()
		require.False(t, p.state(convMixed).bit, "ToValue([]any with nil)")

		empty := rt.NewArray()
		defer empty.Free()
		require.True(t, p.state(empty).bit, "NewArray")
		require.NoError(t, empty.SetIndex(0, 7))
		require.True(t, p.state(empty).bit, "SetIndex append of a number")
		require.NoError(t, empty.SetIndex(1, rt.NewObject()))
		require.False(t, p.state(empty).bit, "SetIndex append of an object")
	})
}
