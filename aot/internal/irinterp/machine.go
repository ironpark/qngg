package irinterp

import (
	"github.com/ironpark/qngg/aot/internal/ir"
)

// slot holds one SSA value: a number, a bool as 0 or 1, or an array.
// Undef, Uninit and NoValue values hold nothing.
type slot struct {
	num float64
	arr *array
}

// funcInfo is a verified function with its edge table.
type funcInfo struct {
	f *ir.Func
	// edge[b][k] is the index of block b in the Preds of b.Succs[k]: the
	// phi operand that edge selects.
	edge [][]int
}

func newFuncInfo(f *ir.Func) *funcInfo {
	fi := &funcInfo{f: f, edge: make([][]int, len(f.Blocks))}

	for _, b := range f.Blocks {
		fi.edge[b.ID] = make([]int, len(b.Succs))

		for k, s := range b.Succs {
			for i, p := range s.Preds {
				if p == b {
					fi.edge[b.ID][k] = i
				}
			}
		}
	}

	return fi
}

// frame is one active call.
type frame struct {
	fn   *funcInfo
	idx  int    // Module.Funcs index
	args []slot // parameter values
	vals []slot // vals[Value.ID]
	blk  *ir.Block
	next int // index of the next instruction of blk
	ret  int // ID of the caller's OpCall value receiving the result; -1 for the outermost call
}

type machine struct {
	funcs   []*funcInfo
	lim     Limits
	steps   int64
	arena   int64
	stack   []*frame
	scratch []slot // parallel phi evaluation
}

func newMachine(mod *ir.Module, lim Limits) *machine {
	m := &machine{lim: lim, funcs: make([]*funcInfo, len(mod.Funcs))}
	for i, f := range mod.Funcs {
		m.funcs[i] = newFuncInfo(f)
	}

	return m
}

func (m *machine) newFrame(idx int, args []slot, ret int) *frame {
	fi := m.funcs[idx]

	return &frame{fn: fi, idx: idx, args: args, vals: make([]slot, fi.f.NumValues), blk: fi.f.Blocks[0], ret: ret}
}

func (m *machine) push(idx int, args []slot, ret int) error {
	if len(m.stack) >= m.lim.MaxDepth {
		return ErrDepthLimit
	}

	m.stack = append(m.stack, m.newFrame(idx, args, ret))

	return nil
}

func (m *machine) tick() error {
	m.steps++
	if m.steps > m.lim.MaxSteps {
		return ErrStepLimit
	}

	return nil
}

// callArgs evaluates call arguments; nil (an ignored parameter) is a zero slot.
func callArgs(fr *frame, args []*ir.Value) []slot {
	out := make([]slot, len(args))

	for i, a := range args {
		if a != nil {
			out[i] = fr.vals[a.ID]
		}
	}

	return out
}

func (m *machine) run(idx int, args []slot) (slot, error) {
	if err := m.push(idx, args, -1); err != nil {
		return slot{}, err
	}

	for {
		fr := m.stack[len(m.stack)-1]

		if err := m.tick(); err != nil {
			return slot{}, err
		}

		if fr.next < len(fr.blk.Insts) {
			v := fr.blk.Insts[fr.next]
			fr.next++

			if v.Op == ir.OpCall {
				if err := m.push(int(v.Aux), callArgs(fr, v.Args), v.ID); err != nil {
					return slot{}, err
				}

				continue
			}

			if err := m.exec(fr, v); err != nil {
				return slot{}, err
			}

			continue
		}

		ret, done, err := m.terminate(fr)
		if err != nil || done {
			return ret, err
		}
	}
}

// terminate executes fr's terminator. done reports that the outermost call
// returned ret.
func (m *machine) terminate(fr *frame) (ret slot, done bool, err error) {
	t := &fr.blk.Term

	switch t.Kind {
	case ir.TermJump:
		m.enter(fr, 0)
	case ir.TermBranch:
		k := 1
		if fr.vals[t.Cond.ID].num != 0 {
			k = 0
		}

		m.enter(fr, k)
	case ir.TermReturn:
		if t.Value != nil {
			ret = fr.vals[t.Value.ID]
		}

		m.stack = m.stack[:len(m.stack)-1]
		if len(m.stack) == 0 {
			return ret, true, nil
		}

		m.stack[len(m.stack)-1].vals[fr.ret] = ret
	case ir.TermTailCall:
		// Replace the frame: same depth, same return target.
		m.stack[len(m.stack)-1] = m.newFrame(t.Callee, callArgs(fr, t.Args), fr.ret)
	default: // ir.TermBail; Verify admits no other kind
		return slot{}, false, &BailError{Code: t.Bail, Func: fr.idx, Block: fr.blk.ID, PC: t.PC}
	}

	return slot{}, false, nil
}

// enter follows edge k of fr's block, evaluating the target's phis in
// parallel.
func (m *machine) enter(fr *frame, k int) {
	from := fr.blk
	to := from.Succs[k]

	if len(to.Phis) > 0 {
		i := fr.fn.edge[from.ID][k]
		buf := m.scratch[:0]

		for _, phi := range to.Phis {
			buf = append(buf, fr.vals[phi.Args[i].ID])
		}

		for j, phi := range to.Phis {
			fr.vals[phi.ID] = buf[j]
		}

		m.scratch = buf
	}

	fr.blk = to
	fr.next = 0
}

// exec evaluates one non-call instruction.
func (m *machine) exec(fr *frame, v *ir.Value) error {
	vals := fr.vals
	arg := func(i int) float64 { return vals[v.Args[i].ID].num }

	if f := unaryOps[v.Op]; f != nil {
		vals[v.ID].num = f(arg(0))

		return nil
	}

	if f := binaryOps[v.Op]; f != nil {
		vals[v.ID].num = f(arg(0), arg(1))

		return nil
	}

	switch v.Op {
	case ir.OpParam:
		vals[v.ID] = fr.args[v.Aux]
	case ir.OpConstNum:
		vals[v.ID].num = v.Num
	case ir.OpConstBool:
		vals[v.ID].num = float64(v.Aux)
	case ir.OpMath:
		vals[v.ID].num = evalMath(ir.MathFn(v.Aux), vals, v.Args)
	case ir.OpNewArray:
		a, code := m.newArray(v.Type.Elem, arg(0))
		if code != ir.BailNone {
			return &BailError{Code: code, Func: fr.idx, Block: fr.blk.ID, PC: v.PC}
		}

		vals[v.ID].arr = a
	case ir.OpArrayLen:
		vals[v.ID].num = float64(vals[v.Args[0].ID].arr.n)
	case ir.OpArrayLoad:
		a := vals[v.Args[0].ID].arr

		x := arg(1)

		i, ok := index(x, a.n)
		switch {
		case ok:
			vals[v.ID].num = a.load(i)
		case v.OOB == ir.OOBBail, x != x: // NaN index: see ir.OpArrayLoad
			return &BailError{Code: ir.BailOutOfBounds, Func: fr.idx, Block: fr.blk.ID, PC: v.PC}
		default:
			vals[v.ID].num = nan
		}
	case ir.OpArrayStore:
		a := vals[v.Args[0].ID].arr
		x := arg(1)

		if x != x { // NaN index: see ir.OpArrayStore
			return &BailError{Code: ir.BailOutOfBounds, Func: fr.idx, Block: fr.blk.ID, PC: v.PC}
		}

		if i, ok := index(x, a.n); ok {
			a.store(i, arg(2))
		}
	}
	// OpUndef and OpUninit produce nothing.

	return nil
}

// newArray implements OpNewArray's length rules and arena accounting.
func (m *machine) newArray(e ir.Elem, length float64) (*array, ir.BailCode) {
	t := 0.0
	if length == length { // not NaN
		t = trunc(length)
	}

	if t < 0 || t > float64(e.MaxElems()) { // ±Inf included
		return nil, ir.BailRangeError
	}

	n := int(t)
	bytes := (int64(n)<<e.Shift() + 7) &^ 7

	if bytes > m.lim.MaxArenaBytes-m.arena {
		return nil, ir.BailMemoryLimit
	}

	m.arena += bytes

	return newArray(e, n), ir.BailNone
}
