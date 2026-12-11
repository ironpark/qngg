// Package ir defines the typed, monomorphic SSA intermediate representation
// that sits between the QuickJS bytecode front end (aot/internal/unit) and
// the Wasm back end (aot/internal/wasmgen).
//
// CONTRACT FILE: every exported declaration in this file is shared between
// the SSA builder, the verifier and the code generator. Names, fields and the
// documented semantics are frozen. Each op's semantics below is normative:
// the builder must only produce an op where the JavaScript operation it
// replaces has exactly this meaning, and the code generator must implement
// exactly this meaning, bit for bit (NaN payloads excepted).
//
// Representation summary:
//
//   - Every value has exactly one static Type. There are no dynamic type
//     tags: a JS operation whose operand types are not statically known is
//     not compiled.
//   - The JS operand stack and local slots exist only inside the builder.
//     IR values are immutable SSA definitions; stack shuffles (dup, swap,
//     nip, ...) produce no IR.
//   - Control flow is a CFG of Blocks in reverse postorder. Merges use OpPhi;
//     phi operands correspond positionally to Block.Preds.
package ir

// Kind is the representation class of a Type.
type Kind uint8

const (
	KindInvalid Kind = iota
	KindNumber       // JS number; Wasm f64
	KindBool         // JS boolean; Wasm i32 holding 0 or 1
	KindUndef        // JS undefined; no Wasm representation
	KindUninit       // TDZ "uninitialized" marker; no Wasm representation, never an operand
	KindArray        // TypedArray view; Wasm (ptr i32, len i32), len = element count
	KindIgnored      // parameter that is never read; no Wasm slot (Func.Params only)
)

// Elem is the element type of a KindArray value.
type Elem uint8

const (
	ElemNone Elem = iota
	ElemInt8
	ElemUint8
	ElemUint8Clamped
	ElemInt16
	ElemUint16
	ElemInt32
	ElemUint32
	ElemFloat32
	ElemFloat64
	// ElemValue is a plain JS Array whose elements are all numbers: (ptr,
	// len) is its JSValue element storage and element count. A load decodes
	// the int or float64 JSValue; a store writes the number as a float64
	// JSValue (NaN canonicalized). Only the shared Tier 2 back end accepts
	// it, and only where every access is proven in bounds at function entry:
	// the code generator emits no bounds checks for it. Never produced by
	// the front end and never allocated (OpNewArray).
	ElemValue
)

// Shift returns log2 of the element size in bytes.
func (e Elem) Shift() uint32 {
	switch e {
	case ElemInt16, ElemUint16:
		return 1
	case ElemInt32, ElemUint32, ElemFloat32:
		return 2
	case ElemFloat64, ElemValue:
		return 3
	default:
		return 0
	}
}

// CtorName returns the JS constructor name ("Float64Array", ...).
func (e Elem) CtorName() string {
	switch e {
	case ElemInt8:
		return "Int8Array"
	case ElemUint8:
		return "Uint8Array"
	case ElemUint8Clamped:
		return "Uint8ClampedArray"
	case ElemInt16:
		return "Int16Array"
	case ElemUint16:
		return "Uint16Array"
	case ElemInt32:
		return "Int32Array"
	case ElemUint32:
		return "Uint32Array"
	case ElemFloat32:
		return "Float32Array"
	case ElemFloat64:
		return "Float64Array"
	case ElemValue:
		return "Array"
	default:
		return ""
	}
}

// MaxElems returns the largest element count whose byte size fits in
// 2^31-1 bytes, QuickJS's ArrayBuffer length limit. OpNewArray bails with
// BailRangeError above it; counts at or below it that the arena cannot hold
// bail with BailMemoryLimit instead.
func (e Elem) MaxElems() uint32 {
	return uint32((1<<31 - 1) >> e.Shift())
}

// Type is the static type of a Value.
type Type struct {
	Kind Kind
	Elem Elem // KindArray only
}

var (
	Number  = Type{Kind: KindNumber}
	Bool    = Type{Kind: KindBool}
	Undef   = Type{Kind: KindUndef}
	Uninit  = Type{Kind: KindUninit}
	Ignored = Type{Kind: KindIgnored}
	NoValue = Type{} // type of ops without a result (OpArrayStore)
)

// ArrayOf returns the array type with element e.
func ArrayOf(e Elem) Type { return Type{Kind: KindArray, Elem: e} }

// Op is an SSA operation.
type Op uint8

// Operations. "Args:" lists operand types in order; "→" gives the result
// type. Number means a float64 with JS number semantics.
const (
	OpInvalid Op = iota

	// OpParam: the value of parameter Aux. → Func.Params[Aux] (never KindIgnored).
	// Appears only in the entry block, at most once per parameter.
	OpParam
	// OpConstNum: the number Num (bit pattern preserved, -0 included). → Number.
	OpConstNum
	// OpConstBool: Aux is 0 or 1. → Bool.
	OpConstBool
	// OpUndef: undefined. → Undef. A function holds at most one, in the entry block.
	OpUndef
	// OpUninit: TDZ marker. → Uninit. At most one, in the entry block.
	// Never an operand of any op, phi or terminator.
	OpUninit
	// OpPhi: Args[i] is the value flowing in from Block.Preds[i]. Every arg
	// has exactly the phi's Type, which is Number, Bool or an array type.
	OpPhi

	// Arithmetic. Args: Number, Number → Number (IEEE-754 binary64).

	OpAdd
	OpSub
	OpMul
	OpDiv
	// OpMod: ECMAScript a % b: NaN if a is NaN/±Inf or b is NaN/±0; a if b is
	// ±Inf and a finite; otherwise fmod (exact, sign of a, -0 preserved).
	OpMod
	// OpPow: ECMAScript a ** b and Math.pow: NaN if b is NaN, NaN if |a| == 1
	// and b is ±Inf, otherwise C pow(a, b). (Implemented by the "pow"
	// import, from libm.wasm: QuickJS-NG's own libm.)
	OpPow
	// OpNeg: -a (sign flip, -0 for +0). Args: Number → Number.
	OpNeg

	// Bitwise. ToInt32(x) is ECMAScript ToInt32 (NaN/±Inf → 0, truncate,
	// modulo 2^32, reinterpret signed). Shift counts use ToUint32(b) & 31.

	// OpAnd/OpOr/OpXor: ToInt32(a) op ToInt32(b), as a signed int32 → Number.
	OpAnd
	OpOr
	OpXor
	// OpShl: ToInt32(a) << count, signed int32 result → Number.
	OpShl
	// OpSar: ToInt32(a) >> count (arithmetic), signed int32 result → Number.
	OpSar
	// OpShr: ToUint32(a) >>> count, unsigned uint32 result → Number.
	OpShr
	// OpBitNot: ~ToInt32(a), signed int32 → Number. Args: Number.
	OpBitNot

	// Number comparisons. Args: Number, Number → Bool. Any NaN operand
	// gives false (true for OpNe). +0 and -0 compare equal.

	OpLt
	OpLe
	OpGt
	OpGe
	OpEq // a === b, also a == b, for two numbers
	OpNe // a !== b, also a != b, for two numbers

	// Boolean ops.

	// OpBoolEq / OpBoolNe: a === b / a !== b for two booleans. Args: Bool, Bool → Bool.
	OpBoolEq
	OpBoolNe
	// OpNot: !a. Args: Bool → Bool.
	OpNot

	// Conversions.

	// OpToBool: ToBoolean of a number: a is neither ±0 nor NaN. Args: Number → Bool.
	OpToBool
	// OpBoolToNum: ToNumber of a boolean: 1 or 0. Args: Bool → Number.
	OpBoolToNum

	// OpMath: the pure builtin MathFn(Aux) applied to Args (all Number).
	// → Number, except MathIsNaN/MathIsFinite → Bool. See MathFn.
	OpMath

	// Typed arrays.

	// OpNewArray: new <Elem>Array(len). Args: Number (len) → ArrayOf(Elem).
	// Semantics: t = NaN ? 0 : trunc(len); if t < 0 or t > Elem.MaxElems()
	// (±Inf included) bail BailRangeError; if the arena cannot grow to hold
	// the array (memory.grow fails, or the end would pass 2 GiB) bail
	// BailMemoryLimit; otherwise a fresh, zero-filled, 8-byte-aligned array
	// of t elements.
	OpNewArray
	// OpArrayLen: a.length. Args: array → Number.
	OpArrayLen
	// OpArrayLoad: a[i]. Args: array, Number → Number. i is a valid index iff
	// it is an integer value (trunc(i) == i; -0 is index 0) with
	// 0 <= i < len. For a valid index the element is converted to a number
	// (Float32 promoted exactly; integer kinds sign- or zero-extended). For
	// an invalid index JS yields undefined; the compiled behavior is chosen
	// by Value.OOB: OOBNaN yields NaN (only legal when every use of the value
	// is a ToNumber/ToBoolean context), OOBBail bails with BailOutOfBounds.
	// A NaN index bails with BailOutOfBounds in either mode: QuickJS-NG
	// treats NaN as the ordinary property key "NaN" on typed arrays, which
	// JS code may have set, so compiled code cannot know the result.
	OpArrayLoad
	// OpArrayStore: a[i] = v. Args: array, Number, Number → NoValue. A NaN
	// index bails with BailOutOfBounds (QuickJS-NG would create an ordinary
	// "NaN" property; see OpArrayLoad). For any other invalid index (see
	// OpArrayLoad) it does nothing. Otherwise v is
	// converted to the element type: Float64 exact; Float32 round-to-nearest
	// demotion; Uint8Clamped ToUint8Clamp (NaN → 0, clamp to [0,255], round
	// half to even); other integer kinds ToInt32 then truncation to the
	// element width.
	OpArrayStore

	// OpCall: direct call to Module.Funcs[Aux]. Args[i] corresponds to the
	// callee's Params[i]; for a KindIgnored callee parameter Args[i] is nil.
	// → callee's Result type.
	OpCall

	numOps
)

// NumOps is the number of defined ops (for tables indexed by Op).
const NumOps = int(numOps)

// MathFn identifies the pure builtin computed by OpMath.
type MathFn uint8

const (
	MathInvalid MathFn = iota

	// Inline (exact in Wasm).

	MathSqrt     // 1 arg
	MathFloor    // 1
	MathCeil     // 1
	MathTrunc    // 1
	MathAbs      // 1
	MathRound    // 1: ECMAScript Math.round (ties toward +Inf, -0 for [-0.5, -0])
	MathSign     // 1: NaN → NaN, ±0 → ±0, else ±1
	MathFround   // 1: round to float32 and back
	MathMin      // ≥2 (variadic): left fold of ECMAScript min (NaN wins, -0 < +0)
	MathMax      // ≥2 (variadic): left fold of ECMAScript max (NaN wins, +0 > -0)
	MathImul     // 2: ToInt32(a)*ToInt32(b) mod 2^32 as signed → Number
	MathClz32    // 1: count leading zeros of ToUint32(a)
	MathIsNaN    // 1: Number.isNaN on a number → Bool
	MathIsFinite // 1: Number.isFinite on a number → Bool

	// Imported from libm.wasm, QuickJS-NG's own libm (package jsmath is
	// the Go reference).

	MathSin   // 1
	MathCos   // 1
	MathTan   // 1
	MathAsin  // 1
	MathAcos  // 1
	MathAtan  // 1
	MathAtan2 // 2
	MathExp   // 1
	MathLog   // 1
	MathLog2  // 1
	MathLog10 // 1
	MathCbrt  // 1
	MathHypot // exactly 2

	numMathFns
)

// NumMathFns is the number of defined MathFns.
const NumMathFns = int(numMathFns)

// MathFnInfo describes a MathFn.
type MathFnInfo struct {
	Name           string // JS property name on Math (or Number for isNaN/isFinite)
	Arity          int    // exact argument count, or -1 for variadic (≥2)
	Transcendental bool   // implemented by an import from libm.wasm
	ReturnsBool    bool
}

// MathFns is indexed by MathFn.
var MathFns = [numMathFns]MathFnInfo{
	MathSqrt:     {Name: "sqrt", Arity: 1},
	MathFloor:    {Name: "floor", Arity: 1},
	MathCeil:     {Name: "ceil", Arity: 1},
	MathTrunc:    {Name: "trunc", Arity: 1},
	MathAbs:      {Name: "abs", Arity: 1},
	MathRound:    {Name: "round", Arity: 1},
	MathSign:     {Name: "sign", Arity: 1},
	MathFround:   {Name: "fround", Arity: 1},
	MathMin:      {Name: "min", Arity: -1},
	MathMax:      {Name: "max", Arity: -1},
	MathImul:     {Name: "imul", Arity: 2},
	MathClz32:    {Name: "clz32", Arity: 1},
	MathIsNaN:    {Name: "isNaN", Arity: 1, ReturnsBool: true},
	MathIsFinite: {Name: "isFinite", Arity: 1, ReturnsBool: true},
	MathSin:      {Name: "sin", Arity: 1, Transcendental: true},
	MathCos:      {Name: "cos", Arity: 1, Transcendental: true},
	MathTan:      {Name: "tan", Arity: 1, Transcendental: true},
	MathAsin:     {Name: "asin", Arity: 1, Transcendental: true},
	MathAcos:     {Name: "acos", Arity: 1, Transcendental: true},
	MathAtan:     {Name: "atan", Arity: 1, Transcendental: true},
	MathAtan2:    {Name: "atan2", Arity: 2, Transcendental: true},
	MathExp:      {Name: "exp", Arity: 1, Transcendental: true},
	MathLog:      {Name: "log", Arity: 1, Transcendental: true},
	MathLog2:     {Name: "log2", Arity: 1, Transcendental: true},
	MathLog10:    {Name: "log10", Arity: 1, Transcendental: true},
	MathCbrt:     {Name: "cbrt", Arity: 1, Transcendental: true},
	MathHypot:    {Name: "hypot", Arity: 2, Transcendental: true},
}

// OOBMode selects how OpArrayLoad handles an invalid index.
type OOBMode uint8

const (
	OOBUnset OOBMode = iota // invalid on OpArrayLoad after building
	OOBNaN                  // produce NaN inline
	OOBBail                 // bail with BailOutOfBounds
)

// BailCode is the value the generated code stores in the $bail global
// immediately before trapping with `unreachable`. The runtime reads it to
// classify the trap. 0 means "no bail" (any other trap).
type BailCode int32

const (
	BailNone        BailCode = 0
	BailRangeError  BailCode = 1 // invalid typed-array length
	BailMemoryLimit BailCode = 2 // arena allocation exceeded the memory limit
	BailOutOfBounds BailCode = 3 // OOBBail load at an invalid index, or any load/store at a NaN index
	BailTDZ         BailCode = 4 // read of an uninitialized lexical binding
)

// Value is one SSA definition.
type Value struct {
	ID    int // unique within the Func, in [0, Func.NumValues) after Finalize
	Op    Op
	Type  Type
	Args  []*Value
	Block *Block

	Num float64 // OpConstNum
	Aux int64   // OpParam index, OpConstBool 0/1, OpMath MathFn, OpCall callee index
	OOB OOBMode // OpArrayLoad
	PC  int     // bytecode PC this value came from (diagnostics), -1 if none
}

// TermKind is the kind of a block terminator.
type TermKind uint8

const (
	TermInvalid TermKind = iota
	// TermJump: continue at Succs[0].
	TermJump
	// TermBranch: Cond (Bool) true → Succs[0], false → Succs[1].
	// Succs[0] != Succs[1].
	TermBranch
	// TermReturn: return Value. Value is nil iff Func.Result is Undef;
	// otherwise Value.Type == Func.Result.
	TermReturn
	// TermTailCall: return the result of calling Module.Funcs[Callee] with
	// Args (same conventions as OpCall). Callee's Result == Func.Result.
	TermTailCall
	// TermBail: store Bail into $bail and trap.
	TermBail
)

// Term is a block terminator.
type Term struct {
	Kind   TermKind
	Cond   *Value   // TermBranch
	Value  *Value   // TermReturn
	Callee int      // TermTailCall
	Args   []*Value // TermTailCall
	Bail   BailCode // TermBail
	PC     int
}

// Block is a basic block.
type Block struct {
	ID    int      // index in Func.Blocks after Finalize
	Phis  []*Value // OpPhi values, evaluated in parallel on entry
	Insts []*Value // non-phi values in execution order
	Term  Term
	Preds []*Block // predecessors; phi Args are positional over Preds
	Succs []*Block // successors, determined by Term (see TermKind)
}

// Func is one compiled function.
type Func struct {
	Name   string // diagnostic name
	Index  int    // position in Module.Funcs
	Params []Type // KindNumber, KindArray or KindIgnored
	Result Type   // Number, Bool or Undef

	// Blocks are in reverse postorder; Blocks[0] is the entry block and has
	// no predecessors. Every block is reachable from the entry.
	Blocks    []*Block
	NumValues int
}

// Module is the unit handed to the code generator.
type Module struct {
	Funcs []*Func // Funcs[i].Index == i
}

// OpInfo describes an Op's operand shape for verification and printing.
type OpInfo struct {
	Name    string
	NumArgs int // exact operand count, -1 when variable (OpPhi, OpMath, OpCall)
}

// Ops is indexed by Op.
var Ops = [numOps]OpInfo{
	OpInvalid:    {Name: "invalid", NumArgs: 0},
	OpParam:      {Name: "param", NumArgs: 0},
	OpConstNum:   {Name: "constnum", NumArgs: 0},
	OpConstBool:  {Name: "constbool", NumArgs: 0},
	OpUndef:      {Name: "undef", NumArgs: 0},
	OpUninit:     {Name: "uninit", NumArgs: 0},
	OpPhi:        {Name: "phi", NumArgs: -1},
	OpAdd:        {Name: "add", NumArgs: 2},
	OpSub:        {Name: "sub", NumArgs: 2},
	OpMul:        {Name: "mul", NumArgs: 2},
	OpDiv:        {Name: "div", NumArgs: 2},
	OpMod:        {Name: "mod", NumArgs: 2},
	OpPow:        {Name: "pow", NumArgs: 2},
	OpNeg:        {Name: "neg", NumArgs: 1},
	OpAnd:        {Name: "and", NumArgs: 2},
	OpOr:         {Name: "or", NumArgs: 2},
	OpXor:        {Name: "xor", NumArgs: 2},
	OpShl:        {Name: "shl", NumArgs: 2},
	OpSar:        {Name: "sar", NumArgs: 2},
	OpShr:        {Name: "shr", NumArgs: 2},
	OpBitNot:     {Name: "bitnot", NumArgs: 1},
	OpLt:         {Name: "lt", NumArgs: 2},
	OpLe:         {Name: "le", NumArgs: 2},
	OpGt:         {Name: "gt", NumArgs: 2},
	OpGe:         {Name: "ge", NumArgs: 2},
	OpEq:         {Name: "eq", NumArgs: 2},
	OpNe:         {Name: "ne", NumArgs: 2},
	OpBoolEq:     {Name: "booleq", NumArgs: 2},
	OpBoolNe:     {Name: "boolne", NumArgs: 2},
	OpNot:        {Name: "not", NumArgs: 1},
	OpToBool:     {Name: "tobool", NumArgs: 1},
	OpBoolToNum:  {Name: "booltonum", NumArgs: 1},
	OpMath:       {Name: "math", NumArgs: -1},
	OpNewArray:   {Name: "newarray", NumArgs: 1},
	OpArrayLen:   {Name: "arraylen", NumArgs: 1},
	OpArrayLoad:  {Name: "arrayload", NumArgs: 2},
	OpArrayStore: {Name: "arraystore", NumArgs: 3},
	OpCall:       {Name: "call", NumArgs: -1},
}
