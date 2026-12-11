package baseline

import (
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Core WebAssembly binary value and block types.
const (
	tI32  = wasmenc.TypeI32
	tI64  = wasmenc.TypeI64
	tF32  = wasmenc.TypeF32
	tF64  = wasmenc.TypeF64
	tVoid = wasmenc.TypeVoid
)

// Core WebAssembly opcodes used by the baseline compiler.
const (
	opUnreachable  = wasmenc.OpUnreachable
	opBlock        = wasmenc.OpBlock
	opLoop         = wasmenc.OpLoop
	opIf           = wasmenc.OpIf
	opElse         = wasmenc.OpElse
	opEnd          = wasmenc.OpEnd
	opBr           = wasmenc.OpBr
	opBrIf         = wasmenc.OpBrIf
	opBrTable      = wasmenc.OpBrTable
	opReturn       = wasmenc.OpReturn
	opCall         = wasmenc.OpCall
	opCallIndirect = wasmenc.OpCallIndirect
	opDrop         = wasmenc.OpDrop
	opSelect       = wasmenc.OpSelect

	opI32Load    = wasmenc.OpI32Load
	opI64Load    = wasmenc.OpI64Load
	opF32Load    = wasmenc.OpF32Load
	opF64Load    = wasmenc.OpF64Load
	opI32Load8S  = wasmenc.OpI32Load8S
	opI32Load8U  = wasmenc.OpI32Load8U
	opI32Load16S = wasmenc.OpI32Load16S
	opI32Load16U = wasmenc.OpI32Load16U
	opI32Store   = wasmenc.OpI32Store
	opI64Store   = wasmenc.OpI64Store
	opF32Store   = wasmenc.OpF32Store
	opF64Store   = wasmenc.OpF64Store
	opI32Store8  = wasmenc.OpI32Store8
	opI32Store16 = wasmenc.OpI32Store16

	opI32Eqz = wasmenc.OpI32Eqz
	opI32Eq  = wasmenc.OpI32Eq
	opI32Ne  = wasmenc.OpI32Ne
	opI32LtS = wasmenc.OpI32LtS
	opI32LtU = wasmenc.OpI32LtU
	opI32GtS = wasmenc.OpI32GtS
	opI32GtU = wasmenc.OpI32GtU
	opI32LeS = wasmenc.OpI32LeS
	opI32LeU = wasmenc.OpI32LeU
	opI32GeS = wasmenc.OpI32GeS
	opI32GeU = wasmenc.OpI32GeU

	opI64Eqz = wasmenc.OpI64Eqz
	opI64Eq  = wasmenc.OpI64Eq
	opI64Ne  = wasmenc.OpI64Ne
	opI64LtS = wasmenc.OpI64LtS
	opI64LtU = wasmenc.OpI64LtU
	opI64GtS = wasmenc.OpI64GtS
	opI64GtU = wasmenc.OpI64GtU
	opI64LeS = wasmenc.OpI64LeS
	opI64LeU = wasmenc.OpI64LeU
	opI64GeS = wasmenc.OpI64GeS
	opI64GeU = wasmenc.OpI64GeU

	opF64Eq = wasmenc.OpF64Eq
	opF64Ne = wasmenc.OpF64Ne
	opF64Lt = wasmenc.OpF64Lt
	opF64Gt = wasmenc.OpF64Gt
	opF64Le = wasmenc.OpF64Le
	opF64Ge = wasmenc.OpF64Ge

	opI32Add  = wasmenc.OpI32Add
	opI32Sub  = wasmenc.OpI32Sub
	opI32Mul  = wasmenc.OpI32Mul
	opI32RemS = wasmenc.OpI32RemS
	opI32And  = wasmenc.OpI32And
	opI32Or   = wasmenc.OpI32Or
	opI32Xor  = wasmenc.OpI32Xor
	opI32Shl  = wasmenc.OpI32Shl
	opI32ShrS = wasmenc.OpI32ShrS
	opI32ShrU = wasmenc.OpI32ShrU

	opI64Add  = wasmenc.OpI64Add
	opI64Sub  = wasmenc.OpI64Sub
	opI64Mul  = wasmenc.OpI64Mul
	opI64And  = wasmenc.OpI64And
	opI64Or   = wasmenc.OpI64Or
	opI64Xor  = wasmenc.OpI64Xor
	opI64Shl  = wasmenc.OpI64Shl
	opI64ShrS = wasmenc.OpI64ShrS
	opI64ShrU = wasmenc.OpI64ShrU

	opF64Abs   = wasmenc.OpF64Abs
	opF64Neg   = wasmenc.OpF64Neg
	opF64Ceil  = wasmenc.OpF64Ceil
	opF64Floor = wasmenc.OpF64Floor
	opF64Trunc = wasmenc.OpF64Trunc
	opF64Sqrt  = wasmenc.OpF64Sqrt
	opF64Add   = wasmenc.OpF64Add
	opF64Sub   = wasmenc.OpF64Sub
	opF64Mul   = wasmenc.OpF64Mul
	opF64Div   = wasmenc.OpF64Div
	opF64Min   = wasmenc.OpF64Min
	opF64Max   = wasmenc.OpF64Max

	opI32WrapI64        = wasmenc.OpI32WrapI64
	opI64ExtendI32S     = wasmenc.OpI64ExtendI32S
	opI64ExtendI32U     = wasmenc.OpI64ExtendI32U
	opF32DemoteF64      = wasmenc.OpF32DemoteF64
	opF64ConvertI32S    = wasmenc.OpF64ConvertI32S
	opF64ConvertI32U    = wasmenc.OpF64ConvertI32U
	opF64ConvertI64S    = wasmenc.OpF64ConvertI64S
	opF64PromoteF32     = wasmenc.OpF64PromoteF32
	opI64ReinterpretF64 = wasmenc.OpI64ReinterpretF64
	opF64ReinterpretI64 = wasmenc.OpF64ReinterpretI64
)

// 0xfc-prefixed non-trapping float-to-int sub-opcodes.
const (
	fcI32TruncSatF64S = wasmenc.FCI32TruncSatF64S
	fcI32TruncSatF64U = wasmenc.FCI32TruncSatF64U
	fcI64TruncSatF64S = wasmenc.FCI64TruncSatF64S
)

// wasmModule is a module under assembly together with the deopt stress
// report of the functions compiled into it.
type wasmModule struct {
	wasmmod.Module

	stressReport *DeoptStressReport // deopt stress mode (Options.DeoptStress)
}
