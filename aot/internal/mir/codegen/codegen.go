package codegen

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Version identifies the code MIR O0 emits. It goes into the cache keys of
// modules compiled with MIR (and only those); bump it whenever the
// generated code changes, including through mir/build or mir/rc (the
// aot package's TestMIRVersionMatchesCodegenFingerprint pins it).
const Version = "mir-v17"

// Size limits, the same as baseline's: Wasmtime rejects functions with
// more than 50,000 locals, and Cranelift's translation cost grows with
// locals x control constructs.
const (
	maxLocals  = 45_000
	maxSSACost = 1 << 24
)

// interruptStride is the number of loop iterations between interrupt
// counter updates (baseline's interruptCoarsenStride).
const interruptStride int32 = 64

// ErrTooLarge reports a function over the size limits; it goes to
// baseline instead.
var ErrTooLarge = errors.New("mir/codegen: function too large")

// ErrUnsupported reports MIR the code generator does not lower (deopt
// exits, which O0 does not produce).
var ErrUnsupported = errors.New("mir/codegen: unsupported")

// Options mirror the baseline options that change Tier 1 code.
type Options struct {
	DisableInterrupts bool
	DisableStackCheck bool
	// EnableICFastPath uses the global variable IC helpers and the
	// instanceof IC, as baseline does with the same option.
	EnableICFastPath bool
	// EnableSpeculate emits the Tier 1.5 budget countdown and call IC
	// recording, as baseline does.
	EnableSpeculate bool
	// EnableArrayFastPath inlines the dense array and typed array element
	// accesses and the array and string lengths, as baseline does with
	// the same option.
	EnableArrayFastPath bool
}

// Input is one function to compile.
type Input struct {
	Module *wasmmod.Module
	ABI    *rtabi.ABI
	Fn     *qjsbc.Func // the bytecode F was built from
	F      *mir.Func   // after the RC pass
	// Unwind gives the owned values to free on exception exits: the RC
	// pass's result (required).
	Unwind  Unwind
	Options Options
	Name    string // export name
	// DirectCall, if set, returns an extra helper of Module that call v
	// (OpCall or OpCallMethod with n arguments) calls instead of the
	// generic direct call helper (wasmmod.DirectCallHelperID(n)), with its
	// signature: a call of known targets in the batch (O2, spec_call.go).
	DirectCall func(v *mir.Value, n int) (uint32, bool)
	// Fast, if set, makes Compile emit the function's fast-ABI entry
	// instead of a JSAOTFunc (spec_call_fast.go).
	Fast *FastEntry
}

// Compile lowers in.F to a JSAOTFunc. It changes in.Module (imports and
// memory needs) only when it succeeds.
func Compile(in Input) (wasmmod.Func, error) {
	g, err := newGen(in)
	if err != nil {
		return wasmmod.Func{}, err
	}

	if err := g.emit(); err != nil {
		return wasmmod.Func{}, err
	}

	if n := int(g.nParams) + len(g.locals); n > maxLocals || n*g.c.CtrlCount() > maxSSACost {
		return wasmmod.Func{}, fmt.Errorf("%w: %d locals x %d control constructs", ErrTooLarge, n, g.c.CtrlCount())
	}

	m := in.Module

	for imp, used := range g.rtUsed {
		if used {
			m.UseRT(rtabi.Import(imp))
		}
	}

	m.NeedMemory = m.NeedMemory || g.needMemory
	m.NeedSP = m.NeedSP || g.needSP

	g.addHelpers()

	for _, argc := range slices.Sorted(maps.Keys(g.directArgc)) {
		if argc <= 3 {
			m.UseHelper(wasmmod.DirectCallHelperID(argc), func() wasmmod.Func {
				return wasmmod.BuildDirectCallFixed(m, g.abi, argc)
			})
		} else {
			m.UseHelper(wasmmod.HelperCallN, func() wasmmod.Func { return wasmmod.BuildDirectCallVar(m, g.abi) })
		}
	}

	return wasmmod.Func{Name: in.Name, Sig: g.sig(), Locals: g.locals, Body: g.c}, nil
}

// gen is the code generator of one function.
type gen struct {
	in     Input
	abi    *rtabi.ABI
	fn     *qjsbc.Func
	f      *mir.Func
	opt    Options
	unwind Unwind
	c      *wasmmod.Code

	rtUsed     [rtabi.ImportCount]bool
	directArgc map[int]bool // direct call helpers used, by argc (4 = $callN)
	needMemory bool
	needSP     bool

	locals []byte // types of the locals after the parameters
	loc    []uint32
	byID   []*mir.Value

	// Fixed locals.
	fnRT, fnBytecode, fnBCBuf, fnCPool, outerVarRefs, fnStackFrame uint32
	intCountdown                                                   uint32
	tmpI0, rcPtr, rcCnt, tmpPtr, savedSP                           uint32
	tmpL0, tmpL1                                                   uint32
	scratch                                                        [numClasses]uint32
	capVR                                                          []uint32 // by var_ref index, without spilling
	vrSpill                                                        bool
	vrBase                                                         uint32
	fx                                                             fastLocals

	needs prologueNeeds

	// Control flow.
	cfg   *structure
	ctx   []frame
	exits *exitTrie
	// exitOf is the exit node of each exception exit (see exitKey).
	exitOf map[exitKey]int
	// projs[v] are the projections of multi-result op v, by result index.
	projs map[*mir.Value][]*mir.Value
	// dx is the state of the deopt exits (deopt.go).
	dx deoptGen
	// The Wasm parameters (locals in a fast-ABI entry) of the argument
	// count, argv and icData; the parameter count. entry is the state of
	// a fast-ABI entry, nil for a JSAOTFunc (spec_call_fast.go).
	pArgc, pArgv, pIC, nParams uint32
	entry                      *entryGen
}

type prologueNeeds struct {
	rt, bytecode, bcBuf, cpool, outerVarRefs, stackFrame, countdown, specBudget bool
}

// exitKey names an exception exit: an op, a terminator or a landing pad.
type exitKey struct {
	v *mir.Value
	b *mir.Block
}

func newGen(in Input) (*gen, error) {
	f := in.F

	g := &gen{
		in:     in,
		abi:    in.ABI,
		fn:     in.Fn,
		f:      f,
		opt:    in.Options,
		unwind: in.Unwind,
		c:      &wasmmod.Code{},
		exitOf: map[exitKey]int{},
		projs:  map[*mir.Value][]*mir.Value{},
	}

	if g.unwind == nil {
		return nil, errors.New("codegen: no Unwind (run the RC pass)")
	}

	g.byID = make([]*mir.Value, f.NumValues)

	if err := g.initEntry(); err != nil {
		return nil, err
	}

	for _, b := range f.Blocks {
		for _, v := range b.Phis {
			g.byID[v.ID] = v
		}

		for _, v := range b.Insts {
			g.byID[v.ID] = v

			if v.Op == mir.OpProj && len(v.Args) == 1 {
				p := v.Args[0]
				k := int(v.Aux)

				for len(g.projs[p]) <= k {
					g.projs[p] = append(g.projs[p], nil)
				}

				g.projs[p][k] = v
			}
		}
	}

	dom := mir.ComputeDominators(f)

	if err := g.scanDeopts(dom); err != nil {
		return nil, err
	}

	cfg, err := analyze(f, dom)
	if err != nil {
		return nil, err
	}

	g.cfg = cfg

	uses := g.usesWithExits()

	live := computeLiveness(f, uses)
	alloc := allocate(f, in.Fn, dom, live, uses, g.fixedParam)

	g.layout(alloc)
	g.scanNeeds()
	g.layoutDeopt()

	if err := g.buildExits(); err != nil {
		return nil, err
	}

	return g, nil
}

type usePos struct {
	b *mir.Block
	i int
}

// usesWithExits returns the uses at each position: the operands, and for
// an exception exit the owned values it frees (built once per position).
func (g *gen) usesWithExits() usesFunc {
	withExits := make([][][]*mir.Value, len(g.f.Blocks))

	for p, x := range g.exitUses() {
		if len(x) == 0 {
			continue
		}

		if withExits[p.b.ID] == nil {
			withExits[p.b.ID] = make([][]*mir.Value, len(p.b.Insts)+1)
		}

		base := p.b.Term.Args
		if p.i < len(p.b.Insts) {
			base = p.b.Insts[p.i].Args
		}

		withExits[p.b.ID][p.i] = append(slices.Clip(base), x...)
	}

	return func(b *mir.Block, i int) []*mir.Value {
		if w := withExits[b.ID]; w != nil && w[i] != nil {
			return w[i]
		}

		if i < len(b.Insts) {
			return b.Insts[i].Args
		}

		return b.Term.Args
	}
}

// exitUses returns the owned values each exception exit frees, by the
// position that reads them.
func (g *gen) exitUses() map[usePos][]*mir.Value {
	m := map[usePos][]*mir.Value{}

	for _, b := range g.f.Blocks {
		for i, v := range b.Insts {
			if g.throwsToExit(b, i) {
				m[usePos{b, i}] = g.unwind.UnwindSet(v)
			}
		}

		switch {
		case isPad(b):
			m[usePos{b, len(b.Insts)}] = padExit(g.unwind, b)
		case b.Term.Kind == mir.TermTailCall, b.Term.Kind == mir.TermThrow && len(b.Succs) == 0:
			m[usePos{b, len(b.Insts)}] = g.unwind.TermUnwindSet(b)
		}
	}

	g.deoptUses(m)

	return m
}

// throwsToExit reports whether an exception of b.Insts[i] leaves the
// function (rather than going to a landing pad).
func (g *gen) throwsToExit(b *mir.Block, i int) bool {
	v := b.Insts[i]
	fl := v.Info().Flags

	if fl&mir.FMayThrow == 0 || isPad(b) {
		return false
	}

	return fl&mir.FUncatchable != 0 || i != len(b.Insts)-1 || b.Term.Kind != mir.TermTry
}

func (g *gen) allocLocal(t byte) uint32 {
	idx := g.nParams + uint32(len(g.locals))
	g.locals = append(g.locals, t)

	return idx
}

// layout assigns the Wasm locals: the colors of each class, then the fixed
// locals.
func (g *gen) layout(a *allocation) {
	var base [numClasses]uint32

	for c := clsI64; c < numClasses; c++ {
		base[c] = g.nParams + uint32(len(g.locals))
		for range a.ncolor[c] {
			g.locals = append(g.locals, classType[c])
		}
	}

	g.loc = make([]uint32, g.f.NumValues)

	for id := range g.loc {
		g.loc[id] = noLocal

		v := g.byID[id]
		if v == nil {
			continue
		}

		if p := g.fixedParam(v); p != noLocal {
			g.loc[id] = p
		} else if k := a.color[id]; k >= 0 {
			g.loc[id] = base[classOf(v.Rep)] + uint32(k)
		}
	}

	i32 := wasmenc.TypeI32
	g.fnRT, g.fnBytecode, g.fnBCBuf, g.fnCPool = g.allocLocal(i32), g.allocLocal(i32), g.allocLocal(i32), g.allocLocal(i32)
	g.outerVarRefs, g.fnStackFrame, g.intCountdown = g.allocLocal(i32), g.allocLocal(i32), g.allocLocal(i32)
	g.tmpI0, g.rcPtr, g.rcCnt, g.tmpPtr, g.savedSP = g.allocLocal(i32), g.allocLocal(i32), g.allocLocal(i32),
		g.allocLocal(i32), g.allocLocal(i32)
	g.tmpL0, g.tmpL1 = g.allocLocal(wasmenc.TypeI64), g.allocLocal(wasmenc.TypeI64)

	for c := clsI64; c < numClasses; c++ {
		g.scratch[c] = g.allocLocal(classType[c])
	}

	g.layoutFast()

	g.vrSpill = g.fn.VarRefCount > maxVarRefLocals
	if g.vrSpill {
		g.vrBase = g.allocLocal(i32)
	} else {
		g.capVR = make([]uint32, g.fn.VarRefCount)
		for i := range g.capVR {
			g.capVR[i] = g.allocLocal(i32)
		}
	}
}

// maxVarRefLocals is baseline's: a function with more captured variables
// keeps their JSVarRef pointers in an array on the C stack.
const maxVarRefLocals = 16

// scanNeeds decides which cached pointers the prologue loads.
func (g *gen) scanNeeds() {
	n := &g.needs
	n.rt = !g.opt.DisableStackCheck
	n.specBudget = g.opt.EnableSpeculate && g.f.ICCount > 0 && g.abi.HasSpeculate()

	for _, b := range g.f.Blocks {
		for _, v := range b.Insts {
			fl := v.Info().Flags
			if fl&mir.FObservesFrames != 0 && v.PC >= 0 {
				n.stackFrame, n.bcBuf, n.rt = true, true, true
			}

			switch v.Op {
			case mir.OpConstPool:
				if !isRemat(g.fn, v) {
					n.cpool = true
				}
			case mir.OpLoadClosure, mir.OpStoreClosure:
				n.outerVarRefs = true
			case mir.OpNewTarget:
				n.rt = true
			case mir.OpInterruptPoll:
				n.countdown = !g.opt.DisableInterrupts
			default:
			}

			if auxIsAtom(v.Op) && atomNeedsLoad(uint32(v.Aux)) {
				n.bcBuf = true
			}

			g.scanSpecNeeds(v)
		}

		if b.Term.Kind == mir.TermThrow || b.Term.Kind == mir.TermTailCall {
			if b.Term.PC >= 0 {
				n.stackFrame, n.bcBuf, n.rt = true, true, true
			}
		}
	}

	g.scanFastNeeds()

	if n.bcBuf || n.cpool || n.specBudget {
		n.bytecode = true
	}
}

func auxIsAtom(op mir.Op) bool {
	k := op.Info().Aux

	return k == mir.AuxAtom || k == mir.AuxAtomFlags
}

// atomNeedsLoad reports whether atom a of the bytecode file is a
// file-local atom, which the code reads from the bytecode (the runtime
// renumbers them when it loads the file).
func atomNeedsLoad(a uint32) bool {
	return a >= uint32(qjsbc.FirstLocalAtom) && a&uint32(qjsbc.AtomTagInt) == 0
}

func (g *gen) useRT(imp rtabi.Import) { g.rtUsed[imp] = true }

func (g *gen) call(imp rtabi.Import) {
	g.useRT(imp)
	g.entryCall(imp)
	g.c.CallRT(imp)
}

func (g *gen) op(o ...byte) { g.c.Op(o...) }

func (g *gen) mem(o byte, align, off uint32) {
	g.needMemory = true
	g.c.Mem(o, align, off)
}

// emit generates the whole function.
func (g *gen) emit() error {
	g.prologue()

	// The deopt exit's block encloses the body and the exception exits;
	// its code follows them (deopt.go).
	if g.dx.guards > 0 {
		g.c.Block(wasmenc.TypeVoid)
		g.push(frameDeopt, 0)
		g.openDeoptStubs()
	}

	// The exit blocks enclose the body: an exception exit branches to the
	// node that frees its owned values (see exitTrie).
	for i := range g.exits.nodes {
		g.c.Block(wasmenc.TypeVoid)
		g.push(frameExit, i)
	}

	if err := g.doTree(0); err != nil {
		return err
	}

	g.op(wasmenc.OpUnreachable)

	for i := len(g.exits.nodes) - 1; i >= 0; i-- {
		g.pop()
		g.c.End()

		nd := &g.exits.nodes[i]
		if i == 0 {
			g.releaseVarRefSpill()
			g.entryLeave(true)
			g.c.U64Const(rtabi.JSException)
			g.op(wasmenc.OpReturn)

			break
		}

		// Exception cleanup is cold. Let the runtime check the tag and
		// release the value to keep each shared cleanup node a single call.
		g.c.LocalGet(paramCtx)
		g.c.LocalGet(nd.local)
		g.call(rtabi.FreeValue)

		if nd.parent != i-1 {
			g.c.Br(uint32(i - 1 - nd.parent))
		}
	}

	if g.dx.guards > 0 {
		g.closeDeoptStubs()
		g.pop()
		g.c.End()
		g.deoptSharedExit()
	}

	return nil
}

// prologue loads the cached pointers, reserves the var ref array and
// counts down the speculation budget. The stack check is the entry
// block's OpStackCheck.
func (g *gen) prologue() {
	n := &g.needs
	c := g.c

	if g.entry != nil {
		g.entryPrologue()

		return
	}

	if n.rt {
		c.LocalGet(paramCtx)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffCtxRuntime)
		c.LocalSet(g.fnRT)
	}

	if g.vrSpill {
		g.needSP = true

		c.GlobalGet(0)
		c.I32Const(g.varRefSpillBytes())
		g.op(wasmenc.OpI32Sub)
		c.LocalTee(g.vrBase)
		c.GlobalSet(0)
	}

	if n.bytecode {
		c.LocalGet(paramFuncObj)
		g.op(wasmenc.OpI32WrapI64)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffObjFuncBytecode)
		c.LocalSet(g.fnBytecode)
	}

	if n.cpool {
		c.LocalGet(g.fnBytecode)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffFuncBCCPool)
		c.LocalSet(g.fnCPool)
	}

	if n.bcBuf {
		c.LocalGet(g.fnBytecode)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffFuncBCByteCodeBuf)
		c.LocalSet(g.fnBCBuf)
	}

	if n.outerVarRefs {
		c.LocalGet(paramFuncObj)
		g.op(wasmenc.OpI32WrapI64)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffObjFuncVarRefs)
		c.LocalSet(g.outerVarRefs)
	}

	if n.stackFrame {
		c.LocalGet(g.fnRT)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffRTCurStackFrame)
		c.LocalSet(g.fnStackFrame)
	}

	if n.specBudget {
		g.specBudgetCheck()
	}

	if n.countdown {
		c.I32Const(interruptStride)
		c.LocalSet(g.intCountdown)
	}
}

// specBudgetCheck counts down b->aot_spec_budget and requests Tier 1.5
// when it reaches zero (baseline's emitSpecBudgetCheck).
func (g *gen) specBudgetCheck() {
	c := g.c

	c.LocalGet(g.fnBytecode)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffFuncBCAOTSpecBudget)
	c.LocalTee(g.tmpI0)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(g.fnBytecode)
	c.LocalGet(g.tmpI0)
	c.I32Const(1)
	g.op(wasmenc.OpI32Sub)
	c.LocalTee(g.tmpI0)
	g.mem(wasmenc.OpI32Store, 2, g.abi.OffFuncBCAOTSpecBudget)
	c.LocalGet(g.tmpI0)
	g.op(wasmenc.OpI32Eqz)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(paramCtx)
	c.LocalGet(g.fnBytecode)
	g.call(rtabi.Speculate)
	c.End()
	c.End()
}

func (g *gen) varRefSpillBytes() int32 {
	return int32((g.fn.VarRefCount*4 + 15) &^ 15)
}

// releaseVarRefSpill gives back the var ref array before a return.
func (g *gen) releaseVarRefSpill() {
	if !g.vrSpill {
		return
	}

	g.c.LocalGet(g.vrBase)
	g.c.I32Const(g.varRefSpillBytes())
	g.op(wasmenc.OpI32Add)
	g.c.GlobalSet(0)
}

// buildExits collects the exception exits and builds the exit trie.
func (g *gen) buildExits() error {
	type exit struct {
		key  exitKey
		vals []*mir.Value
	}

	var exits []exit

	for _, b := range g.f.Blocks {
		for i, v := range b.Insts {
			if g.throwsToExit(b, i) {
				exits = append(exits, exit{exitKey{v: v}, g.unwind.UnwindSet(v)})
			}
		}

		switch {
		case isPad(b) && (b.Term.Kind == mir.TermJump || len(b.Succs) == 0):
			exits = append(exits, exit{exitKey{b: b}, padExit(g.unwind, b)})
		case b.Term.Kind == mir.TermTailCall:
			// Its TermUnwindSet is freed before the call (tailCall).
			exits = append(exits, exit{exitKey{b: b}, nil})
		case b.Term.Kind == mir.TermThrow && len(b.Succs) == 0:
			exits = append(exits, exit{exitKey{b: b}, g.unwind.TermUnwindSet(b)})
		}
	}

	// The locals are dense (below g.nParams+len(g.locals)): deduplicate
	// each set with a stamp per local.
	nloc := int(g.nParams) + len(g.locals)
	sets := make([][]uint32, len(exits))
	stamp := make([]int, nloc)

	for k, e := range exits {
		for _, v := range e.vals {
			if l := g.loc[v.ID]; l != noLocal && v.Rep == mir.RepTagged && v.Type&rcTypes != 0 && stamp[l] != k+1 {
				stamp[l] = k + 1
				sets[k] = append(sets[k], l)
			}
		}
	}

	orderExitSets(sets, nloc)

	g.exits = newExitTrie()

	for k, e := range exits {
		g.exitOf[e.key] = g.exits.insert(sets[k])
		// Every node needs a Wasm block. Stop as soon as these blocks
		// alone exceed Compile's size budget, before ordering the trie
		// or searching the control stack for each branch.
		if nloc*len(g.exits.nodes) > maxSSACost {
			return fmt.Errorf("%w: %d locals x at least %d exit blocks", ErrTooLarge, nloc, len(g.exits.nodes))
		}
	}

	g.exits.order()

	for k, n := range g.exitOf {
		g.exitOf[k] = g.exits.pos[n]
	}

	return nil
}

// orderExitSets sorts each set of locals (below nloc) most shared first:
// by descending number of sets holding the local, then by local. It sorts
// each set as the ranks of its locals in that order, which is cheaper
// than comparing frequencies.
func orderExitSets(sets [][]uint32, nloc int) {
	freq := make([]int, nloc)

	for _, s := range sets {
		for _, l := range s {
			freq[l]++
		}
	}

	var byRank []uint32

	for l, n := range freq {
		if n > 0 {
			byRank = append(byRank, uint32(l))
		}
	}

	slices.SortFunc(byRank, func(a, b uint32) int {
		if freq[a] != freq[b] {
			return freq[b] - freq[a]
		}

		return int(a) - int(b)
	})

	rank := freq // reused: indexed by local

	for r, l := range byRank {
		rank[l] = r
	}

	for _, s := range sets {
		for i, l := range s {
			s[i] = uint32(rank[l])
		}

		slices.Sort(s)

		for i, r := range s {
			s[i] = byRank[r]
		}
	}
}

// exitTrie shares the cleanup code of the exception exits (plan §7): each
// exit frees a set of locals, in a fixed order (most shared first), so
// the sets form a trie whose nodes each free one local and continue at
// their parent; the root returns JS_EXCEPTION. Each node is a Wasm block
// around the function body and the nodes after it in preorder: a branch
// to the block of a node lands on its code, which ends falling through to
// its parent (the previous node) or branching to it.
type exitTrie struct {
	nodes []exitNode // in preorder after order
	pos   []int      // insertion index -> preorder position
}

type exitNode struct {
	parent int
	local  uint32
	kids   map[uint32]int
}

func newExitTrie() *exitTrie {
	return &exitTrie{nodes: []exitNode{{parent: -1, kids: map[uint32]int{}}}}
}

func (t *exitTrie) insert(locals []uint32) int {
	n := 0

	for _, l := range locals {
		k, ok := t.nodes[n].kids[l]
		if !ok {
			k = len(t.nodes)
			t.nodes = append(t.nodes, exitNode{parent: n, local: l, kids: map[uint32]int{}})
			t.nodes[n].kids[l] = k
		}

		n = k
	}

	return n
}

// order renumbers the nodes in preorder (children by local).
func (t *exitTrie) order() {
	t.pos = make([]int, len(t.nodes))

	var pre []int

	var walk func(n int)

	walk = func(n int) {
		t.pos[n] = len(pre)
		pre = append(pre, n)

		keys := make([]uint32, 0, len(t.nodes[n].kids))
		for l := range t.nodes[n].kids {
			keys = append(keys, l)
		}

		slices.Sort(keys)

		for _, l := range keys {
			walk(t.nodes[n].kids[l])
		}
	}

	walk(0)

	nodes := make([]exitNode, len(t.nodes))
	for i, n := range pre {
		nd := t.nodes[n]
		if nd.parent >= 0 {
			nd.parent = t.pos[nd.parent]
		}

		nd.kids = nil
		nodes[i] = nd
	}

	t.nodes = nodes
}
