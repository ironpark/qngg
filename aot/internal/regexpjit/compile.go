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
			if !fq.NoBacktrack && fq.ExitIdx < n {
				isEntry[fq.ExitIdx] = true
			}

			i += fq.Span - 1

			continue
		}

		inst := prog.Insts[i]
		if hasJumpTarget(inst.Op) {
			isEntry[inst.TargetIdx] = true
		}

		switch inst.Op {
		case OpSplitGotoFirst,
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

	g16 := &vmGen{
		prog: prog, a: a, plan: plan, imps: imps,
		isWide: true, isUnicode: prog.Flags.IsUnicode(),
	}
	body16 := g16.emitFunc()
	locals16 := []localDecl{{count: 13, typ: valI32}}

	if g16.usedVec0 {
		locals16 = append(locals16, localDecl{count: 1, typ: valV128})
	}

	fn16 := mod.addFunc(execType, locals16, body16)

	// Inline the 8-bit fast path directly in exec; dispatch cbuf_type != 0 to fn16.
	var w wasmBuf
	w.localGet(vmCBufType)
	w.ifStart(blockVoid)
	w.localGet(vmCtx)
	w.localGet(vmCapture)
	w.localGet(vmCBuf)
	w.localGet(vmCIndex)
	w.localGet(vmCLen)
	w.localGet(vmCBufType)
	w.localGet(vmBTStack)
	w.localGet(vmBTCap)
	w.call(fn16)
	w.op(wReturn)
	w.end()

	g8 := &vmGen{
		prog: prog, a: a, plan: plan, imps: imps,
		isWide: false, isUnicode: prog.Flags.IsUnicode(),
	}
	w.b = append(w.b, g8.emitFunc()...)

	locals8 := []localDecl{{count: 13, typ: valI32}}
	if g8.usedVec0 {
		locals8 = append(locals8, localDecl{count: 1, typ: valV128})
	}

	fnExec := mod.addFunc(execType, locals8, w.b)
	mod.addExport("exec", fnExec)

	return mod.encode(), nil
}
