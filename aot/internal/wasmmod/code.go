package wasmmod

import (
	"encoding/binary"
	"math"

	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

type callFixupKind uint8

const (
	fixupRT callFixupKind = iota
	fixupHelper
	fixupModuleFunc
	fixupExtraHelper
)

// callFixup records a deferred rtImport, internal helper, or intra-module
// function call index in a Code buffer.
type callFixup struct {
	at   int
	kind callFixupKind
	idx  uint32
}

// Code is a function body instruction stream under construction. Calls to
// runtime imports, internal helpers and other functions of the module are
// recorded as fixups and resolved to function indices by Module.Encode.
type Code struct {
	b      []byte
	fixups []callFixup
	// ctrl counts the structured control constructs (block, loop, if)
	// opened, for the per-function compile cost limit (see ssaCost).
	ctrl int
}

// NewCode reserves the estimated instruction bytes for a function.
func NewCode(size int) *Code { return &Code{b: make([]byte, 0, size)} }

// Op appends raw instruction bytes.
func (c *Code) Op(o ...byte) { c.b = append(c.b, o...) }

// Len returns the number of bytes emitted so far.
func (c *Code) Len() int { return len(c.b) }

// Bytes returns the bytes emitted so far, call indices unresolved (for
// comparing code sequences).
func (c *Code) Bytes() []byte { return c.b }

// CtrlCount returns the number of structured control constructs (block, loop,
// if) opened so far.
func (c *Code) CtrlCount() int { return c.ctrl }

// U32 appends v as an unsigned LEB128 immediate.
func (c *Code) U32(v uint32) { c.b = wasmenc.AppendULEB(c.b, uint64(v)) }

// FC appends a 0xfc-prefixed instruction with sub-opcode sub.
func (c *Code) FC(sub uint32) {
	c.Op(wasmenc.OpPrefixFC)
	c.U32(sub)
}

// I32Const appends i32.const v.
func (c *Code) I32Const(v int32) {
	c.Op(wasmenc.OpI32Const)
	c.b = wasmenc.AppendSLEB(c.b, int64(v))
}

// I64Const appends i64.const v.
func (c *Code) I64Const(v int64) {
	c.Op(wasmenc.OpI64Const)
	c.b = wasmenc.AppendSLEB(c.b, v)
}

// U64Const appends i64.const with the bits of v.
func (c *Code) U64Const(v uint64) {
	c.I64Const(int64(v))
}

// F64Const appends f64.const v.
func (c *Code) F64Const(v float64) {
	c.Op(wasmenc.OpF64Const)
	c.b = binary.LittleEndian.AppendUint64(c.b, math.Float64bits(v))
}

// LocalGet, LocalSet and LocalTee access local i.
func (c *Code) LocalGet(i uint32) { c.Op(wasmenc.OpLocalGet); c.U32(i) }
func (c *Code) LocalSet(i uint32) { c.Op(wasmenc.OpLocalSet); c.U32(i) }
func (c *Code) LocalTee(i uint32) { c.Op(wasmenc.OpLocalTee); c.U32(i) }

// GlobalGet and GlobalSet access global i.
func (c *Code) GlobalGet(i uint32) { c.Op(wasmenc.OpGlobalGet); c.U32(i) }
func (c *Code) GlobalSet(i uint32) { c.Op(wasmenc.OpGlobalSet); c.U32(i) }

// Block, Loop and If open a structured control construct of block type bt;
// Else and End continue and close it.
func (c *Code) Block(bt byte) { c.ctrl++; c.Op(wasmenc.OpBlock, bt) }
func (c *Code) Loop(bt byte)  { c.ctrl++; c.Op(wasmenc.OpLoop, bt) }
func (c *Code) If(bt byte)    { c.ctrl++; c.Op(wasmenc.OpIf, bt) }
func (c *Code) Else()         { c.Op(wasmenc.OpElse) }
func (c *Code) End()          { c.Op(wasmenc.OpEnd) }

// Br and BrIf branch to the label depth levels out.
func (c *Code) Br(depth uint32)   { c.Op(wasmenc.OpBr); c.U32(depth) }
func (c *Code) BrIf(depth uint32) { c.Op(wasmenc.OpBrIf); c.U32(depth) }

// BrTable appends br_table with the given label depths.
func (c *Code) BrTable(targets []uint32, def uint32) {
	c.Op(wasmenc.OpBrTable)
	c.U32(uint32(len(targets)))

	for _, t := range targets {
		c.U32(t)
	}

	c.U32(def)
}

// Mem appends the load or store o with its alignment exponent and offset.
func (c *Code) Mem(o byte, align, offset uint32) {
	c.Op(o)
	c.U32(align)
	c.U32(offset)
}

// CallRT calls the runtime import rt. The module must also UseRT(rt).
func (c *Code) CallRT(rt rtabi.Import) {
	c.Op(wasmenc.OpCall)
	c.fixups = append(c.fixups, callFixup{at: len(c.b), kind: fixupRT, idx: uint32(rt)})
}

// CallHelper calls the internal helper h. The module must also UseHelper(h).
func (c *Code) CallHelper(h HelperID) {
	c.Op(wasmenc.OpCall)
	c.fixups = append(c.fixups, callFixup{at: len(c.b), kind: fixupHelper, idx: uint32(h)})
}

// CallModuleFunc calls Module.Funcs[funcIdx].
func (c *Code) CallModuleFunc(funcIdx uint32) {
	c.Op(wasmenc.OpCall)
	c.fixups = append(c.fixups, callFixup{at: len(c.b), kind: fixupModuleFunc, idx: funcIdx})
}

// CallExtraHelper calls Module.ExtraHelpers[extraIdx].
func (c *Code) CallExtraHelper(extraIdx uint32) {
	c.Op(wasmenc.OpCall)
	c.fixups = append(c.fixups, callFixup{at: len(c.b), kind: fixupExtraHelper, idx: extraIdx})
}

// CallIndirect appends call_indirect of type typeIdx through table tableIdx.
func (c *Code) CallIndirect(typeIdx, tableIdx uint32) {
	c.Op(wasmenc.OpCallIndirect)
	c.U32(typeIdx)
	c.U32(tableIdx)
}

func (c *Code) resolve(rtIndex, helperIndex []uint32, funcBase, extraBase uint32) []byte {
	out := make([]byte, 0, len(c.b)+3*len(c.fixups))
	prev := 0

	for _, fx := range c.fixups {
		out = append(out, c.b[prev:fx.at]...)

		switch fx.kind {
		case fixupRT:
			out = wasmenc.AppendULEB(out, uint64(rtIndex[fx.idx]))
		case fixupHelper:
			out = wasmenc.AppendULEB(out, uint64(helperIndex[fx.idx]))
		case fixupModuleFunc:
			out = wasmenc.AppendULEB(out, uint64(funcBase+fx.idx))
		case fixupExtraHelper:
			out = wasmenc.AppendULEB(out, uint64(extraBase+fx.idx))
		}

		prev = fx.at
	}

	return append(out, c.b[prev:]...)
}
