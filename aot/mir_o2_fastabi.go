package aot

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Fast-ABI entries of O2 code (docs/mir-plan.md M4e).
//
// A function O2 compiles that functions of its batch call directly gets a
// fast-ABI entry besides its export (baseline.SpecBatchItem.AltFast): the
// same MIR compiled by mir/codegen with baseline's fast-ABI parameter
// layout (codegen.FastEntry), so that Tier 1.5 callers and O2 callers,
// itself included, call it as they call a Tier 1.5 fast-ABI body. Without
// it a call into O2 code set up a JSStackFrame and arg_buf per call, which
// made calls into O2 code about 1.45 times as slow as into Tier 1.5 code
// (TestMIRO2CallEntryMeasure), the same as Tier 1.5 without its fast ABI.

// o2FastEntries turns the fast-ABI entries of O2 code on (tests and
// measurements switch them off with QNGG_MIR_O2_FAST=0).
var o2FastEntries = os.Getenv("QNGG_MIR_O2_FAST") != "0"

// o2OnlyLines, if set, limits O2 to the functions whose source starts at
// these lines (measurements of a function in O2 behind callers in Tier
// 1.5; a specManager captures it when it is made).
var o2OnlyLines map[int]bool

// altFast returns the baseline.SpecBatchItem.AltFast hook compiling p's
// fast-ABI entry.
func (p *o2Prepared) altFast(
	abi *rtabi.ABI, bo baseline.Options,
) func(*wasmmod.Module, *baseline.BatchCalls, baseline.AltFastEntry) (wasmmod.Func, bool) {
	cgOpt := codegen.Options{
		DisableInterrupts:   bo.DisableInterrupts,
		DisableStackCheck:   bo.DisableStackCheck,
		EnableICFastPath:    bo.EnableICFastPath,
		EnableArrayFastPath: bo.EnableArrayFastPath,
	}

	return func(m *wasmmod.Module, calls *baseline.BatchCalls, e baseline.AltFastEntry) (wasmmod.Func, bool) {
		t0 := time.Now()

		wf, err := codegen.Compile(codegen.Input{
			Module: m, ABI: abi, Fn: p.fn, F: p.f, Unwind: p.res, Options: cgOpt,
			DirectCall: p.directCall(calls),
			Fast: &codegen.FastEntry{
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
	calls   *baseline.BatchCalls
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
