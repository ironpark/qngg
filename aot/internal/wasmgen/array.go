package wasmgen

import (
	"math"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// storeConv is how a number is converted to an element before a store.
type storeConv uint8

const (
	convFloat64 storeConv = iota + 1 // exact
	convFloat32                      // round to nearest (f32.demote_f64)
	convClamp                        // ToUint8Clamp
	convInt                          // ToInt32, then the store truncates to the width
)

// elemSpec is the memory access of one element kind: the load and its
// conversion to f64, and the store with its conversion from f64. The
// access alignment is Elem.Shift().
type elemSpec struct {
	load    byte
	loadCvt byte // conversion of the loaded value to f64; 0 for Float64
	store   byte
	conv    storeConv
}

var elemSpecs = [...]elemSpec{
	ir.ElemInt8:         {load: opI32Load8S, loadCvt: opF64ConvertI32S, store: opI32Store8, conv: convInt},
	ir.ElemUint8:        {load: opI32Load8U, loadCvt: opF64ConvertI32U, store: opI32Store8, conv: convInt},
	ir.ElemUint8Clamped: {load: opI32Load8U, loadCvt: opF64ConvertI32U, store: opI32Store8, conv: convClamp},
	ir.ElemInt16:        {load: opI32Load16S, loadCvt: opF64ConvertI32S, store: opI32Store16, conv: convInt},
	ir.ElemUint16:       {load: opI32Load16U, loadCvt: opF64ConvertI32U, store: opI32Store16, conv: convInt},
	ir.ElemInt32:        {load: opI32Load, loadCvt: opF64ConvertI32S, store: opI32Store, conv: convInt},
	ir.ElemUint32:       {load: opI32Load, loadCvt: opF64ConvertI32U, store: opI32Store, conv: convInt},
	ir.ElemFloat32:      {load: opF32Load, loadCvt: opF64PromoteF32, store: opF32Store, conv: convFloat32},
	ir.ElemFloat64:      {load: opF64Load, store: opF64Store, conv: convFloat64},
}

// newArray lowers OpNewArray: $alloc checks the length and returns the
// pointer; once it has returned, the length is a valid ToIndex result and
// i32.trunc_sat_f64_u(len) is exactly that element count (NaN → 0).
func (e *funcEmitter) newArray(v *ir.Value) {
	e.m.allocUsed = true
	n := v.Args[0]

	e.get(n)
	e.c.i32Const(int32(v.Type.Elem.Shift()))
	e.c.call(opCall, funcRef{kind: refAlloc})

	l := e.loc[v.ID]
	if l == noLocal {
		e.c.op(opDrop)

		return
	}

	e.c.localSet(l)
	e.get(n)
	e.c.fc(fcI32TruncSatF64U)
	e.c.localSet(l + 1)
}

// indexKind classifies an index operand.
type indexKind uint8

const (
	indexDynamic indexKind = iota // checked at run time; the index ends in scratchI0
	indexConst                    // an integer constant in [0, 2^32); only the bound is checked
	indexInvalid                  // a non-NaN constant that is never a valid index
	indexNaN                      // the constant NaN: every access bails
)

// index pushes the validity of i as an index of a (i32 0/1) and says how
// to push the index itself afterwards. i is valid iff u = u32(trunc_sat(i))
// converts back to i (an integer in [0, 2^32); -0 passes as 0) and u < len.
// For a constant invalid index it pushes nothing.
func (e *funcEmitter) index(a, i *ir.Value) indexKind {
	if i.Op == ir.OpConstNum {
		x := i.Num

		switch {
		case x != x:
			return indexNaN
		case x != math.Trunc(x) || !(x >= 0 && x < two32):
			return indexInvalid
		}

		e.c.i32Const(int32(uint32(x)))
		e.length(a)
		e.c.op(opI32LtU)

		return indexConst
	}

	x := e.loc[i.ID]
	e.c.localGet(x)
	e.c.fc(fcI32TruncSatF64U)
	e.c.localTee(e.scratchI0)
	e.c.op(opF64ConvertI32U)
	e.c.localGet(x)
	e.c.op(opF64Eq)
	e.c.localGet(e.scratchI0)
	e.length(a)
	e.c.op(opI32LtU, opI32And)

	return indexDynamic
}

// address pushes ptr + (index << shift) for an index already checked.
func (e *funcEmitter) address(a, i *ir.Value, kind indexKind) {
	e.ptr(a)

	if kind == indexConst {
		e.c.i32Const(int32(uint32(i.Num)))
	} else {
		e.c.localGet(e.scratchI0)
	}

	if s := a.Type.Elem.Shift(); s > 0 {
		e.c.i32Const(int32(s))
		e.c.op(opI32Shl)
	}

	e.c.op(opI32Add)
}

// load lowers OpArrayLoad, leaving the number on the stack.
func (e *funcEmitter) load(v *ir.Value) {
	a, i := v.Args[0], v.Args[1]

	switch kind := e.index(a, i); kind {
	case indexNaN:
		e.emitBail(int32(ir.BailOutOfBounds))
	case indexInvalid:
		e.outOfBounds(v, kind)
	default:
		e.validLoad(v, kind)
	}
}

// validLoad loads at an index that may be valid. The out-of-bounds arm
// comes first, as in mod: Cranelift allocates the registers of a loop with
// an epoch-interruption check better with the cold arm ahead.
func (e *funcEmitter) validLoad(v *ir.Value, kind indexKind) {
	a, i := v.Args[0], v.Args[1]

	spec := elemSpecs[a.Type.Elem]

	e.c.op(opI32Eqz)
	e.c.structured(opIf, tF64)
	e.outOfBounds(v, kind)
	e.c.op(opElse)
	e.address(a, i, kind)
	e.c.mem(spec.load, a.Type.Elem.Shift())

	if spec.loadCvt != 0 {
		e.c.op(spec.loadCvt)
	}

	e.c.end()
}

// outOfBounds handles a load at an invalid index: OOBBail bails, OOBNaN
// pushes NaN unless the (dynamic) index is NaN, which bails in either mode.
func (e *funcEmitter) outOfBounds(v *ir.Value, kind indexKind) {
	if v.OOB == ir.OOBBail {
		e.emitBail(int32(ir.BailOutOfBounds))

		return
	}

	if kind == indexDynamic {
		e.bailIfNaN(v.Args[1])
	}

	e.c.f64Const(math.NaN())
}

// bailIfNaN bails with BailOutOfBounds when the index i is NaN, which
// QuickJS-NG treats as the ordinary property key "NaN" (ir.OpArrayLoad).
// Only the invalid-index path needs it.
func (e *funcEmitter) bailIfNaN(i *ir.Value) {
	e.get(i)
	e.get(i)
	e.c.op(opF64Ne)
	e.c.structured(opIf, tVoid)
	e.emitBail(int32(ir.BailOutOfBounds))
	e.c.end()
}

// store lowers OpArrayStore: a NaN index bails, any other invalid index
// does nothing. For a dynamic index the invalid arm comes first (see
// validLoad).
func (e *funcEmitter) store(v *ir.Value) {
	a, i, x := v.Args[0], v.Args[1], v.Args[2]
	kind := e.index(a, i)

	switch kind {
	case indexNaN:
		e.emitBail(int32(ir.BailOutOfBounds))

		return
	case indexInvalid:
		return
	}

	spec := elemSpecs[a.Type.Elem]

	if kind == indexDynamic {
		e.c.op(opI32Eqz)
		e.c.structured(opIf, tVoid)
		e.bailIfNaN(i)
		e.c.op(opElse)
	} else {
		e.c.structured(opIf, tVoid)
	}

	e.address(a, i, kind)

	switch spec.conv {
	case convFloat64:
		e.get(x)
	case convFloat32:
		e.get(x)
		e.c.op(opF32DemoteF64)
	case convClamp:
		// NaN stays NaN through min/max and nearest, and saturates to 0;
		// f64.nearest rounds half to even, as ToUint8Clamp does.
		e.get(x)
		e.c.f64Const(255)
		e.c.op(opF64Min)
		e.c.f64Const(0)
		e.c.op(opF64Max, opF64Nearest)
		e.c.fc(fcI32TruncSatF64U)
	case convInt:
		e.toInt32(x)
	}

	e.c.mem(spec.store, a.Type.Elem.Shift())
	e.c.end()
}

// Parameters and locals of the $alloc helper.
const (
	allocLen   uint32 = 0 // f64: requested length
	allocShift uint32 = 1 // i32: log2 element size
	allocT     uint32 = 2 // f64: ToIndex(len) before the range check
	allocPtr   uint32 = 3 // i64: 8-aligned start
	allocEnd   uint32 = 4 // i64: 8-aligned end
	allocBytes uint32 = 5 // i64: byte size
)

// allocFunc builds $alloc(len f64, shift i32) -> ptr i32, implementing
// OpNewArray: ToIndex with BailRangeError, 64-bit size arithmetic, the
// 2 GiB ceiling and memory.grow failure (a Store.Limiter refusal included)
// with BailMemoryLimit, and only then the $heap commit and zero fill.
func allocFunc() moduleFunc {
	c := &code{}

	// t = NaN ? 0 : trunc(len)
	c.localGet(allocLen)
	c.op(opF64Trunc)
	c.f64Const(0)
	c.localGet(allocLen)
	c.localGet(allocLen)
	c.op(opF64Eq, opSelect)
	c.localTee(allocT)

	// !(t >= 0 && t <= MaxElems) → RangeError (±Inf included).
	c.f64Const(0)
	c.op(opF64Ge)
	c.localGet(allocT)
	c.i32Const(math.MaxInt32)
	c.localGet(allocShift)
	c.op(opI32ShrU, opF64ConvertI32U, opF64Le, opI32And, opI32Eqz)
	c.structured(opIf, tVoid)
	c.bail(int32(ir.BailRangeError))
	c.end()

	// bytes = u64(t) << shift; ptr = align8($heap); end = align8(ptr + bytes)
	c.localGet(allocT)
	c.fc(fcI64TruncSatF64U)
	c.localGet(allocShift)
	c.op(opI64ExtendI32U, opI64Shl)
	c.localSet(allocBytes)
	c.globalGet(globalHeap)
	c.op(opI64ExtendI32U)
	align8(c)
	c.localTee(allocPtr)
	c.localGet(allocBytes)
	c.op(opI64Add)
	align8(c)
	c.localTee(allocEnd)

	// end > 2 GiB → MemoryLimit.
	c.i64Const(MaxPages * PageBytes)
	c.op(opI64GtU)
	c.structured(opIf, tVoid)
	c.bail(int32(ir.BailMemoryLimit))
	c.end()

	// Grow when end passes the current memory; grow == -1 → MemoryLimit.
	c.localGet(allocEnd)
	c.op(opMemorySize, 0, opI64ExtendI32U)
	c.i64Const(16)
	c.op(opI64Shl, opI64GtU)
	c.structured(opIf, tVoid)
	c.localGet(allocEnd)
	c.i64Const(PageBytes - 1)
	c.op(opI64Add)
	c.i64Const(16)
	c.op(opI64ShrU, opI32WrapI64, opMemorySize, 0, opI32Sub, opMemoryGrow, 0)
	c.i32Const(-1)
	c.op(opI32Eq)
	c.structured(opIf, tVoid)
	c.bail(int32(ir.BailMemoryLimit))
	c.end()
	c.end()

	// Commit, then zero the array (the arena may hold stale data).
	c.localGet(allocEnd)
	c.op(opI32WrapI64)
	c.globalSet(globalHeap)
	c.localGet(allocPtr)
	c.op(opI32WrapI64)
	c.i32Const(0)
	c.localGet(allocBytes)
	c.op(opI32WrapI64)
	c.fc(fcMemoryFill)
	c.op(0) // memory index
	c.localGet(allocPtr)
	c.op(opI32WrapI64)

	return moduleFunc{
		sig:    FuncSig{Params: []ValType{F64, I32}, Results: []ValType{I32}},
		locals: []byte{tF64, tI64, tI64, tI64},
		body:   c,
	}
}

// align8 rounds the i64 on the stack up to a multiple of 8.
func align8(c *code) {
	c.i64Const(7)
	c.op(opI64Add)
	c.i64Const(-8)
	c.op(opI64And)
}
