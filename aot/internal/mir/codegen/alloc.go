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
// function object and the argument count are the function's parameters.
func fixedParam(v *mir.Value) uint32 {
	switch v.Op {
	case mir.OpThis:
		return paramThisVal
	case mir.OpFuncObj:
		return paramFuncObj
	case mir.OpArgCount:
		return paramArgc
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
func allocate(f *mir.Func, fn *qjsbc.Func, dom *mir.DomTree, live *liveness, uses usesFunc) *allocation {
	a := &allocation{color: make([]int32, f.NumValues)}
	for i := range a.color {
		a.color[i] = -1
	}

	needs := func(v *mir.Value) bool {
		return classOf(v.Rep) != clsNone && !isRemat(fn, v) && fixedParam(v) == noLocal
	}

	byID := make([]*mir.Value, f.NumValues)
	// projs lists the projections of each multi-result op: the op's
	// lowering writes them, so they take their colors with the op.
	projs := map[*mir.Value][]*mir.Value{}

	for _, b := range f.Blocks {
		for _, v := range b.Phis {
			byID[v.ID] = v
		}

		for _, v := range b.Insts {
			byID[v.ID] = v

			if v.Op == mir.OpProj && len(v.Args) == 1 {
				projs[v.Args[0]] = append(projs[v.Args[0]], v)
			}
		}
	}

	var occupied [numClasses][]bool

	take := func(c class, k int32) {
		for int(k) >= len(occupied[c]) {
			occupied[c] = append(occupied[c], false)
		}

		occupied[c][k] = true

		if int(k) >= a.ncolor[c] {
			a.ncolor[c] = int(k) + 1
		}
	}

	isFree := func(c class, k int32) bool {
		return int(k) >= len(occupied[c]) || !occupied[c][k]
	}

	firstFree := func(c class) int32 {
		for k, o := range occupied[c] {
			if !o {
				return int32(k)
			}
		}

		return int32(len(occupied[c]))
	}

	release := func(v *mir.Value) {
		if k := a.color[v.ID]; k >= 0 {
			occupied[classOf(v.Rep)][k] = false
		}
	}

	const unused = -2

	lastUse := make([]int, f.NumValues)

	var visit func(bi int)

	visit = func(bi int) {
		b := f.Blocks[bi]

		for c := range occupied {
			clear(occupied[c])
		}

		in, out := live.in[bi], live.out[bi]
		inIDs := in.Members()

		for _, id := range inIDs {
			lastUse[id] = unused
		}

		for _, v := range b.Phis {
			lastUse[v.ID] = unused
		}

		for _, v := range b.Insts {
			lastUse[v.ID] = unused
		}

		for i := range len(b.Insts) + 1 {
			for _, x := range uses(b, i) {
				lastUse[x.ID] = i
			}
		}

		for _, id := range inIDs {
			if v := byID[id]; v != nil && a.color[id] >= 0 {
				take(classOf(v.Rep), a.color[id])
			}
		}

		// Projections of the op ending the predecessor's try, written
		// before this block starts.
		if len(b.Preds) == 1 && b.Preds[0].Term.Kind == mir.TermTry && len(b.Preds[0].Insts) > 0 {
			for _, p := range projs[b.Preds[0].Insts[len(b.Preds[0].Insts)-1]] {
				if p.Block == b && a.color[p.ID] >= 0 {
					take(classOf(p.Rep), a.color[p.ID])
				}
			}
		}

		for _, id := range inIDs {
			if v := byID[id]; v != nil && lastUse[id] == unused && !out.Has(id) {
				release(v)
			}
		}

		for _, phi := range b.Phis {
			if !needs(phi) {
				continue
			}

			c := classOf(phi.Rep)
			k := int32(-1)

			for _, x := range phi.Args {
				if kx := a.color[x.ID]; kx >= 0 && classOf(x.Rep) == c && isFree(c, kx) {
					k = kx

					break
				}
			}

			if k < 0 {
				k = firstFree(c)
			}

			a.color[phi.ID] = k
			take(c, k)
		}

		for _, phi := range b.Phis {
			if lastUse[phi.ID] == unused && !out.Has(phi.ID) {
				release(phi)
			}
		}

		for i, v := range b.Insts {
			if needs(v) && a.color[v.ID] < 0 {
				c := classOf(v.Rep)
				k := firstFree(c)
				a.color[v.ID] = k
				take(c, k)
			}

			for _, p := range projs[v] {
				if needs(p) && a.color[p.ID] < 0 {
					c := classOf(p.Rep)
					k := firstFree(c)
					a.color[p.ID] = k
					take(c, k)
				}
			}

			for _, x := range uses(b, i) {
				if lastUse[x.ID] == i && !out.Has(x.ID) {
					release(x)
				}
			}

			if lastUse[v.ID] == unused && !out.Has(v.ID) {
				release(v)
			}
		}

		for _, c := range dom.Children[bi] {
			visit(c)
		}
	}

	if len(f.Blocks) > 0 {
		visit(0)
	}

	return a
}
