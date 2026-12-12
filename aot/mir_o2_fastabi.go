package aot

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/rtmod"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// Fast-ABI entries of O2 code (docs/mir-plan.md M4e).
//
// A function O2 compiles that functions of its batch call directly gets a
// fast-ABI entry besides its export (rtmod.SpecBatchItem.AltFast): the
// same MIR compiled by mir/codegen with baseline's fast-ABI parameter
// layout (codegen.FastEntry), so that Tier 1.5 callers and O2 callers,
// itself included, call it as they call a Tier 1.5 fast-ABI body. Without
// it a call into O2 code set up a JSStackFrame and arg_buf per call, which
// made calls into O2 code about 1.45 times as slow as into Tier 1.5 code
// (TestMIRO2CallEntryMeasure), the same as Tier 1.5 without its fast ABI.

// o2FastEntries turns the fast-ABI entries of O2 code on (tests and
// measurements switch them off with QNGG_MIR_O2_FAST=0).
var o2FastEntries = os.Getenv("QNGG_MIR_O2_FAST") != "0"

// o2FastCells turns the fast cells on (QNGG_MIR_O2_FAST_CELLS=0 switches
// them off).
var o2FastCells = os.Getenv("QNGG_MIR_O2_FAST_CELLS") != "0"

// altFast returns the rtmod.SpecBatchItem.AltFast hook compiling p's
// fast-ABI entry.
func (p *o2Prepared) altFast(
	abi *rtabi.ABI, bo rtmod.Options,
) func(*wasmmod.Module, *rtmod.BatchCalls, rtmod.AltFastEntry) (wasmmod.Func, bool) {
	cgOpt := codegen.Options{
		DisableInterrupts:   bo.DisableInterrupts,
		DisableStackCheck:   bo.DisableStackCheck,
		EnableICFastPath:    bo.EnableICFastPath,
		EnableArrayFastPath: bo.EnableArrayFastPath,
	}

	return func(m *wasmmod.Module, calls *rtmod.BatchCalls, e rtmod.AltFastEntry) (wasmmod.Func, bool) {
		t0 := time.Now()

		wf, err := codegen.Compile(codegen.Input{
			Module: m, ABI: abi, Fn: p.fn, F: p.f, Unwind: p.res, Options: cgOpt,
			DirectCall: p.directCall(calls),
			Fast: &codegen.FastEntry{
				ExtraIdx: e.ExtraIdx, Tier1Slot: e.Tier1Slot, GenCell: e.GenCell,
				Self: func(v *mir.Value) bool {
					idx, ok := p.f.CallInst[v]

					return ok && p.bfb != nil && p.bfb.DirectCalls[idx].CalleeBC == e.BC
				},
				ArgParams: e.ArgParams, ICParam: e.ICParam, Sig: e.Sig, BC: e.BC, Leaf: e.Leaf,
				LazyFrameEnter: e.LazyFrameEnter, StackStep: e.StackStep,
			},
		})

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
	calls   *rtmod.BatchCalls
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

// Fast cells (rtmod.SpecBatchItem.AltFastCell): a word pair per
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
