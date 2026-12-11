package wasmgen

import (
	"errors"
	"fmt"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// noLocal marks a value without storage: a constant (rematerialized at
// each use), an Undef/Uninit/NoValue value, or a value nothing reads.
const noLocal = ^uint32(0)

// funcEmitter lowers one ir.Func.
type funcEmitter struct {
	m *moduleEmitter
	f *ir.Func
	c *code

	sig       FuncSig
	paramSlot []uint32 // first Wasm parameter of each ir parameter
	live      []bool   // by value ID: the value must be computed
	used      []bool   // by value ID: some live value or terminator reads it
	loc       []uint32 // by value ID: first local holding the value, or noLocal
	locals    []byte   // declared local types, after the parameters

	// Scratch locals for short-lived temporaries and parallel-copy cycles.
	scratchF0 uint32
	scratchF1 uint32
	scratchI0 uint32
	scratchI1 uint32

	// i64 scratch locals of the inline remainder (see fmod), declared only
	// when the function computes a %.
	scratchL0 uint32
	scratchL1 uint32
	scratchL2 uint32

	// i64 scratch local decoding plain Array (ir.ElemValue) elements,
	// declared only when the function accesses one.
	scratchV uint32

	// Reusable SIMD128 locals shared across innermost vectorized loops.
	vecStart     uint32
	vecI         uint32
	vecEnd       uint32
	vecShiftBase uint32
	vecBase      uint32
	vecLayouts   map[int]*vecLayout

	// Reusable i32 locals shared across innermost 4x-unrolled scalar loops.
	unrollI    uint32
	unrollEnd  uint32
	unrollStep uint32

	cfg *structure
	ctx []frame // enclosing control constructs, innermost last
}

func lowerFunc(m *moduleEmitter, f *ir.Func) (moduleFunc, error) {
	e := &funcEmitter{m: m, f: f, c: &code{}, sig: funcSig(f)}
	if len(e.sig.Params) > maxFuncParams {
		return moduleFunc{}, fmt.Errorf("%d Wasm parameters exceed the engine limit of %d",
			len(e.sig.Params), maxFuncParams)
	}

	e.assignParams()
	e.computeLiveness()

	cfg, err := analyze(m, f, e.live)
	if err != nil {
		return moduleFunc{}, err
	}

	e.cfg = cfg

	if err := e.assignLocals(); err != nil {
		return moduleFunc{}, err
	}

	if err := e.body(); err != nil {
		return moduleFunc{}, err
	}

	return moduleFunc{sig: e.sig, locals: e.locals, body: e.c}, nil
}

func (e *funcEmitter) assignParams() {
	e.paramSlot = make([]uint32, len(e.f.Params))

	var next uint32

	for i, p := range e.f.Params {
		e.paramSlot[i] = next

		switch p.Kind {
		case ir.KindNumber:
			next++
		case ir.KindArray:
			next += 2
		}
	}
}

// effectful reports whether v must run even when its result is unused: it
// may store, bail, call or advance the arena. A load bails at a NaN index
// in either OOB mode, so only an OOBNaN load at a non-NaN constant index
// is pure.
func effectful(v *ir.Value) bool {
	switch v.Op {
	case ir.OpArrayStore, ir.OpCall, ir.OpNewArray:
		return true
	case ir.OpArrayLoad:
		i := v.Args[1]
		if v.Args[0].Type.Elem == ir.ElemValue {
			return false // proven in bounds at entry: never bails
		}

		return v.OOB == ir.OOBBail || i.Op != ir.OpConstNum || i.Num != i.Num
	default:
		return false
	}
}

// computeLiveness marks the values that must be computed: effectful ones,
// terminator operands, and transitively their operands (phi operands
// included). Pure values nothing reads are not emitted.
func (e *funcEmitter) computeLiveness() {
	n := e.f.NumValues
	e.live = make([]bool, n)
	e.used = make([]bool, n)

	var work []*ir.Value

	mark := func(v *ir.Value) {
		if !e.live[v.ID] {
			e.live[v.ID] = true
			work = append(work, v)
		}
	}
	use := func(v *ir.Value) {
		if v != nil {
			e.used[v.ID] = true
			mark(v)
		}
	}

	for _, b := range e.f.Blocks {
		for _, v := range b.Insts {
			if effectful(v) {
				mark(v)
			}
		}

		t := &b.Term
		use(t.Cond)
		use(t.Value)

		for _, a := range t.Args {
			use(a)
		}
	}

	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]

		for _, a := range v.Args {
			use(a)
		}
	}
}

// stored reports whether v needs locals of its own: it is read, and it is
// neither a parameter (which lives in its parameter locals) nor a constant.
func (e *funcEmitter) stored(v *ir.Value) bool {
	return e.used[v.ID] && v.Op != ir.OpParam && v.Op != ir.OpConstNum && v.Op != ir.OpConstBool
}

// assignLocals gives every stored value its own locals. Layout after the
// parameters: the f64 values, two f64 scratch locals, the i32 values (bools,
// array ptr/len pairs), two i32 scratch locals, the arena save locals, and
// three i64 scratch locals if the function computes a %.
func (e *funcEmitter) assignLocals() error {
	f := e.f
	e.loc = make([]uint32, f.NumValues)
	base := uint32(len(e.sig.Params))

	var numF uint32

	for _, b := range f.Blocks {
		for _, list := range [2][]*ir.Value{b.Phis, b.Insts} {
			for _, v := range list {
				if e.stored(v) && v.Type.Kind == ir.KindNumber {
					numF++
				}
			}
		}
	}

	nextF := base
	nextI := base + numF + 2 // after the two f64 scratch locals

	for _, b := range f.Blocks {
		for _, list := range [2][]*ir.Value{b.Phis, b.Insts} {
			for _, v := range list {
				e.loc[v.ID] = noLocal

				switch {
				case v.Op == ir.OpParam:
					e.loc[v.ID] = e.paramSlot[v.Aux]
				case !e.stored(v):
				case v.Type.Kind == ir.KindNumber:
					e.loc[v.ID] = nextF
					nextF++
				case v.Type.Kind == ir.KindBool:
					e.loc[v.ID] = nextI
					nextI++
				case v.Type.Kind == ir.KindArray:
					e.loc[v.ID] = nextI
					nextI += 2
				}
			}
		}
	}

	e.scratchF0 = nextF
	e.scratchF1 = nextF + 1
	e.scratchI0 = nextI
	e.scratchI1 = nextI + 1
	nextI += 2

	nextI = e.cfg.assignArenaLocals(nextI)

	hasMod := e.computesMod()
	extraVecI, extraVecV := e.prepareVectorLocals(nextI, hasMod)

	if extraVecI > 0 {
		e.vecStart = nextI
		e.vecI = nextI + 1
		e.vecEnd = nextI + 2
		e.vecShiftBase = nextI + 3
		nextI += extraVecI
	}

	nextI += e.prepareUnrollLocals(nextI, hasMod, extraVecI > 0)

	firstL := nextI

	if hasMod {
		e.scratchL0, e.scratchL1, e.scratchL2 = nextI, nextI+1, nextI+2
		nextI += 3
	}

	if usesValueElems(f) {
		e.scratchV = nextI
		nextI++
	}

	firstV := nextI

	if extraVecV > 0 {
		e.vecBase = firstV
		nextI += extraVecV
	}

	// LocalBound is the contract the middle end relies on to skip functions
	// that would not fit; exceeding it is a bug in this package.
	if int(nextI) > LocalBound(f) {
		return fmt.Errorf("internal error: %d locals exceed LocalBound %d", nextI, LocalBound(f))
	}

	// The engine limit counts parameters and declared locals together.
	if nextI > maxFuncLocals {
		return fmt.Errorf("%d locals (parameters included) exceed the engine limit of %d", nextI, maxFuncLocals)
	}

	e.locals = make([]byte, 0, nextI-base)

	for i := base; i < nextI; i++ {
		t := tI32

		switch {
		case i < base+numF+2:
			t = tF64
		case i >= firstV:
			t = tV128
		case i >= firstL:
			t = tI64
		}

		e.locals = append(e.locals, t)
	}

	return nil
}

// computesMod reports whether some live % of the function is lowered to
// code (one of two constants folds to a constant).
func (e *funcEmitter) computesMod() bool {
	for _, b := range e.f.Blocks {
		for _, v := range b.Insts {
			if v.Op == ir.OpMod && e.live[v.ID] {
				return true
			}
		}
	}

	return false
}

// get pushes v: a constant, or the local(s) holding it (ptr then len for
// an array).
func (e *funcEmitter) get(v *ir.Value) {
	switch v.Op {
	case ir.OpConstNum:
		e.c.f64Const(v.Num)
	case ir.OpConstBool:
		e.c.i32Const(int32(v.Aux))
	default:
		e.c.localGet(e.loc[v.ID])

		if v.Type.Kind == ir.KindArray {
			e.c.localGet(e.loc[v.ID] + 1)
		}
	}
}

// ptr and length push an array's pointer or element count.
func (e *funcEmitter) ptr(a *ir.Value)    { e.c.localGet(e.loc[a.ID]) }
func (e *funcEmitter) length(a *ir.Value) { e.c.localGet(e.loc[a.ID] + 1) }

// set pops the single-slot result of v into its local, or drops it.
func (e *funcEmitter) set(v *ir.Value) {
	if l := e.loc[v.ID]; l != noLocal {
		e.c.localSet(l)

		return
	}

	e.c.op(opDrop)
}

// errUnsupported reports IR the lowering does not handle. Verify rejects
// all of it, so it indicates a mismatch between Verify and this package.
var errUnsupported = errors.New("unsupported IR")

// inst lowers one live non-phi value.
func (e *funcEmitter) inst(v *ir.Value) error {
	if op := f64Binary[v.Op]; op != 0 {
		e.get(v.Args[0])
		e.get(v.Args[1])
		e.c.op(op)
		e.set(v)

		return nil
	}

	if op := i32Bitwise[v.Op]; op != 0 {
		e.bitwise(v, op)

		return nil
	}

	switch v.Op {
	case ir.OpParam, ir.OpConstNum, ir.OpConstBool, ir.OpUndef, ir.OpUninit:
		// No code: params live in their parameter locals, constants are
		// rematerialized at each use, Undef and Uninit have no representation.
		return nil
	case ir.OpNeg:
		e.get(v.Args[0])
		e.c.op(opF64Neg)
	case ir.OpBitNot:
		e.toInt32(v.Args[0])
		e.c.i32Const(-1)
		e.c.op(opI32Xor, opF64ConvertI32S)
	case ir.OpMod:
		e.mod(v.Args[0], v.Args[1])
	case ir.OpPow:
		if e.m.fastMath {
			e.emitFastPow(v.Args[0], v.Args[1])
		} else {
			e.get(v.Args[0])
			e.get(v.Args[1])
			e.c.call(opCall, e.m.useHost(hostPow))
		}
	case ir.OpBoolEq:
		e.get(v.Args[0])
		e.get(v.Args[1])
		e.c.op(opI32Eq)
	case ir.OpBoolNe:
		e.get(v.Args[0])
		e.get(v.Args[1])
		e.c.op(opI32Ne)
	case ir.OpNot:
		e.get(v.Args[0])
		e.c.op(opI32Eqz)
	case ir.OpToBool:
		// Neither ±0 nor NaN: |a| > 0 is false exactly for those.
		e.get(v.Args[0])
		e.c.op(opF64Abs)
		e.c.f64Const(0)
		e.c.op(opF64Gt)
	case ir.OpBoolToNum:
		e.get(v.Args[0])
		e.c.op(opF64ConvertI32U)
	case ir.OpMath:
		return e.math(v)
	case ir.OpNewArray:
		e.newArray(v)

		return nil
	case ir.OpArrayLen:
		e.length(v.Args[0])
		e.c.op(opF64ConvertI32U)
	case ir.OpArrayLoad:
		e.load(v)
	case ir.OpArrayStore:
		e.store(v)

		return nil
	case ir.OpCall:
		e.call(v)

		return nil
	default:
		return fmt.Errorf("%w: v%d op %d", errUnsupported, v.ID, v.Op)
	}

	e.set(v)

	return nil
}

// f64Binary maps the ops that are a single f64 instruction over their two
// operands (arithmetic → f64, comparisons → i32 0/1, NaN giving false
// except for OpNe, exactly as ir.go specifies).
var f64Binary = [ir.NumOps]byte{
	ir.OpAdd: opF64Add,
	ir.OpSub: opF64Sub,
	ir.OpMul: opF64Mul,
	ir.OpDiv: opF64Div,
	ir.OpLt:  opF64Lt,
	ir.OpLe:  opF64Le,
	ir.OpGt:  opF64Gt,
	ir.OpGe:  opF64Ge,
	ir.OpEq:  opF64Eq,
	ir.OpNe:  opF64Ne,
}

// i32Bitwise maps the binary bitwise ops to their i32 instruction. Wasm
// shifts already mask the count with 31.
var i32Bitwise = [ir.NumOps]byte{
	ir.OpAnd: opI32And,
	ir.OpOr:  opI32Or,
	ir.OpXor: opI32Xor,
	ir.OpShl: opI32Shl,
	ir.OpSar: opI32ShrS,
	ir.OpShr: opI32ShrU,
}

// bitwise lowers ToInt32(a) op ToInt32(b); ToUint32 has the same bits.
func (e *funcEmitter) bitwise(v *ir.Value, op byte) {
	e.toInt32(v.Args[0])
	e.toInt32(v.Args[1])
	e.c.op(op)

	if v.Op == ir.OpShr {
		e.c.op(opF64ConvertI32U)
	} else {
		e.c.op(opF64ConvertI32S)
	}

	e.set(v)
}

// call lowers OpCall: the arguments by the callee ABI, then the result
// into v's local (or dropped).
func (e *funcEmitter) call(v *ir.Value) {
	callee := int(v.Aux)
	e.args(v.Args)
	e.c.call(opCall, funcRef{kind: refFunc, index: callee})

	if v.Type.Kind == ir.KindNumber || v.Type.Kind == ir.KindBool {
		e.set(v)
	}

	if e.m.shared && e.m.funcCanBail[callee] {
		e.emitSharedBailCheck()
	}
}

// args pushes call arguments; nil (an ignored parameter) pushes nothing.
func (e *funcEmitter) args(args []*ir.Value) {
	for _, a := range args {
		if a != nil {
			e.get(a)
		}
	}
}
