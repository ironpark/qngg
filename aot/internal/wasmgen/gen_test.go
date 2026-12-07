package wasmgen_test

import (
	"math/rand/v2"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
)

// A generator of random, Verify-clean modules for FuzzEmit.
//
// Structured mode writes a small imperative program over typed variables
// (numbers, booleans, typed arrays) and converts it to SSA while it goes:
// if/else, counter-bounded while and do-while loops with conditional and
// labeled break/continue, early returns, swaps, array allocation, loads and
// stores, calls to lower-numbered functions, fuel-guarded self recursion
// and tail calls. Every merge gets phis (also trivial ones), so the
// lowering sees swap cycles, constant phi operands, array phis and
// critical edges. Every loop is bounded, so every program terminates.
//
// Random-CFG mode wires random edges between a few blocks (possibly
// irreducible, possibly non-terminating) over straight-line code, to cover
// control-flow shapes no structured program produces.

// genTricky are the numbers constants and arguments are drawn from.
var genTricky = []float64{
	0, negZero, 1, -1, 2, 3, 0.5, -0.5, 1.5, 2.5, 7, 255.5, -129,
	nan, inf, -inf, 1 << 31, 1 << 32, 1<<32 + 1, 1 << 52, 1<<52 + 1, 1 << 63, 1e20, 1e22, 5e-324,
	0.49999999999999994,
}

func genNum(rng *rand.Rand) float64 {
	if rng.IntN(3) == 0 {
		return float64(rng.IntN(6))
	}

	return genTricky[rng.IntN(len(genTricky))]
}

var genElems = []ir.Elem{
	ir.ElemInt8, ir.ElemUint8, ir.ElemUint8Clamped, ir.ElemInt16, ir.ElemUint16,
	ir.ElemInt32, ir.ElemUint32, ir.ElemFloat32, ir.ElemFloat64,
}

// genModule generates 1-4 functions, each calling only lower ones. arena
// adds statements aimed at loop-scoped arena reclamation (arenaStmt).
func genModule(rng *rand.Rand, arena bool) []*irtest.Builder {
	n := 1 + rng.IntN(4)
	bs := make([]*irtest.Builder, 0, n)
	funcs := make([]*ir.Func, 0, n)

	for i := range n {
		fg := newFnGen(rng, i, funcs, i == n-1)
		fg.arena = arena
		fg.generate()
		bs = append(bs, fg.b)
		funcs = append(funcs, fg.b.F)
	}

	return bs
}

// join is a block with several incoming edges: a loop header (phis made
// up front, one per variable plus the loop counter, operands appended per
// edge) or a merge (the variable environments of the edges, settled into
// phis once all edges are known).
type join struct {
	blk  *ir.Block
	phis []*ir.Value
	envs [][]*ir.Value
}

func (j *join) record(env []*ir.Value) {
	if j.phis != nil {
		for k, p := range j.phis {
			p.Args = append(p.Args, env[k])
		}

		return
	}

	j.envs = append(j.envs, slices.Clone(env))
}

type loopCtx struct {
	header  *join
	exit    *join
	counter *ir.Value
	while   bool // continue is allowed (it re-tests the condition)
}

type fnGen struct {
	rng     *rand.Rand
	b       *irtest.Builder
	callees []*ir.Func

	vars  []ir.Type
	env   []*ir.Value
	cur   *ir.Block
	fuel  *ir.Value   // parameter 0: bounds recursion
	extra []*ir.Value // loop counters in scope
	loops []*loopCtx
	arena bool // generate arenaStmt too
	watch int  // arena mode: the number variable arenaStmt last wrote, plus 1
	stmts int
}

func newFnGen(rng *rand.Rand, index int, callees []*ir.Func, top bool) *fnGen {
	params := []ir.Type{ir.Number}

	for range rng.IntN(4) {
		switch k := rng.IntN(6); {
		case k < 3:
			params = append(params, ir.Number)
		case k < 5 || top:
			params = append(params, f64T)
		default:
			params = append(params, ir.ArrayOf(genElems[rng.IntN(len(genElems))]))
		}

		if !top && rng.IntN(8) == 0 {
			params[len(params)-1] = ir.Ignored
		}
	}

	result := []ir.Type{ir.Number, ir.Number, ir.Bool, ir.Undef}[rng.IntN(4)]

	return &fnGen{
		rng:     rng,
		b:       irtest.New(index, "gen", params, result),
		callees: callees,
		stmts:   4 + rng.IntN(20),
	}
}

func (g *fnGen) generate() {
	b := g.b
	g.cur = b.Block()
	f := b.F

	var params []*ir.Value

	for i, p := range f.Params {
		if p.Kind != ir.KindIgnored {
			params = append(params, b.Param(g.cur, i))
		}
	}

	g.fuel = params[0]

	if f.Result == ir.Undef || g.rng.IntN(4) == 0 {
		b.Undef(g.cur)
	}

	if g.rng.IntN(4) == 0 {
		b.Uninit(g.cur)
	}

	// Variables: numbers, booleans and arrays, initialized from the
	// parameters or constants.
	addVar := func(t ir.Type, v *ir.Value) {
		g.vars = append(g.vars, t)
		g.env = append(g.env, v)
	}

	for range 2 + g.rng.IntN(3) {
		addVar(ir.Number, g.pickOr(params, ir.Number, func() *ir.Value { return g.num(genNum(g.rng)) }))
	}

	for range 1 + g.rng.IntN(2) {
		addVar(ir.Bool, g.b.Bool(g.cur, g.rng.IntN(2) == 0))
	}

	for range 1 + g.rng.IntN(3) {
		t := ir.ArrayOf(genElems[g.rng.IntN(len(genElems))])
		if g.rng.IntN(2) == 0 {
			t = f64T
		}

		addVar(t, g.pickOr(params, t, func() *ir.Value {
			return g.b.NewArray(g.cur, t.Elem, g.num(float64(g.rng.IntN(6))))
		}))
	}

	// In arena mode every array parameter gets a variable, so an array a
	// self tail call passes is read (and rotated) by the next invocation.
	if g.arena {
		for _, p := range params {
			if p.Type.Kind == ir.KindArray {
				addVar(p.Type, p)
			}
		}
	}

	g.seq(0)

	for g.cur != nil {
		g.ret()
	}
}

// pickOr returns a random value of type t from vs, or mk() if none (or by chance).
func (g *fnGen) pickOr(vs []*ir.Value, t ir.Type, mk func() *ir.Value) *ir.Value {
	var ok []*ir.Value

	for _, v := range vs {
		if v.Type == t {
			ok = append(ok, v)
		}
	}

	if len(ok) == 0 || g.rng.IntN(3) == 0 {
		return mk()
	}

	return ok[g.rng.IntN(len(ok))]
}

func (g *fnGen) num(x float64) *ir.Value { return g.b.Num(g.cur, x) }

func (g *fnGen) varsOf(t ir.Type) []int {
	var out []int

	for k, vt := range g.vars {
		if vt == t {
			out = append(out, k)
		}
	}

	return out
}

func (g *fnGen) arrayVars() []int {
	var out []int

	for k, vt := range g.vars {
		if vt.Kind == ir.KindArray {
			out = append(out, k)
		}
	}

	return out
}

func (g *fnGen) seq(depth int) {
	for n := 1 + g.rng.IntN(4); n > 0 && g.cur != nil && g.stmts > 0; n-- {
		g.stmts--
		g.stmt(depth)
	}
}

func (g *fnGen) stmt(depth int) {
	// Drawn only in arena mode, so other modes keep their programs (and
	// the saved fuzz seeds their meaning).
	if g.arena && g.rng.IntN(4) == 0 {
		g.arenaStmt()

		return
	}

	switch r := g.rng.IntN(20); {
	case r < 5:
		g.assign()
	case r < 7:
		g.store()
	case r < 8:
		g.swap()
	case r < 11 && depth < 3:
		g.ifStmt(depth, nil)
	case r < 13 && depth < 3:
		g.loop(depth)
	case r < 15 && len(g.loops) > 0:
		g.jumpOut()
	case r < 16:
		g.ifStmt(depth, g.ret)
	case r < 17 && g.rng.IntN(2) == 0:
		g.ifStmt(depth, func() {
			irtest.Bail(g.cur, ir.BailCode(1+g.rng.IntN(4)))
			g.cur = nil
		})
	case r < 18:
		g.callStmt(depth)
	default:
		g.assign()
	}
}

func (g *fnGen) assign() {
	k := g.rng.IntN(len(g.vars))

	switch t := g.vars[k]; t.Kind {
	case ir.KindNumber:
		g.env[k] = g.numExpr(2, false)
	case ir.KindBool:
		g.env[k] = g.boolExpr(2)
	default:
		same := g.varsOf(t)
		if g.rng.IntN(3) == 0 && len(same) > 1 {
			g.env[k] = g.env[same[g.rng.IntN(len(same))]]
		} else {
			g.env[k] = g.newArray(t)
		}
	}
}

func (g *fnGen) newArray(t ir.Type) *ir.Value {
	var n *ir.Value

	switch g.rng.IntN(8) {
	case 0:
		n = g.numExpr(1, true) // anything: RangeError, NaN → 0, ...
	case 1:
		n = g.b.Op(g.cur, ir.OpMod, g.numExpr(1, true), g.num(9))
	default:
		n = g.num(float64(g.rng.IntN(6)))
	}

	return g.b.NewArray(g.cur, t.Elem, n)
}

func (g *fnGen) store() {
	as := g.arrayVars()
	a := g.env[as[g.rng.IntN(len(as))]]
	g.b.Store(g.cur, a, g.index(), g.numExpr(2, true))
}

func (g *fnGen) index() *ir.Value {
	switch g.rng.IntN(6) {
	case 0:
		return g.numExpr(1, false)
	case 1:
		if len(g.extra) > 0 {
			return g.extra[g.rng.IntN(len(g.extra))]
		}
	case 2:
		return g.num(genNum(g.rng))
	}

	return g.num(float64(g.rng.IntN(5)))
}

// arenaStmt exercises loop-scoped arena reclamation. Either a temporary
// array that dies within the statement (an enclosing loop may then reset
// $heap every iteration), or a double-buffer rotation, prev = cur;
// cur = new; cur[i] = step + c; m = prev[i] + 0, whose header phis (or
// self-tail-call arguments) must keep the arena from resetting: a reset
// would let the new buffer reuse the old one's memory, and prev[i] would
// read this step's value.
func (g *fnGen) arenaStmt() {
	b, blk := g.b, g.cur
	nums := g.varsOf(ir.Number)
	m := nums[g.rng.IntN(len(nums))]
	as := g.arrayVars()
	k := as[g.rng.IntN(len(as))]
	t := g.vars[k]
	i := g.num(float64(g.rng.IntN(2)))
	n := g.num(float64(2 + g.rng.IntN(4)))

	// The stored value differs between loop iterations (the counter) and
	// between self-tail-call invocations (the fuel parameter), so a buffer
	// clobbered by the next one's allocation reads differently.
	step := g.fuel
	if len(g.extra) > 0 {
		step = g.extra[len(g.extra)-1]
	}

	val := b.Op(blk, ir.OpAdd, step, g.num(float64(1+g.rng.IntN(100))))

	var others []int

	for _, j := range g.varsOf(t) {
		if j != k {
			others = append(others, j)
		}
	}

	if len(others) == 0 || g.rng.IntN(2) == 0 {
		g.watch = m + 1
		tmp := b.NewArray(blk, t.Elem, n)
		b.Store(blk, tmp, i, val)
		g.env[m] = b.Op(blk, ir.OpAdd, g.env[m], b.Load(blk, tmp, i, ir.OOBBail))

		return
	}

	g.watch = m + 1
	j := others[g.rng.IntN(len(others))]
	g.env[j] = g.env[k]
	g.env[k] = b.NewArray(blk, t.Elem, n)
	b.Store(blk, g.env[k], i, val)
	g.env[m] = b.Op(blk, ir.OpAdd, b.Load(blk, g.env[j], i, ir.OOBNaN), g.num(0))
}

// swap exchanges two variables of the same type (a parallel assignment).
func (g *fnGen) swap() {
	k := g.rng.IntN(len(g.vars))
	same := g.varsOf(g.vars[k])
	j := same[g.rng.IntN(len(same))]
	g.env[k], g.env[j] = g.env[j], g.env[k]
}

var genBinary = []ir.Op{
	ir.OpAdd, ir.OpSub, ir.OpMul, ir.OpDiv, ir.OpMod, ir.OpPow,
	ir.OpAnd, ir.OpOr, ir.OpXor, ir.OpShl, ir.OpSar, ir.OpShr,
}

// numExpr builds a number expression. nanOK says the consumer is a
// ToNumber/ToBoolean context, where an OOBNaN load is legal.
func (g *fnGen) numExpr(depth int, nanOK bool) *ir.Value {
	b, blk := g.b, g.cur

	if depth <= 0 || g.rng.IntN(4) == 0 {
		return g.numLeaf()
	}

	switch g.rng.IntN(11) {
	case 0, 1, 2, 3:
		op := genBinary[g.rng.IntN(len(genBinary))]

		return b.Op(blk, op, g.numExpr(depth-1, true), g.numExpr(depth-1, true))
	case 4:
		op := []ir.Op{ir.OpNeg, ir.OpBitNot}[g.rng.IntN(2)]

		return b.Op(blk, op, g.numExpr(depth-1, true))
	case 5:
		return g.mathExpr(depth)
	case 6:
		return b.Op(blk, ir.OpBoolToNum, g.boolExpr(depth-1))
	case 7, 8:
		as := g.arrayVars()
		a := g.env[as[g.rng.IntN(len(as))]]
		oob := ir.OOBBail

		if nanOK && g.rng.IntN(3) != 0 {
			oob = ir.OOBNaN
		}

		return b.Load(blk, a, g.index(), oob)
	case 9:
		as := g.arrayVars()

		return b.Len(blk, g.env[as[g.rng.IntN(len(as))]])
	default:
		if v := g.call(depth, ir.Number); v != nil {
			return v
		}

		return g.numLeaf()
	}
}

func (g *fnGen) mathExpr(depth int) *ir.Value {
	for {
		fn := ir.MathFn(1 + g.rng.IntN(ir.NumMathFns-1))
		info := ir.MathFns[fn]

		if info.ReturnsBool {
			continue
		}

		n := info.Arity
		if n < 0 {
			n = 2 + g.rng.IntN(3)
		}

		args := make([]*ir.Value, n)
		for i := range args {
			args[i] = g.numExpr(depth-1, true)
		}

		return g.b.Math(g.cur, fn, args...)
	}
}

func (g *fnGen) numLeaf() *ir.Value {
	switch r := g.rng.IntN(8); {
	case r < 4:
		nv := g.varsOf(ir.Number)

		return g.env[nv[g.rng.IntN(len(nv))]]
	case r < 5 && len(g.extra) > 0:
		return g.extra[g.rng.IntN(len(g.extra))]
	case r < 6:
		return g.fuel
	default:
		return g.num(genNum(g.rng))
	}
}

func (g *fnGen) boolExpr(depth int) *ir.Value {
	b, blk := g.b, g.cur

	if depth <= 0 {
		if bv := g.varsOf(ir.Bool); g.rng.IntN(2) == 0 {
			return g.env[bv[g.rng.IntN(len(bv))]]
		}

		return b.Op(blk, ir.OpLt, g.numLeaf(), g.numLeaf())
	}

	switch g.rng.IntN(9) {
	case 0, 1, 2:
		op := []ir.Op{ir.OpLt, ir.OpLe, ir.OpGt, ir.OpGe}[g.rng.IntN(4)]

		return b.Op(blk, op, g.numExpr(depth-1, true), g.numExpr(depth-1, true))
	case 3:
		op := []ir.Op{ir.OpEq, ir.OpNe}[g.rng.IntN(2)]

		return b.Op(blk, op, g.numExpr(depth-1, false), g.numExpr(depth-1, false))
	case 4:
		return b.Op(blk, ir.OpNot, g.boolExpr(depth-1))
	case 5:
		op := []ir.Op{ir.OpBoolEq, ir.OpBoolNe}[g.rng.IntN(2)]

		return b.Op(blk, op, g.boolExpr(depth-1), g.boolExpr(depth-1))
	case 6:
		return b.Op(blk, ir.OpToBool, g.numExpr(depth-1, true))
	case 7:
		fn := []ir.MathFn{ir.MathIsNaN, ir.MathIsFinite}[g.rng.IntN(2)]

		return b.Math(blk, fn, g.numExpr(depth-1, false))
	default:
		if v := g.call(depth, ir.Bool); v != nil {
			return v
		}

		return g.boolExpr(0)
	}
}

// callArgs builds arguments for callee: fuel-1 first, then values of the
// parameter types (a fresh array when no variable has the type).
func (g *fnGen) callArgs(callee *ir.Func) []*ir.Value {
	args := make([]*ir.Value, len(callee.Params))

	for i, p := range callee.Params {
		switch {
		case i == 0:
			args[i] = g.b.Op(g.cur, ir.OpSub, g.fuel, g.num(1))
		case p.Kind == ir.KindNumber:
			args[i] = g.numExpr(1, false)
		case p.Kind == ir.KindArray:
			vs := g.varsOf(p)
			if len(vs) == 0 || g.rng.IntN(5) == 0 {
				args[i] = g.newArray(p)
			} else {
				args[i] = g.env[vs[g.rng.IntN(len(vs))]]
			}
		}
	}

	return args
}

// call calls a random lower-numbered function returning result, or
// returns nil when there is none.
func (g *fnGen) call(depth int, result ir.Type) *ir.Value {
	var ok []*ir.Func

	for _, c := range g.callees {
		if c.Result == result {
			ok = append(ok, c)
		}
	}

	if len(ok) == 0 || depth <= 0 {
		return nil
	}

	callee := ok[g.rng.IntN(len(ok))]

	return g.b.Call(g.cur, callee, g.callArgs(callee)...)
}

// callStmt calls a lower function or (guarded by fuel > 0) itself, and
// assigns a number result to a variable.
func (g *fnGen) callStmt(depth int) {
	self := g.b.F

	if len(g.callees) == 0 || g.rng.IntN(3) == 0 {
		if depth >= 3 {
			return
		}

		cond := g.b.Op(g.cur, ir.OpGt, g.fuel, g.num(0))
		g.ifWith(depth, cond, func() {
			g.assignCall(self)
		})

		return
	}

	g.assignCall(g.callees[g.rng.IntN(len(g.callees))])
}

func (g *fnGen) assignCall(callee *ir.Func) {
	v := g.b.Call(g.cur, callee, g.callArgs(callee)...)
	if v.Type == ir.Number || v.Type == ir.Bool {
		vs := g.varsOf(v.Type)
		g.env[vs[g.rng.IntN(len(vs))]] = v
	}
}

// ret ends the current block with a return, a tail call to a lower
// function, or a fuel-guarded self tail call.
func (g *fnGen) ret() {
	f := g.b.F

	switch g.rng.IntN(6) {
	case 0:
		cond := g.b.Op(g.cur, ir.OpGt, g.fuel, g.num(0))
		yes, no := g.b.Block(), g.b.Block()
		irtest.Branch(g.cur, cond, yes, no)

		g.cur = yes
		irtest.TailCall(yes, f, g.callArgs(f)...)
		g.cur = no
		g.plainReturn()

		return
	case 1:
		for _, c := range g.callees {
			if c.Result == f.Result {
				irtest.TailCall(g.cur, c, g.callArgs(c)...)
				g.cur = nil

				return
			}
		}
	}

	g.plainReturn()
}

func (g *fnGen) plainReturn() {
	var v *ir.Value

	switch g.b.F.Result {
	case ir.Number:
		// In arena mode, usually make what arenaStmt read observable.
		if g.arena && g.watch > 0 && g.rng.IntN(4) != 0 {
			v = g.env[g.watch-1]

			break
		}

		v = g.numExpr(2, false)
	case ir.Bool:
		v = g.boolExpr(2)
	}

	irtest.Return(g.cur, v)
	g.cur = nil
}

// settle turns a merge's recorded environments into the current one,
// adding a phi for each variable (also, sometimes, when every edge brings
// the same value).
func (g *fnGen) settle(j *join) {
	g.cur = j.blk
	env := make([]*ir.Value, len(g.vars))

	for k, t := range g.vars {
		first := j.envs[0][k]
		same := true
		args := make([]*ir.Value, len(j.envs))

		for e, en := range j.envs {
			args[e] = en[k]
			same = same && en[k] == first
		}

		if same && g.rng.IntN(3) != 0 {
			env[k] = first

			continue
		}

		env[k] = g.b.Phi(j.blk, t, args...)
	}

	g.env = env
}

// ifStmt: if (cond) { seq or then() } [else { seq }].
func (g *fnGen) ifStmt(depth int, then func()) {
	cond := g.boolExpr(2)
	if then == nil {
		then = func() { g.seq(depth + 1) }
	}

	g.ifWith(depth, cond, then)
}

func (g *fnGen) ifWith(depth int, cond *ir.Value, then func()) {
	b := g.b
	merge := &join{blk: b.Block()}
	tb := b.Block()
	before := slices.Clone(g.env)
	hasElse := g.rng.IntN(2) == 0

	var eb *ir.Block

	if hasElse {
		eb = b.Block()
		irtest.Branch(g.cur, cond, tb, eb)
	} else {
		irtest.Branch(g.cur, cond, tb, merge.blk)
		merge.record(g.env)
	}

	g.cur = tb
	then()
	g.fallInto(merge)

	if hasElse {
		g.env = slices.Clone(before)
		g.cur = eb
		g.seq(depth + 1)
		g.fallInto(merge)
	}

	if len(merge.envs) == 0 {
		g.cur = nil

		return
	}

	g.settle(merge)
}

func (g *fnGen) fallInto(j *join) {
	if g.cur != nil {
		irtest.Jump(g.cur, j.blk)
		j.record(g.env)
		g.cur = nil
	}
}

// headerEnv is the environment of an edge into a loop header.
func headerEnv(env []*ir.Value, counter *ir.Value) []*ir.Value {
	return append(slices.Clone(env), counter)
}

func (g *fnGen) loop(depth int) {
	b := g.b
	limit := float64(g.rng.IntN(5))
	while := g.rng.IntN(3) != 0

	hdr := &join{blk: b.Block()}
	for _, t := range g.vars {
		hdr.phis = append(hdr.phis, b.Phi(hdr.blk, t))
	}

	counter := b.Phi(hdr.blk, ir.Number)
	hdr.phis = append(hdr.phis, counter)
	exit := &join{blk: b.Block()}
	lc := &loopCtx{header: hdr, exit: exit, counter: counter, while: while}

	zero := g.num(0)
	irtest.Jump(g.cur, hdr.blk)
	hdr.record(headerEnv(g.env, zero))
	g.env = slices.Clone(hdr.phis[:len(g.vars)])
	g.cur = hdr.blk

	if while {
		body := b.Block()
		irtest.Branch(hdr.blk, b.Op(hdr.blk, ir.OpLt, counter, g.num(limit)), body, exit.blk)
		exit.record(g.env)
		g.cur = body
	} else {
		limit = max(limit, 1)
	}

	g.loops = append(g.loops, lc)
	g.extra = append(g.extra, counter)
	g.seq(depth + 1)
	g.loops = g.loops[:len(g.loops)-1]
	g.extra = g.extra[:len(g.extra)-1]

	if g.cur != nil {
		inc := b.Op(g.cur, ir.OpAdd, counter, g.num(1))

		if while {
			irtest.Jump(g.cur, hdr.blk)
			hdr.record(headerEnv(g.env, inc))
		} else {
			irtest.Branch(g.cur, b.Op(g.cur, ir.OpLt, inc, g.num(limit)), hdr.blk, exit.blk)
			hdr.record(headerEnv(g.env, inc))
			exit.record(g.env)
		}

		g.cur = nil
	}

	if len(exit.envs) == 0 {
		return
	}

	g.settle(exit)
}

// jumpOut emits a (possibly conditional) break or continue of an
// enclosing loop, usually the innermost.
func (g *fnGen) jumpOut() {
	lc := g.loops[len(g.loops)-1]
	if g.rng.IntN(4) == 0 {
		lc = g.loops[g.rng.IntN(len(g.loops))]
	}

	b := g.b
	cont := lc.while && g.rng.IntN(2) == 0

	var (
		target *join
		env    []*ir.Value
	)

	if cont {
		target, env = lc.header, headerEnv(g.env, b.Op(g.cur, ir.OpAdd, lc.counter, g.num(1)))
	} else {
		target, env = lc.exit, g.env
	}

	if g.rng.IntN(4) == 0 {
		irtest.Jump(g.cur, target.blk)
		target.record(env)
		g.cur = nil

		return
	}

	rest := b.Block()
	cond := g.boolExpr(1)

	if g.rng.IntN(2) == 0 {
		irtest.Branch(g.cur, cond, target.blk, rest)
	} else {
		irtest.Branch(g.cur, b.Op(g.cur, ir.OpNot, cond), rest, target.blk)
	}

	target.record(env)
	g.cur = rest
}

// genRandomCFG builds f(x number, a Float64Array) number over random edges
// between up to 8 blocks; each non-entry block has a number phi whose
// operands are entry values, and code over entry values, its phi and its
// own values. The graph may be irreducible and may not terminate.
func genRandomCFG(rng *rand.Rand) *irtest.Builder {
	b := irtest.New(0, "cfg", []ir.Type{ir.Number, f64T}, ir.Number)
	n := 2 + rng.IntN(7)
	blocks := make([]*ir.Block, n)

	for i := range blocks {
		blocks[i] = b.Block()
	}

	e := blocks[0]
	x, a := b.Param(e, 0), b.Param(e, 1)
	entryNums := []*ir.Value{x, b.Num(e, genNum(rng)), b.Len(e, a)}
	conds := make([]*ir.Value, n)
	conds[0] = b.Op(e, ir.OpLt, x, b.Num(e, genNum(rng)))

	for i, blk := range blocks[1:] {
		phi := b.Phi(blk, ir.Number)
		local := []*ir.Value{phi}

		for range rng.IntN(4) {
			op := genBinary[rng.IntN(len(genBinary))]
			local = append(local, b.Op(blk, op, local[rng.IntN(len(local))], entryNums[rng.IntN(len(entryNums))]))
		}

		if rng.IntN(3) == 0 {
			b.Store(blk, a, b.Num(blk, float64(rng.IntN(3))), local[len(local)-1])
		}

		conds[i+1] = b.Op(blk, ir.OpLt, local[len(local)-1], b.Num(blk, float64(rng.IntN(20))))

		if rng.IntN(4) == 0 {
			irtest.Return(blk, local[len(local)-1])
		}
	}

	for i, blk := range blocks {
		if blk.Term.Kind != ir.TermInvalid {
			continue
		}

		s := 1 + rng.IntN(n-1)
		if t := 1 + rng.IntN(n-1); t != s && rng.IntN(3) != 0 {
			irtest.Branch(blk, conds[i], blocks[s], blocks[t])
		} else {
			irtest.Jump(blk, blocks[s])
		}
	}

	for _, blk := range blocks[1:] {
		phi := blk.Phis[0]
		for range blk.Preds {
			phi.Args = append(phi.Args, entryNums[rng.IntN(len(entryNums))])
		}
	}

	return b
}

// genArgs draws arguments for f: fuel first (small), then tricky numbers
// and Float64Arrays of up to 5 elements.
func genArgs(rng *rand.Rand, f *ir.Func) ([]arg, bool) {
	args := make([]arg, len(f.Params))

	for i, p := range f.Params {
		switch {
		case p.Kind == ir.KindArray && p.Elem != ir.ElemFloat64:
			return nil, false // irinterp takes only Float64Array arguments
		case p.Kind == ir.KindArray:
			xs := make([]float64, rng.IntN(6))
			for k := range xs {
				xs[k] = genNum(rng)
			}

			args[i] = f64s(xs...)
		case i == 0:
			args[i] = num(float64(rng.IntN(4)))
		default:
			args[i] = num(genNum(rng))
		}
	}

	return args, true
}
