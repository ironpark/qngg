package aot

import (
	"fmt"
	"math"
	"slices"
)

type ctrlLabel struct {
	isLoop bool
	target int
}

// funcEmitter lowers an analyzed funcPlan into WebAssembly instructions.
type funcEmitter struct {
	plan          *funcPlan
	fnIndex       map[string]uint32
	mathImportIdx map[string]uint32
	c             codeBuf

	// Parameter local mapping: argLocal[i] is the Wasm local index of JS param i
	// (for ParamFloat64Slice, argLocal[i] is ptr and argLocal[i]+1 is len).
	argLocal []uint32

	varBase   uint32
	stkBase   uint32
	tmpF0     uint32
	tmpF1     uint32
	savedHP   uint32
	tmpI0     uint32
	tmpI1     uint32
	pcLocal   uint32
	taPtr     map[int]uint32
	taLen     map[int]uint32
	tempTAPtr uint32
	tempTALen uint32

	labels []ctrlLabel
}

func emitFunction(
	plan *funcPlan,
	fnIndex map[string]uint32,
	mathImportIdx map[string]uint32,
) ([]wasmLocalDecl, []byte, error) {
	e := &funcEmitter{
		plan:          plan,
		fnIndex:       fnIndex,
		mathImportIdx: mathImportIdx,
		argLocal:      make([]uint32, len(plan.paramKinds)),
		taPtr:         make(map[int]uint32),
		taLen:         make(map[int]uint32),
	}

	decls := e.allocateLocals()

	if plan.allocsMem {
		e.c.globalGet(0)
		e.c.localSet(e.savedHP)
	}

	if plan.reducible {
		e.emitRange(0, len(plan.blocks)-1)
	} else {
		e.emitDispatcher()
	}

	e.emitEpilogue()
	e.c.f64Const(math.NaN())

	return decls, e.c.b, nil
}

func (e *funcEmitter) allocateLocals() []wasmLocalDecl {
	var next uint32

	for i, k := range e.plan.paramKinds {
		e.argLocal[i] = next
		if k == ParamFloat64Slice {
			next += 2
		} else {
			next++
		}
	}

	f64Start := next
	e.varBase = next
	next += uint32(e.plan.fn.VarCount)
	e.stkBase = next
	next += uint32(max(e.plan.fn.StackSize, 1))
	e.tmpF0 = next
	e.tmpF1 = next + 1
	next += 2
	f64LocalCount := next - f64Start

	i32Start := next
	e.tmpI0 = next
	e.tmpI1 = next + 1
	next += 2

	if e.plan.allocsMem {
		e.savedHP = next
		e.tempTAPtr = next + 1
		e.tempTALen = next + 2
		next += 3
	}

	if len(e.plan.varTA) > 0 {
		taVars := make([]int, 0, len(e.plan.varTA))
		for v := range e.plan.varTA {
			taVars = append(taVars, v)
		}

		slices.Sort(taVars)

		for _, v := range taVars {
			e.taPtr[v] = next
			e.taLen[v] = next + 1
			next += 2
		}
	}

	if !e.plan.reducible {
		e.pcLocal = next
		next++
	}

	i32LocalCount := next - i32Start

	var decls []wasmLocalDecl
	if f64LocalCount > 0 {
		decls = append(decls, wasmLocalDecl{count: f64LocalCount, typ: wasmF64})
	}

	if i32LocalCount > 0 {
		decls = append(decls, wasmLocalDecl{count: i32LocalCount, typ: wasmI32})
	}

	return decls
}

func (e *funcEmitter) emitEpilogue() {
	if e.plan.allocsMem {
		e.c.localGet(e.savedHP)
		e.c.globalSet(0)
	}
}

func (e *funcEmitter) pushLabel(isLoop bool, target int) {
	e.labels = append(e.labels, ctrlLabel{isLoop: isLoop, target: target})
}

func (e *funcEmitter) popLabel() {
	e.labels = e.labels[:len(e.labels)-1]
}

type cfgUnit struct {
	lo, hi int
	isLoop bool
}

func (e *funcEmitter) partitionUnits(lo, hi int) []cfgUnit {
	var units []cfgUnit

	i := lo
	for i <= hi {
		if end, ok := e.plan.loops[i]; ok && end <= hi {
			units = append(units, cfgUnit{lo: i, hi: end, isLoop: true})
			i = end + 1
		} else {
			units = append(units, cfgUnit{lo: i, hi: i, isLoop: false})
			i++
		}
	}

	return units
}

func (e *funcEmitter) emitRange(lo, hi int) {
	if lo > hi {
		return
	}

	e.emitUnits(e.partitionUnits(lo, hi))
}

func (e *funcEmitter) emitLoopBody(header, end int) {
	units := append([]cfgUnit{{lo: header, hi: header}}, e.partitionUnits(header+1, end)...)
	e.emitUnits(units)
}

func (e *funcEmitter) emitUnits(units []cfgUnit) {
	for u := len(units) - 1; u >= 1; u-- {
		e.c.block()
		e.pushLabel(false, units[u].lo)
	}

	for u, un := range units {
		if u > 0 {
			e.c.end()
			e.popLabel()
		}

		if un.isLoop {
			e.c.loop()
			e.pushLabel(true, un.lo)
			e.emitLoopBody(un.lo, un.hi)
			e.c.end()
			e.popLabel()
		} else {
			e.emitBlock(e.plan.blocks[un.lo], true)
		}
	}
}

func (e *funcEmitter) emitDispatcher() {
	n := len(e.plan.blocks)
	e.c.i32Const(0)
	e.c.localSet(e.pcLocal)

	e.c.loop()

	for range n {
		e.c.block()
	}

	e.c.localGet(e.pcLocal)
	e.c.op(wBrTable)
	e.c.u32(uint32(n))

	for i := range n {
		e.c.u32(uint32(i))
	}

	e.c.u32(uint32(n))

	for bi, bb := range e.plan.blocks {
		e.c.end()
		e.emitBlock(bb, false)
		e.c.br(uint32(n - 1 - bi))
	}

	e.c.end()
}

func (e *funcEmitter) emitBranchTo(target int, structured bool) {
	if !structured {
		e.c.i32Const(int32(target))
		e.c.localSet(e.pcLocal)

		return
	}

	for i := len(e.labels) - 1; i >= 0; i-- {
		if e.labels[i].target == target {
			e.c.br(uint32(len(e.labels) - 1 - i))

			return
		}
	}

	panic(fmt.Sprintf("structured branch target %d not found", target))
}

func (e *funcEmitter) emitCondBranchTo(target int, structured bool, fallTarget int) {
	if !structured {
		e.c.ifVoid()
		e.c.i32Const(int32(target))
		e.c.localSet(e.pcLocal)
		e.c.elseOp()
		e.c.i32Const(int32(fallTarget))
		e.c.localSet(e.pcLocal)
		e.c.end()

		return
	}

	for i := len(e.labels) - 1; i >= 0; i-- {
		if e.labels[i].target == target {
			e.c.brIf(uint32(len(e.labels) - 1 - i))

			return
		}
	}

	panic(fmt.Sprintf("structured cond branch target %d not found", target))
}

func (e *funcEmitter) stkLocal(depth int) uint32 {
	return e.stkBase + uint32(depth)
}

func (e *funcEmitter) taLocals(v symVal) (ptrLoc, lenLoc uint32) {
	if v.taIsArg {
		p := e.argLocal[v.taSlot]

		return p, p + 1
	}

	if v.taSlot >= 0 {
		return e.taPtr[v.taSlot], e.taLen[v.taSlot]
	}

	return e.tempTAPtr, e.tempTALen
}

func (e *funcEmitter) emitBlock(bb *basicBlock, structured bool) {
	stk := append([]symVal(nil), bb.entryStack...)
	hasTerm := false

	for _, inst := range bb.insts {
		var terminated bool

		stk, terminated = e.emitInst(bb, inst, stk, structured)
		if terminated {
			hasTerm = true
		}
	}

	if !structured && !hasTerm && bb.fallTarget >= 0 {
		e.c.i32Const(int32(bb.fallTarget))
		e.c.localSet(e.pcLocal)
	}
}

func (e *funcEmitter) emitInst(
	bb *basicBlock, inst Inst, stk []symVal, structured bool,
) ([]symVal, bool) {
	switch inst.Op {
	case op_nop, op_set_loc_uninitialized:
		return stk, false

	case op_push_minus1, op_push_0, op_push_1, op_push_2, op_push_3,
		op_push_4, op_push_5, op_push_6, op_push_7,
		op_push_i8, op_push_i16, op_push_i32,
		op_push_false, op_push_true, op_undefined,
		op_push_const, op_push_const8:
		return e.emitPushConst(inst, stk), false

	case op_drop, op_dup, op_dup1, op_dup2, op_swap, op_nip:
		return e.emitStackOp(inst.Op, stk), false

	case op_get_arg, op_get_arg0, op_get_arg1, op_get_arg2, op_get_arg3,
		op_put_arg, op_put_arg0, op_put_arg1, op_put_arg2, op_put_arg3,
		op_set_arg, op_set_arg0, op_set_arg1, op_set_arg2, op_set_arg3,
		op_get_loc, op_get_loc8, op_get_loc0, op_get_loc1, op_get_loc2, op_get_loc3, op_get_loc_check,
		op_get_loc0_loc1,
		op_put_loc, op_put_loc8, op_put_loc0, op_put_loc1, op_put_loc2, op_put_loc3,
		op_put_loc_check, op_put_loc_check_init,
		op_set_loc, op_set_loc8, op_set_loc0, op_set_loc1, op_set_loc2, op_set_loc3,
		op_inc_loc, op_dec_loc, op_add_loc:
		return e.emitVarOp(inst, stk), false

	case op_neg, op_plus, op_dec, op_inc, op_post_inc, op_post_dec, op_not, op_lnot,
		op_add, op_sub, op_mul, op_div, op_mod, op_pow,
		op_and, op_or, op_xor, op_shl, op_sar, op_shr,
		op_lt, op_lte, op_gt, op_gte, op_eq, op_neq, op_strict_eq, op_strict_neq:
		return e.emitArithOp(inst.Op, stk), false

	case op_get_var, op_get_var_undef, op_get_field, op_get_field2,
		op_get_var_ref, op_get_var_ref0, op_get_var_ref1, op_get_var_ref2, op_get_var_ref3, op_get_var_ref_check,
		op_get_length, op_call_constructor, op_get_array_el, op_put_array_el,
		op_call_method, op_tail_call_method,
		op_call, op_call0, op_call1, op_call2, op_call3, op_tail_call:
		return e.emitObjectAndCallOp(inst, stk)

	default:
		return e.emitControlOp(bb, inst.Op, stk, structured)
	}
}

func (e *funcEmitter) emitPushConst(inst Inst, stk []symVal) []symVal {
	var v float64

	switch inst.Op {
	case op_push_minus1:
		v = -1
	case op_push_0, op_push_1, op_push_2, op_push_3, op_push_4, op_push_5, op_push_6, op_push_7:
		v = float64(inst.Op - op_push_0)
	case op_push_i8, op_push_i16, op_push_i32:
		v = float64(inst.Imm)
	case op_push_false:
		v = 0
	case op_push_true:
		v = 1
	case op_undefined:
		v = math.NaN()
	case op_push_const, op_push_const8:
		switch cv := e.plan.fn.CPool[int(inst.Imm)].(type) {
		case int32:
			v = float64(cv)
		case float64:
			v = cv
		case bool:
			if cv {
				v = 1
			}
		}
	}

	e.c.f64Const(v)
	e.c.localSet(e.stkLocal(len(stk)))

	return append(stk, symVal{kind: vkNum})
}

func (e *funcEmitter) emitStackOp(op opcode, stk []symVal) []symVal {
	n := len(stk)

	switch op {
	case op_drop:
		return stk[:n-1]
	case op_dup:
		top := stk[n-1]
		if top.kind == vkNum {
			e.c.localGet(e.stkLocal(n - 1))
			e.c.localSet(e.stkLocal(n))
		}

		return append(stk, top)
	case op_dup1:
		a, b := stk[n-2], stk[n-1]
		if b.kind == vkNum {
			e.c.localGet(e.stkLocal(n - 1))
			e.c.localSet(e.stkLocal(n))
		}

		if a.kind == vkNum {
			e.c.localGet(e.stkLocal(n - 2))
			e.c.localSet(e.stkLocal(n - 1))
		}

		return append(stk[:n-2], a, a, b)
	case op_dup2:
		a, b := stk[n-2], stk[n-1]
		if a.kind == vkNum {
			e.c.localGet(e.stkLocal(n - 2))
			e.c.localSet(e.stkLocal(n))
		}

		if b.kind == vkNum {
			e.c.localGet(e.stkLocal(n - 1))
			e.c.localSet(e.stkLocal(n + 1))
		}

		return append(stk, a, b)
	case op_swap:
		if stk[n-2].kind == vkNum && stk[n-1].kind == vkNum {
			e.c.localGet(e.stkLocal(n - 2))
			e.c.localSet(e.tmpF0)
			e.c.localGet(e.stkLocal(n - 1))
			e.c.localSet(e.stkLocal(n - 2))
			e.c.localGet(e.tmpF0)
			e.c.localSet(e.stkLocal(n - 1))
		}

		stk[n-2], stk[n-1] = stk[n-1], stk[n-2]

		return stk
	case op_nip:
		if stk[n-1].kind == vkNum {
			e.c.localGet(e.stkLocal(n - 1))
			e.c.localSet(e.stkLocal(n - 2))
		}

		stk[n-2] = stk[n-1]

		return stk[:n-1]
	default:
		return stk
	}
}

func (e *funcEmitter) emitVarOp(inst Inst, stk []symVal) []symVal {
	switch inst.Op {
	case op_get_arg, op_get_arg0, op_get_arg1, op_get_arg2, op_get_arg3:
		idx := argIndex(inst)
		if idx < len(e.plan.paramKinds) && e.plan.paramKinds[idx] == ParamFloat64Slice {
			return append(stk, symVal{kind: vkTA, ta: taFloat64, taSlot: idx, taIsArg: true})
		}

		e.c.localGet(e.argLocal[idx])
		e.c.localSet(e.stkLocal(len(stk)))

		return append(stk, symVal{kind: vkNum})

	case op_put_arg, op_put_arg0, op_put_arg1, op_put_arg2, op_put_arg3:
		e.c.localGet(e.stkLocal(len(stk) - 1))
		e.c.localSet(e.argLocal[argIndex(inst)])

		return stk[:len(stk)-1]

	case op_set_arg, op_set_arg0, op_set_arg1, op_set_arg2, op_set_arg3:
		e.c.localGet(e.stkLocal(len(stk) - 1))
		e.c.localSet(e.argLocal[argIndex(inst)])

		return stk

	case op_get_loc, op_get_loc8, op_get_loc0, op_get_loc1, op_get_loc2, op_get_loc3, op_get_loc_check:
		return e.emitGetLoc(locIndex(inst), stk)

	case op_get_loc0_loc1:
		stk = e.emitGetLoc(0, stk)

		return e.emitGetLoc(1, stk)

	case op_put_loc, op_put_loc8, op_put_loc0, op_put_loc1, op_put_loc2, op_put_loc3,
		op_put_loc_check, op_put_loc_check_init:
		idx := locIndex(inst)
		top := stk[len(stk)-1]

		if top.kind == vkTA {
			srcPtr, srcLen := e.taLocals(top)
			e.c.localGet(srcPtr)
			e.c.localSet(e.taPtr[idx])
			e.c.localGet(srcLen)
			e.c.localSet(e.taLen[idx])
		} else {
			e.c.localGet(e.stkLocal(len(stk) - 1))
			e.c.localSet(e.varBase + uint32(idx))
		}

		return stk[:len(stk)-1]

	case op_set_loc, op_set_loc8, op_set_loc0, op_set_loc1, op_set_loc2, op_set_loc3:
		e.c.localGet(e.stkLocal(len(stk) - 1))
		e.c.localSet(e.varBase + uint32(locIndex(inst)))

		return stk

	case op_inc_loc, op_dec_loc:
		idx := uint32(inst.Imm)
		e.c.localGet(e.varBase + idx)
		e.c.f64Const(1)

		if inst.Op == op_inc_loc {
			e.c.op(wF64Add)
		} else {
			e.c.op(wF64Sub)
		}

		e.c.localSet(e.varBase + idx)

		return stk

	case op_add_loc:
		idx := uint32(inst.Imm)
		e.c.localGet(e.varBase + idx)
		e.c.localGet(e.stkLocal(len(stk) - 1))
		e.c.op(wF64Add)
		e.c.localSet(e.varBase + idx)

		return stk[:len(stk)-1]

	default:
		return stk
	}
}

func (e *funcEmitter) emitGetLoc(idx int, stk []symVal) []symVal {
	if ta, ok := e.plan.varTA[idx]; ok {
		return append(stk, symVal{kind: vkTA, ta: ta, taSlot: idx})
	}

	e.c.localGet(e.varBase + uint32(idx))
	e.c.localSet(e.stkLocal(len(stk)))

	return append(stk, symVal{kind: vkNum})
}

func (e *funcEmitter) emitArithOp(op opcode, stk []symVal) []symVal {
	n := len(stk)

	switch op {
	case op_plus:
		return stk
	case op_neg:
		e.c.localGet(e.stkLocal(n - 1))
		e.c.op(wF64Neg)
		e.c.localSet(e.stkLocal(n - 1))

		return stk
	case op_inc, op_dec:
		e.c.localGet(e.stkLocal(n - 1))
		e.c.f64Const(1)

		if op == op_inc {
			e.c.op(wF64Add)
		} else {
			e.c.op(wF64Sub)
		}

		e.c.localSet(e.stkLocal(n - 1))

		return stk
	case op_post_inc, op_post_dec:
		e.c.localGet(e.stkLocal(n - 1))
		e.c.f64Const(1)

		if op == op_post_inc {
			e.c.op(wF64Add)
		} else {
			e.c.op(wF64Sub)
		}

		e.c.localSet(e.stkLocal(n))

		return append(stk, symVal{kind: vkNum})
	case op_not:
		e.c.localGet(e.stkLocal(n - 1))
		e.emitToInt32()
		e.c.i32Const(-1)
		e.c.op(wI32Xor)
		e.c.op(wF64ConvertI32S)
		e.c.localSet(e.stkLocal(n - 1))

		return stk
	case op_lnot:
		e.c.localGet(e.stkLocal(n - 1))
		e.emitIsTruthy()
		e.c.op(wI32Eqz)
		e.c.op(wF64ConvertI32U)
		e.c.localSet(e.stkLocal(n - 1))

		return stk
	default:
		return e.emitBinaryOp(op, stk)
	}
}

func (e *funcEmitter) emitBinaryOp(op opcode, stk []symVal) []symVal {
	n := len(stk)
	lhs, rhs := e.stkLocal(n-2), e.stkLocal(n-1)

	switch op {
	case op_add, op_sub, op_mul, op_div:
		e.c.localGet(lhs)
		e.c.localGet(rhs)

		switch op {
		case op_add:
			e.c.op(wF64Add)
		case op_sub:
			e.c.op(wF64Sub)
		case op_mul:
			e.c.op(wF64Mul)
		case op_div:
			e.c.op(wF64Div)
		}
	case op_pow:
		e.c.localGet(lhs)
		e.c.localGet(rhs)
		e.c.call(e.mathImportIdx["pow"])
	case op_mod:
		e.c.localGet(lhs)
		e.c.localTee(e.tmpF0)
		e.c.localGet(rhs)
		e.c.localTee(e.tmpF1)
		e.c.op(wF64Div)
		e.c.op(wF64Trunc)
		e.c.localGet(e.tmpF1)
		e.c.op(wF64Mul)
		e.c.localSet(e.tmpF1)
		e.c.localGet(e.tmpF0)
		e.c.localGet(e.tmpF1)
		e.c.op(wF64Sub)
	case op_and, op_or, op_xor, op_shl, op_sar, op_shr:
		e.emitBitwiseOp(op, lhs, rhs)
	default:
		e.emitCompareOp(op, lhs, rhs)
	}

	e.c.localSet(lhs)

	return stk[:n-1]
}

func (e *funcEmitter) emitBitwiseOp(op opcode, lhs, rhs uint32) {
	e.c.localGet(lhs)
	e.emitToInt32()
	e.c.localGet(rhs)
	e.emitToInt32()

	switch op {
	case op_and:
		e.c.op(wI32And)
		e.c.op(wF64ConvertI32S)
	case op_or:
		e.c.op(wI32Or)
		e.c.op(wF64ConvertI32S)
	case op_xor:
		e.c.op(wI32Xor)
		e.c.op(wF64ConvertI32S)
	case op_shl:
		e.c.op(wI32Shl)
		e.c.op(wF64ConvertI32S)
	case op_sar:
		e.c.op(wI32ShrS)
		e.c.op(wF64ConvertI32S)
	case op_shr:
		e.c.op(wI32ShrU)
		e.c.op(wF64ConvertI32U)
	}
}

func (e *funcEmitter) emitCompareOp(op opcode, lhs, rhs uint32) {
	e.c.localGet(lhs)
	e.c.localGet(rhs)

	switch op {
	case op_lt:
		e.c.op(wF64Lt)
	case op_lte:
		e.c.op(wF64Le)
	case op_gt:
		e.c.op(wF64Gt)
	case op_gte:
		e.c.op(wF64Ge)
	case op_eq, op_strict_eq:
		e.c.op(wF64Eq)
	case op_neq, op_strict_neq:
		e.c.op(wF64Ne)
	}

	e.c.op(wF64ConvertI32U)
}

func (e *funcEmitter) emitObjectAndCallOp(inst Inst, stk []symVal) ([]symVal, bool) {
	switch inst.Op {
	case op_get_var, op_get_var_undef:
		return e.emitGetVar(inst.Atom, stk), false

	case op_get_var_ref, op_get_var_ref0, op_get_var_ref1, op_get_var_ref2, op_get_var_ref3, op_get_var_ref_check:
		cv := e.plan.fn.ClosureVars[varRefIndex(inst)]

		return e.emitGetVar(cv.Name, stk), false

	case op_get_field:
		e.c.f64Const(mathConstants[inst.Atom])
		e.c.localSet(e.stkLocal(len(stk) - 1))
		stk[len(stk)-1] = symVal{kind: vkNum}

		return stk, false

	case op_get_field2:
		return append(stk, symVal{kind: vkMathMethod, name: inst.Atom}), false

	case op_get_length:
		_, lenLoc := e.taLocals(stk[len(stk)-1])
		e.c.localGet(lenLoc)
		e.c.op(wF64ConvertI32U)
		e.c.localSet(e.stkLocal(len(stk) - 1))
		stk[len(stk)-1] = symVal{kind: vkNum}

		return stk, false

	case op_call_constructor:
		ctor := stk[len(stk)-3]
		e.emitAllocTypedArray(ctor.ta, e.stkLocal(len(stk)-1))

		return append(stk[:len(stk)-3], symVal{kind: vkTA, ta: ctor.ta, taSlot: -1}), false

	case op_get_array_el:
		ptrLoc, lenLoc := e.taLocals(stk[len(stk)-2])
		e.emitTALoad(stk[len(stk)-2].ta, ptrLoc, lenLoc, e.stkLocal(len(stk)-1))
		e.c.localSet(e.stkLocal(len(stk) - 2))

		return append(stk[:len(stk)-2], symVal{kind: vkNum}), false

	case op_put_array_el:
		ptrLoc, lenLoc := e.taLocals(stk[len(stk)-3])
		e.emitTAStore(stk[len(stk)-3].ta, ptrLoc, lenLoc, e.stkLocal(len(stk)-2), e.stkLocal(len(stk)-1))

		return stk[:len(stk)-3], false

	case op_call_method, op_tail_call_method:
		return e.emitMathCall(inst, stk)

	default:
		return e.emitDirectCall(inst, stk)
	}
}

func (e *funcEmitter) emitGetVar(atom string, stk []symVal) []symVal {
	switch atom {
	case "Math":
		return append(stk, symVal{kind: vkMathObj})
	case "Uint8Array":
		return append(stk, symVal{kind: vkTACtor, ta: taUint8})
	case "Int32Array":
		return append(stk, symVal{kind: vkTACtor, ta: taInt32})
	case "Float64Array":
		return append(stk, symVal{kind: vkTACtor, ta: taFloat64})
	case "Infinity":
		e.c.f64Const(math.Inf(1))
		e.c.localSet(e.stkLocal(len(stk)))

		return append(stk, symVal{kind: vkNum})
	case "NaN":
		e.c.f64Const(math.NaN())
		e.c.localSet(e.stkLocal(len(stk)))

		return append(stk, symVal{kind: vkNum})
	}

	if v, ok := e.plan.constGlobs[atom]; ok {
		e.c.f64Const(v)
		e.c.localSet(e.stkLocal(len(stk)))

		return append(stk, symVal{kind: vkNum})
	}

	return append(stk, symVal{kind: vkFuncRef, name: atom})
}

func (e *funcEmitter) emitMathCall(inst Inst, stk []symVal) ([]symVal, bool) {
	argc := int(inst.Imm)
	meth := stk[len(stk)-argc-1].name
	argBase := len(stk) - argc

	switch meth {
	case "imul":
		e.c.localGet(e.stkLocal(argBase))
		e.emitToInt32()
		e.c.localGet(e.stkLocal(argBase + 1))
		e.emitToInt32()
		e.c.op(wI32Mul)
		e.c.op(wF64ConvertI32S)
	case "clz32":
		e.c.localGet(e.stkLocal(argBase))
		e.emitToInt32()
		e.c.op(wI32Clz)
		e.c.op(wF64ConvertI32U)
	default:
		for i := range argc {
			e.c.localGet(e.stkLocal(argBase + i))
		}

		e.emitMathOpOrImport(meth)
	}

	if inst.Op == op_tail_call_method {
		e.c.localSet(e.tmpF0)
		e.emitEpilogue()
		e.c.localGet(e.tmpF0)
		e.c.op(wReturn)

		return nil, true
	}

	resSlot := len(stk) - argc - 2
	e.c.localSet(e.stkLocal(resSlot))

	return append(stk[:resSlot], symVal{kind: vkNum}), false
}

func (e *funcEmitter) emitMathOpOrImport(meth string) {
	switch meth {
	case "sqrt":
		e.c.op(wF64Sqrt)
	case "floor":
		e.c.op(wF64Floor)
	case "ceil":
		e.c.op(wF64Ceil)
	case "trunc":
		e.c.op(wF64Trunc)
	case "abs":
		e.c.op(wF64Abs)
	case "min":
		e.c.op(wF64Min)
	case "max":
		e.c.op(wF64Max)
	default:
		e.c.call(e.mathImportIdx[meth])
	}
}

func (e *funcEmitter) emitDirectCall(inst Inst, stk []symVal) ([]symVal, bool) {
	argc := callArgCount(inst)
	callee := stk[len(stk)-argc-1].name
	argBase := len(stk) - argc

	for i := range argc {
		arg := stk[argBase+i]
		if arg.kind == vkTA {
			ptrLoc, lenLoc := e.taLocals(arg)
			e.c.localGet(ptrLoc)
			e.c.localGet(lenLoc)
		} else {
			e.c.localGet(e.stkLocal(argBase + i))
		}
	}

	e.c.call(e.fnIndex[callee])

	if inst.Op == op_tail_call {
		e.c.localSet(e.tmpF0)
		e.emitEpilogue()
		e.c.localGet(e.tmpF0)
		e.c.op(wReturn)

		return nil, true
	}

	resSlot := len(stk) - argc - 1
	e.c.localSet(e.stkLocal(resSlot))

	return append(stk[:resSlot], symVal{kind: vkNum}), false
}

func (e *funcEmitter) emitControlOp(
	bb *basicBlock, op opcode, stk []symVal, structured bool,
) ([]symVal, bool) {
	switch op {
	case op_if_false, op_if_false8:
		e.c.localGet(e.stkLocal(len(stk) - 1))
		e.emitIsTruthy()
		e.c.op(wI32Eqz)
		e.emitCondBranchTo(bb.jumpTarget, structured, bb.fallTarget)

		return stk[:len(stk)-1], true

	case op_if_true, op_if_true8:
		e.c.localGet(e.stkLocal(len(stk) - 1))
		e.emitIsTruthy()
		e.emitCondBranchTo(bb.jumpTarget, structured, bb.fallTarget)

		return stk[:len(stk)-1], true

	case op_goto, op_goto8, op_goto16:
		e.emitBranchTo(bb.jumpTarget, structured)

		return stk, true

	case op_return:
		e.c.localGet(e.stkLocal(len(stk) - 1))
		e.c.localSet(e.tmpF0)
		e.emitEpilogue()
		e.c.localGet(e.tmpF0)
		e.c.op(wReturn)

		return nil, true

	case op_return_undef:
		e.emitEpilogue()
		e.c.f64Const(math.NaN())
		e.c.op(wReturn)

		return nil, true

	default:
		return stk, false
	}
}

func (e *funcEmitter) emitIsTruthy() {
	e.c.localTee(e.tmpF0)
	e.c.f64Const(0)
	e.c.op(wF64Ne)
	e.c.localGet(e.tmpF0)
	e.c.localGet(e.tmpF0)
	e.c.op(wF64Eq)
	e.c.op(wI32And)
}

func (e *funcEmitter) emitToInt32() {
	e.c.truncSatI64F64S()
	e.c.op(wI32WrapI64)
}

func (e *funcEmitter) emitAllocTypedArray(kind taKind, lenSlot uint32) {
	e.c.localGet(lenSlot)
	e.c.truncSatF64U()
	e.c.localTee(e.tempTALen)

	if shift := kind.elemShift(); shift > 0 {
		e.c.i32Const(shift)
		e.c.op(wI32Shl)
	}

	e.c.localSet(e.tmpI1)

	e.c.globalGet(0)
	e.c.localTee(e.tempTAPtr)

	e.c.localGet(e.tmpI1)
	e.c.op(wI32Add)
	e.c.i32Const(7)
	e.c.op(wI32Add)
	e.c.i32Const(-8)
	e.c.op(wI32And)
	e.c.localTee(e.tmpI0)

	e.c.op(wMemorySize)
	e.c.op(0x00)
	e.c.i32Const(16)
	e.c.op(wI32Shl)
	e.c.op(wI32GtU)
	e.c.ifVoid()
	e.c.localGet(e.tmpI0)
	e.c.i32Const(65535)
	e.c.op(wI32Add)
	e.c.i32Const(16)
	e.c.op(wI32ShrU)
	e.c.op(wMemorySize)
	e.c.op(0x00)
	e.c.op(wI32Sub)
	e.c.op(wMemoryGrow)
	e.c.op(0x00)
	e.c.op(wDrop)
	e.c.end()

	e.c.localGet(e.tmpI0)
	e.c.globalSet(0)

	e.c.localGet(e.tempTAPtr)
	e.c.i32Const(0)
	e.c.localGet(e.tmpI1)
	e.c.memoryFill()
}

func (e *funcEmitter) emitTALoad(kind taKind, ptrLoc, lenLoc, idxSlot uint32) {
	e.c.localGet(idxSlot)
	e.c.truncSatF64S()
	e.c.localTee(e.tmpI0)
	e.c.localGet(lenLoc)
	e.c.op(wI32LtU)
	e.c.ifF64()
	e.c.localGet(ptrLoc)
	e.c.localGet(e.tmpI0)

	if shift := kind.elemShift(); shift > 0 {
		e.c.i32Const(shift)
		e.c.op(wI32Shl)
	}

	e.c.op(wI32Add)

	switch kind {
	case taUint8:
		e.c.memLoad(wI32Load8U, 0, 0)
		e.c.op(wF64ConvertI32U)
	case taInt32:
		e.c.memLoad(wI32Load, 2, 0)
		e.c.op(wF64ConvertI32S)
	case taFloat64:
		e.c.memLoad(wF64Load, 3, 0)
	}

	e.c.elseOp()
	e.c.f64Const(math.NaN())
	e.c.end()
}

func (e *funcEmitter) emitTAStore(kind taKind, ptrLoc, lenLoc, idxSlot, valSlot uint32) {
	e.c.localGet(idxSlot)
	e.c.truncSatF64S()
	e.c.localTee(e.tmpI0)
	e.c.localGet(lenLoc)
	e.c.op(wI32LtU)
	e.c.ifVoid()
	e.c.localGet(ptrLoc)
	e.c.localGet(e.tmpI0)

	if shift := kind.elemShift(); shift > 0 {
		e.c.i32Const(shift)
		e.c.op(wI32Shl)
	}

	e.c.op(wI32Add)
	e.c.localGet(valSlot)

	switch kind {
	case taUint8:
		e.emitToInt32()
		e.c.memStore(wI32Store8, 0, 0)
	case taInt32:
		e.emitToInt32()
		e.c.memStore(wI32Store, 2, 0)
	case taFloat64:
		e.c.memStore(wF64Store, 3, 0)
	}

	e.c.end()
}
