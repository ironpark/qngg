// Package qjsbc decodes QuickJS-NG BC_VERSION 29 bytecode images (as produced
// by qngg.Runtime.Compile) into a validated, normalized in-memory form.
//
// CONTRACT FILE: the exported declarations in this file are shared with the
// ir/unit builders and the aot package. Their names, fields and documented
// guarantees are frozen; implementations live in other files of this package.
//
// Decoding is hardened against hostile input: every length read from the
// wire is checked against the remaining input and the configured Limits
// before anything is allocated, recursion depth is bounded, the header
// checksum is verified, and trailing bytes are rejected.
package qjsbc

import (
	"fmt"
	"strconv"
)

// AtomID identifies an atom of one decoded File. Equal AtomIDs denote the
// same JavaScript property key and distinct AtomIDs denote distinct keys, so
// compilers must compare identifiers by AtomID, never by decoded string (two
// identifiers containing different lone UTF-16 surrogates decode to the same
// UTF-8 string).
//
//   - AtomNull (0) means "no atom" (for example an anonymous function name).
//   - 1 <= id < FirstLocalAtom: a QuickJS predefined atom (quickjs-atom.h).
//   - FirstLocalAtom <= id < FirstLocalAtom+len(atom table): an atom of the
//     file's own atom table, at index id-FirstLocalAtom.
//   - id&AtomTagInt != 0: an integer atom whose value is id&^AtomTagInt.
type AtomID uint32

const (
	AtomNull       AtomID = 0
	FirstLocalAtom AtomID = jsAtomEnd
	AtomTagInt     AtomID = 1 << 31
)

// Limits bounds the resources one Decode may consume. Zero fields take the
// default shown.
type Limits struct {
	MaxBytecodeBytes int // default 16 MiB
	MaxAtoms         int // default 1_000_000
	MaxObjects       int // default 100_000 (every decoded object, cpool entry and nested value)
	MaxFunctions     int // default 65_535
	MaxInstructions  int // default 1_000_000 (decoded instructions summed over the file)
	MaxNesting       int // default 128 (object/array/function nesting depth)
}

// ErrorKind classifies a decode failure.
type ErrorKind uint8

const (
	ErrMalformed ErrorKind = iota + 1 // structurally invalid or truncated input
	ErrVersion                        // first byte is not BC_VERSION 29
	ErrChecksum                       // header checksum does not match bc_csum of the payload
	ErrLimit                          // input exceeds a Limits budget
)

// Error is the only error type Decode returns.
type Error struct {
	Offset int // byte offset in the input where decoding failed
	Kind   ErrorKind
	Detail string
}

func (e *Error) Error() string {
	var k string

	switch e.Kind {
	case ErrMalformed:
		k = "malformed bytecode"
	case ErrVersion:
		k = "unsupported bytecode version"
	case ErrChecksum:
		k = "bytecode checksum mismatch"
	case ErrLimit:
		k = "bytecode exceeds limit"
	default:
		k = "bytecode error"
	}

	return fmt.Sprintf("qjsbc: %s at offset %d: %s", k, e.Offset, e.Detail)
}

// File is a decoded bytecode image. It is immutable after Decode returns.
type File struct {
	IsModule bool
	Root     *Func       // the script or module body function
	Module   *ModuleInfo // non-nil iff IsModule

	atoms      []string // file-local atom table (UTF-8)
	wellFormed []bool   // atoms[i] contains no lone surrogate
	funcs      []*Func  // Root and every nested function, pre-order
}

// FuncKind is the bytecode func_kind field.
type FuncKind uint8

const (
	FuncNormal FuncKind = iota
	FuncGenerator
	FuncAsync
	FuncAsyncGenerator
)

// Func is one decoded function bytecode object.
type Func struct {
	Name AtomID // func_name; AtomNull when anonymous

	Kind             FuncKind
	HasPrototype     bool
	HasSimpleParams  bool
	IsDerivedCtor    bool
	NeedHomeObject   bool
	NewTargetAllowed bool
	SuperCallAllowed bool
	SuperAllowed     bool
	ArgumentsAllowed bool
	Strict           bool

	ArgCount        int // <= 65535
	VarCount        int // <= 65535
	DefinedArgCount int // Function.prototype.length; <= 65535
	StackSize       int // <= 65535
	VarRefCount     int // <= 65535

	// VarDefs is empty or has exactly ArgCount+VarCount entries:
	// [0, ArgCount) describe arguments, [ArgCount, ArgCount+VarCount) locals.
	VarDefs     []VarDef
	ClosureVars []ClosureVar
	CPool       []Const

	// Insts is the normalized instruction stream (see Inst).
	Insts []Inst

	// FileName, Line and Col locate the function's source (Line and Col
	// count from 1) when the bytecode carries debug information; otherwise
	// they are AtomNull and 0.
	FileName AtomID
	Line     int
	Col      int
}

// VarKind is QuickJS's JSVarKindEnum.
type VarKind uint8

// VarDef is one argument or local variable definition.
type VarDef struct {
	Name       AtomID
	ScopeLevel int // 0 = function top-level scope
	ScopeNext  int // next variable in the same scope chain, -1 if none
	Kind       VarKind
	IsConst    bool
	IsLexical  bool
	IsCaptured bool
	VarRefIdx  int // valid iff IsCaptured
}

// ClosureType is QuickJS's JSClosureTypeEnum (JS_CLOSURE_LOCAL ...).
type ClosureType uint8

// ClosureVar is one variable captured from an enclosing scope.
type ClosureVar struct {
	Name      AtomID
	VarIdx    int
	Type      ClosureType
	IsConst   bool
	IsLexical bool
	VarKind   VarKind
}

// ConstKind classifies a constant-pool entry.
type ConstKind uint8

const (
	ConstUndefined ConstKind = iota + 1
	ConstNull
	ConstBool
	ConstInt32
	ConstFloat64
	ConstString
	ConstFunc  // nested function bytecode
	ConstOther // BigInt, RegExp, object/array literal, template object, ...
)

// Const is one constant-pool entry.
type Const struct {
	Kind ConstKind
	Bool bool    // ConstBool
	Int  int32   // ConstInt32
	Num  float64 // ConstFloat64 (bit-exact, -0 and NaN payload preserved)
	Str  string  // ConstString (UTF-8)
	Func *Func   // ConstFunc
}

// Inst is one normalized instruction. Decode guarantees:
//
//   - Op is a canonical opcode: never OpInvalid, never a short form. Short
//     forms are rewritten to their general form with the operand in A:
//     push_minus1/push_0..push_7/push_i8/push_i16 -> OpPushI32;
//     push_const8 -> OpPushConst; fclosure8 -> OpFclosure;
//     get_loc0..3/get_loc8 -> OpGetLoc; put_loc0..3/put_loc8 -> OpPutLoc;
//     set_loc0..3/set_loc8 -> OpSetLoc; get_arg0..3 -> OpGetArg;
//     put_arg0..3 -> OpPutArg; set_arg0..3 -> OpSetArg;
//     get_var_ref0..3 -> OpGetVarRef; put_var_ref0..3 -> OpPutVarRef;
//     set_var_ref0..3 -> OpSetVarRef; call0..3 -> OpCall (A = argc);
//     if_false8 -> OpIfFalse; if_true8 -> OpIfTrue; goto8/goto16 -> OpGoto;
//     get_loc0_loc1 -> two OpGetLoc instructions (A=0 then A=1), both
//     carrying the PC of the original instruction.
//   - Operands are range-checked: local indexes < VarCount, argument
//     indexes < ArgCount, var_ref indexes < len(ClosureVars), constant-pool
//     indexes < len(CPool) (and OpFclosure's entry is ConstFunc), atoms
//     resolve, and every branch target is the start of an instruction.
//
// Operand placement by opcode format:
//
//   - loc/arg/var_ref/const/u8/u16/u32/i8/i16/i32/npop/npopx formats: A.
//   - atom: Atom. atom_u8/atom_u16: Atom and B.
//   - label formats: Target (index into Func.Insts).
//   - atom_label_u8/atom_label_u16: Atom, Target and B.
//   - label_u16: Target and B. npop_u16: A and B. u32x2: A and B.
type Inst struct {
	Op     Op
	PC     int // byte offset of the original instruction in the function's bytecode
	A      int32
	B      int32
	Atom   AtomID
	Target int // index into Func.Insts for label formats, -1 otherwise
}

// ExportType is QuickJS's JSExportTypeEnum.
type ExportType uint8

const (
	ExportLocal    ExportType = 0
	ExportIndirect ExportType = 1
)

// Export is one module export entry.
type Export struct {
	Type ExportType
	// VarIdx is the exported binding's closure-variable index in Root
	// (u.local.var_idx; ExportLocal only), validated < len(Root.ClosureVars).
	VarIdx       int
	ReqModuleIdx int    // ExportIndirect only
	LocalName    AtomID // ExportIndirect only
	Name         AtomID // export_name
}

// Import is one module import entry.
type Import struct {
	VarIdx       int // closure-variable index in Root, validated
	Name         AtomID
	ReqModuleIdx int
}

// ModuleInfo is the decoded BC_TAG_MODULE header.
type ModuleInfo struct {
	Name        AtomID
	ReqModules  []AtomID
	Exports     []Export
	StarExports []int // req_module_idx of each `export * from`
	Imports     []Import
	HasTLA      bool
}

// String returns the QuickJS mnemonic of op (for example "push_i32"), or
// "op(N)" for a value outside the opcode table.
func (op Op) String() string {
	if int(op) < len(opTable) && opTable[op].name != "" {
		return opTable[op].name
	}

	return "op(" + strconv.Itoa(int(op)) + ")"
}
