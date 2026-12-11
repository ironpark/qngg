package ir

// argClass is the required type of a fixed operand.
type argClass uint8

const (
	argNumber argClass = iota + 1
	argBool
	argArray // any array type
)

// resClass is the required result type of an op.
type resClass uint8

const (
	resSpecial resClass = iota // checked by op-specific code (phi, math, call, param)
	resNumber
	resBool
	resArray // any array type but a plain Array (ElemValue)
	resNoValue
	resUndef
	resUninit
)

// opSig is the operand and result signature of an op, transcribed from the
// op comments in ir.go.
type opSig struct {
	args []argClass // operand types, for ops with a fixed operand count
	res  resClass
}

var (
	argsN   = []argClass{argNumber}
	argsNN  = []argClass{argNumber, argNumber}
	argsB   = []argClass{argBool}
	argsBB  = []argClass{argBool, argBool}
	argsA   = []argClass{argArray}
	argsAN  = []argClass{argArray, argNumber}
	argsANN = []argClass{argArray, argNumber, argNumber}
)

// opSigs is indexed by Op. OpPhi, OpMath, OpCall and OpParam have resSpecial.
var opSigs = [numOps]opSig{
	OpConstNum:   {res: resNumber},
	OpConstBool:  {res: resBool},
	OpUndef:      {res: resUndef},
	OpUninit:     {res: resUninit},
	OpAdd:        {args: argsNN, res: resNumber},
	OpSub:        {args: argsNN, res: resNumber},
	OpMul:        {args: argsNN, res: resNumber},
	OpDiv:        {args: argsNN, res: resNumber},
	OpMod:        {args: argsNN, res: resNumber},
	OpPow:        {args: argsNN, res: resNumber},
	OpNeg:        {args: argsN, res: resNumber},
	OpAnd:        {args: argsNN, res: resNumber},
	OpOr:         {args: argsNN, res: resNumber},
	OpXor:        {args: argsNN, res: resNumber},
	OpShl:        {args: argsNN, res: resNumber},
	OpSar:        {args: argsNN, res: resNumber},
	OpShr:        {args: argsNN, res: resNumber},
	OpBitNot:     {args: argsN, res: resNumber},
	OpLt:         {args: argsNN, res: resBool},
	OpLe:         {args: argsNN, res: resBool},
	OpGt:         {args: argsNN, res: resBool},
	OpGe:         {args: argsNN, res: resBool},
	OpEq:         {args: argsNN, res: resBool},
	OpNe:         {args: argsNN, res: resBool},
	OpBoolEq:     {args: argsBB, res: resBool},
	OpBoolNe:     {args: argsBB, res: resBool},
	OpNot:        {args: argsB, res: resBool},
	OpToBool:     {args: argsN, res: resBool},
	OpBoolToNum:  {args: argsB, res: resNumber},
	OpNewArray:   {args: argsN, res: resArray},
	OpArrayLen:   {args: argsA, res: resNumber},
	OpArrayLoad:  {args: argsAN, res: resNumber},
	OpArrayStore: {args: argsANN, res: resNoValue},
}

// OOBNaN legality. An OpArrayLoad may use OOBNaN only when every use of
// its value is a ToNumber/ToBoolean context: a position where JavaScript
// would observe undefined and NaN identically.

// numericOperands marks the ops all of whose operands are ToNumber or
// ToBoolean contexts. OpMath is handled per MathFn by mathNonCoercing.
var numericOperands = [numOps]bool{
	OpAdd: true, OpSub: true, OpMul: true, OpDiv: true, OpMod: true, OpPow: true, OpNeg: true,
	OpAnd: true, OpOr: true, OpXor: true, OpShl: true, OpSar: true, OpShr: true, OpBitNot: true,
	OpLt: true, OpLe: true, OpGt: true, OpGe: true,
	OpToBool: true,
}

// mathNonCoercing marks the MathFns whose argument is not converted with
// ToNumber: Number.isNaN(undefined) is false while Number.isNaN(NaN) is
// true, and Number.isFinite does not coerce either.
var mathNonCoercing = [numMathFns]bool{
	MathIsNaN:    true,
	MathIsFinite: true,
}

// numericUse reports whether operand i of user is a ToNumber/ToBoolean
// context. user is nil for terminator uses (branch condition, return value,
// tail-call argument), which never are.
func numericUse(user *Value, i int) bool {
	if user == nil || int(user.Op) >= NumOps {
		return false
	}

	switch user.Op {
	case OpNewArray:
		return i == 0 // the length
	case OpArrayStore:
		return i == 2 // the stored value; never the index
	case OpMath:
		return user.Aux > int64(MathInvalid) && user.Aux < int64(NumMathFns) && !mathNonCoercing[user.Aux]
	default:
		return numericOperands[user.Op]
	}
}

func validElem(e Elem) bool { return e >= ElemInt8 && e <= ElemValue }

// validValueType reports whether t may be the type of an operand: Number,
// Bool or a well-formed array type.
func validValueType(t Type) bool {
	switch t.Kind {
	case KindNumber, KindBool:
		return t.Elem == ElemNone
	case KindArray:
		return validElem(t.Elem)
	default:
		return false
	}
}

func validParamType(t Type) bool {
	switch t.Kind {
	case KindNumber, KindIgnored:
		return t.Elem == ElemNone
	case KindArray:
		return validElem(t.Elem)
	default:
		return false
	}
}

func validResultType(t Type) bool {
	return t == Number || t == Bool || t == Undef
}

func (c argClass) String() string {
	switch c {
	case argNumber:
		return "number"
	case argBool:
		return "bool"
	case argArray:
		return "an array"
	default:
		return "?"
	}
}

func (c argClass) accepts(t Type) bool {
	switch c {
	case argNumber:
		return t == Number
	case argBool:
		return t == Bool
	case argArray:
		return t.Kind == KindArray && validElem(t.Elem)
	default:
		return false
	}
}

func (r resClass) String() string {
	switch r {
	case resNumber:
		return "number"
	case resBool:
		return "bool"
	case resArray:
		return "an array type"
	case resNoValue:
		return "novalue"
	case resUndef:
		return "undef"
	case resUninit:
		return "uninit"
	default:
		return "?"
	}
}

func (r resClass) accepts(t Type) bool {
	switch r {
	case resNumber:
		return t == Number
	case resBool:
		return t == Bool
	case resArray:
		// Only OpNewArray produces resArray: plain Arrays are never allocated.
		return t.Kind == KindArray && validElem(t.Elem) && t.Elem != ElemValue
	case resNoValue:
		return t == NoValue
	case resUndef:
		return t == Undef
	case resUninit:
		return t == Uninit
	default:
		return false
	}
}
