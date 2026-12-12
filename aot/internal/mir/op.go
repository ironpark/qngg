package mir

// Effects is a set of abstract heap categories an op reads or writes
// (plan D5). Optimizations may reorder, merge or remove ops only as these
// sets (and the flags below) allow; no pass may hard-code effects.
type Effects uint16

// Heap categories.
const (
	// EObjSlots: own property values and the property tables of objects.
	EObjSlots Effects = 1 << iota
	// EElements: the backing store of fast arrays, its pointer and its
	// element count (u.array.count): appending can reallocate it.
	EElements
	// EArrayLen: the length of arrays.
	EArrayLen
	// ETAData: typed array and ArrayBuffer data, base and length (detach
	// and resize change both).
	ETAData
	// EGlobals: global variables and the global object.
	EGlobals
	// EVarRefs: captured variables (JSVarRef cells).
	EVarRefs
	// EShapesProto: the layout of live objects: their shapes (shape
	// transitions, property additions, deletions and attribute changes)
	// and prototype links. Releasing objects does not write it: freeing
	// an object never changes the layout of a live one (shapes ids are not
	// reused for another layout), so a shape guard on a held object
	// survives a Free or an allocation (M4a).
	EShapesProto
	// EAlloc: the allocator (and the GC it can trigger).
	EAlloc
	// EExcState: the pending exception of the runtime.
	EExcState
	// ECurPC: the cur_pc field of the current stack frame, which the
	// lowering updates before an op that can throw or run JavaScript.
	ECurPC
	// EProtoEpoch: rt->proto_epoch (and the epoch cells that cache it),
	// which every release of an object may bump (freeing a prototype or a
	// pinned function): FMayRelease writes it. Facts that trust an address
	// the code does not hold (a prototype holder) read it.
	EProtoEpoch
	// EElemValues: the element values of fast arrays (M4c). EElements is
	// the rest of a fast array's element storage (the pointer, the count,
	// the fast_array flag): an in-bounds store writes only the values, so
	// the storage a loop reads stays invariant across it. Every write of
	// EElements implies one of EElemValues. (The aot_num_elems flag an
	// in-bounds store may clear is read by no MIR op, only by Tier 1's
	// loop versions, which run behind a call.)
	EElemValues
)

// EAll is every category.
const EAll = EObjSlots | EElements | EArrayLen | ETAData | EGlobals | EVarRefs | EShapesProto |
	EAlloc | EExcState | ECurPC | EProtoEpoch | EElemValues

// unobservable are the categories whose writes a resumed interpreter
// cannot tell apart from no write: re-executing an allocation, a cur_pc
// store or an exception-state change is harmless (see the checkpoint
// invariant in Verify), and so is an epoch bump (it only makes compiled
// code revalidate).
const unobservable = EAlloc | ECurPC | EExcState | EProtoEpoch

var effectNames = [...]string{
	"slots", "elems", "alen", "tadata", "globals", "varrefs", "shapes", "alloc", "exc", "curpc", "epoch",
	"evals",
}

func (e Effects) String() string {
	if e == 0 {
		return "-"
	}

	if e == EAll {
		return "all"
	}

	s := ""

	for i, n := range effectNames {
		if e&(1<<i) != 0 {
			if s != "" {
				s += ","
			}

			s += n
		}
	}

	return s
}

// Flags are per-op behaviour bits.
type Flags uint16

// Op flags.
const (
	// FMayThrow: the op can raise an exception. It needs a frame state.
	FMayThrow Flags = 1 << iota
	// FMayDeopt: the op can leave compiled code through a deopt exit. It
	// needs a frame state.
	FMayDeopt
	// FMayRunJS: the op can call arbitrary JavaScript, so it reads and
	// writes every category and can release objects.
	FMayRunJS
	// FMayRelease: the op can free objects (implies an EProtoEpoch write:
	// freeing a prototype or pinned function bumps proto_epoch).
	FMayRelease
	// FObservesFrames: the op observes the frame chain (backtraces); see
	// plan D9.
	FObservesFrames
	// FUncatchable: every exception the op raises is uncatchable (an
	// interrupt), so it never needs an exception edge.
	FUncatchable
	// FHiddenWrites: what the op writes a resumed interpreter cannot tell
	// from no write (a reallocation that keeps the values), so a guard
	// after it in its instruction may resume before it.
	FHiddenWrites
)

var flagNames = [...]string{"throw", "deopt", "runjs", "release", "frames", "uncatchable", "hidden"}

func (f Flags) String() string {
	s := ""

	for i, n := range flagNames {
		if f&(1<<i) != 0 {
			if s != "" {
				s += ","
			}

			s += n
		}
	}

	if s == "" {
		return "-"
	}

	return s
}

// Own is how an op treats one operand's reference (plan D4). It holds on
// every exit of the op, normal and exceptional alike.
//
// The table mirrors the runtime helper each op lowers to (aot_rt_ops.c,
// aot_rt_ctor.c): an operand is Consume iff the helper frees it (or keeps
// it in its result) on success and on error, so the lowering passes the
// operands straight through and an inline fast path must release a
// Consume operand itself (a no-op for the non-refcounted values such fast
// paths handle). The exceptions are the Pure ops that cannot throw
// (ToBool, LNot, TypeTest): their operands are Borrow, and a lowering that
// reaches a consuming helper (qjs_rt_to_bool, qjs_rt_typeof_is) dups the
// operand on that path, as baseline's emitToBoolBorrowed does.
type Own uint8

const (
	// Borrow: the op uses the value without taking its reference; the
	// value must stay valid until the op has finished.
	Borrow Own = iota
	// Consume: the op takes the reference (the operand must be owned) on
	// every exit.
	Consume
)

// ResOwn is the ownership of an op's result.
type ResOwn uint8

const (
	// ResNotRC: no result, or a representation that is never refcounted.
	ResNotRC ResOwn = iota
	// ResOwned: the op returns a new reference.
	ResOwned
	// ResBorrowFrame: borrowed from the caller (parameters, this,
	// new_target, the function object) or from the function itself (the
	// constants: constant pool entries live as long as the function
	// object, atoms' strings as long as the runtime); valid for the whole
	// call and never freed by the function.
	ResBorrowFrame
	// ResBorrowHeap: borrowed from a heap location of the op's read
	// categories; the borrow ends at a write to one of them or at an op
	// that may run JavaScript.
	ResBorrowHeap
	// ResBorrowArg: borrowed from operand OpInfo.ResFrom.
	ResBorrowArg
)

// AuxKind says what Value.Aux means for an op (printing and checks).
type AuxKind uint8

// Aux kinds.
const (
	AuxNone       AuxKind = iota
	AuxInt                // a plain integer (argument index, count, kind, magic, flags)
	AuxBool               // 0 or 1
	AuxFloat              // float64 bits
	AuxAtom               // an atom of the bytecode file
	AuxAtomFlags          // atom | flags<<32
	AuxCPool              // an index into the function's constant pool
	AuxSlot               // a frame slot: argument i, or variable j as NumArgs+j
	AuxClosure            // an index into the function object's var_refs
	AuxVarCheck           // a TDZ check: slot (AuxSlot) or closure index | 1<<32 for closure variables
	AuxBinary             // a BinaryOp
	AuxCompare            // a CompareOp
	AuxUnary              // a UnaryOp
	AuxTest               // a TestOp
	AuxTypes              // a TypeSet
	AuxProj               // result index (>= 1)
	AuxEpochGuard         // an index into Func.EpochGuards
)

// Op is a MIR operation. Its metadata is OpTable[op].
type Op uint8

// MIR operations. See OpTable for the signatures and effects of each.
const (
	OpInvalid Op = iota

	// Parameters and constants.

	OpParam // argument Aux of the call (undefined when Aux >= argc)
	OpThis
	OpNewTarget
	OpFuncObj
	OpArgCount
	OpConstUndef
	OpConstNull
	OpConstUninit
	OpConstBool
	OpConstInt32
	OpConstFloat64
	OpConstBigInt32
	OpConstEmptyString
	OpConstAtom // the string (or symbol) of atom Aux
	OpConstPool // constant pool entry Aux as is (push_const; a function bytecode for define_class)

	// SSA plumbing.

	OpPhi
	OpProj // result Aux of a multi-result op Args[0]

	// Frame and captured variables.

	OpInitLocalRef  // create the var_ref of frame slot Aux holding Args[0]
	OpLoadLocalRef  // read the var_ref of frame slot Aux
	OpStoreLocalRef // write Args[0] to the var_ref of frame slot Aux
	OpCloseLocalRef // detach the var_ref of frame slot Aux (close_loc)
	OpLoadClosure   // read func_obj->var_refs[Aux]
	OpStoreClosure  // write Args[0] to func_obj->var_refs[Aux]
	OpCheckInit     // Args[0] unless it is uninitialized (then ReferenceError)
	OpCheckNotInit  // ReferenceError unless Args[0] is uninitialized
	OpToThis        // the this value of a sloppy function (push_this)

	// Generic JavaScript operations (runtime helpers).

	OpBinary      // Aux BinaryOp
	OpCompare     // Aux CompareOp
	OpStrictEq    // Aux 0: ===, 1: !==
	OpUnary       // Aux UnaryOp
	OpPostIncDec  // Aux UnaryOp (inc or dec): ToNumeric(Args[0]); Proj 1 is the updated value
	OpLNot        // !Args[0]
	OpTypeTest    // Aux TestOp
	OpTypeof      // typeof Args[0]
	OpToPropKey   // ToPropertyKey(Args[0])
	OpToPropKey2  // ToPropertyKey(Args[1]) after checking Args[0] is not null or undefined
	OpToObject    // ToObject(Args[0])
	OpIn          // Args[0] in Args[1]
	OpInstanceof  // Args[0] instanceof Args[1]
	OpDelete      // delete Args[0][Args[1]]
	OpPrivateIn   // #brand in obj
	OpGetField    // Args[0].atom
	OpGetLength   // Args[0].length
	OpPutField    // Args[0].atom = Args[1]
	OpGetElem     // Args[0][Args[1]]
	OpPutElem     // Args[0][Args[1]] = Args[2]
	OpDefineField // define own Args[0].atom = Args[1]; flags: 1 + its slot in a fused object literal, or 0
	OpDefineMethod
	OpDefineMethodComputed
	OpDefineArrayEl
	OpAppend
	OpSetName
	OpSetNameComputed
	OpSetHomeObject
	OpSetProto
	OpGetSuper
	OpGetSuperValue      // Args[1][Args[2]] with receiver Args[0]
	OpPutSuperValue      // Args[1][Args[2]] = Args[3] with receiver Args[0]
	OpCopyDataProperties // copy Args[1]'s own enumerable properties to Args[0], excluding Args[2]'s
	OpGetPrivateField
	OpPutPrivateField
	OpDefinePrivateField
	OpAddBrand
	OpCheckBrand
	OpPrivateSymbol
	OpGetGlobal
	OpGetGlobalUndef
	OpPutGlobal
	OpPutGlobalInit
	OpDefineGlobalVar
	OpCheckDefineGlobalVar
	OpDefineGlobalFunc
	OpDeleteGlobal
	OpMakeGlobalRef // reference object or undefined; Proj 1 is the property key
	OpMakeLocalRef  // Aux atom | index<<32 | kind<<48 (local, argument, closure)
	OpGetRefValue
	OpPutRefValue
	OpCall       // Args[0](...Args[1:]); Aux argc
	OpCallMethod // Args[0].call(Args[1], ...Args[2:]); Aux argc
	OpConstruct  // new Args[0](...Args[2:]) with new.target Args[1]; Aux argc
	OpApply      // Function.prototype.apply-like call; Aux magic
	OpNewObject
	OpNewArray // an array of Args; Aux count
	OpNewClosure
	OpSpecialObject // Aux kind (arguments, mapped arguments, home object, ...)
	OpRest          // rest parameter from argument Aux on
	OpRegexp
	OpDefineClass         // Proj 1 is the prototype
	OpDefineClassComputed // borrows the computed name before parent and constructor
	OpInitCtor
	OpCheckCtor
	OpCheckCtorReturn
	OpCheckObject
	OpForInStart
	OpForInNext // Proj 1 is done
	OpForOfStart
	OpForOfNext // Proj 1 is done, Proj 2 the iterator slot's new value
	OpIteratorGetValueDone
	OpIteratorNext
	OpIteratorCall
	OpIteratorClose
	OpIteratorCloseThrow // close an iterator while an exception unwinds

	// Speculation (O2, package mir/opt). A guard is a branch on one of
	// these conditions to a TermDeopt block or to a slow path; the loads
	// and stores below are only valid where such a guard dominates them.

	OpShapeOf        // shape_id of Args[0] if it is an object, else 0 (RepPtr)
	OpWordEq         // Args[0] (RepPtr) == uint32(Aux)
	OpTagIn          // whether Args[0]'s type is one of TypeSet Aux
	OpAssume         // Args[0], which a dominating guard proved to be of TypeSet Aux
	OpLoadSlot       // value of the data property at byte offset Aux of the prop array of object Args[0]
	OpLoadHolderSlot // value at offset Aux>>32 of the prop array of prototype uint32(Aux); Args[0] holds it alive
	OpStoreSlot      // store Args[1] at byte offset Aux of object Args[0]'s prop array, releasing the old value
	OpEpochOK        // whether Func.EpochGuards[Aux] holds for receiver Args[0] (see EpochGuard)
	OpCellValid      // whether the global constant cell at address Aux is valid
	// OpDeoptCount counts a deopt of the function in its bytecode's
	// aot_spec_budget (0 while speculated code is installed); at Aux>>32
	// it reverts the function to its fallback code (qjs_rt_deopt) and
	// re-arms the budget with Aux&0xffffffff. Only deopt blocks hold it,
	// before their TermDeopt (O2's invalidation policy).
	OpDeoptCount

	// Representations.

	OpToBool
	OpBox
	OpUnboxInt32
	OpUnboxFloat64

	// Control and runtime.

	OpInterruptPoll
	OpStackCheck
	OpCatch // the pending exception, at the start of an exception landing pad

	// Guards.

	OpCheckTag    // Args[0], deopting unless its type is in Aux
	OpDeoptIf     // deopt at the op's state if Args[0] (a Bool) is true
	OpStressCheck // whether the deopt stress mode deopts here (qjs_rt_deopt_stress_check)

	// Reference counting (inserted by the RC pass only).

	OpDup
	OpFree

	// Inlining (M4b).

	OpBitsNe // whether Args[0]'s bits differ from uint64(Aux) (an inlined callee's function object)
	// OpCFuncNe: whether Args[0], whose bits a dominating OpBitsNe proved
	// a C function's, is no longer it: its class or its u.cfunc signature
	// (uint64(Aux)) differs (the address was reused).
	OpCFuncNe
	OpMathF64 // Aux MathOp: Math.sqrt, ... of Args, or a JS_CFUNC_f_f[_f] (see MathOp)
	// OpConstObj: the object whose bits are uint64(Aux), a global
	// variable's value, which a dominating OpCellValid of its cell keeps
	// alive (or an immutable global const's); owned (a dup).
	OpConstObj

	// Loops and representations (O2, M4c: package mir/opt loop*.go and
	// repr*.go). Int32 ops take and give untagged int32s; a speculated
	// int32 op is an OK condition a guard branches on followed by the
	// wrapping op. Array ops act on a fast JS_CLASS_ARRAY that a dominating
	// OpArrayFastOK guard proved; they take the array as their first
	// operand so it stays alive while they use its storage (plan D10).

	OpI32Arith   // Args[0] op Args[1] wrapping (Aux BinaryOp: add, sub, mul, and, or, xor, shl, sar)
	OpI32ArithOK // whether Args[0] op Args[1] (Aux add, sub, mul) is exact: no int32 overflow, no -0
	OpI32NegOK   // whether -Args[0] is an int32 (not 0, whose negation is -0, nor INT32_MIN)
	OpI32Cmp     // Args[0] cmp Args[1] (Aux CompareOp; eq and neq also stand for === and !==)
	OpBoxDouble  // Box as a double, normalizing NaN but keeping integral doubles
	OpF64Cmp     // unboxed number comparison
	OpF64Arith   // Args[0] op Args[1] on unboxed numbers (Aux add, sub, mul, div)
	OpNumArith   // Args[0] op Args[1] on numbers (tagged, Aux add, sub, mul, div), boxed as the fast paths box
	OpNumCmp     // Args[0] cmp Args[1] on numbers (tagged, Aux CompareOp)
	OpIndexOK    // whether 0 <= Args[0] < Args[1] (int32s)
	// OpI32MulZeroOK is whether int32 product Args[0]*Args[1], whose
	// range makes it exact, is not -0 (a zero product with a negative
	// operand); Aux 1 says Args[0] is not negative.
	OpI32MulZeroOK
	// OpLoopRangeOK checks a loop's element accesses at its entry: with
	// the loop's trip test on an induction variable p (Args[0] its entry
	// value, Args[1] the bound) and an index q+d of another induction
	// variable (Args[2] its entry value), every index the loop can use is
	// in [0, Args[3]). Aux packs the test and the steps (LoopRange).
	OpLoopRangeOK
	// OpArrayDistinct compares tagged receiver bits before moving a
	// store past another array's loads.
	OpArrayDistinct

	OpArrayFastOK // whether Args[0] is a fast JS_CLASS_ARRAY object
	OpArrayNumsOK // whether every element of fast array Args[0] is a number (its aot_num_elems bit)
	OpArrayCount  // u.array.count of fast array Args[0]
	OpArrayValues // the element pointer of fast array Args[0]
	OpArrayLength // the length property of fast array Args[0] (a number)
	OpElemIsI32   // whether element Args[2] of Args[0] (values Args[1], in bounds) is an int32
	OpLoadElem    // element Args[2] of Args[0] (values Args[1]), in bounds
	OpLoadElemI32 // element Args[2] of Args[0] (values Args[1]), in bounds, known int32, untagged
	OpLoadElemNum // element Args[2] of Args[0] (values Args[1]), in bounds, known a number
	// OpStoreElem replaces element Args[2] of Args[0] (values Args[1])
	// with Args[3], in bounds. With Aux 1, the old and new elements are
	// known numbers. Otherwise clear aot_num_elems unless storing a number.
	OpStoreElem
	// OpArrayPreExtend appends zeros to fast array Args[0] until it has
	// Args[1] elements (a countdown fill's pre-extension, baseline's
	// emitCountdownPreExtend), and reports whether it did; false leaves
	// the array fast, possibly longer, with zeros the fill overwrites.
	OpArrayPreExtend
	OpNumToInt32 // ToInt32 of number Args[0] (exact for every number, NaN and infinities 0)

	// Constructor templates and escape analysis (O2, M4d: package mir/opt
	// escape*.go).

	// OpCtorOK: whether constructor Args[0] still creates its objects as
	// the template of Func.Ctors[Aux] does (see CtorGuard).
	OpCtorOK
	// OpAllocObj: a new plain object of layout Func.Layouts[Aux] with
	// prototype Args[0] (borrowed, which the layout's Proto names) and
	// property values Args[1:] (borrowed: the object takes references of
	// its own). It deopts at its state when the allocation fails (the
	// interpreter then makes the object, or throws).
	OpAllocObj

	// Array.prototype.push and pop (O2, M4.5: opt.Intrinsics).

	// OpArrayPushOK: whether Args[0] is a fast, extensible JS_CLASS_ARRAY
	// with the realm's standard prototype and a writable length equal to
	// its count, with room for one more element, which it makes by
	// reallocating the elements (qjs_rt_arr_reserve) when full; the
	// reallocation leaves the array as it was (FHiddenWrites).
	OpArrayPushOK
	// OpArrayPush appends Args[1] to the array Args[0] (that OpArrayPushOK
	// accepted, with nothing between) and returns its new length.
	OpArrayPush
	// OpArrayPopOK: whether Args[0] is a fast JS_CLASS_ARRAY with the
	// realm's standard prototype and a writable length equal to its
	// count.
	OpArrayPopOK
	// OpArrayPop removes the last element of the array Args[0] (that
	// OpArrayPopOK accepted, with nothing between) and returns it, or
	// undefined when it is empty.
	OpArrayPop

	// OpCharCodeAtOK accepts a flat string (including the cached string
	// of a linearized rope) and an int32 index.
	// OpCharCodeAt then returns the UTF-16 code unit, or NaN out of bounds.
	OpCharCodeAtOK
	OpCharCodeAt
	// OpIsBytecodeFunc tests the target of Function.prototype.call.
	OpIsBytecodeFunc

	// OpCheckNumElems and OpCheckFloat64Array produce
	// views (pointer and length) borrowed for the duration of the call.
	// Only the kernel lowerer handles these ops, before RC or JS codegen.
	OpCheckNumElems
	OpCheckFloat64Array
	OpKernelLen
	OpLoadElemF64
	OpStoreElemF64
	OpKernelScalar // Aux is the numeric IR opcode
	OpKernelCall   // Aux is the direct callee index

	NumOps
)

// BinaryOp is the Aux of OpBinary.
type BinaryOp uint8

// Binary operators.
const (
	BinAdd BinaryOp = iota
	BinSub
	BinMul
	BinDiv
	BinMod
	BinPow
	BinShl
	BinSar
	BinShr
	BinAnd
	BinOr
	BinXor
	numBinaryOps
)

var binaryNames = [numBinaryOps]string{
	"add", "sub", "mul", "div", "mod", "pow", "shl", "sar", "shr", "and", "or", "xor",
}

// CompareOp is the Aux of OpCompare.
type CompareOp uint8

// Comparison operators.
const (
	CmpLt CompareOp = iota
	CmpLte
	CmpGt
	CmpGte
	CmpEq
	CmpNeq
	numCompareOps
)

var compareNames = [numCompareOps]string{"lt", "lte", "gt", "gte", "eq", "neq"}

// UnaryOp is the Aux of OpUnary and OpPostIncDec.
type UnaryOp uint8

// Unary operators.
const (
	UnNeg UnaryOp = iota
	UnPlus
	UnInc
	UnDec
	UnBitNot
	numUnaryOps
)

var unaryNames = [numUnaryOps]string{"neg", "plus", "inc", "dec", "bitnot"}

// TestOp is the Aux of OpTypeTest.
type TestOp uint8

// Type tests.
const (
	TestUndefined TestOp = iota
	TestNull
	TestNullish
	TestTypeofUndefined
	TestTypeofFunction
	numTestOps
)

var testNames = [numTestOps]string{"isundef", "isnull", "isnullish", "typeofundef", "typeoffunc"}

// auxLimit is the exclusive upper bound of Aux for the enum aux kinds.
var auxLimit = map[AuxKind]int64{
	AuxBool:    2,
	AuxBinary:  int64(numBinaryOps),
	AuxCompare: int64(numCompareOps),
	AuxUnary:   int64(numUnaryOps),
	AuxTest:    int64(numTestOps),
}

// SiteUse says whether an op carries an IC site number (Value.Site).
type SiteUse uint8

// Site uses.
const (
	SiteNone     SiteUse = iota // Site must be -1
	SiteOptional                // Site may be set
	SiteRequired                // Site must be set
)

// Variadic marks OpInfo.Args of an op with a variable operand count.
const Variadic = -1

// OpInfo is the metadata of one op.
type OpInfo struct {
	Name string
	// Args is the exact operand count, or Variadic (at least MinArgs).
	Args    int
	MinArgs int
	// ArgRep is the representation of every operand; RepNone means any
	// representation but RepNone (see also checkArgs).
	ArgRep Rep
	// Result is the representation of the result (RepNone: no result).
	Result Rep
	// Type is the result's type upper bound.
	Type TypeSet
	// Extra are the types of results 1.. (read with OpProj).
	Extra []TypeSet
	// Reads and Writes are the heap categories (after the implications of
	// the flags; see init).
	Reads, Writes Effects
	Flags         Flags
	// Own is the ownership of each operand; a variadic op's last entry
	// covers the rest. Missing entries are Borrow.
	Own []Own
	// ResOwn is the ownership of the result; ResFrom is the operand of
	// ResBorrowArg.
	ResOwn  ResOwn
	ResFrom int
	Aux     AuxKind
	Site    SiteUse
	// Pure ops can be removed when unused and freely moved (no effects, no
	// flags).
	Pure bool

	// observable is the declared Writes before the implications, minus the
	// unobservable categories: what the checkpoint invariant forbids.
	observable Effects
}

// OperandOwn returns the ownership of operand i.
func (in *OpInfo) OperandOwn(i int) Own {
	if len(in.Own) == 0 {
		return Borrow
	}

	if i >= len(in.Own) {
		return in.Own[len(in.Own)-1]
	}

	return in.Own[i]
}

// Results is the number of results of the op: 0 for RepNone ops, else 1
// plus len(Extra).
func (in *OpInfo) Results() int {
	if in.Result == RepNone {
		return 0
	}

	return 1 + len(in.Extra)
}

// ObservableWrites is what the op writes that a resumed interpreter could
// observe: every category for ops that may run JavaScript.
func (in *OpInfo) ObservableWrites() Effects {
	return in.observable
}

const (
	js   = FMayThrow | FMayRunJS
	thr  = FMayThrow
	cons = Consume
	borr = Borrow
)

// OpTable is indexed by Op.
var OpTable = normalizeOps([NumOps]OpInfo{
	OpInvalid: {Name: "invalid"},
	OpCheckNumElems: {Name: "checknumelems", Args: 1, Aux: AuxInt, ArgRep: RepTagged, Result: RepPtr,
		Reads: EElements | EElemValues},
	OpCheckFloat64Array: {Name: "checkfloat64array", Args: 1, Aux: AuxInt,
		ArgRep: RepTagged, Result: RepPtr, Reads: EElements},
	OpKernelLen: {Name: "kernellen", Args: 1, ArgRep: RepPtr, Result: RepFloat64, Type: TNumber, Pure: true},
	OpLoadElemF64: {Name: "loadelemf64", Args: 2, Aux: AuxInt,
		Result: RepFloat64, Type: TNumber, Reads: EElemValues},
	OpStoreElemF64: {Name: "storeelemf64", Args: 3, Writes: EElemValues},
	OpKernelScalar: {Name: "kernelscalar", Args: Variadic, Aux: AuxInt, Pure: true},
	OpKernelCall:   {Name: "kernelcall", Args: Variadic, Aux: AuxInt, Reads: EElemValues, Writes: EElemValues},

	OpParam: {Name: "param", Result: RepTagged, Type: TJS, ResOwn: ResBorrowFrame, Aux: AuxInt, Pure: true},
	OpThis:  {Name: "this", Result: RepTagged, Type: TJS, ResOwn: ResBorrowFrame, Pure: true},
	OpNewTarget: {Name: "newtarget", Result: RepTagged, Type: TUndefined | TObject, ResOwn: ResBorrowFrame,
		Pure: true},
	OpFuncObj:          {Name: "funcobj", Result: RepTagged, Type: TObject, ResOwn: ResBorrowFrame, Pure: true},
	OpArgCount:         {Name: "argc", Result: RepInt32, Type: TInt32, Pure: true},
	OpConstUndef:       constant("undef", TUndefined, AuxNone),
	OpConstNull:        constant("null", TNull, AuxNone),
	OpConstUninit:      constant("uninit", TUninit, AuxNone),
	OpConstBool:        constant("constbool", TBool, AuxBool),
	OpConstInt32:       constant("int", TInt32, AuxInt),
	OpConstFloat64:     constant("float", TNumber, AuxFloat),
	OpConstBigInt32:    constant("bigint", TBigInt, AuxInt),
	OpConstEmptyString: constant("emptystr", TString, AuxNone),
	// An atom's string may have to be allocated (integer atoms).
	OpConstAtom: {Name: "atom", Result: RepTagged, Type: TString | TSymbol, ResOwn: ResOwned, Aux: AuxAtom,
		Writes: EAlloc, Flags: thr},
	OpConstPool: constant("cpool", TJS, AuxCPool),

	OpPhi:  {Name: "phi", Args: Variadic, Result: RepTagged, Type: TAny, Own: []Own{cons}, ResOwn: ResOwned, Pure: true},
	OpProj: {Name: "proj", Args: 1, Result: RepTagged, Type: TAny, ResOwn: ResOwned, Aux: AuxProj, Pure: true},

	OpInitLocalRef: {Name: "initlocalref", Args: 1, ArgRep: RepTagged, Own: []Own{cons}, Aux: AuxSlot,
		Writes: EVarRefs | EAlloc, Flags: thr},
	OpLoadLocalRef: {Name: "loadlocalref", Result: RepTagged, Type: TAny, ResOwn: ResBorrowHeap, Aux: AuxSlot,
		Reads: EVarRefs},
	OpStoreLocalRef: {Name: "storelocalref", Args: 1, ArgRep: RepTagged, Own: []Own{cons}, Aux: AuxSlot,
		Writes: EVarRefs, Flags: FMayRelease},
	OpCloseLocalRef: {Name: "closelocalref", Aux: AuxSlot, Reads: EVarRefs, Writes: EVarRefs | EAlloc, Flags: thr},
	OpLoadClosure: {Name: "loadclosure", Result: RepTagged, Type: TAny, ResOwn: ResBorrowHeap, Aux: AuxClosure,
		Reads: EVarRefs},
	OpStoreClosure: {Name: "storeclosure", Args: 1, ArgRep: RepTagged, Own: []Own{cons}, Aux: AuxClosure,
		Writes: EVarRefs, Flags: FMayRelease},
	OpCheckInit: {Name: "checkinit", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TJS,
		ResOwn: ResBorrowArg, Aux: AuxVarCheck, Flags: thr},
	OpCheckNotInit: {Name: "checknotinit", Args: 1, ArgRep: RepTagged, Aux: AuxVarCheck, Flags: thr},
	OpToThis: {Name: "tothis", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TObject, ResOwn: ResOwned,
		Reads: EGlobals, Writes: EAlloc, Flags: thr},

	OpBinary:  consuming(generic("binary", 2, TNumeric|TString, AuxBinary)),
	OpCompare: generic("compare", 2, TBool, AuxCompare),
	OpStrictEq: {Name: "stricteq", Args: 2, ArgRep: RepTagged, Result: RepTagged, Type: TBool, ResOwn: ResOwned,
		Aux: AuxBool, Flags: thr},
	OpUnary:      consuming(generic("unary", 1, TNumeric, AuxUnary)),
	OpPostIncDec: consuming(withExtra(generic("postincdec", 1, TNumeric, AuxUnary), TNumeric)),
	OpLNot:       {Name: "lnot", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TBool, ResOwn: ResOwned, Pure: true},
	OpTypeTest: {Name: "typetest", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TBool, ResOwn: ResOwned,
		Aux: AuxTest, Pure: true},
	OpTypeof: {Name: "typeof", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TString, ResOwn: ResOwned,
		Own: []Own{cons}, Flags: thr},
	OpToPropKey:  consuming(generic("topropkey", 1, TJS, AuxNone)),
	OpToPropKey2: withOwn(generic("topropkey2", 2, TJS, AuxNone), []Own{borr, cons}),
	OpToObject: {Name: "toobject", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TObject, ResOwn: ResOwned,
		Own: []Own{cons}, Writes: EAlloc, Flags: thr},
	OpIn:         consuming(generic("in", 2, TBool, AuxNone)),
	OpInstanceof: withSite(generic("instanceof", 2, TBool, AuxNone), SiteRequired),
	OpDelete:     consuming(generic("delete", 2, TBool, AuxNone)),
	OpPrivateIn: {Name: "privatein", Args: 2, ArgRep: RepTagged, Result: RepTagged, Type: TBool, ResOwn: ResOwned,
		Own: []Own{cons}, Reads: EObjSlots, Flags: thr},
	OpGetField:             withSite(generic("getfield", 1, TJS, AuxAtom), SiteRequired),
	OpGetLength:            withSite(generic("getlength", 1, TJS, AuxNone), SiteRequired),
	OpPutField:             withSite(effect("putfield", 2, []Own{borr, cons}, AuxAtom), SiteRequired),
	OpGetElem:              generic("getelem", 2, TJS, AuxNone),
	OpPutElem:              effect("putelem", 3, []Own{borr, borr, cons}, AuxNone),
	OpDefineField:          effect("definefield", 2, []Own{borr, cons}, AuxAtomFlags),
	OpDefineMethod:         effect("definemethod", 2, []Own{borr, cons}, AuxAtomFlags),
	OpDefineMethodComputed: effect("definemethodcomputed", 3, []Own{borr, cons, cons}, AuxInt),
	// Ops that define properties on existing objects change their layout
	// (EShapesProto): defining an element can also turn a fast array into
	// a generic one.
	OpDefineArrayEl: {Name: "definearrayel", Args: 3, ArgRep: RepTagged, Own: []Own{borr, borr, cons},
		Writes: EElements | EArrayLen | EObjSlots | EShapesProto | EAlloc, Flags: thr},
	OpAppend: withOwn(generic("append", 3, TJS, AuxNone), []Own{borr, borr, cons}),
	OpSetName: {Name: "setname", Args: 1, ArgRep: RepTagged, Aux: AuxAtom,
		Writes: EObjSlots | EShapesProto | EAlloc, Flags: thr},
	OpSetNameComputed: {Name: "setnamecomputed", Args: 2, ArgRep: RepTagged,
		Writes: EObjSlots | EShapesProto | EAlloc, Flags: thr},
	OpSetHomeObject: {Name: "sethomeobject", Args: 2, ArgRep: RepTagged, Writes: EObjSlots},
	OpSetProto: {Name: "setproto", Args: 2, ArgRep: RepTagged, Own: []Own{borr, cons}, Writes: EShapesProto,
		Flags: thr},
	OpGetSuper: {Name: "getsuper", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TObject | TNull,
		Own: []Own{cons}, ResOwn: ResOwned, Reads: EShapesProto, Flags: thr},
	OpGetSuperValue:      consuming(generic("getsupervalue", 3, TJS, AuxNone)),
	OpPutSuperValue:      consuming(effect("putsupervalue", 4, nil, AuxNone)),
	OpCopyDataProperties: effect("copydataproperties", 3, nil, AuxNone),
	OpGetPrivateField: {Name: "getprivatefield", Args: 2, ArgRep: RepTagged, Result: RepTagged, Type: TJS,
		Own: []Own{cons}, ResOwn: ResOwned, Reads: EObjSlots, Flags: thr},
	OpPutPrivateField: {Name: "putprivatefield", Args: 3, ArgRep: RepTagged, Own: []Own{cons},
		Writes: EObjSlots, Flags: thr},
	OpDefinePrivateField: {Name: "defineprivatefield", Args: 3, ArgRep: RepTagged, Own: []Own{borr, cons, cons},
		Writes: EObjSlots | EShapesProto | EAlloc, Flags: thr},
	OpAddBrand: {Name: "addbrand", Args: 2, ArgRep: RepTagged, Own: []Own{cons},
		Writes: EObjSlots | EShapesProto | EAlloc, Flags: thr},
	OpCheckBrand: {Name: "checkbrand", Args: 2, ArgRep: RepTagged, Reads: EObjSlots, Flags: thr},
	OpPrivateSymbol: {Name: "privatesymbol", Result: RepTagged, Type: TSymbol, ResOwn: ResOwned, Aux: AuxAtom,
		Writes: EAlloc, Flags: thr},
	OpGetGlobal:      withSite(generic("getglobal", 0, TJS, AuxAtom), SiteRequired),
	OpGetGlobalUndef: withSite(generic("getglobalundef", 0, TJS, AuxAtom), SiteRequired),
	OpPutGlobal:      withSite(effect("putglobal", 1, []Own{cons}, AuxAtom), SiteRequired),
	OpPutGlobalInit: {Name: "putglobalinit", Args: 1, ArgRep: RepTagged, Own: []Own{cons}, Aux: AuxAtom,
		Reads: EGlobals, Writes: EGlobals, Flags: thr},
	OpDefineGlobalVar: {Name: "defineglobalvar", Aux: AuxAtomFlags, Reads: EGlobals,
		Writes: EGlobals | EShapesProto | EAlloc, Flags: thr},
	OpCheckDefineGlobalVar: {Name: "checkdefineglobalvar", Aux: AuxAtomFlags, Reads: EGlobals | EShapesProto, Flags: thr},
	OpDefineGlobalFunc: {Name: "defineglobalfunc", Args: 1, ArgRep: RepTagged, Own: []Own{cons}, Aux: AuxAtomFlags,
		Reads: EGlobals, Writes: EGlobals | EShapesProto | EAlloc, Flags: thr},
	OpDeleteGlobal:  generic("deleteglobal", 0, TBool, AuxAtom),
	OpMakeGlobalRef: withExtra(generic("makeglobalref", 0, TJS, AuxAtom), TJS),
	OpMakeLocalRef:  withExtra(generic("makelocalref", 0, TObject, AuxAtomFlags), TJS),
	OpGetRefValue:   generic("getrefvalue", 2, TJS, AuxNone),
	OpPutRefValue:   effect("putrefvalue", 3, []Own{cons}, AuxNone),
	OpCall:          consuming(withSite(variadic(generic("call", Variadic, TJS, AuxInt), 1), SiteOptional)),
	OpCallMethod:    consuming(variadic(generic("callmethod", Variadic, TJS, AuxInt), 2)),
	OpConstruct:     consuming(variadic(generic("construct", Variadic, TObject, AuxInt), 2)),
	OpApply:         consuming(generic("apply", 3, TJS, AuxInt)),
	OpNewObject: {Name: "newobject", Result: RepTagged, Type: TObject, ResOwn: ResOwned, Site: SiteOptional,
		Writes: EAlloc, Flags: thr},
	OpNewArray: {Name: "newarray", Args: Variadic, ArgRep: RepTagged, Result: RepTagged, Type: TObject,
		Own: []Own{cons}, ResOwn: ResOwned, Aux: AuxInt, Writes: EAlloc, Flags: thr},
	OpNewClosure: {Name: "newclosure", Result: RepTagged, Type: TObject, ResOwn: ResOwned, Aux: AuxCPool,
		Reads: EVarRefs, Writes: EAlloc | EVarRefs, Flags: thr},
	OpSpecialObject: {Name: "specialobject", Result: RepTagged, Type: TJS, ResOwn: ResOwned, Aux: AuxInt,
		Reads: EVarRefs, Writes: EAlloc | EVarRefs, Flags: thr | FObservesFrames},
	OpRest: {Name: "rest", Result: RepTagged, Type: TObject, ResOwn: ResOwned, Aux: AuxInt,
		Writes: EAlloc, Flags: thr},
	OpRegexp: {Name: "regexp", Args: 2, ArgRep: RepTagged, Result: RepTagged, Type: TObject, ResOwn: ResOwned,
		Own: []Own{cons}, Writes: EAlloc, Flags: thr},
	OpDefineClass: withExtra(consuming(generic("defineclass", 2, TObject, AuxAtomFlags)), TObject),
	OpDefineClassComputed: withExtra(withOwn(generic("defineclasscomputed", 3, TObject, AuxAtomFlags),
		[]Own{borr, cons, cons}), TObject),
	OpInitCtor:  generic("initctor", 0, TObject, AuxNone),
	OpCheckCtor: {Name: "checkctor", Args: 1, ArgRep: RepTagged, Flags: thr},
	OpCheckCtorReturn: {Name: "checkctorreturn", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TBool,
		ResOwn: ResOwned, Flags: thr},
	OpCheckObject:          {Name: "checkobject", Args: 1, ArgRep: RepTagged, Flags: thr},
	OpForInStart:           consuming(generic("forinstart", 1, TObject, AuxNone)),
	OpForInNext:            withExtra(generic("forinnext", 1, TJS, AuxNone), TBool),
	OpForOfStart:           withExtra(consuming(generic("forofstart", 1, TJS, AuxNone)), TJS),
	OpForOfNext:            withExtra(withOwn(generic("forofnext", 2, TJS, AuxNone), []Own{cons, borr}), TBool, TJS),
	OpIteratorGetValueDone: withExtra(consuming(generic("iteratorgetvaluedone", 1, TJS, AuxNone)), TBool),
	OpIteratorNext:         consuming(generic("iteratornext", 3, TJS, AuxNone)),
	OpIteratorCall:         withExtra(withOwn(generic("iteratorcall", 2, TJS, AuxInt), []Own{borr, cons}), TBool),
	OpIteratorClose:        withOwn(effect("iteratorclose", 1, nil, AuxNone), []Own{cons}),
	OpIteratorCloseThrow:   {Name: "iteratorclosethrow", Args: 1, ArgRep: RepTagged, Own: []Own{cons}, Flags: FMayRunJS},

	// The shape of a held object only changes through ops that write
	// EShapesProto (MayRunJS ones included); a release never does.
	OpShapeOf: {Name: "shapeof", Args: 1, ArgRep: RepTagged, Result: RepPtr, Type: TNone, Reads: EShapesProto},
	OpWordEq:  {Name: "wordeq", Args: 1, ArgRep: RepPtr, Result: RepBool, Type: TBool, Aux: AuxInt, Pure: true},
	OpTagIn:   {Name: "tagin", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool, Aux: AuxTypes, Pure: true},
	// Not Pure: it must stay below the guard that proves it.
	OpAssume: {Name: "assume", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TAny, ResOwn: ResBorrowArg,
		Aux: AuxTypes},
	// The loads dup the value: a borrow of a property would end at a
	// release of its object, which Clobbers does not see.
	OpLoadSlot: {Name: "loadslot", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TJS, ResOwn: ResOwned,
		Aux: AuxInt, Reads: EObjSlots},
	OpLoadHolderSlot: {Name: "loadholderslot", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TJS,
		ResOwn: ResOwned, Aux: AuxInt, Reads: EObjSlots},
	OpStoreSlot: {Name: "storeslot", Args: 2, ArgRep: RepTagged, Own: []Own{borr, cons}, Aux: AuxInt,
		Writes: EObjSlots, Flags: FMayRelease},
	// Revalidation (qjs_rt_spec_revalidate) reads live objects and writes
	// only the cell, which caches the answer: no observable effect.
	OpEpochOK: {Name: "epochok", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool, Aux: AuxEpochGuard,
		Reads: EShapesProto | EProtoEpoch},
	OpCellValid: {Name: "cellvalid", Result: RepBool, Type: TBool, Aux: AuxInt, Reads: EGlobals},
	// The bytecode's tiering fields are not JavaScript state: ECurPC
	// keeps the op (DCE) without an observable write before the deopt.
	OpDeoptCount: {Name: "deoptcount", Aux: AuxInt, Writes: ECurPC},

	OpToBool:       {Name: "tobool", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool, Pure: true},
	OpBox:          {Name: "box", Args: 1, Result: RepTagged, Type: TNumber | TBool, ResOwn: ResOwned, Pure: true},
	OpUnboxInt32:   {Name: "unboxi32", Args: 1, ArgRep: RepTagged, Result: RepInt32, Type: TInt32, Pure: true},
	OpUnboxFloat64: {Name: "unboxf64", Args: 1, ArgRep: RepTagged, Result: RepFloat64, Type: TNumber, Pure: true},

	OpInterruptPoll: {Name: "interruptpoll", Flags: thr | FUncatchable},
	OpStackCheck:    {Name: "stackcheck", Flags: thr},
	OpCatch:         {Name: "catch", Result: RepTagged, Type: TJS, ResOwn: ResOwned, Reads: EExcState, Writes: EExcState},

	OpCheckTag: {Name: "checktag", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TAny, ResOwn: ResBorrowArg,
		Aux: AuxTypes, Flags: FMayDeopt},
	OpDeoptIf: {Name: "deoptif", Args: 1, ArgRep: RepBool, Flags: FMayDeopt},
	// The PRNG state it advances is not observable: no effects, but not
	// Pure either (each check is a separate draw).
	OpStressCheck: {Name: "stresscheck", Result: RepBool, Type: TBool},

	OpDup:  {Name: "dup", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TAny, ResOwn: ResOwned},
	OpFree: {Name: "free", Args: 1, ArgRep: RepTagged, Own: []Own{cons}, Flags: FMayRelease},

	OpBitsNe:   {Name: "bitsne", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool, Aux: AuxInt, Pure: true},
	OpCFuncNe:  {Name: "cfuncne", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool, Aux: AuxInt, Pure: true},
	OpConstObj: {Name: "constobj", Result: RepTagged, Type: TObject, ResOwn: ResOwned, Aux: AuxInt},
	OpMathF64: {
		Name: "mathf64", Args: Variadic, MinArgs: 1, ArgRep: RepFloat64, Result: RepFloat64, Type: TNumber,
		Aux: AuxInt, Pure: true,
	},

	OpI32Arith: {Name: "i32arith", Args: 2, ArgRep: RepInt32, Result: RepInt32, Type: TInt32, Aux: AuxBinary,
		Pure: true},
	OpI32ArithOK: {Name: "i32arithok", Args: 2, ArgRep: RepInt32, Result: RepBool, Type: TBool, Aux: AuxBinary,
		Pure: true},
	OpI32NegOK: {Name: "i32negok", Args: 1, ArgRep: RepInt32, Result: RepBool, Type: TBool, Pure: true},
	OpI32Cmp: {Name: "i32cmp", Args: 2, ArgRep: RepInt32, Result: RepBool, Type: TBool, Aux: AuxCompare,
		Pure: true},
	OpBoxDouble: {Name: "boxdouble", Args: 1, ArgRep: RepFloat64, Result: RepTagged, Type: TDouble, ResOwn: ResOwned,
		Pure: true},
	OpF64Cmp: {Name: "f64cmp", Args: 2, ArgRep: RepFloat64, Result: RepBool, Type: TBool, Aux: AuxCompare, Pure: true},
	OpF64Arith: {Name: "f64arith", Args: 2, ArgRep: RepFloat64, Result: RepFloat64, Type: TNumber, Aux: AuxBinary,
		Pure: true},
	OpNumArith: {Name: "numarith", Args: 2, ArgRep: RepTagged, Result: RepTagged, Type: TNumber, ResOwn: ResOwned,
		Aux: AuxBinary, Pure: true},
	OpNumCmp: {Name: "numcmp", Args: 2, ArgRep: RepTagged, Result: RepBool, Type: TBool, Aux: AuxCompare,
		Pure: true},
	OpI32MulZeroOK: {Name: "i32mulzerook", Args: 2, ArgRep: RepInt32, Result: RepBool, Type: TBool,
		Aux: AuxInt, Pure: true},
	OpIndexOK:     {Name: "indexok", Args: 2, ArgRep: RepInt32, Result: RepBool, Type: TBool, Pure: true},
	OpLoopRangeOK: {Name: "looprangeok", Args: 4, ArgRep: RepInt32, Result: RepBool, Type: TBool, Aux: AuxInt, Pure: true},
	OpArrayDistinct: {Name: "arraydistinct", Args: 2, ArgRep: RepTagged, Result: RepBool, Type: TBool,
		Pure: true},
	OpArrayFastOK: {Name: "arrayfastok", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool,
		Reads: EElements | EShapesProto},
	OpArrayNumsOK: {Name: "arraynumsok", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool,
		Reads: EElemValues},
	OpArrayCount:  {Name: "arraycount", Args: 1, ArgRep: RepTagged, Result: RepInt32, Type: TInt32, Reads: EElements},
	OpArrayValues: {Name: "arrayvalues", Args: 1, ArgRep: RepTagged, Result: RepPtr, Type: TNone, Reads: EElements},
	OpArrayLength: {Name: "arraylength", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TNumber,
		ResOwn: ResOwned, Reads: EArrayLen},
	// With Aux 1 a float64 element holding an int32 (not -0) is made
	// that int32 in place (the same JavaScript value) and passes.
	OpElemIsI32: {Name: "elemisi32", Args: 3, Result: RepBool, Type: TBool, Aux: AuxInt, Reads: EElemValues},
	// The element is dup'd: a borrow would end when the array is
	// released, which Clobbers does not see (as OpLoadSlot).
	OpLoadElem:    {Name: "loadelem", Args: 3, Result: RepTagged, Type: TJS, ResOwn: ResOwned, Reads: EElemValues},
	OpLoadElemI32: {Name: "loadelemi32", Args: 3, Result: RepInt32, Type: TInt32, Reads: EElemValues},
	OpLoadElemNum: {Name: "loadelemnum", Args: 3, Result: RepTagged, Type: TNumber, ResOwn: ResOwned,
		Reads: EElemValues},
	OpStoreElem: {Name: "storeelem", Args: 4, Aux: AuxBool, Own: []Own{borr, borr, borr, cons}, Writes: EElemValues,
		Flags: FMayRelease},
	OpArrayPreExtend: {Name: "arraypreextend", Args: 2, Result: RepBool, Type: TBool,
		Reads: EElements, Writes: EElements | EArrayLen | EAlloc, Flags: thr},
	OpNumToInt32: {Name: "numtoi32", Args: 1, ArgRep: RepTagged, Result: RepInt32, Type: TInt32, Pure: true},

	// Revalidation (qjs_rt_ctor_revalidate) writes only the cell, as
	// OpEpochOK's.
	OpCtorOK: {Name: "ctorok", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool, Aux: AuxInt,
		Reads: EShapesProto | EProtoEpoch | EObjSlots},
	OpAllocObj: {Name: "allocobj", Args: Variadic, MinArgs: 1, ArgRep: RepTagged, Result: RepTagged, Type: TObject,
		ResOwn: ResOwned, Aux: AuxInt, Writes: EAlloc, Flags: FMayDeopt},

	OpArrayPushOK: {Name: "arraypushok", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool,
		Reads: EElements | EShapesProto | EArrayLen, Writes: EElements | EAlloc, Flags: FHiddenWrites},
	// The array takes a reference of its own to the value.
	OpArrayPush: {Name: "arraypush", Args: 2, ArgRep: RepTagged, Result: RepTagged, Type: TInt32,
		Reads: EElements | EArrayLen, Writes: EElements | EArrayLen},
	OpArrayPopOK: {Name: "arraypopok", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool,
		Reads: EElements | EShapesProto | EArrayLen},
	OpArrayPop: {Name: "arraypop", Args: 1, ArgRep: RepTagged, Result: RepTagged, Type: TJS, ResOwn: ResOwned,
		Reads: EElements | EArrayLen, Writes: EElements | EArrayLen},
	OpCharCodeAtOK:   {Name: "charcodeatok", Args: 2, ArgRep: RepTagged, Result: RepBool, Type: TBool, Pure: true},
	OpCharCodeAt:     {Name: "charcodeat", Args: 2, ArgRep: RepTagged, Result: RepTagged, Type: TNumber, Pure: true},
	OpIsBytecodeFunc: {Name: "isbytecodefunc", Args: 1, ArgRep: RepTagged, Result: RepBool, Type: TBool, Pure: true},
})

// constant is a constant op: borrowed from the function (see
// ResBorrowFrame), pure.
func constant(name string, typ TypeSet, aux AuxKind) OpInfo {
	return OpInfo{Name: name, Result: RepTagged, Type: typ, ResOwn: ResBorrowFrame, Aux: aux, Pure: true}
}

// generic is a runtime-helper op that may run JavaScript and returns an
// owned value (or nothing if typ is TNone).
func generic(name string, nargs int, typ TypeSet, aux AuxKind) OpInfo {
	in := OpInfo{Name: name, Args: nargs, ArgRep: RepTagged, Aux: aux, Flags: js}
	if typ != TNone {
		in.Result, in.Type, in.ResOwn = RepTagged, typ, ResOwned
	}

	return in
}

// effect is a runtime-helper op without a result that may run JavaScript.
func effect(name string, nargs int, own []Own, aux AuxKind) OpInfo {
	in := generic(name, nargs, TNone, aux)
	in.Own = own

	return in
}

func withSite(in OpInfo, s SiteUse) OpInfo {
	in.Site = s

	return in
}

func withExtra(in OpInfo, extra ...TypeSet) OpInfo {
	in.Extra = extra

	return in
}

// consuming makes every operand of in Consume.
func consuming(in OpInfo) OpInfo { return withOwn(in, []Own{cons}) }

func withOwn(in OpInfo, own []Own) OpInfo {
	in.Own = own

	return in
}

func variadic(in OpInfo, minArgs int) OpInfo {
	in.Args, in.MinArgs = Variadic, minArgs

	return in
}

// normalizeOps applies the implications of the flags to every op: running
// JavaScript reads and writes everything and may release objects; throwing
// writes cur_pc and the exception state and observes frames; allocating
// may release (GC); releasing writes proto_epoch.
func normalizeOps(table [NumOps]OpInfo) [NumOps]OpInfo {
	for op := range table {
		in := &table[op]

		if in.Writes&EElements != 0 {
			in.Writes |= EElemValues
		}

		in.observable = in.Writes &^ unobservable
		if in.Flags&FHiddenWrites != 0 {
			in.observable = 0
		}

		if in.Flags&FMayRunJS != 0 {
			in.Reads, in.Writes = EAll, EAll
			in.Flags |= FMayRelease | FObservesFrames
			in.observable = EAll &^ unobservable
		}

		if in.Flags&FMayThrow != 0 {
			in.Flags |= FObservesFrames
			in.Writes |= ECurPC | EExcState
		}

		if in.Writes&EAlloc != 0 {
			in.Flags |= FMayRelease
		}

		if in.Flags&FMayRelease != 0 {
			in.Writes |= EProtoEpoch
		}
	}

	return table
}

func (op Op) String() string {
	if op < NumOps && OpTable[op].Name != "" {
		return OpTable[op].Name
	}

	return "op?"
}

// Info returns the metadata of op.
func (op Op) Info() *OpInfo {
	if op >= NumOps {
		return &OpTable[OpInvalid]
	}

	return &OpTable[op]
}

// IsConst reports whether op is a constant (rematerializable, no operands).
func (op Op) IsConst() bool {
	switch op {
	case OpConstUndef, OpConstNull, OpConstUninit, OpConstBool, OpConstInt32, OpConstFloat64,
		OpConstBigInt32, OpConstEmptyString, OpConstPool:
		return true
	default:
		return false
	}
}
