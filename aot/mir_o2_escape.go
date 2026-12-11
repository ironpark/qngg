package aot

import (
	"os"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Constructor templates and escape analysis in MIR O2 (M4d): Tier 1.5's
// constructor targets with a template (baseline.SpecCtorTarget, read by
// recordCtorFeedback) become opt.CtorTemplate, each with an epoch cell of
// its own, which O2 compiles as allocations (opt.CtorTemplates, in the
// function and in the callees it inlines) and scalar-replaces when they do
// not escape (opt.EscapeAnalysis, last).

// ctorCellStale is the epoch of a constructor template's cell before its
// first revalidation.
const ctorCellStale = 0xFFFFFFFF

// o2EscapeOff turns O2's constructor templates and escape analysis off
// (QNGG_MIR_O2_ESCAPE=0; tests, measurements).
var o2EscapeOff = os.Getenv("QNGG_MIR_O2_ESCAPE") == "0"

// O2's escape counters, which SpecEscapeStats adds to Tier 1.5's.
var o2VirtualObjects, o2DeadAllocs atomic.Int64

// o2Ctors returns the templates of Tier 1.5's constructor targets of tfb, by
// call instruction, or nil.
func (rc *specReadCtx) o2Ctors(tfb *baseline.SpecFeedback) map[int]*opt.CtorTemplate {
	if tfb == nil || len(tfb.Ctors) == 0 || rc.m.knobs.o2Mode != opt.GuardDeopt {
		return nil
	}

	var out map[int]*opt.CtorTemplate

	for idx, ct := range tfb.Ctors {
		t := rc.o2Ctor(&ct)
		if t == nil {
			continue
		}

		if out == nil {
			out = map[int]*opt.CtorTemplate{}
		}

		out[idx] = t
	}

	return out
}

// o2Ctor returns the template of ct, or nil.
func (rc *specReadCtx) o2Ctor(ct *baseline.SpecCtorTarget) *opt.CtorTemplate {
	tm := ct.Template
	if tm == nil || len(tm.LiveAtoms) != len(tm.Fields) || len(tm.Fields) == 0 || ct.CtorShapeID == 0 ||
		ct.ExpectedCtor < rtabi.ObjectTagThreshold || ct.ExpectedProto < rtabi.ObjectTagThreshold || ct.CtorBC == 0 ||
		ct.Delegated && (ct.InitBC == 0 || ct.ExpectedInit < rtabi.ObjectTagThreshold) {
		return nil
	}

	// A cell of its own, stale until the code's first run revalidates it
	// (qjs_rt_ctor_revalidate, which marks what the template relies on):
	// its epoch is one rt->proto_epoch never is (qjs_bump_proto_epoch
	// wraps at 0xFFFFFFFE).
	cell := rc.epochCell(epochCellKey{
		shapeID: ct.CtorShapeID, holder: uint32(ct.ExpectedProto), slotOff: ct.ProtoSlotOffset,
		expected: ct.ExpectedCtor, calleeBC: ct.CtorBC, atom: 1<<31 | ct.InitBC,
	})
	if cell == 0 || !rc.m.writeU32(cell, ctorCellStale) {
		return nil
	}

	t := &opt.CtorTemplate{
		Guard: mir.CtorGuard{
			Expected: ct.ExpectedCtor, CtorBC: ct.CtorBC, ShapeID: ct.CtorShapeID, ProtoSlotOff: ct.ProtoSlotOffset,
			Proto: ct.ExpectedProto, Cell: cell, Delegated: ct.Delegated,
			InitBC: ct.InitBC, InitHolder: ct.InitHolder, InitSlotOff: ct.InitSlotOffset, Init: ct.ExpectedInit,
			InitShapeID: ct.InitShapeID, FnProto: ct.FnProto, ApplySlotOff: ct.ApplySlotOffset, Apply: ct.ExpectedApply,
		},
		Atoms: append([]uint32(nil), tm.LiveAtoms...),
	}

	for _, f := range tm.Fields {
		var k opt.CtorFieldKind

		switch f.SrcKind {
		case baseline.CtorFieldArg:
			k = opt.FieldArg
		case baseline.CtorFieldConst:
			k = opt.FieldConst
		case baseline.CtorFieldArgOrConst:
			k = opt.FieldArgOrConst
		default:
			return nil
		}

		t.Fields = append(t.Fields, opt.CtorField{Kind: k, Arg: f.ArgIdx, Const: f.ConstVal})
	}

	return t
}

// ctorTemplates is the constructor template pass of a function (depth 0)
// or an inlined callee, of feedback fb.
func (p *o2Prepared) ctorTemplates(f *mir.Func, fb *opt.Feedback, in *o2Input, depth int) error {
	if fb == nil || len(fb.Ctors) == 0 || in.mode != opt.GuardDeopt || o2EscapeOff {
		return nil
	}

	var n int

	err := opt.CtorTemplates(f, opt.CtorOptions{
		Template: func(v *mir.Value) *opt.CtorTemplate {
			idx, ok := f.CallInst[v]
			if !ok || depth == 0 && in.slowPCs[v.PC] {
				return nil
			}

			t := fb.Ctors[idx]
			if t != nil {
				p.inlined = append(p.inlined, t.Guard.CtorBC)
				if t.Guard.Delegated {
					p.inlined = append(p.inlined, t.Guard.InitBC)
				}
			}

			return t
		},
		DeoptLimit: o2DeoptLimit, Rearm: max(in.rearm, 1), Sites: &n,
	})

	p.ctorSites += n
	if depth == 0 {
		p.topCtors += n
	}

	return err //nolint:wrapcheck // the pipeline names the pass
}

// escape is the O2 pipeline's escape analysis pass.
func (p *o2Prepared) escape(f *mir.Func, in *o2Input) error {
	if in.mode != opt.GuardDeopt || o2EscapeOff {
		return nil
	}

	return opt.EscapeAnalysis(f, opt.EscapeOptions{Stats: &p.esc}) //nolint:wrapcheck // the pipeline names the pass
}

// coversCtors reports whether p compiles every constructor target of
// Tier 1.5's feedback fb as an allocation.
func (p *o2Prepared) coversCtors(fb *baseline.SpecFeedback) bool {
	return fb == nil || p.topCtors >= len(fb.Ctors)
}

// o2TemplatesCtors reports whether every constructor target of fb has a
// template O2 can compile (o2Ctor's static conditions).
func o2TemplatesCtors(fb *baseline.SpecFeedback) bool {
	for _, ct := range fb.Ctors {
		tm := ct.Template
		if tm == nil || len(tm.LiveAtoms) != len(tm.Fields) || len(tm.Fields) == 0 ||
			len(tm.Fields) > opt.MaxObjFields || ct.CtorShapeID == 0 {
			return false
		}
	}

	return true
}
