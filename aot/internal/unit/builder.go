package unit

import (
	"errors"
	"fmt"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// skipError aborts the build of one function with a reportable reason.
type skipError struct {
	code   SkipCode
	pc     int
	detail string
}

func (e *skipError) Error() string {
	return fmt.Sprintf("unit: skip code %d at pc %d: %s", e.code, e.pc, e.detail)
}

// errRestart aborts a probe build after a parameter kind was refined; the
// function is rebuilt with the new kinds.
var errRestart = errors.New("unit: parameter kinds refined")

// vkind is the builder's view of a value: the IR types plus the
// builder-only kinds that never reach the IR.
type vkind uint8

const (
	vkNumber  vkind = iota
	vkBool          // ir.Bool
	vkUndef         // the function's undefined singleton
	vkUninit        // the function's TDZ singleton
	vkArray         // a typed array
	vkSym           // a compile-time symbol (see symbol)
	vkUnknown       // a parameter whose kind is not inferred yet (probe builds)
	vkIgnored       // a parameter that is never read (final builds)
)

// symKind is the kind of a compile-time symbol.
type symKind uint8

const (
	symFunc     symKind = iota + 1 // a candidate function (aux = candidate id)
	symMath                        // the Math object
	symMathFn                      // Math.<fn> (aux = ir.MathFn, or mathPow)
	symNumber                      // the Number constructor
	symNumberFn                    // Number.isNaN / Number.isFinite (aux = ir.MathFn)
	symTACtor                      // a TypedArray constructor (aux = ir.Elem)
	symNull                        // the null literal
	symStr                         // a string literal or typeof result (str)
)

// mathPow is the symMathFn aux of Math.pow, which lowers to ir.OpPow.
const mathPow = -1

// symbol is a value that exists only on the builder's abstract stack.
type symbol struct {
	kind symKind
	aux  int64
	str  string

	// closure marks a symFunc read from closure variable closureVar
	// (Options.StaticClosures) rather than through a name.
	closure    bool
	closureVar int
}

// bblock is one basic block of the bytecode with its SSA construction state.
type bblock struct {
	start, end int // instruction range [start, end)
	succs      []int
	rpo        int // position in reverse postorder, -1 when unreachable

	ir         *ir.Block
	defs       map[int]*ir.Value // variable → reaching definition at the current point
	entryDepth int               // operand stack depth on entry, -1 until an edge arrives
	nFwd       int               // predecessors registered when the block was started
	header     bool              // target of a retreating edge
	sealed     bool              // every predecessor is registered
	started    bool
}

// pendingPhi is a merge at a loop header that waits for its back edges: a
// phi to complete, or (phi == nil) a check that the variable still holds
// val, a value that cannot flow through a phi.
type pendingPhi struct {
	bb   *bblock
	v    int
	phi  *ir.Value
	val  *ir.Value
	done int // predecessors already handled
}

// retSite records the kind of one return.
type retSite struct {
	kind ir.Kind
	pc   int
}

// builder builds the SSA of one function with the algorithm of Braun et
// al., "Simple and Efficient Construction of SSA Form": variables (argument
// slots, local slots and operand stack positions at block boundaries) are
// resolved on demand, loop-header phis are completed once every block is
// filled, and trivial phis are removed afterwards.
//
// Errors are sticky: after the first one every helper returns the poison
// value and the main loop stops, so handlers need no error plumbing.
type builder struct {
	r     *resolver
	c     *candidate
	fn    *qjsbc.Func
	final bool

	f       *ir.Func
	blocks  []*bblock
	blockAt []int     // instruction index → block index, -1 when not a leader
	order   []*bblock // reachable blocks in reverse postorder
	byIR    map[*ir.Block]*bblock
	entry   *bblock

	cur        *bblock
	stack      []*ir.Value
	pc         int
	terminated bool

	undef, uninit, ignored, poison *ir.Value
	params                         []*ir.Value
	captures                       []*ir.Value // per candidate.captures entry
	syms                           map[symbol]*ir.Value
	symOf                          map[*ir.Value]symbol

	fwd      map[*ir.Value]*ir.Value // removed phi → replacement
	pending  []pendingPhi
	observed []*ir.Value // numbers consumed by a fold that would observe undefined
	forced   map[*ir.Value]bool

	rets        []retSite
	provisional bool // the build depended on a callee signature that is not final
	facts       facts
	err         error
}

func newBuilder(r *resolver, c *candidate, final bool) *builder {
	b := &builder{
		r:        r,
		c:        c,
		fn:       c.fn,
		final:    final,
		f:        &ir.Func{Name: c.debug},
		byIR:     make(map[*ir.Block]*bblock),
		params:   make([]*ir.Value, c.fn.ArgCount),
		captures: make([]*ir.Value, len(c.captures)),
		syms:     make(map[symbol]*ir.Value),
		symOf:    make(map[*ir.Value]symbol),
		fwd:      make(map[*ir.Value]*ir.Value),
		forced:   make(map[*ir.Value]bool),
		facts:    newFacts(),
	}

	b.undef = &ir.Value{Op: ir.OpUndef, Type: ir.Undef, PC: -1}
	b.uninit = &ir.Value{Op: ir.OpUninit, Type: ir.Uninit, PC: -1}
	b.ignored = &ir.Value{Type: ir.Ignored, PC: -1}
	b.poison = &ir.Value{Op: ir.OpConstNum, Type: ir.Number, PC: -1}

	return b
}

// fail records the first error.
func (b *builder) fail(err error) {
	if b.err == nil {
		b.err = err
	}
}

// skip aborts the build with a skip reason at the current instruction.
func (b *builder) skip(code SkipCode, format string, args ...any) *ir.Value {
	b.fail(&skipError{code: code, pc: b.pc, detail: fmt.Sprintf(format, args...)})

	return b.poison
}

func (b *builder) unsupported(format string, args ...any) *ir.Value {
	return b.skip(SkipUnsupportedOpcode, format, args...)
}

func (b *builder) internal(format string, args ...any) *ir.Value {
	b.fail(fmt.Errorf("unit: internal error building %s at pc %d: %s", b.c.debug, b.pc, fmt.Sprintf(format, args...)))

	return b.poison
}

// kind classifies a builder value.
func (b *builder) kind(v *ir.Value) vkind {
	switch v.Type.Kind {
	case ir.KindNumber:
		return vkNumber
	case ir.KindBool:
		return vkBool
	case ir.KindUndef:
		return vkUndef
	case ir.KindUninit:
		return vkUninit
	case ir.KindArray:
		return vkArray
	case ir.KindIgnored:
		return vkIgnored
	default:
		if v.Op == ir.OpParam {
			return vkUnknown
		}

		return vkSym
	}
}

// sym interns a compile-time symbol as a pseudo value.
func (b *builder) sym(s symbol) *ir.Value {
	if v, ok := b.syms[s]; ok {
		return v
	}

	v := &ir.Value{PC: -1}
	b.syms[s] = v
	b.symOf[v] = s

	return v
}

// Variable numbering: arguments, then locals, then operand stack slots.

func (b *builder) argVar(i int) int   { return i }
func (b *builder) locVar(i int) int   { return b.fn.ArgCount + i }
func (b *builder) stackVar(i int) int { return b.fn.ArgCount + b.fn.VarCount + i }

// ---- control-flow graph of the bytecode ----

// buildCFG splits the instructions into basic blocks, orders the reachable
// ones in reverse postorder and marks the targets of retreating edges.
func (b *builder) buildCFG() {
	insts := b.fn.Insts
	if len(insts) == 0 {
		b.unsupported("empty function body")

		return
	}

	leaders := blockLeaders(insts)
	b.blockAt = make([]int, len(insts)+1)

	for i := range b.blockAt {
		b.blockAt[i] = -1
	}

	for i := 0; i < len(insts); {
		end := i + 1
		for end < len(insts) && !leaders[end] {
			end++
		}

		b.blockAt[i] = len(b.blocks)
		b.blocks = append(b.blocks, &bblock{start: i, end: end, rpo: -1, entryDepth: -1})
		i = end
	}

	for _, bb := range b.blocks {
		bb.succs = b.successors(bb)
	}

	b.orderBlocks()
}

// successors lists the blocks the last instruction of bb may continue at.
// A fall-through off the end of the function has no successor; it is
// rejected when the block is built.
func (b *builder) successors(bb *bblock) []int {
	last := &b.fn.Insts[bb.end-1]

	var succs []int

	if last.Target >= 0 && isBranch(last.Op) {
		succs = append(succs, b.blockAt[last.Target])
	}

	if !endsBlock(last.Op) && bb.end < len(b.fn.Insts) {
		if next := b.blockAt[bb.end]; len(succs) == 0 || succs[0] != next {
			succs = append(succs, next)
		}
	}

	return succs
}

func isBranch(op qjsbc.Op) bool {
	return op == qjsbc.OpGoto || op == qjsbc.OpIfFalse || op == qjsbc.OpIfTrue
}

// orderBlocks computes the reverse postorder of the blocks reachable from
// block 0 with an iterative depth-first search.
func (b *builder) orderBlocks() {
	type frame struct {
		bb   *bblock
		next int
	}

	visited := make([]bool, len(b.blocks))
	visited[0] = true
	stack := []frame{{bb: b.blocks[0]}}

	var post []*bblock

	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.next == len(top.bb.succs) {
			post = append(post, top.bb)
			stack = stack[:len(stack)-1]

			continue
		}

		s := top.bb.succs[top.next]
		top.next++

		if s >= 0 && !visited[s] {
			visited[s] = true
			stack = append(stack, frame{bb: b.blocks[s]})
		}
	}

	b.order = make([]*bblock, len(post))
	for i, bb := range post {
		bb.rpo = len(post) - 1 - i
		b.order[bb.rpo] = bb
	}

	for _, bb := range b.order {
		for _, s := range bb.succs {
			if s >= 0 && b.blocks[s].rpo <= bb.rpo {
				b.blocks[s].header = true
			}
		}
	}
}

// ---- driving the build ----

// run builds the whole function. On return b.err is nil, errRestart, a
// *skipError or an internal error.
func (b *builder) run() {
	b.buildCFG()

	if b.err != nil {
		return
	}

	// The IR entry block is synthetic: bytecode block 0 may be a loop header
	// (a function starting with do-while), and an IR entry has no predecessors.
	b.entry = &bblock{rpo: -1, sealed: true, started: true, defs: make(map[int]*ir.Value)}
	b.entry.ir = b.newIRBlock(b.entry)
	b.cur = b.entry
	b.jump(b.blocks[0])

	for _, bb := range b.order {
		if bb.ir == nil || len(bb.ir.Preds) == 0 {
			continue // no live edge reaches the block
		}

		b.fill(bb)

		if b.err != nil {
			return
		}
	}

	// A block that got its first live edge after its turn was never filled.
	// In reducible control flow that cannot happen: only a loop header is
	// entered from a later block, and its forward entry dominates that
	// block. (Folding a constant branch can remove the forward entry of one
	// of the two entries of an irreducible loop.)
	for _, bb := range b.order {
		if bb.ir != nil && len(bb.ir.Preds) > 0 && !bb.started {
			b.pc = b.fn.Insts[bb.start].PC
			b.skip(SkipIrreducibleCFG, "irreducible control flow")

			return
		}
	}

	b.sealAll()
}

func (b *builder) newIRBlock(bb *bblock) *ir.Block {
	blk := &ir.Block{ID: len(b.f.Blocks)}
	b.f.Blocks = append(b.f.Blocks, blk)
	b.byIR[blk] = bb

	return blk
}

// fill translates the instructions of one block.
func (b *builder) fill(bb *bblock) {
	b.cur = bb
	bb.started = true
	bb.nFwd = len(bb.ir.Preds)
	bb.sealed = !bb.header
	b.terminated = false
	b.pc = b.fn.Insts[bb.start].PC

	b.stack = b.stack[:0]
	for k := range bb.entryDepth {
		b.stack = append(b.stack, b.readVar(b.stackVar(k), bb))
	}

	for i := bb.start; i < bb.end && !b.terminated && b.err == nil; i++ {
		in := &b.fn.Insts[i]
		b.pc = in.PC

		if h := handlers[in.Op]; h != nil {
			h(b, in)
		} else {
			b.unsupported("opcode %s", in.Op)
		}
	}

	if b.terminated || b.err != nil {
		return
	}

	if bb.end >= len(b.fn.Insts) {
		b.unsupported("control falls off the end of the function")

		return
	}

	b.jump(b.blocks[b.blockAt[bb.end]])
}

// ---- operand stack ----

func (b *builder) push(v *ir.Value) {
	if len(b.stack) >= b.fn.StackSize {
		b.unsupported("operand stack overflows the declared stack size %d", b.fn.StackSize)

		return
	}

	b.stack = append(b.stack, v)
}

func (b *builder) pop() *ir.Value {
	if len(b.stack) == 0 {
		return b.unsupported("operand stack underflow")
	}

	v := b.stack[len(b.stack)-1]
	b.stack = b.stack[:len(b.stack)-1]

	return v
}

// popN pops n values and returns them in push order.
func (b *builder) popN(n int) []*ir.Value {
	if n < 0 || len(b.stack) < n {
		b.unsupported("operand stack underflow")

		return make([]*ir.Value, max(n, 0))
	}

	vals := append([]*ir.Value(nil), b.stack[len(b.stack)-n:]...)
	b.stack = b.stack[:len(b.stack)-n]

	return vals
}

// need reports whether the stack holds at least n values.
func (b *builder) need(n int) bool {
	if len(b.stack) < n {
		b.unsupported("operand stack underflow")

		return false
	}

	return true
}

// ---- emitting IR ----

func (b *builder) emit(op ir.Op, t ir.Type, args ...*ir.Value) *ir.Value {
	v := &ir.Value{Op: op, Type: t, Args: args, Block: b.cur.ir, PC: b.pc}
	b.cur.ir.Insts = append(b.cur.ir.Insts, v)

	return v
}

func (b *builder) constNum(x float64) *ir.Value {
	v := b.emit(ir.OpConstNum, ir.Number)
	v.Num = x

	return v
}

func (b *builder) constBool(x bool) *ir.Value {
	v := b.emit(ir.OpConstBool, ir.Bool)
	if x {
		v.Aux = 1
	}

	return v
}

// ---- terminators and edges ----

// flush publishes the operand stack as the block's outgoing stack variables.
func (b *builder) flush() {
	for k, v := range b.stack {
		b.cur.defs[b.stackVar(k)] = v
	}
}

func (b *builder) addEdge(to *bblock) {
	if to.ir == nil {
		to.ir = b.newIRBlock(to)
		to.defs = make(map[int]*ir.Value)
	}

	switch {
	case to.started && !to.header:
		// Only loop headers are prepared for edges from later blocks.
		b.skip(SkipIrreducibleCFG, "irreducible control flow")
	case to.entryDepth < 0:
		to.entryDepth = len(b.stack)
	case to.entryDepth != len(b.stack):
		b.unsupported("inconsistent operand stack depth at a merge")
	}

	to.ir.Preds = append(to.ir.Preds, b.cur.ir)
}

func (b *builder) jump(to *bblock) {
	b.flush()
	b.addEdge(to)
	b.cur.ir.Term = ir.Term{Kind: ir.TermJump, PC: b.pc}
	b.cur.ir.Succs = []*ir.Block{to.ir}
	b.terminated = true
}

// branch ends the block with a conditional branch. A constant condition
// becomes a jump, so the untaken side is never built.
func (b *builder) branch(cond *ir.Value, onTrue, onFalse *bblock) {
	if cond.Op == ir.OpConstBool {
		if cond.Aux != 0 {
			onFalse = onTrue
		}

		onTrue = onFalse
	}

	if onTrue == onFalse {
		b.jump(onTrue)

		return
	}

	b.flush()
	b.addEdge(onTrue)
	b.addEdge(onFalse)
	b.cur.ir.Term = ir.Term{Kind: ir.TermBranch, Cond: cond, PC: b.pc}
	b.cur.ir.Succs = []*ir.Block{onTrue.ir, onFalse.ir}
	b.terminated = true
}

func (b *builder) bail(code ir.BailCode) {
	b.cur.ir.Term = ir.Term{Kind: ir.TermBail, Bail: code, PC: b.pc}
	b.terminated = true
}

// deadEnd ends the block at a call whose callee has no known return kind
// yet: in this approximation the call does not return. The result is only
// used to seed the return-kind fixed point, never emitted.
func (b *builder) deadEnd() {
	b.provisional = true
	b.bail(ir.BailTDZ)
}

// ---- variables (Braun et al.) ----

func (b *builder) resolve(v *ir.Value) *ir.Value {
	r, ok := b.fwd[v]
	if !ok {
		return v
	}

	for {
		next, ok := b.fwd[r]
		if !ok {
			break
		}

		r = next
	}

	b.fwd[v] = r

	return r
}

func (b *builder) writeVar(v int, val *ir.Value) { b.cur.defs[v] = val }

// readVar returns the value of variable v at the current end of bb.
func (b *builder) readVar(v int, bb *bblock) *ir.Value {
	if b.err != nil {
		return b.poison
	}

	// Walk up chains of single-predecessor blocks iteratively.
	var chain []*bblock

	for {
		if val, ok := bb.defs[v]; ok {
			return b.cache(chain, v, b.resolve(val))
		}

		if bb == b.entry || bb.header || len(bb.ir.Preds) != 1 {
			break
		}

		chain = append(chain, bb)
		bb = b.byIR[bb.ir.Preds[0]]
	}

	return b.cache(chain, v, b.readMerge(v, bb))
}

func (b *builder) cache(chain []*bblock, v int, val *ir.Value) *ir.Value {
	for _, bb := range chain {
		bb.defs[v] = val
	}

	return val
}

// readMerge computes the value of v on entry to bb, which has no definition
// of v: the initial value in the entry block, otherwise a merge of the
// predecessors' values.
func (b *builder) readMerge(v int, bb *bblock) *ir.Value {
	if bb == b.entry {
		val := b.initial(v)
		bb.defs[v] = val

		return val
	}

	// The forward predecessors are complete and cannot reach bb again
	// without passing a loop header, so reading them first terminates.
	nFwd := len(bb.ir.Preds)
	if bb.header {
		nFwd = bb.nFwd
	}

	vals := make([]*ir.Value, nFwd)
	for i := range vals {
		vals[i] = b.readVar(v, b.byIR[bb.ir.Preds[i]])
	}

	if val, ok := bb.defs[v]; ok { // defined by a nested read through a loop
		return b.resolve(val)
	}

	single, t := b.join(vals)
	if b.err != nil {
		return b.poison
	}

	if !bb.header {
		if single == nil {
			single = b.newPhi(bb, t, vals)
		}

		bb.defs[v] = single

		return single
	}

	return b.readHeader(v, bb, single, t, vals)
}

// readHeader merges v at a loop header whose forward values are vals. A
// value that can flow through a phi gets one, completed when the back
// edges are known; any other value must be the same on every back edge.
func (b *builder) readHeader(v int, bb *bblock, single *ir.Value, t ir.Type, vals []*ir.Value) *ir.Value {
	p := pendingPhi{bb: bb, v: v, done: len(vals)}

	if single != nil && !phiable(single.Type) {
		p.val = single
	} else {
		p.phi = b.newPhi(bb, t, vals)
		single = p.phi
	}

	bb.defs[v] = single

	if bb.sealed {
		b.complete(&p)
	} else {
		b.pending = append(b.pending, p)
	}

	return b.resolve(single)
}

func phiable(t ir.Type) bool {
	return t.Kind == ir.KindNumber || t.Kind == ir.KindBool || t.Kind == ir.KindArray
}

func (b *builder) newPhi(bb *bblock, t ir.Type, args []*ir.Value) *ir.Value {
	phi := &ir.Value{Op: ir.OpPhi, Type: t, Args: args, Block: bb.ir, PC: b.fn.Insts[bb.start].PC}
	bb.ir.Phis = append(bb.ir.Phis, phi)

	return phi
}

// join merges the values flowing into one variable. It returns the single
// value when they are all the same, or the common type when a phi is
// needed. Values of different types are a type conflict; a parameter of
// unknown kind takes the kind of the value it meets.
func (b *builder) join(vals []*ir.Value) (single *ir.Value, t ir.Type) {
	if len(vals) == 0 {
		return b.internal("merge without predecessors"), ir.Type{}
	}

	first := vals[0]
	same := true

	for _, v := range vals[1:] {
		if b.sameValue(first, v) {
			continue
		}

		same = false

		if !b.compatible(first, v) {
			return b.poison, ir.Type{}
		}
	}

	if same {
		return first, first.Type
	}

	return nil, first.Type
}

// sameValue reports whether two values need no merge: they are identical,
// or (in a probe build) parameters of unknown kind already known to share
// one kind, for which either stands in.
func (b *builder) sameValue(x, y *ir.Value) bool {
	if x == y {
		return true
	}

	return b.kind(x) == vkUnknown && b.kind(y) == vkUnknown && b.c.find(int(x.Aux)) == b.c.find(int(y.Aux))
}

// compatible reports whether two different values may meet in a phi. When
// they may not, it records the conflict (or refines a parameter kind and
// restarts) and returns false.
func (b *builder) compatible(x, y *ir.Value) bool {
	kx, ky := b.kind(x), b.kind(y)

	switch {
	case kx == vkUnknown && ky == vkUnknown:
		b.unifyParams(x, y)
	case kx == vkUnknown:
		b.constrainLike(x, y)
	case ky == vkUnknown:
		b.constrainLike(y, x)
	case x.Type == y.Type && phiable(x.Type):
		return true
	default:
		b.skip(SkipTypeConflict, "a variable holds values of different types on different paths")
	}

	return false
}

// initial returns the value of variable v on function entry.
func (b *builder) initial(v int) *ir.Value {
	switch {
	case v < b.fn.ArgCount:
		return b.param(v)
	case v < b.fn.ArgCount+b.fn.VarCount:
		return b.undef
	default:
		return b.internal("operand stack slot read at function entry")
	}
}

// param returns the value of parameter i: an OpParam in the entry block
// once its kind is known, a placeholder while it is not, or the ignored
// marker in a final build.
func (b *builder) param(i int) *ir.Value {
	if p := b.params[i]; p != nil {
		return p
	}

	var p *ir.Value

	switch b.c.paramKind(i) {
	case pkNumber:
		p = &ir.Value{Op: ir.OpParam, Type: ir.Number, Aux: int64(i), Block: b.entry.ir, PC: -1}
		b.entry.ir.Insts = append(b.entry.ir.Insts, p)
	case pkArray:
		p = &ir.Value{Op: ir.OpParam, Type: ir.ArrayOf(ir.ElemFloat64), Aux: int64(i), Block: b.entry.ir, PC: -1}
		b.entry.ir.Insts = append(b.entry.ir.Insts, p)
	case pkIgnored:
		p = b.ignored
	default:
		p = &ir.Value{Op: ir.OpParam, Aux: int64(i), PC: -1}
	}

	b.params[i] = p

	return p
}

// capture returns the value of closure variable idx read as a trailing
// number parameter (Options.CaptureReads): an OpParam in the entry block.
// The caller loads it from var_refs[idx] on every entry and declines when it
// is not a number, so a number is all the body ever observes. Compiled code
// cannot run JavaScript, so the variable cannot change during the call.
func (b *builder) capture(idx int) *ir.Value {
	k := b.c.captureIndex([]int{idx}, 0)
	if k < 0 {
		return b.internal("closure variable %d is not a capture", idx)
	}

	return b.captureParam(k)
}

// captureParam returns capture k of the function: an OpParam in the entry
// block.
func (b *builder) captureParam(k int) *ir.Value {
	if p := b.captures[k]; p != nil {
		return p
	}

	p := &ir.Value{Op: ir.OpParam, Type: ir.Number, Aux: int64(b.fn.ArgCount + k), Block: b.entry.ir, PC: -1}
	b.entry.ir.Insts = append(b.entry.ir.Insts, p)
	b.captures[k] = p

	return p
}

// ---- parameter kind constraints (probe builds) ----

// constrain fixes the kind of the unknown parameter behind v and restarts
// the build.
func (b *builder) constrain(v *ir.Value, k pkind) *ir.Value {
	if b.final {
		return b.internal("parameter %d constrained in a final build", v.Aux)
	}

	b.c.setParamKind(int(v.Aux), k)
	b.fail(errRestart)

	return b.poison
}

// constrainLike gives the unknown parameter behind v the kind of other.
func (b *builder) constrainLike(v, other *ir.Value) {
	switch {
	case other.Type == ir.Number:
		b.constrain(v, pkNumber)
	case other.Type == ir.ArrayOf(ir.ElemFloat64):
		b.constrain(v, pkArray)
	default:
		b.skip(SkipTypeConflict, "a parameter is merged with a value that is neither a number nor a Float64Array")
	}
}

// unifyParams records that two unknown parameters meet in one variable and
// therefore have the same kind.
func (b *builder) unifyParams(x, y *ir.Value) {
	if b.final {
		b.internal("parameters unified in a final build")

		return
	}

	b.c.union(int(x.Aux), int(y.Aux))
	b.fail(errRestart)
}

// ---- sealing ----

// sealAll completes the loop-header merges once every block is filled.
func (b *builder) sealAll() {
	for _, bb := range b.order {
		bb.sealed = true
	}

	for i := 0; i < len(b.pending) && b.err == nil; i++ {
		p := b.pending[i]
		b.pc = b.fn.Insts[p.bb.start].PC
		b.complete(&p)
	}

	b.pending = nil
}

// complete handles the back-edge predecessors of a loop-header merge.
func (b *builder) complete(p *pendingPhi) {
	for i := p.done; i < len(p.bb.ir.Preds) && b.err == nil; i++ {
		val := b.readVar(p.v, b.byIR[p.bb.ir.Preds[i]])
		if b.err != nil {
			return
		}

		if p.phi == nil {
			if !b.sameValue(val, b.resolve(p.val)) {
				b.loopConflict(p.val, val)
			}

			continue
		}

		if val.Type != p.phi.Type || b.kind(val) == vkUnknown {
			b.loopConflict(p.phi, val)

			return
		}

		p.phi.Args = append(p.phi.Args, val)
	}
}

// loopConflict reports a variable whose value on a back edge cannot merge
// with its value on loop entry.
func (b *builder) loopConflict(entry, back *ir.Value) {
	if b.compatible(entry, back) {
		// Same phi-able type but the entry value could not be a phi.
		b.internal("unmerged loop variable")
	}
}

// removeTrivialPhis forwards every phi whose operands are all the same
// value (or the phi itself), to a fixed point, then rewrites all uses.
func (b *builder) removeTrivialPhis() {
	for changed := true; changed; {
		changed = false

		for _, blk := range b.f.Blocks {
			for _, phi := range blk.Phis {
				if _, gone := b.fwd[phi]; gone {
					continue
				}

				if rep := b.trivial(phi); rep != nil {
					b.fwd[phi] = rep
					changed = true
				}
			}
		}
	}

	for _, blk := range b.f.Blocks {
		kept := blk.Phis[:0]

		for _, phi := range blk.Phis {
			if _, gone := b.fwd[phi]; !gone {
				kept = append(kept, phi)
				b.resolveArgs(phi.Args)
			}
		}

		blk.Phis = kept

		for _, v := range blk.Insts {
			b.resolveArgs(v.Args)
		}

		t := &blk.Term
		b.resolveArgs(t.Args)

		if t.Cond != nil {
			t.Cond = b.resolve(t.Cond)
		}

		if t.Value != nil {
			t.Value = b.resolve(t.Value)
		}
	}
}

func (b *builder) resolveArgs(args []*ir.Value) {
	for i, a := range args {
		if a != nil {
			args[i] = b.resolve(a)
		}
	}
}

// trivial returns the value a phi merely forwards, or nil.
func (b *builder) trivial(phi *ir.Value) *ir.Value {
	var rep *ir.Value

	for _, a := range phi.Args {
		a = b.resolve(a)
		if a == phi || a == rep {
			continue
		}

		if rep != nil {
			return nil
		}

		rep = a
	}

	return rep
}
