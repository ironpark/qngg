package aot

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/require"
)

// Observation is everything a caller can observe of one call: the type and
// value of the result (or the exception thrown) and the bytes of every
// array argument afterwards.
type Observation struct {
	// Type is "undefined", "boolean", "number", "throw:<ErrorName>" for a
	// JavaScript exception or "trap:<kind>" for a *TrapError of a direct call.
	Type      string
	Bool      bool     // Type == "boolean"
	NumBits   uint64   // Type == "number": math.Float64bits, every NaN canonical; ±0 differ
	ArrayBits [][]byte // one little-endian image per Float64s argument
}

func (o Observation) String() string {
	var b strings.Builder

	b.WriteString(o.Type)

	switch o.Type {
	case "boolean":
		fmt.Fprintf(&b, " %t", o.Bool)
	case "number":
		fmt.Fprintf(&b, " %v (%#016x)", math.Float64frombits(o.NumBits), o.NumBits)
	}

	for i, a := range o.ArrayBits {
		fmt.Fprintf(&b, " arg%d=%v", i, bytesToFloats(a))
	}

	return b.String()
}

var canonicalNaN = math.Float64bits(math.NaN())

func numBits(x float64) uint64 {
	if math.IsNaN(x) {
		return canonicalNaN
	}

	return math.Float64bits(x)
}

func floatsToBytes(s []float64) []byte {
	out := make([]byte, len(s)*8)
	for i, v := range s {
		binary.LittleEndian.PutUint64(out[i*8:], numBits(v))
	}

	return out
}

func bytesToFloats(b []byte) []float64 {
	out := make([]float64, len(b)/8)
	for i := range out {
		out[i] = math.Float64frombits(binary.LittleEndian.Uint64(b[i*8:]))
	}

	return out
}

// requireSameObservation fails unless got equals want exactly. Every
// operation, transcendental Math functions included, is bit-identical to
// QuickJS (the host math is a port of its libm), so there is no tolerance.
func requireSameObservation(t *testing.T, want, got Observation, msg string) {
	t.Helper()

	same := want.Type == got.Type && want.Bool == got.Bool && want.NumBits == got.NumBits &&
		len(want.ArrayBits) == len(got.ArrayBits)

	for i := 0; same && i < len(want.ArrayBits); i++ {
		same = string(want.ArrayBits[i]) == string(got.ArrayBits[i])
	}

	if !same {
		t.Fatalf("%s\n  QuickJS: %v\n  AOT:     %v", msg, want, got)
	}
}

// oracleStackBytes bounds the QuickJS stack of oracle runtimes: without it
// a few hundred nested calls crash the QuickJS Wasm stack instead of
// throwing a RangeError.
const oracleStackBytes = 256 << 10

// oracleSource is a program for ObserveQuickJS: the source and the
// expression that evaluates, in the source's own scope, to the function.
type oracleSource struct {
	src    string
	module bool
	expr   string
}

// ObserveQuickJS calls the function in a fresh QuickJS runtime. Slice
// arguments are passed as Float64Arrays over copies of their elements;
// slices that overlap in Go share one ArrayBuffer, so they alias the same
// way. The arguments themselves are never modified.
func ObserveQuickJS(t *testing.T, prog oracleSource, args []Arg) Observation {
	t.Helper()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithMaxStackSize(oracleStackBytes))
	require.NoError(t, err)

	defer func() { require.NoError(t, rt.Close()) }()

	opts := []qngg.EvalOption{qngg.WithFilename("oracle.js")}
	if prog.module {
		opts = append(opts, qngg.WithModule())
	}

	v, err := rt.Eval(ctx, prog.src+"\n;globalThis.__f = ("+prog.expr+");\n", opts...)
	require.NoError(t, err)
	v.Free()

	// Coalesce the slices exactly as a direct call does.
	var (
		ranges []addrRange
		refs   []arrayRef
		co     coalescer
	)

	for _, a := range args {
		if a.slice {
			ranges = append(ranges, addrRange{
				addr: uint64(uintptr(unsafe.Pointer(unsafe.SliceData(a.s)))),
				size: uint64(len(a.s)) * 8,
			})
			refs = append(refs, arrayRef{n: uint32(len(a.s))})
		}
	}

	sizes := co.coalesce(ranges, refs, nil)
	spans := make([][]byte, len(sizes))

	var (
		setup strings.Builder
		call  []string
		nums  []float64
	)

	setup.WriteString("globalThis.__spans = [")

	for _, size := range sizes {
		fmt.Fprintf(&setup, "new Float64Array(new ArrayBuffer(%d)),", size)
	}

	setup.WriteString("];\n")

	k := 0

	for _, a := range args {
		if !a.slice {
			call = append(call, fmt.Sprintf("__nums[%d]", len(nums)))
			nums = append(nums, a.num)

			continue
		}

		ref := refs[k]
		k++

		if ref.span < 0 {
			call = append(call, "new Float64Array(0)")

			continue
		}

		if spans[ref.span] == nil {
			spans[ref.span] = make([]byte, sizes[ref.span])
		}

		copy(spans[ref.span][ref.off:], floatsToBytes(a.s))
		call = append(call, fmt.Sprintf("new Float64Array(__spans[%d].buffer, %d, %d)", ref.span, ref.off, ref.n))
	}

	fmt.Fprintf(&setup, `globalThis.__nums = new Float64Array(%d);
globalThis.__out = new Float64Array(1);
globalThis.__run = function () {
	const args = [%s];
	try {
		const r = __f(...args);
		const t = typeof r;
		if (t === "number") __out[0] = r;
		else if (t === "boolean") __out[0] = r ? 1 : 0;
		return t;
	} catch (e) {
		return "throw:" + ((e && e.name) || typeof e);
	}
};
`, len(nums), strings.Join(call, ", "))

	v, err = rt.Eval(ctx, setup.String(), qngg.WithFilename("harness.js"))
	require.NoError(t, err)
	v.Free()

	global := rt.Global()
	defer global.Free()

	typed := func(name string, index int) *qngg.Value {
		v, err := global.Get(name)
		require.NoError(t, err)

		if index < 0 {
			return v
		}

		defer v.Free()

		el, err := v.Index(uint32(index))
		require.NoError(t, err)

		return el
	}

	numsV := typed("__nums", -1)
	defer numsV.Free()

	// Raw bytes keep every bit of the arguments (-0, NaN, infinities).
	require.NoError(t, numsV.WriteTypedArrayBytes(floatsToBytes(nums)))

	spanVals := make([]*qngg.Value, len(spans))
	for i := range spans {
		spanVals[i] = typed("__spans", i)
		defer spanVals[i].Free()

		require.NoError(t, spanVals[i].WriteTypedArrayBytes(spans[i]))
	}

	typ, err := rt.EvalAs[string](ctx, "__run()", qngg.WithFilename("run.js"))
	require.NoError(t, err)

	obs := Observation{Type: typ}

	outV := typed("__out", -1)
	defer outV.Free()

	var out [8]byte

	_, err = outV.ReadTypedArrayBytes(out[:])
	require.NoError(t, err)

	switch typ {
	case "number":
		obs.NumBits = numBits(math.Float64frombits(binary.LittleEndian.Uint64(out[:])))
	case "boolean":
		obs.Bool = binary.LittleEndian.Uint64(out[:]) != 0
	}

	for i := range spans {
		_, err := spanVals[i].ReadTypedArrayBytes(spans[i])
		require.NoError(t, err)
	}

	k = 0

	for _, a := range args {
		if !a.slice {
			continue
		}

		ref := refs[k]
		k++

		var img []byte
		if ref.span >= 0 {
			img = spans[ref.span][ref.off : ref.off+uint64(ref.n)*8]
		}

		obs.ArrayBits = append(obs.ArrayBits, floatsToBytes(bytesToFloats(img)))
	}

	return obs
}

// ObserveDirect calls f with args. A *TrapError is observed as
// "trap:<kind>"; any other error fails the test.
func ObserveDirect(t *testing.T, f *Func, args []Arg) Observation {
	t.Helper()

	res, err := f.Call(context.Background(), args...)

	var obs Observation

	if trap, ok := errors.AsType[*TrapError](err); ok {
		obs.Type = "trap:" + trap.Kind.String()
	} else {
		require.NoError(t, err)

		obs.Type = res.Kind().String()

		switch res.Kind() {
		case KindNumber:
			x, _ := res.Float64()
			obs.NumBits = numBits(x)
		case KindBool:
			obs.Bool, _ = res.Bool()
		case KindUndefined:
		}
	}

	for _, a := range args {
		if a.slice {
			obs.ArrayBits = append(obs.ArrayBits, floatsToBytes(a.s))
		}
	}

	return obs
}

// compileSource compiles src with a throwaway runtime and registers the
// cleanup of the module.
func compileSource(t testing.TB, src string, cfg Config) *Module {
	t.Helper()

	rt, err := qngg.New()
	require.NoError(t, err)

	defer func() { require.NoError(t, rt.Close()) }()

	mod, err := Compile(rt, "test.js", src, cfg)
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, mod.Close()) })

	return mod
}

// instantiate creates an Instance closed with the test.
func instantiate(t testing.TB, mod *Module, cfg ...InstanceConfig) *Instance {
	t.Helper()

	in, err := mod.Instantiate(cfg...)
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, in.Close()) })

	return in
}

// mustFunc resolves a compiled function.
func mustFunc(t testing.TB, in *Instance, name string) *Func {
	t.Helper()

	f, err := in.Func(name)
	if err != nil {
		t.Fatalf("Func(%q): %v; skipped: %+v", name, err, in.mod.Skipped())
	}

	return f
}
