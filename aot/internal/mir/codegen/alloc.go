package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// noLocal marks a value without a Wasm local.
const noLocal = ^uint32(0)

// class is the Wasm value type a representation lives in.
type class uint8

const (
	clsNone class = iota
	clsI64        // RepTagged
	clsI32        // RepInt32, RepBool, RepPtr
	clsF64        // RepFloat64
	numClasses
)

var classType = [numClasses]byte{clsI64: wasmenc.TypeI64, clsI32: wasmenc.TypeI32, clsF64: wasmenc.TypeF64}

func classOf(r mir.Rep) class {
	switch r {
	case mir.RepTagged:
		return clsI64
	case mir.RepInt32, mir.RepBool, mir.RepPtr:
		return clsI32
	case mir.RepFloat64:
		return clsF64
	default:
		return clsNone
	}
}

// Wasm parameters of the JSAOTFunc ABI:
// (ctx i32, funcObj i64, thisVal i64, argc i32, argv i32, icData i32) -> i64.
const (
	paramCtx     uint32 = 0
	paramFuncObj uint32 = 1
	paramThisVal uint32 = 2
	paramArgc    uint32 = 3
	paramArgv    uint32 = 4
	paramICData  uint32 = 5
	numParams    uint32 = 6
)

// isRemat reports whether v is a constant that is rematerialized at each
// use instead of living in a local: the constants without a reference
// count. Refcounted constants (strings, functions and other constant pool
// entries, the empty string) are materialized once, at their definition.
func isRemat(fn *qjsbc.Func, v *mir.Value) bool {
	switch v.Op {
	case mir.OpConstUndef, mir.OpConstNull, mir.OpConstUninit, mir.OpConstBool, mir.OpConstInt32,
		mir.OpConstFloat64, mir.OpConstBigInt32:
		return true
	case mir.OpConstPool:
		if v.Aux < 0 || int(v.Aux) >= len(fn.CPool) {
			return false
		}

		switch fn.CPool[v.Aux].Kind {
		case qjsbc.ConstUndefined, qjsbc.ConstNull, qjsbc.ConstBool, qjsbc.ConstInt32, qjsbc.ConstFloat64:
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// fixedParam returns the Wasm parameter holding v, or noLocal: this, the
// function object and the argument count are the function's parameters
// (and the arguments, in a fast-ABI entry; the argument count is a local
// there).
func (g *gen) fixedParam(v *mir.Value) uint32 {
	switch v.Op {
	case mir.OpThis:
		return paramThisVal
	case mir.OpFuncObj:
		return paramFuncObj
	case mir.OpArgCount:
		return g.pArgc
	case mir.OpParam:
		return g.entryParam(v)
	default:
		return noLocal
	}
}

// allocation is the result of local allocation: each value's color (an
// index among the locals of its class), or -1.
type allocation struct {
	color  []int32 // by value ID
	ncolor [numClasses]int
}

// allocate assigns locals to values by greedy coloring in dominator-tree
// preorder (SSA interference graphs are chordal, so this uses the fewest
// colors for the liveness it is given), coalescing a phi with one of its
// operands when that operand's color is free at the phi's block. A value
// takes its color before the operands that die at its definition release
// theirs, so a result never shares a local with its own operands.
func allocate(
	f *mir.Func, fn *qjsbc.Func, dom *mir.DomTree, live *liveness, uses usesFunc, fixed func(*mir.Value) uint32,
) *allocation {
	r := &allocator{
		f: f, fn: fn, dom: dom, live: live, uses: uses, fixed: fixed,
		a:       &allocation{color: make([]int32, f.NumValues)},
		byID:    make([]*mir.Value, f.NumValues),
		projs:   map[*mir.Value][]*mir.Value{},
		lastUse: make([]int, f.NumValues),
	}

	for i := range r.a.color {
		r.a.color[i] = -1
	}

	for _, b := range f.Blocks {
		for _, v := range b.Phis {
			r.byID[v.ID] = v
		}

		for _, v := range b.Insts {
			r.byID[v.ID] = v

			if v.Op == mir.OpProj && len(v.Args) == 1 {
				r.projs[v.Args[0]] = append(r.projs[v.Args[0]], v)
			}
		}
	}

	if len(f.Blocks) > 0 {
		r.visit(0)
	}

	return r.a
}

// unused marks a value not used in the block being colored.
const unused = -2

type allocator struct {
	f    *mir.Func
	fn   *qjsbc.Func
	dom  *mir.DomTree
	live *liveness
	uses usesFunc
	// fixed returns the parameter holding a value, or noLocal.
	fixed func(*mir.Value) uint32
	a     *allocation
	byID  []*mir.Value
	// projs lists the projections of each multi-result op: the op's
	// lowering writes them, so they take their colors with the op.
	projs    map[*mir.Value][]*mir.Value
	occupied [numClasses][]bool
	// lastUse is the position of each value's last use in the block (len
	// of its Insts for the terminator), or unused.
	lastUse []int
}

func (r *allocator) needs(v *mir.Value) bool {
	return classOf(v.Rep) != clsNone && !isRemat(r.fn, v) && r.fixed(v) == noLocal
}

func (r *allocator) take(c class, k int32) {
	for int(k) >= len(r.occupied[c]) {
		r.occupied[c] = append(r.occupied[c], false)
	}

	r.occupied[c][k] = true

	if int(k) >= r.a.ncolor[c] {
		r.a.ncolor[c] = int(k) + 1
	}
}

func (r *allocator) isFree(c class, k int32) bool {
	return int(k) >= len(r.occupied[c]) || !r.occupied[c][k]
}

func (r *allocator) firstFree(c class) int32 {
	for k, o := range r.occupied[c] {
		if !o {
			return int32(k)
		}
	}

	return int32(len(r.occupied[c]))
}

func (r *allocator) release(v *mir.Value) {
	if k := r.a.color[v.ID]; k >= 0 {
		r.occupied[classOf(v.Rep)][k] = false
	}
}

// retake marks v's color occupied, if it has one.
func (r *allocator) retake(v *mir.Value) {
	if v != nil && r.a.color[v.ID] >= 0 {
		r.take(classOf(v.Rep), r.a.color[v.ID])
	}
}

// fresh gives v the first free color of its class if it needs one.
func (r *allocator) fresh(v *mir.Value) {
	if r.needs(v) && r.a.color[v.ID] < 0 {
		c := classOf(v.Rep)
		k := r.firstFree(c)
		r.a.color[v.ID] = k
		r.take(c, k)
	}
}

func (r *allocator) visit(bi int) {
	b := r.f.Blocks[bi]
	out := r.live.out[bi]

	inIDs := r.enter(b, bi)
	for _, id := range inIDs {
		if v := r.byID[id]; v != nil && r.lastUse[id] == unused && !out.Has(id) {
			r.release(v)
		}
	}

	r.colorPhis(b, out)

	for i, v := range b.Insts {
		r.fresh(v)

		for _, p := range r.projs[v] {
			r.fresh(p)
		}

		for _, x := range r.uses(b, i) {
			if r.lastUse[x.ID] == i && !out.Has(x.ID) {
				r.release(x)
			}
		}

		if r.lastUse[v.ID] == unused && !out.Has(v.ID) {
			r.release(v)
		}
	}

	for _, c := range r.dom.Children[bi] {
		r.visit(c)
	}
}

// enter computes the last uses in b and occupies the colors of the values
// live into it; it returns those values' IDs.
func (r *allocator) enter(b *mir.Block, bi int) []int {
	for c := range r.occupied {
		clear(r.occupied[c])
	}

	inIDs := r.live.in[bi].Members()

	for _, id := range inIDs {
		r.lastUse[id] = unused
	}

	for _, v := range b.Phis {
		r.lastUse[v.ID] = unused
	}

	for _, v := range b.Insts {
		r.lastUse[v.ID] = unused
	}

	for i := range len(b.Insts) + 1 {
		for _, x := range r.uses(b, i) {
			r.lastUse[x.ID] = i
		}
	}

	for _, id := range inIDs {
		r.retake(r.byID[id])
	}

	// Projections of the op ending the predecessor's try, written before
	// this block starts.
	if len(b.Preds) == 1 && b.Preds[0].Term.Kind == mir.TermTry && len(b.Preds[0].Insts) > 0 {
		for _, p := range r.projs[b.Preds[0].Insts[len(b.Preds[0].Insts)-1]] {
			if p.Block == b {
				r.retake(p)
			}
		}
	}

	return inIDs
}

// colorPhis colors b's phis, each with the color of one of its operands
// when that is free.
func (r *allocator) colorPhis(b *mir.Block, out mir.BitSet) {
	for _, phi := range b.Phis {
		if !r.needs(phi) {
			continue
		}

		c := classOf(phi.Rep)
		k := int32(-1)

		for _, x := range phi.Args {
			if kx := r.a.color[x.ID]; kx >= 0 && classOf(x.Rep) == c && r.isFree(c, kx) {
				k = kx

				break
			}
		}

		if k < 0 {
			k = r.firstFree(c)
		}

		r.a.color[phi.ID] = k
		r.take(c, k)
	}

	for _, phi := range b.Phis {
		if r.lastUse[phi.ID] == unused && !out.Has(phi.ID) {
			r.release(phi)
		}
	}
}
