// Package kernel specializes the closed numeric SSA inferred by unit for
// shared-memory calls. The signature, OOB modes and direct call graph come
// from unit. There are no JS calls, allocations or owned references here.
// This is a separate MIR pipeline: an entry decline retries the whole call,
// so JS frame states, RC and mid-loop deopts would be inappropriate.
package kernel

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/mir"
)

// Graph uses MIR blocks, phis, use lists and loop analysis. Keep the
// source immediates for scalar ops outside the range analysis (MathFn,
// OOB, etc.) and the original SSA numbering for deterministic emission.
type Graph struct {
	*mir.Func

	dom      *mir.DomTree
	forest   *mir.LoopForest
	loopErr  error
	source   *ir.Func
	plainIdx []int
	origin   map[*mir.Value]*ir.Value
}

// Build imports one verified numeric function. A checked view replaces
// every use of an array parameter, including through phis and direct calls.
// The shared guard checks the views once at entry; internal callees inherit
// them. No instruction in a kernel can detach, resize or invalidate one.
func Build(f *ir.Func, plainIdx []int) *Graph {
	g := &Graph{Func: mir.NewFunc(f.Name), source: f, plainIdx: plainIdx,
		origin: make(map[*mir.Value]*ir.Value, f.NumValues)}

	values := make([]*mir.Value, f.NumValues)
	for _, b := range f.Blocks {
		mb := g.NewBlock()
		for _, v := range b.Phis {
			m := mb.NewPhi(mir.RepNone)
			g.record(v, m)
			values[v.ID] = m
		}

		for _, v := range b.Insts {
			op, aux := operation(v)
			if op == mir.OpKernelCall && plainIdx != nil {
				aux = int64(plainIdx[aux])
			}

			m := mb.NewValue(op, aux)
			g.record(v, m)

			if v.Op == ir.OpParam && v.Type.Kind == ir.KindArray {
				m.Rep, m.Type = mir.RepTagged, mir.TObject

				check := mir.OpCheckFloat64Array
				if plainIdx != nil || v.Type.Elem == ir.ElemValue {
					check = mir.OpCheckNumElems
				}

				m = mb.NewValue(check, v.Aux, m)
			}

			values[v.ID] = m
		}
	}

	args := func(vs []*ir.Value) []*mir.Value {
		out := make([]*mir.Value, 0, len(vs))
		for _, v := range vs {
			var x *mir.Value
			if v != nil {
				x = values[v.ID]
			}

			out = append(out, x)
		}

		return out
	}
	for m, v := range g.origin {
		for _, x := range args(v.Args) {
			m.AddArg(x)
		}
	}

	g.linkBlocks(f, values, args)
	g.dom = mir.ComputeDominators(g.Func)
	g.forest, g.loopErr = mir.FindLoops(g.Func, g.dom)

	return g
}

// Loops lowers the MIR loop forest for the Wasm structurer, SIMD and
// scalar unroller. Block positions are invariant across lowering, and
// parents precede children. Plain array bounds use the very same forest.
func (g *Graph) Loops() ([][]int, *ir.LoopForest, error) {
	if g.loopErr != nil {
		return nil, nil, g.loopErr
	}

	out := &ir.LoopForest{Innermost: make([]*ir.Loop, len(g.Blocks))}

	loops := make(map[*mir.Loop]*ir.Loop, len(g.forest.Loops))
	for _, l := range g.forest.Loops {
		x := &ir.Loop{Header: l.Header, Blocks: l.Blocks, Latches: l.Latches, Parent: loops[l.Parent], Depth: l.Depth}
		out.Loops = append(out.Loops, x)
		loops[l] = x
	}

	for i, l := range g.forest.Innermost {
		out.Innermost[i] = loops[l]
	}

	return g.dom.Children, out, nil
}

func operation(v *ir.Value) (mir.Op, int64) {
	switch v.Op {
	case ir.OpParam:
		return mir.OpParam, v.Aux
	case ir.OpArrayLen:
		return mir.OpKernelLen, 0
	case ir.OpArrayLoad:
		return mir.OpLoadElemF64, int64(v.OOB)
	case ir.OpArrayStore:
		return mir.OpStoreElemF64, 0
	case ir.OpCall:
		return mir.OpKernelCall, v.Aux
	case ir.OpConstNum:
		return mir.OpConstFloat64, int64(math.Float64bits(v.Num))
	case ir.OpAdd, ir.OpSub, ir.OpMul, ir.OpDiv:
		return mir.OpF64Arith, int64(v.Op - ir.OpAdd)
	case ir.OpLt, ir.OpLe, ir.OpGt, ir.OpGe, ir.OpEq, ir.OpNe:
		return mir.OpF64Cmp, int64(v.Op - ir.OpLt)
	default:
		return mir.OpKernelScalar, int64(v.Op)
	}
}

func opcode(v *mir.Value) ir.Op {
	switch v.Op {
	case mir.OpPhi:
		return ir.OpPhi
	case mir.OpParam, mir.OpCheckNumElems, mir.OpCheckFloat64Array:
		return ir.OpParam
	case mir.OpKernelLen:
		return ir.OpArrayLen
	case mir.OpLoadElemF64:
		return ir.OpArrayLoad
	case mir.OpStoreElemF64:
		return ir.OpArrayStore
	case mir.OpKernelCall:
		return ir.OpCall
	case mir.OpConstFloat64:
		return ir.OpConstNum
	case mir.OpF64Arith:
		return ir.OpAdd + ir.Op(v.Aux)
	case mir.OpF64Cmp:
		return ir.OpLt + ir.Op(v.Aux)
	case mir.OpKernelScalar:
		return ir.Op(v.Aux)
	}

	return ir.OpInvalid
}

func number(v *mir.Value) float64 { return math.Float64frombits(uint64(v.Aux)) }

// Lower specializes the array representation throughout the graph.
// Build redirects calls into the same version. A nil index map selects typed
// arrays. ElemValue is an emission detail: wasmgen will only admit that
// version with a successful entry proof for the whole call tree.
func (g *Graph) Lower() *ir.Func {
	plainIdx := g.plainIdx
	index := func(i int) int {
		if plainIdx != nil {
			return plainIdx[i]
		}

		return i
	}
	f := g.source
	out := &ir.Func{Name: f.Name, Index: index(f.Index), Result: f.Result, Params: slices.Clone(f.Params),
		NumValues: f.NumValues}

	retype := func(t ir.Type) ir.Type {
		if plainIdx != nil && t.Kind == ir.KindArray {
			t.Elem = ir.ElemValue
		}

		return t
	}
	for i, t := range out.Params {
		out.Params[i] = retype(t)
	}

	values := make(map[*mir.Value]*ir.Value, len(g.origin))
	for _, b := range g.Blocks {
		ib := &ir.Block{ID: b.ID}
		out.Blocks = append(out.Blocks, ib)

		for _, m := range slices.Concat(b.Phis, b.Insts) {
			if m.Op == mir.OpCheckNumElems || m.Op == mir.OpCheckFloat64Array {
				values[m] = values[m.Args[0]]

				continue
			}

			v := *g.origin[m]

			v.Block, v.Op, v.Type, v.Args = ib, opcode(m), retype(v.Type), nil
			switch m.Op {
			case mir.OpKernelCall:
				v.Aux = m.Aux
			case mir.OpLoadElemF64:
				v.OOB = ir.OOBMode(m.Aux)
			case mir.OpConstFloat64:
				v.Num = number(m)
			}

			values[m] = &v
			if m.Op == mir.OpPhi {
				ib.Phis = append(ib.Phis, &v)
			} else {
				ib.Insts = append(ib.Insts, &v)
			}
		}
	}

	for m := range g.origin {
		v := values[m]
		for _, a := range m.Args {
			v.Args = append(v.Args, values[a])
		}
	}

	g.lowerBlocks(out, values)

	return out
}

func (g *Graph) record(v *ir.Value, m *mir.Value) {
	g.origin[m] = v

	m.PC = int32(v.PC)
	switch v.Type.Kind {
	case ir.KindNumber:
		m.Rep, m.Type = mir.RepFloat64, mir.TNumber
	case ir.KindBool:
		m.Rep, m.Type = mir.RepBool, mir.TBool
	case ir.KindArray:
		m.Rep, m.Type = mir.RepPtr, mir.TNone
	}
}

func (g *Graph) lowerBlocks(out *ir.Func, values map[*mir.Value]*ir.Value) {
	f := g.source
	for i, b := range g.Blocks {
		ib := out.Blocks[i]
		for _, p := range b.Preds {
			ib.Preds = append(ib.Preds, out.Blocks[p.ID])
		}

		for _, s := range b.Succs {
			ib.Succs = append(ib.Succs, out.Blocks[s.ID])
		}

		t := f.Blocks[i].Term
		switch b.Term.Kind {
		case mir.TermBranch:
			t.Cond = values[b.Term.Args[0]]
		case mir.TermReturn:
			if len(b.Term.Args) > 0 {
				t.Value = values[b.Term.Args[0]]
			}
		case mir.TermTailCall:
			t.Callee = int(b.Term.Aux)

			t.Args = nil
			for _, a := range b.Term.Args {
				t.Args = append(t.Args, values[a])
			}
		}

		ib.Term = t
	}
}

func (g *Graph) linkBlocks(f *ir.Func, values []*mir.Value, args func([]*ir.Value) []*mir.Value) {
	for i, b := range f.Blocks {
		mb := g.Blocks[i]
		for _, p := range b.Preds {
			mb.Preds = append(mb.Preds, g.Blocks[p.ID])
		}

		for _, s := range b.Succs {
			mb.Succs = append(mb.Succs, g.Blocks[s.ID])
		}

		t := mir.Term{PC: int32(b.Term.PC), Site: -1}
		switch b.Term.Kind {
		case ir.TermJump:
			t.Kind = mir.TermJump
		case ir.TermBranch:
			t.Kind = mir.TermBranch
			t.Args = []*mir.Value{values[b.Term.Cond.ID]}
		case ir.TermReturn:
			t.Kind = mir.TermReturn
			if b.Term.Value != nil {
				t.Args = []*mir.Value{values[b.Term.Value.ID]}
			}
		case ir.TermTailCall:
			t.Kind = mir.TermTailCall

			t.Aux = int64(b.Term.Callee)
			if g.plainIdx != nil {
				t.Aux = int64(g.plainIdx[t.Aux])
			}

			t.Args = args(b.Term.Args)
		case ir.TermBail:
			t.Kind = mir.TermDeopt
			t.Aux = int64(b.Term.Bail)
		}

		mb.SetTerm(t)
	}
}
