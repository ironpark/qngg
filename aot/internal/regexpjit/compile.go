package regexpjit

const (
	btSplit        = 0
	btLookahead    = 1
	btNegLookahead = 2
	btQuant        = 3

	retTimeout  = -2
	retFallback = -100

	interruptCounterInit = 10000
)

// Compile decodes QuickJS-NG libregexp bytecode and compiles it into a Core
// WebAssembly binary exporting "exec" with signature:
//
//	(ctx, capture, cbuf, cindex, clen, cbuf_type, bt_stack, bt_cap) -> i32
//
// Unsupported or oversized patterns return a *DeclinedError so the runtime
// leaves them on QuickJS's lre_exec interpreter with 100% parity.
func Compile(bc []byte) ([]byte, error) {
	prog, err := Decode(bc)
	if err != nil {
		return nil, err
	}

	return CompileProgram(prog)
}

// CompileProgram compiles an already-decoded Program into a Core Wasm binary.
func CompileProgram(prog *Program) ([]byte, error) {
	a := Analyze(prog)

	if a.PureLiteral != nil {
		return compilePureLiteral(prog, a), nil
	}

	return compileGeneral(prog, a)
}

type vmImports struct {
	fnTimeout  uint32
	fnCanon    uint32
	fnSpaceNon uint32
}

type statePlan struct {
	stateInsts []int // state ID -> instruction index
	instState  []int // instruction index -> state ID (-1 if not a state entry)
}

func buildStatePlan(prog *Program, a *Analysis) (*statePlan, error) {
	n := len(prog.Insts)
	isEntry := make([]bool, n)
	isEntry[a.BodyStart] = true

	for i := a.BodyStart; i < n; i++ {
		if fq, ok := a.FusedQuants[i]; ok {
			if fq.ExitIdx < n {
				isEntry[fq.ExitIdx] = true
			}

			i += 2

			continue
		}

		inst := prog.Insts[i]
		if hasJumpTarget(inst.Op) {
			isEntry[inst.TargetIdx] = true
		}

		switch inst.Op {
		case OpSplitGotoFirst, OpSplitNextFirst,
			OpLoop, OpLoopSplitGotoFirst, OpLoopSplitNextFirst,
			OpLoopCheckAdvSplitGotoFirst, OpLoopCheckAdvSplitNextFirst:
			if i+1 < n {
				isEntry[i+1] = true
			}
		}
	}

	instState := make([]int, n)
	for i := range instState {
		instState[i] = -1
	}

	var stateInsts []int

	for i := a.BodyStart; i < n; i++ {
		if isEntry[i] {
			instState[i] = len(stateInsts)
			stateInsts = append(stateInsts, i)
		}
	}

	if len(stateInsts) == 0 || len(stateInsts) > maxStates {
		return nil, &DeclinedError{Reason: "state count exceeds limit"}
	}

	return &statePlan{stateInsts: stateInsts, instState: instState}, nil
}

func compileGeneral(prog *Program, a *Analysis) ([]byte, error) {
	plan, err := buildStatePlan(prog, a)
	if err != nil {
		return nil, err
	}

	var mod wasmModule

	mod.memMod = "qjs"
	mod.memName = "memory"

	execParams := []byte{valI32, valI32, valI32, valI32, valI32, valI32, valI32, valI32}
	execType := mod.addType(execParams, []byte{valI32})

	var imps vmImports

	if a.NeedsTimeout {
		ty := mod.addType([]byte{valI32}, []byte{valI32})
		imps.fnTimeout = mod.addFuncImport("qjs", "qjs_rt_lre_check_timeout", ty)
	}

	if a.NeedsCanonicalize {
		ty := mod.addType([]byte{valI32, valI32}, []byte{valI32})
		imps.fnCanon = mod.addFuncImport("qjs", "qjs_rt_lre_canonicalize", ty)
	}

	if a.NeedsSpaceNonASCII {
		ty := mod.addType([]byte{valI32}, []byte{valI32})
		imps.fnSpaceNon = mod.addFuncImport("qjs", "qjs_rt_lre_is_space_non_ascii", ty)
	}

	subParams := []byte{valI32, valI32, valI32, valI32, valI32, valI32, valI32}
	subType := mod.addType(subParams, []byte{valI32})

	// 13 extra i32 locals (indices 7..19).
	subLocals := []localDecl{{count: 13, typ: valI32}}

	g8 := &vmGen{
		prog: prog, a: a, plan: plan, imps: imps,
		isWide: false, isUnicode: prog.Flags.IsUnicode(),
	}
	fn8 := mod.addFunc(subType, subLocals, g8.emitFunc())

	g16 := &vmGen{
		prog: prog, a: a, plan: plan, imps: imps,
		isWide: true, isUnicode: prog.Flags.IsUnicode(),
	}
	fn16 := mod.addFunc(subType, subLocals, g16.emitFunc())

	// Exported wrapper dispatching cbuf_type == 0 -> fn8, else -> fn16.
	var w wasmBuf
	w.localGet(5) // cbuf_type
	w.op(wI32Eqz)
	w.ifStart(blockI32)
	w.localGet(0) // ctx
	w.localGet(1) // capture
	w.localGet(2) // cbuf
	w.localGet(3) // cindex
	w.localGet(4) // clen
	w.localGet(6) // bt_stack
	w.localGet(7) // bt_cap
	w.call(fn8)
	w.elseOp()
	w.localGet(0)
	w.localGet(1)
	w.localGet(2)
	w.localGet(3)
	w.localGet(4)
	w.localGet(6)
	w.localGet(7)
	w.call(fn16)
	w.end()

	fnExec := mod.addFunc(execType, nil, w.b)
	mod.addExport("exec", fnExec)

	return mod.encode(), nil
}
