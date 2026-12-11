package wasmmod

import (
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// The lightweight direct call ABI ("fast ABI") passes arguments as Wasm
// parameters and materializes the callee's JSStackFrame lazily through
// $lazy_frame_enter.
const (
	// fastABIStackStep is the minimum __stack_pointer reservation (bytes,
	// 16-byte aligned) held by a non-leaf fast-ABI function. It enforces
	// QuickJS's rt->stack_limit recursion guard while pre-reserving space for
	// lazy JSStackFrame materialization without a second SP adjustment.
	fastABIStackStep uint32 = 96

	// fastABILeafFrameBytes is the minimum 16-byte aligned __stack_pointer
	// allocation used when a leaf fast-ABI function lazily materializes a
	// JSStackFrame on a cold throwing/slow path.
	fastABILeafFrameBytes uint32 = 64
)

// FastABIStackStepSize is the __stack_pointer reservation of a non-leaf
// fast-ABI function.
func FastABIStackStepSize(abi *rtabi.ABI) uint32 {
	return max((abi.SizeofStackFrame+15)&^15, fastABIStackStep)
}

// FastABILeafFrameSize is the __stack_pointer reservation $lazy_frame_enter
// makes for a leaf fast-ABI function.
func FastABILeafFrameSize(abi *rtabi.ABI) uint32 {
	return max((abi.SizeofStackFrame+15)&^15, fastABILeafFrameBytes)
}

// PackedSFSource supplies the field emitters for EmitPackedStackFrame.
// Each non-nil Push* callback pushes an i64 (already zero-extended / masked to
// its field width) onto the Wasm stack.
type PackedSFSource struct {
	PushPrevFrame func() // u32 zero-extended to i64
	PushCurFunc   func() // u64 JSValue
	PushArgBuf    func() // u32 zero-extended to i64 (nil -> 0)
	PushCurPC     func() // u32 zero-extended to i64 (nil -> 0)
	PushArgCount  func() // u16 zero-extended to i64 (nil -> 0)
	PushStrict    func() // u8 (0 or MaskStackFrameIsStrict) zero-extended to i64 (nil -> 0)
}

// EmitPackedStackFrame writes every 8-byte word of JSStackFrame at baseLocal
// exactly once with zero overlapping stores and zero branches.
func EmitPackedStackFrame(c *Code, abi *rtabi.ABI, baseLocal uint32, src PackedSFSource) {
	type fieldSpec struct {
		off  uint32
		push func()
	}

	fields := []fieldSpec{
		{abi.OffStackFramePrevFrame, src.PushPrevFrame},
		{abi.OffStackFrameArgBuf, src.PushArgBuf},
		{abi.OffStackFrameCurPC, src.PushCurPC},
		{abi.OffStackFrameArgCount, src.PushArgCount},
		{abi.OffStackFrameIsStrictByte, src.PushStrict},
	}

	for off := uint32(0); off < abi.SizeofStackFrame; off += 8 {
		c.LocalGet(baseLocal)

		if off == abi.OffStackFrameCurFunc && src.PushCurFunc != nil {
			src.PushCurFunc()
			c.Mem(wasmenc.OpI64Store, 3, off)

			continue
		}

		pushed := false

		for _, f := range fields {
			if f.push == nil || f.off < off || f.off >= off+8 {
				continue
			}

			f.push()

			if shift := (f.off - off) * 8; shift != 0 {
				c.I64Const(int64(shift))
				c.Op(wasmenc.OpI64Shl)
			}

			if pushed {
				c.Op(wasmenc.OpI64Or)
			}

			pushed = true
		}

		if !pushed {
			c.I64Const(0)
		}

		c.Mem(wasmenc.OpI64Store, 3, off)
	}
}

// BuildLazyFrameEnter emits the shared per-module helper invoked once on
// the first slow path or JS call inside a fast-ABI function to lazily allocate
// (for leaf functions) and link a JSStackFrame into rt->current_stack_frame:
//
//	(rt i32, funcObj i64, bcBuf i32, pcOff i32, strict i32, preallocSF i32) -> (sf i32)
func BuildLazyFrameEnter(m *Module, abi *rtabi.ABI) Func {
	m.NeedMemory = true
	m.NeedSP = true

	const (
		pRT         uint32 = 0
		pFuncObj    uint32 = 1
		pBCBuf      uint32 = 2
		pPCOff      uint32 = 3
		pStrict     uint32 = 4
		pPreallocSF uint32 = 5

		lSF uint32 = 6
	)

	c := &Code{}
	leafBytes := FastABILeafFrameSize(abi)

	// If preallocSF == 0 (leaf fast-ABI), reserve leafBytes on __stack_pointer;
	// otherwise use the stack slot already reserved by the non-leaf prologue.
	c.LocalGet(pPreallocSF)
	c.If(wasmenc.TypeI32)
	c.LocalGet(pPreallocSF)
	c.Else()
	c.GlobalGet(0)
	c.I32Const(int32(leafBytes))
	c.Op(wasmenc.OpI32Sub)
	c.LocalTee(lSF)
	c.GlobalSet(0)
	c.LocalGet(lSF)
	c.End()
	c.LocalSet(lSF)

	if abi.HasPackedStackFrameLayout() {
		EmitPackedStackFrame(c, abi, lSF, PackedSFSource{
			PushPrevFrame: func() {
				c.LocalGet(pRT)
				c.Mem(wasmenc.OpI32Load, 2, abi.OffRTCurStackFrame)
				c.Op(wasmenc.OpI64ExtendI32U)
			},
			PushCurFunc: func() {
				c.LocalGet(pFuncObj)
			},
			PushCurPC: func() {
				// select(bcBuf + pcOff, 0, bcBuf)
				c.LocalGet(pBCBuf)
				c.LocalGet(pPCOff)
				c.Op(wasmenc.OpI32Add)
				c.I32Const(0)
				c.LocalGet(pBCBuf)
				c.Op(wasmenc.OpSelect)
				c.Op(wasmenc.OpI64ExtendI32U)
			},
			PushStrict: func() {
				// select(MaskStackFrameIsStrict, 0, strict)
				c.I64Const(int64(abi.MaskStackFrameIsStrict))
				c.I64Const(0)
				c.LocalGet(pStrict)
				c.Op(wasmenc.OpSelect)
			},
		})
	} else {
		var off uint32
		for ; off+8 <= abi.SizeofStackFrame; off += 8 {
			if off == abi.OffStackFrameCurFunc {
				continue
			}

			c.LocalGet(lSF)
			c.I64Const(0)
			c.Mem(wasmenc.OpI64Store, 3, off)
		}

		if off+4 <= abi.SizeofStackFrame {
			c.LocalGet(lSF)
			c.I32Const(0)
			c.Mem(wasmenc.OpI32Store, 2, off)
		}

		c.LocalGet(lSF)
		c.LocalGet(pRT)
		c.Mem(wasmenc.OpI32Load, 2, abi.OffRTCurStackFrame)
		c.Mem(wasmenc.OpI32Store, 2, abi.OffStackFramePrevFrame)

		c.LocalGet(lSF)
		c.LocalGet(pFuncObj)
		c.Mem(wasmenc.OpI64Store, 3, abi.OffStackFrameCurFunc)

		c.LocalGet(pBCBuf)
		c.If(wasmenc.TypeVoid)
		c.LocalGet(lSF)
		c.LocalGet(pBCBuf)
		c.LocalGet(pPCOff)
		c.Op(wasmenc.OpI32Add)
		c.Mem(wasmenc.OpI32Store, 2, abi.OffStackFrameCurPC)
		c.End()

		c.LocalGet(pStrict)
		c.If(wasmenc.TypeVoid)
		c.LocalGet(lSF)
		c.I32Const(int32(abi.MaskStackFrameIsStrict))
		c.Mem(wasmenc.OpI32Store8, 0, abi.OffStackFrameIsStrictByte)
		c.End()
	}

	// Link rt->current_stack_frame = sf
	c.LocalGet(pRT)
	c.LocalGet(lSF)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffRTCurStackFrame)

	c.LocalGet(lSF)

	return Func{
		Sig: rtabi.FuncSig{
			Params:  []rtabi.ValType{rtabi.I32, rtabi.I64, rtabi.I32, rtabi.I32, rtabi.I32, rtabi.I32},
			Results: []rtabi.ValType{rtabi.I32},
		},
		Locals: []byte{wasmenc.TypeI32},
		Body:   c,
	}
}
