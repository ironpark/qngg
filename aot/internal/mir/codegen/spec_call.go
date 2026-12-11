package codegen

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/rc"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Deopt exits of inlined callees (M4b, opt.Inline).
//
// A guard of an inlined body resumes at a chain of frame states: its own
// (the innermost callee's, ResumeAt), then through Outer each caller's at
// its call (ResumeAfter), the function's own frame last. The exit spills
// every frame into one buffer for qjs_rt_deopt_resume with
// QJS_DEOPT_F_INLINED (qjs_deopt_resume_inlined in
// internal/qjswasm/aot_rt_deopt.c), which resumes the innermost callee in
// the interpreter, then each caller after its call:
//
//   - a word per inlined frame, outermost first: its pc in the low 32
//     bits, its operand stack depth in the high 32;
//   - the slots of every frame, the function's own first: each frame's
//     arguments, variables and operand stack (a caller's stack holds its
//     call's function, this and arguments, from which the helper takes the
//     callee's), packed as one buffer like a single frame's exit (the slot
//     indexes of the borrowed list count from the first frame's first
//     slot).
//
// The pc and operand stack depth the shared exit passes are the
// function's own frame's.

// Site flags of an inlined exit (QJS_DEOPT_F_INLINED, depth in bits
// 16..23).
const (
	deoptFlagInlined    = 1 << 9
	deoptDepthShift     = 16
	maxDeoptInlineDepth = 8
)

// checkInlinedDeoptState checks a guard's state chain s (s.Outer != nil).
func checkInlinedDeoptState(s *mir.FrameState, what string) error {
	depth := 0

	for st := s; st != nil; st = st.Outer {
		inner := st.Outer != nil

		switch {
		case inner && st.Callee == nil:
			return fmt.Errorf("%w: %s: an inner frame without its callee", ErrUnsupported, what)
		case !inner && st.Callee != nil:
			return fmt.Errorf("%w: %s: the outermost frame is an inlined callee's", ErrUnsupported, what)
		case st != s && st.Mode != mir.ResumeAfter:
			return fmt.Errorf("%w: %s: a caller's frame resuming %v", ErrUnsupported, what, st.Mode)
		}

		for i := range st.NumSlots() {
			k := st.Slot(i).Kind
			if inner && (k == mir.SlotInVarRef || k == mir.SlotCatchOffset || k == mir.SlotRetPC) {
				return fmt.Errorf("%w: %s: a %v slot in an inlined frame chain", ErrUnsupported, what, k)
			}
		}

		if inner {
			depth++
		}
	}

	if depth > maxDeoptInlineDepth {
		return fmt.Errorf("%w: %s: %d inlined frames", ErrUnsupported, what, depth)
	}

	return nil
}

// deoptSpillInlined emits the exit of a guard in an inlined body (see the
// top of the file).
func (g *gen) deoptSpillInlined(b *mir.Block, d rc.DeoptExit) {
	c := g.c

	// The chain innermost first (d.Move's order), then the frames
	// outermost first (the buffer's).
	var chain []*mir.FrameState
	for st := d.State; st != nil; st = st.Outer {
		chain = append(chain, st)
	}

	moveBase := make([]int, len(chain))
	for j := 1; j < len(chain); j++ {
		moveBase[j] = moveBase[j-1] + chain[j-1].NumSlots()
	}

	frames := slices.Clone(chain)
	slices.Reverse(frames)

	depth := len(frames) - 1

	var (
		dupSlots  []int
		frees     []*mir.Value
		unwritten bool
		n         int
	)

	type slotRef struct {
		st  *mir.FrameState
		k   int // index in st's slots
		buf int // index in the buffer's slots
	}

	var spill []slotRef

	for fi, st := range frames {
		base := moveBase[len(chain)-1-fi]
		nf := len(st.Args) + len(st.Vars) + len(st.Stack)

		for k := range nf {
			sl := st.Slot(k)

			switch {
			case !spilled(sl):
				unwritten = true
			default:
				spill = append(spill, slotRef{st, k, n + k})

				if sl.V != nil && !d.Move[base+k] && g.mayRC(sl.V) {
					dupSlots = append(dupSlots, n+k)
				}
			}
		}

		// This and new_target: taken from the caller's call (or the
		// function's own call) by the helper.
		for k := nf; k < nf+2; k++ {
			if d.Move[base+k] && g.mayRC(st.Slot(k).V) {
				frees = append(frees, st.Slot(k).V)
			}
		}

		n += nf
	}

	for _, h := range d.Free {
		if g.mayRC(h) {
			frees = append(frees, h)
		}
	}

	vs := g.newVirtualSpill(d.State, frames)

	g.tempSP(depth + n + 1 + len(dupSlots) + len(frees) + vs.size())

	slotsOff := uint32(depth) * 8

	if unwritten {
		c.LocalGet(g.tmpPtr)
		c.I32Const(int32(slotsOff))
		g.op(wasmenc.OpI32Add)
		c.I32Const(0xff)
		c.I32Const(int32(n * 8))
		c.FC(wasmenc.FCMemoryFill)
		c.U32(0)
	}

	for fi, st := range frames[1:] {
		c.LocalGet(g.tmpPtr)
		c.U64Const(uint64(uint32(st.PC)) | uint64(len(st.Stack))<<32)
		g.mem(wasmenc.OpI64Store, 3, uint32(fi)*8)
	}

	for _, r := range spill {
		c.LocalGet(g.tmpPtr)
		g.slotValue(r.st.Slot(r.k))
		g.mem(wasmenc.OpI64Store, 3, slotsOff+uint32(r.buf)*8)
	}

	word := func(i int) uint32 { return slotsOff + uint32(n+i)*8 }

	c.LocalGet(g.tmpPtr)
	c.U64Const(uint64(len(dupSlots)) | uint64(len(frees))<<32)
	g.mem(wasmenc.OpI64Store, 3, word(0))

	for i, k := range dupSlots {
		c.LocalGet(g.tmpPtr)
		c.U64Const(uint64(k))
		g.mem(wasmenc.OpI64Store, 3, word(1+i))
	}

	for i, h := range frees {
		c.LocalGet(g.tmpPtr)
		g.get(h)
		g.mem(wasmenc.OpI64Store, 3, word(1+len(dupSlots)+i))
	}

	g.emitVirtualSpill(vs, word(1+len(dupSlots)+len(frees)))

	outer := frames[0]
	flags := int32(deoptFlagMIR|deoptFlagCaptured|deoptFlagPacked|deoptFlagInlined) | int32(depth)<<deoptDepthShift |
		vs.flag()

	if outer.CopyID != 0 {
		flags |= deoptFlagGosub
	}

	if g.dx.inHandler[b.ID] {
		flags |= deoptFlagCatchHandler
	}

	c.I32Const(outer.PC)
	c.LocalSet(g.dx.pc)
	c.I32Const(int32(len(outer.Stack)))
	c.LocalSet(g.dx.nstack)
	c.I32Const(flags)
	c.LocalSet(g.dx.flags)
	c.Br(g.mustDepth(frameDeopt, 0))
}

// Intrinsic calls (M4b, opt.Intrinsics).

// callSpecInst lowers OpCFuncNe and OpMathF64.
func (g *gen) callSpecInst(v *mir.Value) {
	c := g.c
	abi := g.abi
	a := v.Args

	switch v.Op {
	case mir.OpCFuncNe:
		// baseline's emitVerifyCFuncIdentity: the class, then the 8
		// bytes of u.cfunc.
		g.needMemory = true

		g.get(a[0])
		g.op(wasmenc.OpI32WrapI64)
		c.LocalTee(g.tmpPtr)
		g.mem(wasmenc.OpI32Load16U, 1, abi.OffObjClassID)
		c.I32Const(int32(abi.ClassBytecodeFunction - 1)) // JS_CLASS_C_FUNCTION
		g.op(wasmenc.OpI32Ne)
		c.LocalGet(g.tmpPtr)
		g.mem(wasmenc.OpI64Load, 2, abi.OffObjFuncBytecode+4)
		c.U64Const(uint64(v.Aux))
		g.op(wasmenc.OpI64Ne, wasmenc.OpI32Or)
		g.set(v)
	case mir.OpMathF64:
		for _, x := range a {
			g.get(x)
		}

		op := mir.MathOp(v.Aux)

		switch op.Kind() {
		case mir.MathSqrt:
			g.op(wasmenc.OpF64Sqrt)
		case mir.MathAbs:
			g.op(wasmenc.OpF64Abs)
		case mir.MathFloor:
			g.op(wasmenc.OpF64Floor)
		case mir.MathCeil:
			g.op(wasmenc.OpF64Ceil)
		case mir.MathTrunc:
			g.op(wasmenc.OpF64Trunc)
		case mir.MathMin:
			g.op(wasmenc.OpF64Min)
		case mir.MathMax:
			g.op(wasmenc.OpF64Max)
		case mir.MathCFunc:
			// The guarded C function, through the indirect function
			// table (baseline's emitCallCFuncF64).
			g.in.Module.NeedTable = true
			g.in.Module.NeedCFuncTypes = true

			typ := uint32(wasmmod.CFuncTypeFF)
			if len(a) == 2 {
				typ = wasmmod.CFuncTypeFFF
			}

			c.I32Const(int32(op.Table()))
			c.CallIndirect(typ, 0)
		}

		g.set(v)
	case mir.OpConstObj:
		c.U64Const(uint64(v.Aux))
		g.set(v)
		g.dupVal(v)
	default:
	}
}
