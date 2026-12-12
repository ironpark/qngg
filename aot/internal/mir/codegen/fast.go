package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Inline fast paths (M2c). The ops below try the cases baseline's Tier 1
// handles inline (int32 and float64 arithmetic and comparisons, shape ICs,
// dense arrays and typed arrays) before their runtime helper, with
// baseline's semantics and feedback recording, and skip the checks the
// operands' types (opt.InferTypes) rule out. Each lowering keeps the op
// table's ownership contract on every path: a fast path only ever sees
// values it need not release (numbers, booleans, null, undefined) or
// operands the op borrows; the slow path is the generic helper call, which
// prep and post reconcile with the table as before.

// fastLocals are the scratch locals of the fast paths.
type fastLocals struct {
	i0, i1, i2, i3 uint32 // i32
	f0, f1         uint32 // f64
	l0             uint32 // i64
	cond           uint32 // i32: a comparison fused into the ToBool that follows it
	// fused marks the ToBool ops whose operand's lowering left the truth
	// value in cond, and frame Dups deferred until a slow call.
	fused map[*mir.Value]bool
	// lits maps each fused object literal's NewObject to its fields'
	// DefineFields by slot (scanFastNeeds).
	lits map[*mir.Value][]*mir.Value
	// helpers are the module helpers used, added to the module only when
	// the function compiles (Compile changes the module only on success).
	helpers []wasmmod.HelperID
}

func (g *gen) layoutFast() {
	i32 := wasmenc.TypeI32
	g.fx.i0, g.fx.i1, g.fx.i2, g.fx.i3 = g.allocLocal(i32), g.allocLocal(i32), g.allocLocal(i32), g.allocLocal(i32)
	g.fx.f0, g.fx.f1 = g.allocLocal(wasmenc.TypeF64), g.allocLocal(wasmenc.TypeF64)
	g.fx.l0 = g.allocLocal(wasmenc.TypeI64)
	g.fx.cond = g.allocLocal(i32)
	g.fx.fused = map[*mir.Value]bool{}
}

// useHelper records a module helper for Compile to add.
func (g *gen) useHelper(h wasmmod.HelperID) {
	g.needMemory = true
	g.fx.helpers = append(g.fx.helpers, h)
}

// fast lowers b.Insts[i] with its inline fast paths and reports whether
// it did; the generic lowering handles the op otherwise.
func (g *gen) fast(b *mir.Block, i int, v *mir.Value) bool {
	switch v.Op {
	case mir.OpBinary:
		return g.fastBinary(b, i, v)
	case mir.OpCompare, mir.OpStrictEq:
		g.fastCompare(b, i, v)
	case mir.OpUnary:
		return g.fastUnary(v)
	case mir.OpPostIncDec:
		g.fastPostIncDec(v)
	case mir.OpToBool:
		g.fastToBool(v)
	case mir.OpLNot:
		g.truth(v.Args[0])
		g.op(wasmenc.OpI32Eqz)
		g.boolToJS()
		g.set(v)
	case mir.OpTypeTest:
		return g.fastTypeTest(b, i, v)
	case mir.OpGetElem:
		return g.fastGetElem(v)
	case mir.OpPutElem:
		return g.fastPutElem(v)
	case mir.OpGetField, mir.OpGetLength:
		return g.fastGetField(v)
	case mir.OpPutField:
		return g.fastPutField(v)
	case mir.OpGetGlobal, mir.OpGetGlobalUndef:
		return g.fastGetGlobal(v)
	case mir.OpPutGlobal:
		return g.fastPutGlobal(v)
	case mir.OpInstanceof:
		return g.fastInstanceof(v)
	case mir.OpNewObject:
		return g.fastNewObject(v)
	case mir.OpDefineField:
		return g.fastDefineField(v)
	default:
		return false
	}

	return true
}

// Labeled constructs: blk and iff open a block or an if, pushed on the
// context so the depths of exception branches stay right inside them, and
// return its label; br and brIf branch to a label.
func (g *gen) blk(t byte) int {
	g.c.Block(t)
	g.push(frameOther, -1)

	return len(g.ctx) - 1
}

func (g *gen) loop() int {
	g.c.Loop(wasmenc.TypeVoid)
	g.push(frameOther, -1)

	return len(g.ctx) - 1
}

func (g *gen) iff(t byte) int {
	g.c.If(t)
	g.push(frameOther, -1)

	return len(g.ctx) - 1
}

func (g *gen) br(l int)   { g.c.Br(uint32(len(g.ctx) - 1 - l)) }
func (g *gen) brIf(l int) { g.c.BrIf(uint32(len(g.ctx) - 1 - l)) }

// elseArm switches the innermost if to its else arm.
func (g *gen) elseArm() { g.c.Else() }

// Type facts of operands (opt.InferTypes).

func isInt(v *mir.Value) bool { return v.Rep == mir.RepTagged && v.Type&^mir.TInt32 == 0 }
func isNum(v *mir.Value) bool { return v.Rep == mir.RepTagged && v.Type&^mir.TNumber == 0 }

// Tag tests, each pushing an i32.

// isIntTag: v has JS_TAG_INT.
func (g *gen) isIntTag(v *mir.Value) {
	g.get(v)
	g.c.U64Const(1 << 32)
	g.op(wasmenc.OpI64LtU)
}

// bothIntTag: a and b have JS_TAG_INT.
func (g *gen) bothIntTag(a, b *mir.Value) {
	switch {
	case isInt(a):
		g.isIntTag(b)
	case isInt(b):
		g.isIntTag(a)
	default:
		g.get(a)
		g.get(b)
		g.op(wasmenc.OpI64Or)
		g.c.U64Const(1 << 32)
		g.op(wasmenc.OpI64LtU)
	}
}

// isFloatTag: v is a NaN-boxed float64.
func (g *gen) isFloatTag(v *mir.Value) {
	g.get(v)
	g.c.U64Const(rtabi.Float64AddShift)
	g.op(wasmenc.OpI64Add)
	g.c.U64Const(rtabi.Float64Threshold)
	g.op(wasmenc.OpI64GeU)
}

// isNumTag: v is an int32 or a float64.
func (g *gen) isNumTag(v *mir.Value) {
	g.isIntTag(v)
	g.isFloatTag(v)
	g.op(wasmenc.OpI32Or)
}

// Number conversions.

// int32Of pushes the int32 payload of v (an int32).
func (g *gen) int32Of(v *mir.Value) {
	g.get(v)
	g.op(wasmenc.OpI32WrapI64)
}

// floatBits pushes the f64 of v (a float64).
func (g *gen) floatBits(v *mir.Value) {
	g.get(v)
	g.c.U64Const(rtabi.Float64TagAddend << 32)
	g.op(wasmenc.OpI64Add, wasmenc.OpF64ReinterpretI64)
}

// f64Of pushes the f64 of v, a number (int32 or float64).
func (g *gen) f64Of(v *mir.Value) {
	switch {
	case isInt(v):
		g.int32Of(v)
		g.op(wasmenc.OpF64ConvertI32S)
	case v.Type&^mir.TDouble == 0:
		g.floatBits(v)
	default:
		g.isIntTag(v)
		g.c.If(wasmenc.TypeF64)
		g.int32Of(v)
		g.op(wasmenc.OpF64ConvertI32S)
		g.c.Else()
		g.floatBits(v)
		g.c.End()
	}
}

// f64OrSlow sets dst to the f64 of v, branching to label slow when v is
// not a number (baseline's emitUnboxNumberToF64OrSlow).
func (g *gen) f64OrSlow(v *mir.Value, dst uint32, slow int) {
	if isNum(v) {
		g.f64Of(v)
		g.c.LocalSet(dst)

		return
	}

	g.isFloatTag(v)
	g.iff(wasmenc.TypeF64)
	g.floatBits(v)
	g.elseArm()
	g.get(v)
	g.c.U64Const(1 << 32)
	g.op(wasmenc.OpI64GeU)
	g.brIf(slow)
	g.int32Of(v)
	g.op(wasmenc.OpF64ConvertI32S)
	g.end()
	g.c.LocalSet(dst)
}

// boxF64 pushes the float64 JSValue of f64 local src, NaN normalized
// (baseline's emitBoxF64ToJSValue).
func (g *gen) boxF64(src uint32) {
	c := g.c
	c.LocalGet(src)
	g.op(wasmenc.OpI64ReinterpretF64)
	c.U64Const(rtabi.Float64TagAddend << 32)
	g.op(wasmenc.OpI64Sub)
	c.U64Const(rtabi.JSNaN)
	c.LocalGet(src)
	c.LocalGet(src)
	g.op(wasmenc.OpF64Eq, wasmenc.OpSelect)
}

// boxNumberF64 pushes js_number(src): an int32 when src is an exact int32
// other than -0, else a float64 (baseline's emitBoxNumberF64).
func (g *gen) boxNumberF64(src uint32) {
	c := g.c
	c.LocalGet(src)
	c.FC(wasmenc.FCI32TruncSatF64S)
	c.LocalTee(g.fx.i0)
	g.op(wasmenc.OpF64ConvertI32S)
	c.LocalGet(src)
	g.op(wasmenc.OpF64Eq)
	c.LocalGet(src)
	g.op(wasmenc.OpI64ReinterpretF64)
	c.U64Const(0x8000000000000000)
	g.op(wasmenc.OpI64Ne, wasmenc.OpI32And)
	c.If(wasmenc.TypeI64)
	c.LocalGet(g.fx.i0)
	g.op(wasmenc.OpI64ExtendI32U)
	c.Else()
	g.boxF64(src)
	c.End()
}

// boxInt64 pushes the JSValue of the int64 in local src: an int32 when it
// fits, else a float64 (baseline's emitBoxInt64Result).
func (g *gen) boxInt64(src uint32) {
	c := g.c
	c.LocalGet(src)
	g.op(wasmenc.OpI32WrapI64)
	c.LocalTee(g.fx.i0)
	g.op(wasmenc.OpI64ExtendI32S)
	c.LocalGet(src)
	g.op(wasmenc.OpI64Eq)
	c.If(wasmenc.TypeI64)
	c.LocalGet(g.fx.i0)
	g.op(wasmenc.OpI64ExtendI32U)
	c.Else()
	c.LocalGet(src)
	g.op(wasmenc.OpF64ConvertI64S)
	c.LocalSet(g.fx.f0)
	g.boxF64(g.fx.f0)
	c.End()
}

// boxUint32 pushes the JSValue of the uint32 in local src.
func (g *gen) boxUint32(src uint32) {
	c := g.c
	c.LocalGet(src)
	c.I32Const(0)
	g.op(wasmenc.OpI32LtS)
	c.If(wasmenc.TypeI64)
	c.LocalGet(src)
	g.op(wasmenc.OpF64ConvertI32U)
	c.LocalSet(g.fx.f0)
	g.boxF64(g.fx.f0)
	c.Else()
	c.LocalGet(src)
	g.op(wasmenc.OpI64ExtendI32U)
	c.End()
}

// nextIsOnlyUse reports whether v's only use is w, an instruction after v
// in v's block with only Dup and Free between them, so a value v leaves in
// a scratch local is still there at w.
func nextIsOnlyUse(b *mir.Block, i int, v *mir.Value, op mir.Op) *mir.Value {
	if v.NumUses() != 1 {
		return nil
	}

	u := v.Uses()[0]
	if u.User == nil || u.User.Op != op || u.User.Block != b {
		return nil
	}

	for _, w := range b.Insts[i+1:] {
		if w == u.User {
			return w
		}

		if w.Op != mir.OpDup && w.Op != mir.OpFree {
			return nil
		}
	}

	return nil
}

// setCond finishes an op computing a JS boolean as an i32 on the stack:
// into cond when the ToBool reading it follows (fused), else boxed into
// the op's local.
func (g *gen) setCond(b *mir.Block, i int, v *mir.Value) {
	if w := nextIsOnlyUse(b, i, v, mir.OpToBool); w != nil {
		g.c.LocalSet(g.fx.cond)
		g.fx.fused[w] = true

		return
	}

	g.boolToJS()
	g.set(v)
}

// addHelpers adds the module helpers the fast paths used.
func (g *gen) addHelpers() {
	m := g.in.Module

	for _, h := range g.fx.helpers {
		switch h {
		case wasmmod.HelperTAGet:
			m.UseHelper(h, func() wasmmod.Func { return wasmmod.BuildTAGet(g.abi) })
		case wasmmod.HelperTAPut:
			m.UseHelper(h, func() wasmmod.Func { return wasmmod.BuildTAPut(g.abi) })
		case wasmmod.HelperArrAppend:
			m.UseHelper(h, func() wasmmod.Func { return wasmmod.BuildArrAppend(g.abi) })
		default:
			panic("mir/codegen: unknown fast-path helper")
		}
	}
}
