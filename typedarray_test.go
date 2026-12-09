package qngg

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// taRuntime returns a runtime closed with the test.
func taRuntime(t *testing.T) *Runtime {
	t.Helper()

	rt, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	return rt
}

// taEval evaluates code and frees the result when the test ends.
func taEval(t *testing.T, rt *Runtime, code string) *Value {
	t.Helper()

	v, err := rt.Eval(context.Background(), code, WithFilename("typedarray_test.js"))
	require.NoError(t, err)
	t.Cleanup(v.Free)

	return v
}

// taEvalAs evaluates code and converts its result to T.
func taEvalAs[T any](t *testing.T, rt *Runtime, code string) T {
	t.Helper()

	v, err := rt.EvalAs[T](context.Background(), code, WithFilename("typedarray_test.js"))
	require.NoError(t, err)

	return v
}

// taItems evaluates code returning an array and returns its elements, freed
// when the test ends.
func taItems(t *testing.T, rt *Runtime, code string) []*Value {
	t.Helper()

	arr := taEval(t, rt, code)
	items := make([]*Value, arr.Len())

	for i := range items {
		item, err := arr.Index(uint32(i))
		require.NoError(t, err)
		t.Cleanup(item.Free)

		items[i] = item
	}

	return items
}

// taInfo returns the TypedArrayInfo of v, which must be a usable TypedArray.
func taInfo(t *testing.T, v *Value) TypedArrayInfo {
	t.Helper()

	info, ok := v.TypedArrayInfo()
	require.True(t, ok, "TypedArrayInfo reported false")

	return info
}

// taNoException asserts that no exception is pending in rt.
func taNoException(t *testing.T, rt *Runtime) {
	t.Helper()
	assert.Zero(t, uint32(rt.call(xHasException, rt.jsCtx)), "exception left pending")
}

// taOverlap reports whether the byte ranges of two views intersect.
func taOverlap(a, b TypedArrayInfo) bool {
	return a.ByteLen > 0 && b.ByteLen > 0 &&
		uint64(a.Addr) < uint64(b.Addr)+uint64(b.ByteLen) &&
		uint64(b.Addr) < uint64(a.Addr)+uint64(a.ByteLen)
}

func taFloat64Bytes(bits ...uint64) []byte {
	b := make([]byte, 8*len(bits))
	for i, x := range bits {
		binary.LittleEndian.PutUint64(b[8*i:], x)
	}

	return b
}

func TestTypedArrayKind(t *testing.T) {
	tests := []struct {
		kind TypedArrayKind
		enum int
		name string
		size int
	}{
		{TypedArrayUint8Clamped, 0, "Uint8ClampedArray", 1},
		{TypedArrayInt8, 1, "Int8Array", 1},
		{TypedArrayUint8, 2, "Uint8Array", 1},
		{TypedArrayInt16, 3, "Int16Array", 2},
		{TypedArrayUint16, 4, "Uint16Array", 2},
		{TypedArrayInt32, 5, "Int32Array", 4},
		{TypedArrayUint32, 6, "Uint32Array", 4},
		{TypedArrayBigInt64, 7, "BigInt64Array", 8},
		{TypedArrayBigUint64, 8, "BigUint64Array", 8},
		{TypedArrayFloat16, 9, "Float16Array", 2},
		{TypedArrayFloat32, 10, "Float32Array", 4},
		{TypedArrayFloat64, 11, "Float64Array", 8},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.enum, int(tt.kind), "JSTypedArrayEnum value of %s", tt.name)
		assert.Equal(t, tt.name, tt.kind.String())
		assert.Equal(t, tt.size, tt.kind.BytesPerElement(), tt.name)
	}

	for _, k := range []TypedArrayKind{-1, 12, math.MaxInt8} {
		assert.Equal(t, fmt.Sprintf("TypedArrayKind(%d)", k), k.String())
		assert.Zero(t, k.BytesPerElement(), "unknown kind %d", k)
	}
}

func TestTypedArrayInfoKinds(t *testing.T) {
	rt := taRuntime(t)

	tests := []struct {
		ctor string
		kind TypedArrayKind
	}{
		{"Uint8ClampedArray", TypedArrayUint8Clamped},
		{"Int8Array", TypedArrayInt8},
		{"Uint8Array", TypedArrayUint8},
		{"Int16Array", TypedArrayInt16},
		{"Uint16Array", TypedArrayUint16},
		{"Int32Array", TypedArrayInt32},
		{"Uint32Array", TypedArrayUint32},
		{"BigInt64Array", TypedArrayBigInt64},
		{"BigUint64Array", TypedArrayBigUint64},
		{"Float16Array", TypedArrayFloat16},
		{"Float32Array", TypedArrayFloat32},
		{"Float64Array", TypedArrayFloat64},
	}
	for _, tt := range tests {
		t.Run(tt.ctor, func(t *testing.T) {
			v := taEval(t, rt, fmt.Sprintf("globalThis.ta = new %s(5); ta", tt.ctor))
			info := taInfo(t, v)

			assert.Equal(t, tt.kind, info.Kind)
			assert.Equal(t, tt.ctor, info.Kind.String())
			assert.Equal(t, taEvalAs[int](t, rt, "ta.BYTES_PER_ELEMENT"), info.Kind.BytesPerElement())
			assert.Equal(t, taEvalAs[uint32](t, rt, "ta.byteLength"), info.ByteLen)
			assert.Equal(t, uint32(5*info.Kind.BytesPerElement()), info.ByteLen)
			assert.NotZero(t, info.Addr)
			assert.False(t, info.Immutable)
		})
	}

	t.Run("Subclass", func(t *testing.T) {
		v := taEval(t, rt, `class F64 extends Float64Array {}; new F64(3)`)
		info := taInfo(t, v)
		assert.Equal(t, TypedArrayFloat64, info.Kind)
		assert.Equal(t, uint32(24), info.ByteLen)
	})
}

func TestTypedArrayInfoViews(t *testing.T) {
	rt := taRuntime(t)

	views := taItems(t, rt, `
		globalThis.buf = new ArrayBuffer(64);
		new Uint8Array(buf).forEach((_, i, a) => { a[i] = i; });
		globalThis.views = [
			new Uint8Array(buf),               // 0: the whole buffer
			new Float64Array(buf, 16, 4),      // 1: [16, 48)
			new Float64Array(buf, 16, 4).subarray(1, 3), // 2: [24, 40)
			new Uint8Array(buf, 20, 8),        // 3: [20, 28)
			new Float64Array(buf, 48, 2),      // 4: [48, 64), adjacent to 1
			new Float64Array(buf, 16, 4),      // 5: same bytes as 1
			new Float64Array(8),               // 6: another buffer
		];
		views`)

	infos := make([]TypedArrayInfo, len(views))
	for i, v := range views {
		infos[i] = taInfo(t, v)
	}

	base := infos[0]
	require.NotZero(t, base.Addr)

	offsets := taEvalAs[[]uint32](t, rt, `views.map(v => v.byteOffset)`)
	lengths := taEvalAs[[]uint32](t, rt, `views.map(v => v.byteLength)`)

	for i := range 6 {
		assert.Equal(t, base.Addr+offsets[i], infos[i].Addr, "view %d: Addr = base + byteOffset", i)
		assert.Equal(t, lengths[i], infos[i].ByteLen, "view %d: ByteLen = byteLength", i)
	}

	assert.Equal(t, infos[1].Addr, infos[5].Addr, "views of the same bytes share Addr")
	assert.Equal(t, infos[1].ByteLen, infos[5].ByteLen)

	overlaps := []struct {
		a, b int
		want bool
	}{
		{0, 1, true}, {0, 2, true}, {0, 3, true}, {0, 4, true},
		{1, 2, true}, {1, 3, true}, {2, 3, true}, {1, 5, true},
		{1, 4, false}, {2, 4, false}, {3, 4, false},
		{0, 6, false}, {1, 6, false}, {4, 6, false},
	}
	for _, o := range overlaps {
		assert.Equal(t, o.want, taOverlap(infos[o.a], infos[o.b]), "views %d and %d overlap", o.a, o.b)
		assert.Equal(t, o.want, taOverlap(infos[o.b], infos[o.a]), "views %d and %d overlap", o.b, o.a)
	}

	// Reads go through the view's offset.
	got := make([]byte, 8)
	n, err := views[3].ReadTypedArrayBytes(got)
	require.NoError(t, err)
	assert.Equal(t, 8, n)
	assert.Equal(t, []byte{20, 21, 22, 23, 24, 25, 26, 27}, got)
}

func TestTypedArrayInfoRejects(t *testing.T) {
	rt := taRuntime(t)

	taEval(t, rt, `
		globalThis.hits = 0;
		globalThis.counting = (target) => new Proxy(target, {
			get(t, k, r) { hits++; return Reflect.get(t, k, r); },
			getPrototypeOf(t) { hits++; return Reflect.getPrototypeOf(t); },
			has(t, k) { hits++; return Reflect.has(t, k); },
			ownKeys(t) { hits++; return Reflect.ownKeys(t); },
			getOwnPropertyDescriptor(t, k) { hits++; return Reflect.getOwnPropertyDescriptor(t, k); },
		});
		globalThis.trap = (name) => ({ get() { hits++; throw new Error(name); } });
		undefined`)

	tests := []struct{ name, code string }{
		{"Array", `[1, 2, 3]`},
		{"EmptyArray", `[]`},
		{"DataView", `new DataView(new ArrayBuffer(16))`},
		{"ArrayBuffer", `new ArrayBuffer(16)`},
		{"SharedArrayBuffer", `typeof SharedArrayBuffer === "function" ? new SharedArrayBuffer(16) : {}`},
		{"Proxy", `counting(new Float64Array(2))`},
		{"RevokedProxy", `{ const p = Proxy.revocable(new Float64Array(2), {}); p.revoke(); p.proxy }`},
		{"Spoofed", `({
			constructor: { name: "Float64Array" },
			buffer: new ArrayBuffer(16), byteOffset: 0, byteLength: 16, length: 2,
			BYTES_PER_ELEMENT: 8, [Symbol.toStringTag]: "Float64Array",
		})`},
		{"SpoofedGetters", `Object.defineProperties({}, {
			constructor: trap("constructor"), buffer: trap("buffer"),
			byteOffset: trap("byteOffset"), length: trap("length"),
		})`},
		{"InheritsFloat64ArrayPrototype", `Object.create(Float64Array.prototype)`},
		{"Constructor", `Float64Array`},
		{"Object", `({})`},
		{"Function", `(function () {})`},
		{"Int", `42`},
		{"Float", `1.5`},
		{"NaN", `NaN`},
		{"String", `"Float64Array"`},
		{"Null", `null`},
		{"Undefined", `undefined`},
		{"Bool", `true`},
		{"BigInt", `10n`},
		{"Symbol", `Symbol("x")`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := taEval(t, rt, tt.code)

			info, ok := v.TypedArrayInfo()
			assert.False(t, ok)
			assert.Zero(t, info)

			n, err := v.ReadTypedArrayBytes(make([]byte, 16))
			require.ErrorIs(t, err, errNotTypedArray)
			assert.Zero(t, n)
			require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 16)), errNotTypedArray)

			taNoException(t, rt)
			assert.Zero(t, taEvalAs[int](t, rt, "hits"), "no JavaScript runs")
		})
	}

	t.Run("GoValues", func(t *testing.T) {
		for _, v := range []*Value{rt.NewFloat64(1), rt.NewString("x"), rt.NewObject(), rt.NewArray(), rt.NewNull()} {
			_, ok := v.TypedArrayInfo()
			assert.False(t, ok, v.Type())
			v.Free()
		}

		buf := rt.NewArrayBuffer([]byte{1, 2, 3})
		defer buf.Free()

		_, ok := buf.TypedArrayInfo()
		assert.False(t, ok)
	})

	// Runs last: the counting traps above do count when JavaScript runs.
	t.Run("TrapsAreLive", func(t *testing.T) {
		assert.Positive(t, taEvalAs[int](t, rt, "counting(new Float64Array(2))[0]; hits"))
	})
}

func TestTypedArrayInfoRunsNoJavaScript(t *testing.T) {
	rt := taRuntime(t)

	keys := `["buffer", "byteOffset", "byteLength", "length", "constructor", "BYTES_PER_ELEMENT", Symbol.toStringTag]`
	v := taEval(t, rt, `
		globalThis.hits = 0;
		const trap = (name) => ({ get() { hits++; throw new Error("getter " + String(name)); }, configurable: true });
		const keys = `+keys+`;
		const proto = {};
		for (const k of keys) Object.defineProperty(proto, k, trap(k));
		globalThis.a = new Float64Array([1.5, 2.5]);
		Object.setPrototypeOf(a, proto);
		for (const k of keys) Object.defineProperty(a, k, trap(k));
		// Replacing the global constructor does not matter either.
		Object.defineProperty(globalThis, "Float64Array", trap("Float64Array"));
		a`)

	info := taInfo(t, v)
	assert.Equal(t, TypedArrayFloat64, info.Kind)
	assert.Equal(t, uint32(16), info.ByteLen)
	assert.False(t, info.Immutable)

	got := make([]byte, 16)
	n, err := v.ReadTypedArrayBytes(got)
	require.NoError(t, err)
	assert.Equal(t, 16, n)
	assert.Equal(t, taFloat64Bytes(math.Float64bits(1.5), math.Float64bits(2.5)), got)

	require.NoError(t, v.WriteTypedArrayBytes(taFloat64Bytes(math.Float64bits(3), math.Float64bits(4))))

	assert.Zero(t, taEvalAs[int](t, rt, "hits"), "no getter ran")
	taNoException(t, rt)
	// Element access does not go through the prototype either.
	assert.Equal(t, []float64{3, 4}, taEvalAs[[]float64](t, rt, "[a[0], a[1]]"))
	assert.Zero(t, taEvalAs[int](t, rt, "hits"))

	// The guard sees through the getters, the caller's Get does not.
	_, err = v.Get("length")
	require.Error(t, err)
	assert.Equal(t, 1, taEvalAs[int](t, rt, "hits"))
}

func TestTypedArrayInfoDetached(t *testing.T) {
	rt := taRuntime(t)

	v := taEval(t, rt, `
		const ab = new ArrayBuffer(16);
		globalThis.det = new Float64Array(ab);
		globalThis.moved = ab.transfer();
		det`)
	require.True(t, taEvalAs[bool](t, rt, "det.buffer.detached && det.length === 0 && moved.byteLength === 16"))

	info, ok := v.TypedArrayInfo()
	assert.False(t, ok)
	assert.Zero(t, info)
	taNoException(t, rt)

	_, err := v.ReadTypedArrayBytes(make([]byte, 16))
	require.ErrorIs(t, err, errNotTypedArray)
	require.ErrorIs(t, v.WriteTypedArrayBytes(nil), errNotTypedArray)
	require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 16)), errNotTypedArray)
	taNoException(t, rt)

	// The bytes moved to the new buffer, which views see.
	moved := taEval(t, rt, `new Float64Array(moved)`)
	assert.Equal(t, uint32(16), taInfo(t, moved).ByteLen)
}

func TestTypedArrayInfoResizable(t *testing.T) {
	rt := taRuntime(t)

	views := taItems(t, rt, `
		globalThis.rab = new ArrayBuffer(16, { maxByteLength: 64 });
		globalThis.views = [
			new Float64Array(rab),       // 0: length-tracking
			new Float64Array(rab, 8),    // 1: length-tracking, at offset 8
			new Float64Array(rab, 8, 1), // 2: fixed length
		];
		views`)
	tracking := []bool{true, true, false}

	// state returns [byteOffset, byteLength, inBounds] of each view, as
	// JavaScript sees them. A view is out of bounds when it does not fit in
	// the buffer; a length-tracking view only when its offset does not.
	state := func() [][]int {
		return taEvalAs[[][]int](t, rt, `views.map((v, i) => {
			const off = [0, 8, 8][i], fixed = i === 2;
			const inBounds = fixed ? off + 8 <= rab.byteLength : off <= rab.byteLength;
			return [off, v.byteLength, inBounds ? 1 : 0];
		})`)
	}

	// Before any resize, every view is exact.
	for i, s := range state() {
		info := taInfo(t, views[i])
		assert.Equal(t, uint32(s[1]), info.ByteLen, "view %d before resize", i)
		assert.Equal(t, uint32(16-s[0]), info.ByteLen, "view %d before resize", i)
	}

	// Length-tracking views whose ByteLen differs from their byteLength.
	var stale []string

	for _, size := range []int{48, 12, 4, 16} {
		_ = taEval(t, rt, fmt.Sprintf("rab.resize(%d)", size))

		for i, s := range state() {
			v := views[i]
			off, byteLen, inBounds := s[0], uint32(s[1]), s[2] == 1
			info, ok := v.TypedArrayInfo()
			taNoException(t, rt)

			if !inBounds {
				assert.False(t, ok, "size %d, view %d: out of bounds", size, i)

				_, err := v.ReadTypedArrayBytes(make([]byte, 8))
				require.ErrorIs(t, err, errNotTypedArray)
				require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 8)), errNotTypedArray)

				continue
			}

			if !tracking[i] {
				require.True(t, ok, "size %d, view %d", size, i)
				assert.Equal(t, byteLen, info.ByteLen, "size %d, view %d", size, i)

				continue
			}

			// Whatever ByteLen is reported is memory-safe: whole elements,
			// no more than the view's byteLength, within the buffer.
			if ok {
				assert.LessOrEqual(t, info.ByteLen, byteLen, "size %d, view %d", size, i)
				assert.Zero(t, info.ByteLen%8, "size %d, view %d: whole elements", size, i)
				assert.LessOrEqual(t, off+int(info.ByteLen), size, "size %d, view %d: within the buffer", size, i)
			}

			if !ok || info.ByteLen != byteLen {
				stale = append(stale, fmt.Sprintf("size %d view %d: ok=%v ByteLen=%d, byteLength=%d",
					size, i, ok, info.ByteLen, byteLen))
			}
		}
	}

	t.Run("LengthTrackingByteLenAfterResize", func(t *testing.T) {
		// Before quickjs-ng 947ffe4, JS_GetTypedArrayBuffer reported
		// ta->length, which a resize never updates for length-tracking
		// views: growing a buffer handed compiled code a truncated array.
		if len(stale) > 0 {
			t.Errorf("stale ByteLen of length-tracking views after resize:\n%v", stale)
		}
	})
}

func TestTypedArrayImmutable(t *testing.T) {
	rt := taRuntime(t)

	if !taEvalAs[bool](t, rt, `typeof ArrayBuffer.prototype.transferToImmutable === "function"`) {
		t.Skip("this QuickJS-NG build has no ArrayBuffer.prototype.transferToImmutable")
	}

	v := taEval(t, rt, `globalThis.imm = new Float64Array(new Float64Array([1, 2]).buffer.transferToImmutable()); imm`)
	require.True(t, taEvalAs[bool](t, rt, "imm.buffer.immutable"))

	info := taInfo(t, v)
	assert.True(t, info.Immutable)
	assert.Equal(t, TypedArrayFloat64, info.Kind)
	assert.Equal(t, uint32(16), info.ByteLen)

	got := make([]byte, 16)
	n, err := v.ReadTypedArrayBytes(got)
	require.NoError(t, err)
	assert.Equal(t, 16, n)
	assert.Equal(t, taFloat64Bytes(math.Float64bits(1), math.Float64bits(2)), got)

	require.ErrorIs(t, v.WriteTypedArrayBytes(taFloat64Bytes(0, 0)), errImmutableTypedArray)
	require.ErrorIs(t, v.WriteTypedArrayBytes(nil), errImmutableTypedArray)
	assert.Equal(t, []float64{1, 2}, taEvalAs[[]float64](t, rt, "[imm[0], imm[1]]"), "nothing written")

	// Mutable views report false.
	mut := taEval(t, rt, `new Float64Array(2)`)
	assert.False(t, taInfo(t, mut).Immutable)
}

func TestTypedArrayEmpty(t *testing.T) {
	rt := taRuntime(t)

	tests := []struct {
		name, code string
		kind       TypedArrayKind
	}{
		{"Zero", `new Float64Array(0)`, TypedArrayFloat64},
		{"AtEnd", `new Uint8Array(new ArrayBuffer(8), 8)`, TypedArrayUint8},
		{"ZeroLength", `new Int32Array(new ArrayBuffer(8), 4, 0)`, TypedArrayInt32},
		{"EmptySubarray", `new Float64Array(16).subarray(3, 3)`, TypedArrayFloat64},
		{"EmptyBuffer", `new Uint16Array(new ArrayBuffer(0))`, TypedArrayUint16},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := taEval(t, rt, tt.code)

			info := taInfo(t, v)
			assert.Equal(t, TypedArrayInfo{Kind: tt.kind}, info, "empty views have Addr 0")

			dst := []byte{7, 7, 7}
			n, err := v.ReadTypedArrayBytes(dst)
			require.NoError(t, err)
			assert.Zero(t, n)
			assert.Equal(t, []byte{7, 7, 7}, dst)

			n, err = v.ReadTypedArrayBytes(nil)
			require.NoError(t, err)
			assert.Zero(t, n)

			require.NoError(t, v.WriteTypedArrayBytes(nil))
			require.NoError(t, v.WriteTypedArrayBytes([]byte{}))
			require.ErrorIs(t, v.WriteTypedArrayBytes([]byte{1}), errTypedArrayLength)
		})
	}
}

func TestTypedArrayReadWrite(t *testing.T) {
	rt := taRuntime(t)

	t.Run("Float64BitPatterns", func(t *testing.T) {
		v := taEval(t, rt, `globalThis.f64 = new Float64Array(9); f64`)

		bits := []uint64{
			0x8000000000000000, // -0
			0x7ff8000000000001, // quiet NaN with a payload
			0x7ff0000000000001, // signaling NaN
			0x7ff0000000000000, // +Inf
			0xfff0000000000000, // -Inf
			0x0000000000000001, // smallest subnormal
			0x7fefffffffffffff, // largest finite
			math.Float64bits(1.5),
			0xfff8000000000000, // negative quiet NaN
		}
		src := taFloat64Bytes(bits...)
		require.NoError(t, v.WriteTypedArrayBytes(src))

		got := make([]byte, len(src))
		n, err := v.ReadTypedArrayBytes(got)
		require.NoError(t, err)
		assert.Equal(t, len(src), n)
		assert.Equal(t, src, got, "bit patterns round-trip exactly")

		checks := taEvalAs[[]bool](t, rt, `{
			const a = f64, u = new Uint32Array(a.buffer, a.byteOffset, 2 * a.length);
			[
				Object.is(a[0], -0),
				Number.isNaN(a[1]) && u[2] === 1 && u[3] === 0x7ff80000,
				Number.isNaN(a[2]) && u[4] === 1 && u[5] === 0x7ff00000,
				a[3] === Infinity,
				a[4] === -Infinity,
				a[5] === Number.MIN_VALUE,
				a[6] === Number.MAX_VALUE,
				a[7] === 1.5,
				Number.isNaN(a[8]),
			]
		}`)
		for i, ok := range checks {
			assert.True(t, ok, "JavaScript observes element %d (bits %#x)", i, bits[i])
		}
	})

	t.Run("LittleEndian", func(t *testing.T) {
		v := taEval(t, rt, `globalThis.i16 = new Int16Array([-2, 513]); i16`)

		got := make([]byte, 4)
		_, err := v.ReadTypedArrayBytes(got)
		require.NoError(t, err)
		assert.Equal(t, []byte{0xfe, 0xff, 0x01, 0x02}, got)

		require.NoError(t, v.WriteTypedArrayBytes([]byte{0x00, 0x80, 0x34, 0x12}))
		assert.Equal(t, []int{-32768, 0x1234}, taEvalAs[[]int](t, rt, "Array.from(i16)"))
	})

	t.Run("OffsetViewWritesOnlyItsBytes", func(t *testing.T) {
		v := taEval(t, rt, `
			globalThis.whole = new Uint8Array(32).fill(0xaa);
			new Float64Array(whole.buffer, 8, 2)`)

		require.NoError(t, v.WriteTypedArrayBytes(taFloat64Bytes(math.Float64bits(-1), math.Float64bits(0.25))))

		assert.True(t, taEvalAs[bool](t, rt, `
			whole.slice(0, 8).every(b => b === 0xaa) && whole.slice(24).every(b => b === 0xaa)`),
			"bytes around the view are untouched")
		assert.Equal(t, []float64{-1, 0.25}, taEvalAs[[]float64](t, rt, "Array.from(new Float64Array(whole.buffer, 8, 2))"))
	})

	t.Run("PartialRead", func(t *testing.T) {
		v := taEval(t, rt, `new Uint8Array([1, 2, 3, 4, 5])`)

		short := make([]byte, 3)
		n, err := v.ReadTypedArrayBytes(short)
		require.NoError(t, err)
		assert.Equal(t, 3, n)
		assert.Equal(t, []byte{1, 2, 3}, short)

		long := []byte{9, 9, 9, 9, 9, 9, 9, 9}
		n, err = v.ReadTypedArrayBytes(long)
		require.NoError(t, err)
		assert.Equal(t, 5, n)
		assert.Equal(t, []byte{1, 2, 3, 4, 5, 9, 9, 9}, long, "bytes past the view are untouched")
	})

	t.Run("WrongLengthWritesNothing", func(t *testing.T) {
		v := taEval(t, rt, `globalThis.wl = new Float64Array([1, 2]); wl`)
		before := make([]byte, 16)
		_, err := v.ReadTypedArrayBytes(before)
		require.NoError(t, err)

		for _, size := range []int{0, 1, 8, 15, 17, 24} {
			err := v.WriteTypedArrayBytes(make([]byte, size))
			require.ErrorIs(t, err, errTypedArrayLength, "%d bytes", size)
			assert.ErrorContains(t, err, fmt.Sprintf("Float64Array views 16 bytes, got %d", size))
		}

		after := make([]byte, 16)
		_, err = v.ReadTypedArrayBytes(after)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		assert.Equal(t, []float64{1, 2}, taEvalAs[[]float64](t, rt, "Array.from(wl)"))
	})
}

// TestTypedArrayInFunction uses the methods on the borrowed argument of a
// Function, during the JavaScript call that passed it.
func TestTypedArrayInFunction(t *testing.T) {
	rt := taRuntime(t)

	require.NoError(t, rt.SetFunc("double", func(call *FunctionCall) (*Value, error) {
		arg := call.Arg(0)

		info, ok := arg.TypedArrayInfo()
		if !ok || info.Kind != TypedArrayFloat64 {
			return call.Runtime().NewFloat64(-1), nil
		}

		buf := make([]byte, info.ByteLen)
		if _, err := arg.ReadTypedArrayBytes(buf); err != nil {
			return nil, err
		}

		for i := 0; i < len(buf); i += 8 {
			x := math.Float64frombits(binary.LittleEndian.Uint64(buf[i:]))
			binary.LittleEndian.PutUint64(buf[i:], math.Float64bits(2*x))
		}

		if err := arg.WriteTypedArrayBytes(buf); err != nil {
			return nil, err
		}

		return call.Runtime().NewFloat64(float64(len(buf) / 8)), nil
	}))

	got := taEvalAs[[]float64](t, rt, `
		const a = new Float64Array([1, 2.5, -3]);
		const n = double(a);
		[n, ...a, double([1, 2]), double(new Float32Array(2)), double(new Proxy(a, {}))]`)
	assert.Equal(t, []float64{3, 2, 5, -6, -1, -1, -1}, got)
}

func TestTypedArrayUseAfterFreeAndClose(t *testing.T) {
	t.Run("Free", func(t *testing.T) {
		rt := taRuntime(t)

		v, err := rt.Eval(context.Background(), `new Float64Array(2)`, WithFilename("typedarray_test.js"))
		require.NoError(t, err)
		v.Free()

		assert.PanicsWithError(t, ErrFreed.Error(), func() { v.TypedArrayInfo() })

		_, err = v.ReadTypedArrayBytes(make([]byte, 16))
		require.ErrorIs(t, err, ErrFreed)
		require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 16)), ErrFreed)
	})

	t.Run("Close", func(t *testing.T) {
		rt, err := New()
		require.NoError(t, err)

		v, err := rt.Eval(context.Background(), `new Float64Array(2)`, WithFilename("typedarray_test.js"))
		require.NoError(t, err)
		require.NoError(t, rt.Close())

		assert.PanicsWithError(t, ErrRuntimeClosed.Error(), func() { v.TypedArrayInfo() })

		_, err = v.ReadTypedArrayBytes(make([]byte, 16))
		require.ErrorIs(t, err, ErrRuntimeClosed)
		require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 16)), ErrRuntimeClosed)

		assert.NotPanics(t, v.Free)
	})
}

// Bytes copies what JavaScript sees through a view of a resizable buffer,
// including length-tracking views after the buffer grew or shrank.
func TestTypedArrayBytesResizable(t *testing.T) {
	rt := taRuntime(t)

	views := taItems(t, rt, `
		globalThis.rab = new ArrayBuffer(16, { maxByteLength: 64 });
		new Uint8Array(rab).forEach((_, i, a) => { a[i] = i + 1; });
		globalThis.views = [
			new Uint8Array(rab),         // 0: length-tracking
			new Uint8Array(rab, 8),      // 1: length-tracking, at offset 8
			new Uint8Array(rab, 8, 4),   // 2: fixed length
			new Float64Array(rab),       // 3: length-tracking
			new DataView(rab, 4),        // 4: length-tracking DataView
		];
		views`)

	for _, size := range []int{16, 48, 13, 6, 16} {
		_ = taEval(t, rt, fmt.Sprintf(`rab.resize(%d); new Uint8Array(rab).forEach((_, i, a) => { a[i] = i + 1; })`, size))

		// The bytes JavaScript sees, or [-1] when the view is out of bounds:
		// when it does not fit in the buffer, or, length-tracking, when its
		// offset does not.
		want := taEvalAs[[][]int](t, rt, `views.map((v, i) => {
			const off = [0, 8, 8, 0, 4][i], fixedLen = [0, 0, 4, 0, 0][i];
			if (off + fixedLen > rab.byteLength) return [-1];
			return Array.from(new Uint8Array(rab, off, v.byteLength));
		})`)

		for i, v := range views {
			got, err := v.Bytes()
			taNoException(t, rt)

			if len(want[i]) == 1 && want[i][0] == -1 {
				assert.Empty(t, got, "size %d, view %d: out of bounds", size, i)

				continue
			}

			wantBytes := make([]byte, len(want[i]))
			for k, b := range want[i] {
				wantBytes[k] = byte(b)
			}

			if !assert.NoError(t, err, "size %d, view %d", size, i) {
				continue
			}

			if len(wantBytes) == 0 {
				assert.Empty(t, got, "size %d, view %d", size, i)
			} else {
				assert.Equal(t, wantBytes, got, "size %d, view %d", size, i)
			}
		}
	}
}
