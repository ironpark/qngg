package aot

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
	"github.com/ironpark/qngg/aot/internal/mir/spec"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/rtmod"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// o2FastEntries turns the fast-ABI entries of O2 code on (tests and
// measurements switch them off with QNGG_MIR_O2_FAST=0).
var o2FastEntries = os.Getenv("QNGG_MIR_O2_FAST") != "0"

// o2FastCells turns the fast cells on (QNGG_MIR_O2_FAST_CELLS=0 switches
// them off).
var o2FastCells = os.Getenv("QNGG_MIR_O2_FAST_CELLS") != "0"

// Both kinds of entry must agree on the Wasm signature and frame layout.
func fastInput(m *wasmmod.Module, abi *rtabi.ABI, fn *qjsbc.Func, o rtmod.Options, e spec.AltFastEntry) codegen.Input {
	return codegen.Input{
		Module: m, ABI: abi, Fn: fn,
		Options: codegen.Options{
			DisableInterrupts: o.DisableInterrupts, DisableStackCheck: o.DisableStackCheck,
			EnableICFastPath: o.EnableICFastPath, EnableArrayFastPath: o.EnableArrayFastPath,
		},
		Fast: &codegen.FastEntry{
			ArgParams: e.ArgParams, ICParam: e.ICParam, Sig: e.Sig, BC: e.BC, Leaf: e.Leaf,
			LazyFrameEnter: e.LazyFrameEnter, StackStep: e.StackStep,
		},
	}
}

// emitGenericFast lowers companion copies and declined O2 entries through
// O0. Private helpers have no feedback, deopt guards or tier-up budget.
func emitGenericFast(
	m *wasmmod.Module, abi *rtabi.ABI, fn *qjsbc.Func, o rtmod.Options, e spec.AltFastEntry,
) (wasmmod.Func, bool) {
	f, rej := build.Build(fn, build.Options{MappedArguments: true, O0: true})
	if rej != nil {
		return wasmmod.Func{}, false
	}

	res, err := mirPasses(f, fn, o.EnableArrayFastPath, nil)
	if err != nil {
		return wasmmod.Func{}, false
	}

	in := fastInput(m, abi, fn, o, e)
	in.F, in.Unwind = f, res
	wf, err := codegen.Compile(in)

	return wf, err == nil
}

// altFast returns the spec.BatchItem.AltFast hook compiling p's
// fast-ABI entry.
func (p *o2Prepared) altFast(
	abi *rtabi.ABI, bo rtmod.Options,
) func(*wasmmod.Module, *spec.BatchCalls, spec.AltFastEntry) (wasmmod.Func, bool) {
	return func(m *wasmmod.Module, calls *spec.BatchCalls, e spec.AltFastEntry) (wasmmod.Func, bool) {
		t0 := time.Now()

		in := fastInput(m, abi, p.fn, bo, e)
		in.F, in.Unwind = p.f, p.res
		in.DirectCall = p.directCall(calls)
		in.Fast.ExtraIdx, in.Fast.Tier1Slot, in.Fast.GenCell = e.ExtraIdx, e.Tier1Slot, e.GenCell
		in.Fast.Self = func(v *mir.Value) bool {
			idx, ok := p.f.CallInst[v]

			return ok && p.bfb != nil && p.bfb.DirectCalls[idx].CalleeBC == e.BC
		}

		wf, err := codegen.Compile(in)
		s := o2Counters
		s.mu.Lock()
		defer s.mu.Unlock()

		s.Codegen += time.Since(t0)

		if err != nil {
			switch {
			case errors.Is(err, codegen.ErrTooLarge):
				s.Rejects["fast entry: too-large"]++
			case errors.Is(err, codegen.ErrUnsupported):
				s.Rejects["fast entry: unsupported"]++
			default:
				s.Rejects["fast entry: error"]++
				s.Errors = append(s.Errors, fmt.Sprintf("%s fast entry: %v", p.f.Name, err))
			}

			return wasmmod.Func{}, false
		}

		s.FastEntries++
		s.WasmBytes += wf.Body.Len()

		return wf, true
	}
}

// o2DirectCalls caches the direct call helpers of p's call sites in one
// batch module, which p's export and its fast-ABI entry share.
type o2DirectCalls struct {
	calls   *spec.BatchCalls
	helpers map[o2DirectKey]o2DirectHelper
}

type o2DirectKey struct {
	v *mir.Value
	n int
}

type o2DirectHelper struct {
	idx uint32
	ok  bool
}

// Fast cells (spec.BatchItem.AltFastCell): a word pair per
// function O2 compiles with fast-ABI entries, the table slots of its live
// O2 code's export and fast-ABI entry, or 0 while its live code is not
// O2's or has no entry. A direct call whose generation cell missed (the
// callee was compiled again: Crypto's am3 is compiled three times in O2
// everywhere, and the callers in its first batch made generic calls for
// the rest of the run) calls the live entry through the function table.

// fastCellKey marks the epoch cell keys of fast cells.
const fastCellKey = 1 << 62

// fastCell returns the fast cell of the function at bcPtr (entry's),
// allocating it the first time, or 0.
func (rc *specReadCtx) fastCell(bcPtr uint32, entry *specEntry) uint32 {
	if !rc.m.knobs.o2Fast || !rc.m.knobs.o2FastCells {
		return 0
	}

	// A small function can reach its budget before any caller names it.
	// Reserve its export now. Once queued, its job cannot be amended by
	// a later caller. Bound the extra fast bodies and shared epoch cells.
	const maxEagerInsts = 64
	if !entry.o2.directTarget && (rc.syncMode || len(entry.fn().Insts) > maxEagerInsts) {
		return 0
	}

	if entry.o2.fast == 0 {
		// A new cell holds the proto epoch and 0: write 0, 0.
		addr := rc.epochCell(epochCellKey{calleeBC: bcPtr, expected: fastCellKey})
		if addr == 0 || !rc.m.writeU32(addr, 0) || !rc.m.writeU32(addr+4, 0) {
			return 0
		}

		entry.o2.fast = addr
	}

	return entry.o2.fast
}

// externalFastCell snapshots only the address. Reserve it before promotion
// so even the first caller can use a later batch. A queued job already
// captured its cell (or lack of one) and cannot be amended here.
func (rc *specReadCtx) externalFastCell(res resolvedCallee) uint32 {
	e := res.calleeEntry
	if rc.syncMode || e.syncMode {
		return 0
	}

	if e.state == specIdle && e.icCount != 0 && e.withinSpecLimits(res.calleeFn) {
		return rc.fastCell(res.calleeBC, e)
	}

	if e.o2.fastUsed || e.state == specQueued || e.o2.readyFast != 0 {
		return e.o2.fast
	}

	return 0
}

// markDirectTarget records that a function other than the one at rootBC
// calls res directly: res may get a fast cell.
func markDirectTarget(res resolvedCallee, rootBC uint32) {
	if res.calleeEntry != nil && res.calleeBC != rootBC {
		res.calleeEntry.o2.directTarget = true
	}
}

// setFastCell points entry's fast cell, if any, at the code in table
// slots slot (the export) and fast (its fast-ABI entry), or clears it.
func (m *specManager) setFastCell(entry *specEntry, slot, fast uint32) {
	if entry.o2.fast == 0 {
		return
	}

	if fast == 0 {
		slot = 0
	}

	_ = m.writeU32(entry.o2.fast, slot)
	_ = m.writeU32(entry.o2.fast+4, fast)
}

// fastExports appends to funcs the fast-ABI entries of the items to
// install that export one, returning the index in funcs of each item's
// (0: none).
func (m *specManager) fastExports(inst *wasmtime.Instance, items []specBatchItemResult, funcs *[]*wasmtime.Func) []int {
	at := make([]int, len(items))
	avail := m.host.Table().Available() - len(*funcs)

	for i, it := range items {
		if it.fastExport == "" || avail <= 0 {
			continue
		}

		if fn := inst.GetFunc(m.host.Store(), it.fastExport); fn != nil {
			at[i] = len(*funcs)
			*funcs = append(*funcs, fn)
			avail--
		}
	}

	return at
}

type o2CallPolicy struct{ allInlines bool }

func o2CallDeferrals() o2CallPolicy { return o2CallPolicy{allInlines: o2AllOverInlines} }
