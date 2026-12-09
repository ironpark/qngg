package wasmgen

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// SIMD128 (v128) auto-vectorization code generator for innermost TypedArray
// loops analyzed by ir.AnalyzeVectorLoops.
//
// Each vectorized loop is emitted immediately before its original scalar loop
// inside a `block $skip_simd ... end`:
//
//  1. Runtime prologue guards check integer IV bounds, non-negative/in-bounds
//     array ranges, exact int32/uint32 scalars (when needed), and non-aliasing
//     memory ranges (allowing exact ptr(dst) == ptr(src) at identical offsets
//     and element types). Any guard failure branches to $skip_simd with zero
//     state modified, falling through to the original scalar loop.
//  2. The SIMD loop processes floor((end - start) / lanes) vector iterations
//     using strictly 0-ULP bit-identical WebAssembly SIMD128 instructions.
//  3. After the SIMD loop, the updated IV and any exact integer reduction
//     accumulators are written back to their scalar phi locals, and control
//     falls through into the original scalar loop to handle the 0..lanes-1
//     tail elements and exit edge.

// vecLayout holds the per-plan local-slot assignments carved out of the
// function's shared SIMD local pool.
type vecLayout struct {
	ivVecSlot    uint32         // v128 local for vector IV (when IVAsValue)
	redSlots     []uint32       // v128 local per plan.Reductions[k]
	hoistScalars []*ir.Value    // loop-invariant scalars splatted in prologue
	hoistSlot    map[int]uint32 // scalar Value.ID -> v128 local
	bodySlot     map[int]uint32 // body Value.ID -> v128 local
	shiftScalars []*ir.Value    // dynamic shift counts converted via toInt32 in prologue
	shiftSlot    map[int]uint32 // shift RHS Value.ID -> i32 local
	numV128      uint32         // total v128 locals required by this plan
	numShiftI32  uint32         // total extra i32 shift locals required
}

// buildVecLayout computes the reusable v128 and i32 shift slots for plan.
// Slots are relative offsets (0-based); the emitter adds e.vecBase / e.vecShiftBase.
func buildVecLayout(f *ir.Func, plan *ir.VecPlan) *vecLayout {
	l := &vecLayout{
		hoistSlot: make(map[int]uint32),
		bodySlot:  make(map[int]uint32),
		shiftSlot: make(map[int]uint32),
	}

	b := f.Blocks[plan.Body]
	inLoop := func(v *ir.Value) bool {
		return v != nil && (v.Block.ID == plan.Header || v.Block.ID == plan.Body)
	}

	var nextV uint32

	if plan.IVAsValue {
		l.ivVecSlot = nextV
		nextV++
	}

	l.redSlots = make([]uint32, len(plan.Reductions))
	for i := range plan.Reductions {
		l.redSlots[i] = nextV
		nextV++
	}

	vecUsed := make(map[int]bool)

	recordVecArg := func(a *ir.Value) {
		if a == nil || a.Op == ir.OpConstNum || a == plan.IVPhi {
			return
		}

		if inLoop(a) {
			vecUsed[a.ID] = true

			return
		}

		if _, exists := l.hoistSlot[a.ID]; !exists {
			l.hoistSlot[a.ID] = nextV
			l.hoistScalars = append(l.hoistScalars, a)
			nextV++
		}
	}

	recordShiftArg := func(a *ir.Value) {
		if a == nil || a.Op == ir.OpConstNum || inLoop(a) {
			return
		}

		if _, exists := l.shiftSlot[a.ID]; !exists {
			l.shiftSlot[a.ID] = l.numShiftI32
			l.shiftScalars = append(l.shiftScalars, a)
			l.numShiftI32++
		}
	}

	for _, r := range plan.Reductions {
		recordVecArg(r.Operand)
	}

	for _, v := range b.Insts {
		if plan.SkipInst[v.ID] {
			continue
		}

		collectInstLayoutArgs(v, recordVecArg, recordShiftArg)
	}

	for _, v := range b.Insts {
		if !plan.SkipInst[v.ID] && vecUsed[v.ID] {
			l.bodySlot[v.ID] = nextV
			nextV++
		}
	}

	l.numV128 = nextV

	return l
}

func collectInstLayoutArgs(v *ir.Value, recordVec, recordShift func(*ir.Value)) {
	switch v.Op {
	case ir.OpArrayLoad:
	case ir.OpArrayStore:
		recordVec(v.Args[2])
	case ir.OpShl, ir.OpSar, ir.OpShr:
		recordVec(v.Args[0])
		recordShift(v.Args[1])
	default:
		for _, a := range v.Args {
			recordVec(a)
		}
	}
}

// planLocalsValid reports whether every scalar/array IR value referenced by
// plan has an assigned Wasm local (not pruned as dead by computeLiveness).
func (e *funcEmitter) planLocalsValid(plan *ir.VecPlan) bool {
	if e.loc[plan.IVPhi.ID] == noLocal {
		return false
	}

	if plan.Limit.Op == ir.OpArrayLen {
		if e.loc[plan.Limit.Args[0].ID] == noLocal {
			return false
		}
	} else if plan.Limit.Op != ir.OpConstNum && e.loc[plan.Limit.ID] == noLocal {
		return false
	}

	for _, hv := range plan.HeaderExprs {
		if hv.Op != ir.OpConstNum && hv.Op != ir.OpConstBool && e.loc[hv.ID] == noLocal {
			return false
		}
	}

	for _, ab := range plan.Arrays {
		if e.loc[ab.Array.ID] == noLocal {
			return false
		}
	}

	for _, r := range plan.Reductions {
		if e.loc[r.Phi.ID] == noLocal {
			return false
		}
	}

	for _, g := range plan.IntGuards {
		if g.Value.Op != ir.OpConstNum && e.loc[g.Value.ID] == noLocal {
			return false
		}
	}

	return true
}

func (e *funcEmitter) layoutScalarsValid(lay *vecLayout) bool {
	for _, sv := range lay.hoistScalars {
		if e.loc[sv.ID] == noLocal {
			return false
		}
	}

	for _, sv := range lay.shiftScalars {
		if e.loc[sv.ID] == noLocal {
			return false
		}
	}

	return true
}

// prepareVectorLocals filters candidate VecPlans for liveness and LocalBound
// budget, returning the number of extra i32 locals and v128 locals to declare.
func (e *funcEmitter) prepareVectorLocals(curLocals uint32, hasMod bool) (extraI32, extraV128 uint32) {
	if len(e.cfg.vecPlans) == 0 {
		return 0, 0
	}

	limit := min(uint32(LocalBound(e.f)), uint32(maxFuncLocals))
	if hasMod {
		if curLocals+3 > limit {
			e.cfg.vecPlans = nil

			return 0, 0
		}

		limit -= 3
	}

	headers := make([]int, 0, len(e.cfg.vecPlans))
	for h := range e.cfg.vecPlans {
		headers = append(headers, h)
	}

	slices.Sort(headers)

	e.vecLayouts = make(map[int]*vecLayout, len(headers))

	var maxShift, maxV uint32

	for _, h := range headers {
		plan := e.cfg.vecPlans[h]
		if e.cfg.loopHP[h] != noLocal || !e.planLocalsValid(plan) {
			delete(e.cfg.vecPlans, h)

			continue
		}

		lay := buildVecLayout(e.f, plan)
		if !e.layoutScalarsValid(lay) {
			delete(e.cfg.vecPlans, h)

			continue
		}

		candShift := max(maxShift, lay.numShiftI32)
		candV := max(maxV, lay.numV128)

		if curLocals+3+candShift+candV > limit {
			delete(e.cfg.vecPlans, h)

			continue
		}

		e.vecLayouts[h] = lay
		maxShift = candShift
		maxV = candV
	}

	if len(e.cfg.vecPlans) == 0 {
		e.vecLayouts = nil

		return 0, 0
	}

	return 3 + maxShift, maxV
}

// emitVectorLoop emits the guarded SIMD128 fast path for plan immediately
// before the scalar loop header. On guard failure or after completing all full
// vector iterations, control falls through to the scalar loop.
func (e *funcEmitter) emitVectorLoop(plan *ir.VecPlan) error {
	lay := e.vecLayouts[plan.Header]
	if lay == nil {
		return nil
	}

	c := e.c
	lanes := int32(plan.Kind.Lanes())
	ivLoc := e.loc[plan.IVPhi.ID]

	c.structured(opBlock, tVoid)

	// 1. Guard: start = ivPhi is an exact uint32 in [0, 2^31 - 1].
	c.localGet(ivLoc)
	c.fc(fcI32TruncSatF64U)
	c.localTee(e.vecStart)
	c.op(opF64ConvertI32U)
	c.localGet(ivLoc)
	c.op(opF64Ne)
	c.brIf(0)

	// When IV is used as a float64 data value, reject -0.0 so lane 0 keeps exact sign.
	if plan.IVAsValue && plan.Kind == ir.VecF64x2 {
		c.localGet(ivLoc)
		c.op(opI64ReinterpretF64)
		c.i64Const(0)
		c.op(opI64LtS)
		c.brIf(0)
	}

	// 2. Compute safe integer upper bound end_u into vecEnd, guard end_u <= 0x7FFFFFFF.
	if err := e.emitVecLimit(plan); err != nil {
		return err
	}

	c.localTee(e.vecEnd)
	c.i32Const(0)
	c.op(opI32LtS)
	c.brIf(0)

	// 3. Guard: end_u >= start_u && (end_u - start_u) >= lanes.
	c.localGet(e.vecEnd)
	c.localGet(e.vecStart)
	c.op(opI32LtU)
	c.brIf(0)

	c.localGet(e.vecEnd)
	c.localGet(e.vecStart)
	c.op(opI32Sub)
	c.i32Const(lanes)
	c.op(opI32LtU)
	c.brIf(0)

	// 4. vecEnd = start + ((end_u - start) & ~(lanes - 1))
	c.localGet(e.vecStart)
	c.localGet(e.vecEnd)
	c.localGet(e.vecStart)
	c.op(opI32Sub)
	c.i32Const(^(lanes - 1))
	c.op(opI32And, opI32Add)
	c.localSet(e.vecEnd)

	// 5. Bounds guards for every accessed array.
	for _, ab := range plan.Arrays {
		e.emitVecBoundsGuard(ab)
	}

	// 6. Exact int32 / uint32 runtime guards on loop-invariant scalars & reduction inits.
	for _, g := range plan.IntGuards {
		e.emitVecIntScalarGuard(g.Value, g.Unsigned)
	}

	for _, r := range plan.Reductions {
		if r.NeedIntGuard {
			e.emitVecIntScalarGuard(r.Phi, r.Unsigned)
		}
	}

	// 7. Runtime aliasing / memory overlap guards.
	arrayBounds := make(map[int]ir.VecArrayBound, len(plan.Arrays))
	for _, ab := range plan.Arrays {
		arrayBounds[ab.Array.ID] = ab
	}

	for _, chk := range plan.AliasChecks {
		e.emitVecAliasGuard(arrayBounds[chk.A.ID], arrayBounds[chk.B.ID], chk.AllowEqual)
	}

	// 8. Hoist loop-invariant scalar splats, shift counts, vI, and reduction accumulators.
	e.emitVecPrologueHoists(plan, lay)

	// 9. Vector loop: for (vecI = vecStart; vecI < vecEnd; vecI += lanes)
	c.localGet(e.vecStart)
	c.localSet(e.vecI)
	c.structured(opLoop, tVoid)

	if e.m.shared && !e.m.disableInterrupts {
		e.emitSharedInterruptCheck()
	}

	e.emitVecBody(plan, lay)

	if plan.IVAsValue {
		e.emitVecIVStep(plan.Kind, e.vecBase+lay.ivVecSlot)
	}

	c.localGet(e.vecI)
	c.i32Const(lanes)
	c.op(opI32Add)
	c.localTee(e.vecI)
	c.localGet(e.vecEnd)
	c.op(opI32LtU)
	c.brIf(0)
	c.end()

	// 10. Write back updated IV and reduction accumulators to scalar phi locals.
	c.localGet(e.vecEnd)
	c.op(opF64ConvertI32U)
	c.localSet(ivLoc)

	for i, r := range plan.Reductions {
		e.emitVecReductionEpilogue(r, e.vecBase+lay.redSlots[i])
	}

	c.end()

	return nil
}

// emitVecLimit pushes a safe uint32 upper bound end_u such that every i < end_u
// satisfies the loop's continuation condition (exact for integer limits; leaves
// fractional/inclusive remainder to the scalar tail).
func (e *funcEmitter) emitVecLimit(plan *ir.VecPlan) error {
	if plan.Limit.Op == ir.OpArrayLen {
		e.length(plan.Limit.Args[0])

		return nil
	}

	for _, hv := range plan.HeaderExprs {
		if err := e.inst(hv); err != nil {
			return err
		}
	}

	e.get(plan.Limit)
	e.c.fc(fcI32TruncSatF64U)

	return nil
}

// emitVecBoundsGuard branches to $skip_simd (depth 0) if any element access
// in [vecStart + MinOff, vecEnd + MaxOff) could fall outside [0, ab.Array.length).
func (e *funcEmitter) emitVecBoundsGuard(ab ir.VecArrayBound) {
	e.emitRangeBoundsGuard(ab.Array, e.vecStart, e.vecEnd, ab.MinOff, ab.MaxOff)
}

// emitRangeBoundsGuard branches to depth 0 if any element access in
// [startLoc + minOff, endLoc + maxOff) could fall outside [0, arr.length).
func (e *funcEmitter) emitRangeBoundsGuard(arr *ir.Value, startLoc, endLoc uint32, minOff, maxOff int32) {
	c := e.c

	if minOff < 0 {
		c.localGet(startLoc)
		c.i32Const(-minOff)
		c.op(opI32LtU)
		c.brIf(0)
	}

	switch {
	case maxOff == 0:
		c.localGet(endLoc)
		e.length(arr)
		c.op(opI32GtU)
		c.brIf(0)
	case maxOff > 0:
		e.length(arr)
		c.i32Const(maxOff)
		c.op(opI32LtU)
		c.brIf(0)

		c.localGet(endLoc)
		e.length(arr)
		c.i32Const(maxOff)
		c.op(opI32Sub, opI32GtU)
		c.brIf(0)
	default:
		c.localGet(endLoc)
		c.i32Const(-maxOff)
		c.op(opI32Sub)
		e.length(arr)
		c.op(opI32GtU)
		c.brIf(0)
	}
}

// emitVecIntScalarGuard branches to $skip_simd (depth 0) if v is not an exact
// int32 (or exact uint32 when unsigned is true).
func (e *funcEmitter) emitVecIntScalarGuard(v *ir.Value, unsigned bool) {
	c := e.c
	e.get(v)

	if unsigned {
		c.fc(fcI32TruncSatF64U)
		c.op(opF64ConvertI32U)
	} else {
		c.fc(fcI32TruncSatF64S)
		c.op(opF64ConvertI32S)
	}

	e.get(v)
	c.op(opF64Ne)
	c.brIf(0)
}

// emitVecByteAddr64 pushes u64(ptr(ab.Array)) + (u64(idxLocal + off) << shift)
// using unsigned 64-bit arithmetic to avoid any 32-bit wraparound.
func (e *funcEmitter) emitVecByteAddr64(ab ir.VecArrayBound, idxLocal uint32, off int32) {
	c := e.c
	e.ptr(ab.Array)
	c.op(opI64ExtendI32U)

	c.localGet(idxLocal)

	switch {
	case off > 0:
		c.i32Const(off)
		c.op(opI32Add)
	case off < 0:
		c.i32Const(-off)
		c.op(opI32Sub)
	}

	c.op(opI64ExtendI32U)

	if sh := ab.Array.Type.Elem.Shift(); sh > 0 {
		c.i64Const(int64(sh))
		c.op(opI64Shl)
	}

	c.op(opI64Add)
}

// emitVecAliasGuard branches to $skip_simd (depth 0) if array A (stored) and
// array B could have a loop-carried memory overlap.
func (e *funcEmitter) emitVecAliasGuard(a, b ir.VecArrayBound, allowEqual bool) {
	c := e.c

	e.emitVecByteAddr64(a, e.vecEnd, a.MaxOff)
	e.emitVecByteAddr64(b, e.vecStart, b.MinOff)
	c.op(opI64LeU)

	e.emitVecByteAddr64(b, e.vecEnd, b.MaxOff)
	e.emitVecByteAddr64(a, e.vecStart, a.MinOff)
	c.op(opI64LeU, opI32Or)

	if allowEqual {
		e.ptr(a.Array)
		e.ptr(b.Array)
		c.op(opI32Eq, opI32Or)
	}

	c.op(opI32Eqz)
	c.brIf(0)
}

func (e *funcEmitter) emitVecPrologueHoists(plan *ir.VecPlan, lay *vecLayout) {
	c := e.c
	isClamped := plan.Kind == ir.VecI8x16 && hasClampedStore(plan)

	if plan.IVAsValue {
		slot := e.vecBase + lay.ivVecSlot

		switch plan.Kind {
		case ir.VecF64x2:
			c.localGet(e.vecStart)
			c.op(opF64ConvertI32U)
			c.fd(fdF64x2Splat)
			c.v128ConstF64(0, 1)
			c.fd(fdF64x2Add)
		case ir.VecI32x4:
			c.localGet(e.vecStart)
			c.fd(fdI32x4Splat)
			c.v128ConstI32(0, 1, 2, 3)
			c.fd(fdI32x4Add)
		case ir.VecI16x8:
			c.localGet(e.vecStart)
			c.fd(fdI16x8Splat)
			c.v128ConstI16([8]int16{0, 1, 2, 3, 4, 5, 6, 7})
			c.fd(fdI16x8Add)
		case ir.VecI8x16:
			c.localGet(e.vecStart)
			c.fd(fdI8x16Splat)
			c.v128ConstI8([16]int8{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
			c.fd(fdI8x16Add)
		}

		c.localSet(slot)
	}

	for _, sv := range lay.hoistScalars {
		slot := e.vecBase + lay.hoistSlot[sv.ID]

		switch plan.Kind {
		case ir.VecF64x2:
			e.get(sv)
			c.fd(fdF64x2Splat)
		case ir.VecF32x4:
			e.get(sv)
			c.op(opF32DemoteF64)
			c.fd(fdF32x4Splat)
		case ir.VecI32x4:
			e.toInt32(sv)
			c.fd(fdI32x4Splat)
		case ir.VecI16x8:
			e.toInt32(sv)
			c.fd(fdI16x8Splat)
		case ir.VecI8x16:
			if isClamped {
				e.emitClampU8(sv)
			} else {
				e.toInt32(sv)
			}

			c.fd(fdI8x16Splat)
		}

		c.localSet(slot)
	}

	for _, sv := range lay.shiftScalars {
		e.toInt32(sv)
		c.localSet(e.vecShiftBase + lay.shiftSlot[sv.ID])
	}

	for i, r := range plan.Reductions {
		slot := e.vecBase + lay.redSlots[i]

		if r.Op == ir.VecRedAnd {
			c.v128ConstI32(-1, -1, -1, -1)
		} else {
			c.v128ConstI32(0, 0, 0, 0)
		}

		switch {
		case r.NeedIntGuard && r.Unsigned:
			e.get(r.Phi)
			c.fc(fcI32TruncSatF64U)
		case r.NeedIntGuard:
			e.get(r.Phi)
			c.fc(fcI32TruncSatF64S)
		default:
			e.toInt32(r.Phi)
		}

		c.fdLane(fdI32x4ReplaceLane, 0)
		c.localSet(slot)
	}
}

func (e *funcEmitter) emitClampU8(v *ir.Value) {
	c := e.c
	e.get(v)
	c.f64Const(255)
	c.op(opF64Min)
	c.f64Const(0)
	c.op(opF64Max, opF64Nearest)
	c.fc(fcI32TruncSatF64U)
}

func hasClampedStore(plan *ir.VecPlan) bool {
	for _, ab := range plan.Arrays {
		if ab.HasStore && ab.Array.Type.Elem == ir.ElemUint8Clamped {
			return true
		}
	}

	return false
}

func toUint8ClampConst(x float64) uint8 {
	if math.IsNaN(x) || x <= 0 {
		return 0
	}

	if x >= 255 {
		return 255
	}

	return uint8(math.RoundToEven(x))
}

func (e *funcEmitter) emitVecIVStep(kind ir.VecKind, ivVecLoc uint32) {
	c := e.c
	c.localGet(ivVecLoc)

	switch kind {
	case ir.VecF64x2:
		c.v128ConstF64(2, 2)
		c.fd(fdF64x2Add)
	case ir.VecI32x4:
		c.v128ConstI32(4, 4, 4, 4)
		c.fd(fdI32x4Add)
	case ir.VecI16x8:
		c.v128ConstI16([8]int16{8, 8, 8, 8, 8, 8, 8, 8})
		c.fd(fdI16x8Add)
	case ir.VecI8x16:
		c.v128ConstI8([16]int8{16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16})
		c.fd(fdI8x16Add)
	}

	c.localSet(ivVecLoc)
}

// emitVecAddr pushes ptr(acc.Array) + ((vecI + negOff) << shift) and returns
// the non-negative static byte offset to encode in memarg.
func (e *funcEmitter) emitVecAddr(acc ir.VecAccess) uint32 {
	c := e.c
	sh := acc.Array.Type.Elem.Shift()

	e.ptr(acc.Array)
	c.localGet(e.vecI)

	var memOff uint32

	if acc.Offset < 0 {
		c.i32Const(-acc.Offset)
		c.op(opI32Sub)
	} else if acc.Offset > 0 {
		memOff = uint32(acc.Offset) << sh
	}

	if sh > 0 {
		c.i32Const(int32(sh))
		c.op(opI32Shl)
	}

	c.op(opI32Add)

	return memOff
}

// emitVecOperand pushes a v128 value for operand a inside the SIMD loop body.
func (e *funcEmitter) emitVecOperand(plan *ir.VecPlan, lay *vecLayout, a *ir.Value, isClamped bool) {
	c := e.c

	if a == plan.IVPhi {
		c.localGet(e.vecBase + lay.ivVecSlot)

		return
	}

	if a.Op == ir.OpConstNum {
		e.emitVecConst(plan.Kind, a.Num, isClamped)

		return
	}

	if slot, ok := lay.hoistSlot[a.ID]; ok {
		c.localGet(e.vecBase + slot)

		return
	}

	c.localGet(e.vecBase + lay.bodySlot[a.ID])
}

func (e *funcEmitter) emitVecConst(kind ir.VecKind, num float64, isClamped bool) {
	c := e.c

	switch kind {
	case ir.VecF64x2:
		c.v128ConstF64(num, num)
	case ir.VecF32x4:
		f := float32(num)
		c.v128ConstF32(f, f, f, f)
	case ir.VecI32x4:
		x := ToInt32(num)
		c.v128ConstI32(x, x, x, x)
	case ir.VecI16x8:
		x := int16(ToInt32(num))
		c.v128ConstI16([8]int16{x, x, x, x, x, x, x, x})
	case ir.VecI8x16:
		var x int8
		if isClamped {
			x = int8(toUint8ClampConst(num))
		} else {
			x = int8(ToInt32(num))
		}

		c.v128ConstI8([16]int8{x, x, x, x, x, x, x, x, x, x, x, x, x, x, x, x})
	}
}

func (e *funcEmitter) emitVecBody(plan *ir.VecPlan, lay *vecLayout) {
	c := e.c
	b := e.f.Blocks[plan.Body]
	isClamped := plan.Kind == ir.VecI8x16 && hasClampedStore(plan)

	for _, v := range b.Insts {
		if plan.SkipInst[v.ID] {
			continue
		}

		switch v.Op {
		case ir.OpArrayLoad:
			slot, used := lay.bodySlot[v.ID]
			if !used {
				continue
			}

			e.emitVecLoad(plan.Kind, plan.AccessByID[v.ID])
			c.localSet(e.vecBase + slot)

		case ir.OpArrayStore:
			e.emitVecStore(plan, lay, plan.AccessByID[v.ID], v.Args[2], isClamped)

		default:
			slot, used := lay.bodySlot[v.ID]
			if !used {
				continue
			}

			e.emitVecOp(plan, lay, v, isClamped)
			c.localSet(e.vecBase + slot)
		}
	}

	for i, r := range plan.Reductions {
		accLoc := e.vecBase + lay.redSlots[i]
		c.localGet(accLoc)
		e.emitVecOperand(plan, lay, r.Operand, false)

		switch r.Op {
		case ir.VecRedAdd:
			c.fd(fdI32x4Add)
		case ir.VecRedSub:
			c.fd(fdI32x4Sub)
		case ir.VecRedAnd:
			c.fd(fdV128And)
		case ir.VecRedOr:
			c.fd(fdV128Or)
		case ir.VecRedXor:
			c.fd(fdV128Xor)
		}

		c.localSet(accLoc)
	}
}

func (e *funcEmitter) emitVecLoad(kind ir.VecKind, acc ir.VecAccess) {
	c := e.c
	elem := acc.Array.Type.Elem
	align := elem.Shift()
	memOff := e.emitVecAddr(acc)

	switch kind {
	case ir.VecF64x2:
		switch elem {
		case ir.ElemFloat64:
			c.fdMem(fdV128Load, align, memOff)
		case ir.ElemFloat32:
			c.fdMem(fdV128Load64Zero, align, memOff)
			c.fd(fdF64x2PromoteLowF32x4)
		case ir.ElemInt32:
			c.fdMem(fdV128Load64Zero, align, memOff)
			c.fd(fdF64x2ConvertLowI32x4S)
		case ir.ElemUint32:
			c.fdMem(fdV128Load64Zero, align, memOff)
			c.fd(fdF64x2ConvertLowI32x4U)
		}
	case ir.VecF32x4, ir.VecI16x8, ir.VecI8x16:
		c.fdMem(fdV128Load, align, memOff)
	case ir.VecI32x4:
		switch elem {
		case ir.ElemInt32, ir.ElemUint32:
			c.fdMem(fdV128Load, align, memOff)
		case ir.ElemInt16:
			c.fdMem(fdV128Load16x4S, align, memOff)
		case ir.ElemUint16:
			c.fdMem(fdV128Load16x4U, align, memOff)
		case ir.ElemInt8:
			c.fdMem(fdV128Load32Zero, align, memOff)
			c.fd(fdI16x8ExtendLowI8x16S)
			c.fd(fdI32x4ExtendLowI16x8S)
		case ir.ElemUint8, ir.ElemUint8Clamped:
			c.fdMem(fdV128Load32Zero, align, memOff)
			c.fd(fdI16x8ExtendLowI8x16U)
			c.fd(fdI32x4ExtendLowI16x8U)
		}
	}
}

func (e *funcEmitter) emitVecStore(plan *ir.VecPlan, lay *vecLayout, acc ir.VecAccess, val *ir.Value, isClamped bool) {
	c := e.c
	elem := acc.Array.Type.Elem
	align := elem.Shift()
	memOff := e.emitVecAddr(acc)
	e.emitVecOperand(plan, lay, val, isClamped)

	if plan.Kind == ir.VecF64x2 && elem == ir.ElemFloat32 {
		c.fd(fdF32x4DemoteF64x2Zero)
		c.fdMemLane(fdV128Store64Lane, align, memOff, 0)

		return
	}

	c.fdMem(fdV128Store, align, memOff)
}

// vecBinaryOpcode maps (VecKind, Op) to its 0xFD sub-opcode for uniform binary ops.
var vecBinaryOpcode = map[ir.Op][6]uint32{
	ir.OpAdd: {
		ir.VecF64x2: fdF64x2Add,
		ir.VecF32x4: fdF32x4Add,
		ir.VecI32x4: fdI32x4Add,
		ir.VecI16x8: fdI16x8Add,
		ir.VecI8x16: fdI8x16Add,
	},
	ir.OpSub: {
		ir.VecF64x2: fdF64x2Sub,
		ir.VecF32x4: fdF32x4Sub,
		ir.VecI32x4: fdI32x4Sub,
		ir.VecI16x8: fdI16x8Sub,
		ir.VecI8x16: fdI8x16Sub,
	},
	ir.OpMul: {ir.VecF64x2: fdF64x2Mul, ir.VecF32x4: fdF32x4Mul, ir.VecI32x4: fdI32x4Mul, ir.VecI16x8: fdI16x8Mul},
	ir.OpDiv: {ir.VecF64x2: fdF64x2Div, ir.VecF32x4: fdF32x4Div},
}

var vecNegOpcode = [6]uint32{
	ir.VecF64x2: fdF64x2Neg,
	ir.VecF32x4: fdF32x4Neg,
	ir.VecI32x4: fdI32x4Neg,
	ir.VecI16x8: fdI16x8Neg,
	ir.VecI8x16: fdI8x16Neg,
}

func (e *funcEmitter) emitVecOp(plan *ir.VecPlan, lay *vecLayout, v *ir.Value, isClamped bool) {
	c := e.c

	switch v.Op {
	case ir.OpAdd, ir.OpSub, ir.OpMul, ir.OpDiv:
		e.emitVecOperand(plan, lay, v.Args[0], isClamped)
		e.emitVecOperand(plan, lay, v.Args[1], isClamped)

		if plan.ClampedSat[v.ID] {
			if v.Op == ir.OpAdd {
				c.fd(fdI8x16AddSatU)
			} else {
				c.fd(fdI8x16SubSatU)
			}

			return
		}

		c.fd(vecBinaryOpcode[v.Op][plan.Kind])

	case ir.OpNeg:
		e.emitVecOperand(plan, lay, v.Args[0], isClamped)
		c.fd(vecNegOpcode[plan.Kind])

	case ir.OpAnd, ir.OpOr, ir.OpXor:
		e.emitVecOperand(plan, lay, v.Args[0], isClamped)
		e.emitVecOperand(plan, lay, v.Args[1], isClamped)

		switch v.Op {
		case ir.OpAnd:
			c.fd(fdV128And)
		case ir.OpOr:
			c.fd(fdV128Or)
		case ir.OpXor:
			c.fd(fdV128Xor)
		}

	case ir.OpBitNot:
		e.emitVecOperand(plan, lay, v.Args[0], isClamped)
		c.fd(fdV128Not)

	case ir.OpShl, ir.OpSar, ir.OpShr:
		e.emitVecOperand(plan, lay, v.Args[0], isClamped)

		if v.Args[1].Op == ir.OpConstNum {
			c.i32Const(ToInt32(v.Args[1].Num) & 31)
		} else {
			c.localGet(e.vecShiftBase + lay.shiftSlot[v.Args[1].ID])
		}

		e.emitVecShift(plan.Kind, v.Op)

	case ir.OpMath:
		e.emitVecMath(plan, lay, v, isClamped)
	}
}

func (e *funcEmitter) emitVecShift(kind ir.VecKind, op ir.Op) {
	table := [6][3]uint32{
		ir.VecI32x4: {fdI32x4Shl, fdI32x4ShrS, fdI32x4ShrU},
		ir.VecI16x8: {fdI16x8Shl, fdI16x8ShrS, fdI16x8ShrU},
		ir.VecI8x16: {fdI8x16Shl, fdI8x16ShrS, fdI8x16ShrU},
	}

	idx := 0

	switch op {
	case ir.OpSar:
		idx = 1
	case ir.OpShr:
		idx = 2
	}

	e.c.fd(table[kind][idx])
}

var vecUnaryMath = map[ir.MathFn][6]uint32{
	ir.MathAbs:   {ir.VecF64x2: fdF64x2Abs, ir.VecF32x4: fdF32x4Abs, ir.VecI32x4: fdI32x4Abs},
	ir.MathSqrt:  {ir.VecF64x2: fdF64x2Sqrt, ir.VecF32x4: fdF32x4Sqrt},
	ir.MathFloor: {ir.VecF64x2: fdF64x2Floor, ir.VecF32x4: fdF32x4Floor},
	ir.MathCeil:  {ir.VecF64x2: fdF64x2Ceil, ir.VecF32x4: fdF32x4Ceil},
	ir.MathTrunc: {ir.VecF64x2: fdF64x2Trunc, ir.VecF32x4: fdF32x4Trunc},
}

func (e *funcEmitter) emitVecMath(plan *ir.VecPlan, lay *vecLayout, v *ir.Value, isClamped bool) {
	c := e.c
	fn := ir.MathFn(v.Aux)

	if sub := vecUnaryMath[fn][plan.Kind]; sub != 0 {
		e.emitVecOperand(plan, lay, v.Args[0], isClamped)
		c.fd(sub)

		return
	}

	switch fn {
	case ir.MathFround:
		e.emitVecOperand(plan, lay, v.Args[0], isClamped)

		if plan.Kind == ir.VecF64x2 {
			c.fd(fdF32x4DemoteF64x2Zero)
			c.fd(fdF64x2PromoteLowF32x4)
		}

	case ir.MathMin, ir.MathMax:
		sub := fdF64x2Min
		if plan.Kind == ir.VecF32x4 {
			sub = fdF32x4Min
			if fn == ir.MathMax {
				sub = fdF32x4Max
			}
		} else if fn == ir.MathMax {
			sub = fdF64x2Max
		}

		e.emitVecOperand(plan, lay, v.Args[0], isClamped)

		for _, a := range v.Args[1:] {
			e.emitVecOperand(plan, lay, a, isClamped)
			c.fd(sub)
		}

	case ir.MathImul:
		e.emitVecOperand(plan, lay, v.Args[0], isClamped)
		e.emitVecOperand(plan, lay, v.Args[1], isClamped)

		if plan.Kind == ir.VecI16x8 {
			c.fd(fdI16x8Mul)
		} else {
			c.fd(fdI32x4Mul)
		}
	}
}

// emitVecReductionEpilogue horizontally reduces the 4 i32 lanes of accVecLoc
// into a single i32 and stores it as f64 into r.Phi's scalar local.
func (e *funcEmitter) emitVecReductionEpilogue(r ir.VecReduction, accVecLoc uint32) {
	c := e.c

	var combine byte

	switch r.Op {
	case ir.VecRedAdd, ir.VecRedSub:
		combine = opI32Add
	case ir.VecRedAnd:
		combine = opI32And
	case ir.VecRedOr:
		combine = opI32Or
	case ir.VecRedXor:
		combine = opI32Xor
	}

	c.localGet(accVecLoc)
	c.fdLane(fdI32x4ExtractLane, 0)
	c.localGet(accVecLoc)
	c.fdLane(fdI32x4ExtractLane, 1)
	c.op(combine)

	c.localGet(accVecLoc)
	c.fdLane(fdI32x4ExtractLane, 2)
	c.localGet(accVecLoc)
	c.fdLane(fdI32x4ExtractLane, 3)
	c.op(combine)

	c.op(combine)

	if r.Unsigned {
		c.op(opF64ConvertI32U)
	} else {
		c.op(opF64ConvertI32S)
	}

	c.localSet(e.loc[r.Phi.ID])
}
