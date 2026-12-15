package aot

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// icSite is one Tier 1 property IC site (QJSAOTPropIC) of a compiled function.
type icSite struct {
	host aotbridge.Host
	addr uint32
}

type icEntry struct {
	shapeID, slotOffset, protoEpoch, holderPtr uint32
}

// firstICSite returns the first IC site of the AOT-compiled global function
// name, which must have one.
func firstICSite(t *testing.T, rt *qngg.Runtime, name string) icSite {
	t.Helper()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	abi, err := host.ABIOffsets()
	require.NoError(t, err)

	fn, err := rt.Get(name)
	require.NoError(t, err)
	defer fn.Free()

	bc, err := host.Binder().FunctionBytecodePtr(fn)
	require.NoError(t, err)
	require.NotZero(t, bc)

	b, err := host.Memory().Read(bc+abi.BytecodeAOTIC, 4)
	require.NoError(t, err)

	ic := binary.LittleEndian.Uint32(b)
	require.NotZero(t, ic, "%s has no IC table", name)

	return icSite{host: host, addr: ic}
}

func (s icSite) entries(t *testing.T) []icEntry {
	t.Helper()

	b, err := s.host.Memory().Read(s.addr, 64)
	require.NoError(t, err)

	var out []icEntry

	for w := range 4 {
		e := icEntry{
			shapeID:    binary.LittleEndian.Uint32(b[w*16:]),
			slotOffset: binary.LittleEndian.Uint32(b[w*16+4:]),
			protoEpoch: binary.LittleEndian.Uint32(b[w*16+8:]),
			holderPtr:  binary.LittleEndian.Uint32(b[w*16+12:]),
		}
		if e.shapeID != 0 {
			out = append(out, e)
		}
	}

	return out
}

func (s icSite) clear(t *testing.T) {
	t.Helper()
	require.NoError(t, s.host.Memory().Write(s.addr, make([]byte, 64)))
}

// TestShapeIDStableAcrossRebuild checks that objects whose layout is rebuilt
// after every earlier object of that layout died, or built while others of
// it are alive, get the shape_id the layout had before, so the IC sites that
// read them stay monomorphic instead of seeing one new shape per rebuild.
func TestShapeIDStableAcrossRebuild(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	var ctorBody, readSum strings.Builder

	// More properties than the old 16-property freed-shape cache held.
	for i := range 40 {
		fmt.Fprintf(&ctorBody, "this.p%d = %d;\n", i, i)
		fmt.Fprintf(&readSum, "o.p%d + ", i)
	}

	src := fmt.Sprintf(`
		function Big() { %s }
		function readLast(o) { return o.p39; }
		function readSum(o) { return %s 0; }
		class Base { constructor(v) { this.v = v; } }
		class Mid extends Base { constructor(v) { super(v); this.m = v; } }
		class Leaf extends Mid { constructor(v) { super(v); this.l = v; } get dbl() { return this.v * 2; } }
		function readV(o) { return o.v; }
		function literal(i) { const o = {}; o.a = i; o.b = i; o.c = i; return o; }
		function readC(o) { return o.c; }
		function round() {
			let s = 0;
			const bigs = [new Big(), new Big(), new Big()];
			for (const o of bigs) s += readLast(o) + readSum(o);
			const leaves = [new Leaf(1), new Leaf(2)];
			for (const o of leaves) s += readV(o) + o.dbl;
			const lits = [literal(1), literal(2), literal(3)];
			for (const o of lits) s += readC(o);
			return s;
		}
	`, ctorBody.String(), readSum.String())

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, b, err := Eval(ctx, rt, src, EvalConfig{Filename: "shape_id_stable.js", DisableSpeculate: true})
	require.NoError(t, err)
	v.Free()

	defer func() { require.NoError(t, b.Close()) }()

	round, err := rt.Get("round")
	require.NoError(t, err)
	defer round.Free()

	want := int64(3*(39+780) + (1 + 2 + 2*(1+2)) + (1 + 2 + 3))

	for range 12 {
		r, err := round.Call(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, want, r.Int64())
		r.Free()
		rt.GC()
	}

	for _, name := range []string{"readLast", "readSum", "readV", "readC"} {
		es := firstICSite(t, rt, name).entries(t)
		require.NotEmpty(t, es, name)
		assert.NotEqual(t, uint32(0xFFFFFFFF), es[0].shapeID, "%s went megamorphic", name)
		assert.Len(t, es, 1, "%s saw more than one shape_id for one layout: %+v", name, es)
	}
}

// TestShapeIDNotReusedAcrossPrototypes checks the invalidation side: a layout
// whose prototype is a new object each round is a new layout, even when the
// new prototype lands at the freed one's address, so it must never get an
// earlier round's shape_id back.
func TestShapeIDNotReusedAcrossPrototypes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const src = `
		function readTag(o) { return o.tag; }
		function round(r) {
			function K(v) { this.a = v; this.b = v; }
			K.prototype.tag = r;
			const k = new K(r);
			return readTag(k) + readTag(k);
		}
	`

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, b, err := Eval(ctx, rt, src, EvalConfig{Filename: "shape_id_proto.js", DisableSpeculate: true})
	require.NoError(t, err)
	v.Free()

	defer func() { require.NoError(t, b.Close()) }()

	round, err := rt.Get("round")
	require.NoError(t, err)
	defer round.Free()

	site := firstICSite(t, rt, "readTag")
	seen := map[uint32]uint32{} // shape_id -> prototype holder address
	holders := map[uint32]bool{}
	reused := 0

	for r := range 60 {
		site.clear(t)

		res, err := round.Call(ctx, nil, r)
		require.NoError(t, err)
		assert.Equal(t, int64(2*r), res.Int64())
		res.Free()

		es := site.entries(t)
		require.Len(t, es, 1)

		e := es[0]
		require.NotZero(t, e.holderPtr, "o.tag is a prototype hit")

		if holders[e.holderPtr] {
			reused++
		}

		holders[e.holderPtr] = true

		prev, dup := seen[e.shapeID]
		assert.False(t, dup, "round %d: shape_id %d reused (prototype %#x, earlier %#x)", r, e.shapeID, e.holderPtr, prev)
		seen[e.shapeID] = e.holderPtr

		rt.GC()
	}

	t.Logf("prototype addresses reused in %d of 60 rounds", reused)
}

// TestMegamorphicReadWays checks the local hit path independently of the
// parity tests, which also pass if every saturated read goes through C.
func TestMegamorphicReadWays(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, b, err := Eval(ctx, rt, `
		function own(o) { return o.x; }
		function inherited(o) { return o.x; }
		function warm() {
			const base = { x: 3 };
			for (let i = 0; i < 8; i++) {
				const o = Object.create(base);
				o["p" + i] = i;
				inherited(o);
				o.x = i;
				own(o);
			}
		}
	`, EvalConfig{DisableSpeculate: true})
	require.NoError(t, err)
	v.Free()

	defer func() { require.NoError(t, b.Close()) }()

	warm, err := rt.Get("warm")
	require.NoError(t, err)
	defer warm.Free()

	r, err := warm.Call(ctx, nil)
	require.NoError(t, err)
	r.Free()

	for _, name := range []string{"own", "inherited"} {
		entries := firstICSite(t, rt, name).entries(t)
		require.Len(t, entries, 4)
		require.Equal(t, uint32(0xffffffff), entries[0].shapeID)

		found := false

		for _, e := range entries[1:] {
			if e.shapeID == 0xffffffff {
				continue
			}

			found = true
			require.Equal(t, name == "inherited", e.holderPtr != 0)

			if e.holderPtr != 0 {
				require.NotZero(t, e.protoEpoch)
			}
		}

		require.True(t, found, "%s retained no data way", name)
	}
}
