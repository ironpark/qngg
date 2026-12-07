package wasmgen_test

import (
	"bytes"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// TestEnter calls $enter and checks that it sets $heap to its argument and
// clears $bail, in a module with an allocating function, in one without
// and in a module without any function.
func TestEnter(t *testing.T) {
	t.Parallel()

	// f0(n): return new Float64Array(n).length
	alloc := irtest.New(0, "alloc", []ir.Type{ir.Number}, ir.Number)
	ae := alloc.Block()
	irtest.Return(ae, alloc.Len(ae, alloc.NewArray(ae, ir.ElemFloat64, alloc.Param(ae, 0))))

	// f0(x): return x
	plain := irtest.New(0, "plain", []ir.Type{ir.Number}, ir.Number)
	pe := plain.Block()
	irtest.Return(pe, plain.Param(pe, 0))

	for name, mod := range map[string]*ir.Module{
		"allocating": build(t, alloc),
		"plain":      build(t, plain),
		"empty":      {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			in := instantiate(t, mod)
			if in.enter == nil {
				t.Fatal("no $enter export")
			}

			// The export comes right after the memory and the globals,
			// whatever else the module holds, and emission is deterministic.
			again, err := wasmgen.Emit(mod)
			if err != nil || !bytes.Equal(again.Wasm, in.out.Wasm) {
				t.Fatalf("Emit is not deterministic (err %v)", err)
			}

			enter := func(heap int32) {
				t.Helper()

				in.store.SetEpochDeadline(callTicks)

				if err := in.enter.CallUnchecked(in.store, []wasmtime.ValRaw{wasmtime.ValRawI32(heap)}); err != nil {
					t.Fatalf("$enter(%d): %v", heap, err)
				}
			}

			if in.heapTop() != wasmgen.HeapBase || in.bail.Get(in.store).I32() != 0 {
				t.Fatalf("initial $heap %d, $bail %d", in.heapTop(), in.bail.Get(in.store).I32())
			}

			for _, heap := range []int32{4096, wasmgen.HeapBase, -8 /* 0xfffffff8: the argument is stored as is */} {
				in.setGlobal(t, in.bail, int32(ir.BailTDZ))
				enter(heap)

				if got := in.heap.Get(in.store).I32(); got != heap {
					t.Fatalf("$heap is %d after $enter(%d)", got, heap)
				}

				if got := in.bail.Get(in.store).I32(); got != 0 {
					t.Fatalf("$bail is %d after $enter", got)
				}
			}

			if name != "allocating" {
				return
			}

			// A bail leaves its code behind; $enter clears it, and the next
			// call allocates from the top it was given.
			f0 := func(n float64) (float64, error) {
				vals := []wasmtime.ValRaw{rawF64(n)}
				in.store.SetEpochDeadline(callTicks)
				err := in.funcs[0].CallUnchecked(in.store, vals)

				return fromRaw(vals[0]), err
			}

			enter(wasmgen.HeapBase)

			if _, err := f0(-1); err == nil || in.bail.Get(in.store).I32() != int32(ir.BailRangeError) {
				t.Fatalf("alloc(-1): err %v, $bail %d", err, in.bail.Get(in.store).I32())
			}

			enter(1024)

			if got, err := f0(3); err != nil || got != 3 {
				t.Fatalf("alloc(3) = %v, %v", got, err)
			}

			if top := in.heapTop(); top != 1024+24 {
				t.Fatalf("$heap is %d after allocating 24 bytes at 1024", top)
			}
		})
	}
}
