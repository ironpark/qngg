package unit

import (
	"errors"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// finish turns the filled blocks of a final build into canonical IR:
// trivial phis are removed, loads observed by folds are forced to bail,
// dead values are dropped, every load gets its out-of-bounds mode, and the
// function is put in ir.Finalize form.
func (b *builder) finish() {
	b.removeTrivialPhis()
	b.forceObserved()
	b.eliminateDead()
	b.chooseOOB()

	b.f.Params = make([]ir.Type, b.fn.ArgCount+len(b.c.captures))
	for i := range b.fn.ArgCount {
		b.f.Params[i] = b.c.paramKind(i).irType()
	}

	for k := range b.c.captures {
		b.f.Params[b.fn.ArgCount+k] = ir.Number
	}

	b.f.Result = b.c.ret.irType()

	if err := ir.Finalize(b.f); err != nil {
		b.fail(err)

		return
	}

	if _, err := ir.FindLoops(b.f, nil); err != nil {
		if !errors.Is(err, ir.ErrIrreducible) {
			b.fail(err)

			return
		}

		b.pc = -1
		b.skip(SkipIrreducibleCFG, "irreducible control flow")
	}
}

// forceObserved marks every array load that can reach an observed value
// (directly or through phis) as forced to bail out of bounds: a fold
// assumed that value was a number, which an out-of-bounds load is not.
func (b *builder) forceObserved() {
	seen := make(map[*ir.Value]bool)
	work := make([]*ir.Value, 0, len(b.observed))

	for _, v := range b.observed {
		work = append(work, b.resolve(v))
	}

	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]

		if seen[v] {
			continue
		}

		seen[v] = true

		switch v.Op {
		case ir.OpArrayLoad:
			b.forced[v] = true
		case ir.OpPhi:
			work = append(work, v.Args...)
		}
	}
}

// hasEffect reports whether v must stay even when its result is unused.
func (b *builder) hasEffect(v *ir.Value) bool {
	switch v.Op {
	case ir.OpCall, ir.OpArrayStore, ir.OpNewArray:
		return true // may store, bail or not return
	case ir.OpArrayLoad:
		return b.forced[v]
	default:
		return false
	}
}

// eachUse calls fn for every operand of every value and terminator.
func (b *builder) eachUse(fn func(user *ir.Value, index int, operand *ir.Value)) {
	for _, blk := range b.f.Blocks {
		for _, list := range [2][]*ir.Value{blk.Phis, blk.Insts} {
			for _, v := range list {
				for i, a := range v.Args {
					if a != nil {
						fn(v, i, a)
					}
				}
			}
		}

		t := &blk.Term
		if t.Cond != nil {
			fn(nil, 0, t.Cond)
		}

		if t.Value != nil {
			fn(nil, 0, t.Value)
		}

		for i, a := range t.Args {
			if a != nil {
				fn(nil, i, a)
			}
		}
	}
}

// eliminateDead removes the values without effect whose result is unused.
func (b *builder) eliminateDead() {
	uses := make(map[*ir.Value]int)

	b.eachUse(func(_ *ir.Value, _ int, a *ir.Value) { uses[a]++ })

	dead := make(map[*ir.Value]bool)

	var work []*ir.Value

	for _, blk := range b.f.Blocks {
		for _, list := range [2][]*ir.Value{blk.Phis, blk.Insts} {
			for _, v := range list {
				if uses[v] == 0 && !b.hasEffect(v) {
					work = append(work, v)
				}
			}
		}
	}

	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]

		if dead[v] {
			continue
		}

		dead[v] = true

		for _, a := range v.Args {
			if a == nil {
				continue
			}

			uses[a]--
			if uses[a] == 0 && !b.hasEffect(a) {
				work = append(work, a)
			}
		}
	}

	if len(dead) == 0 {
		return
	}

	for _, blk := range b.f.Blocks {
		blk.Phis = keepLive(blk.Phis, dead)
		blk.Insts = keepLive(blk.Insts, dead)
	}
}

func keepLive(list []*ir.Value, dead map[*ir.Value]bool) []*ir.Value {
	kept := list[:0]

	for _, v := range list {
		if !dead[v] {
			kept = append(kept, v)
		}
	}

	return kept
}

// chooseOOB decides how every array load handles an invalid index: NaN
// when each use is a ToNumber/ToBoolean context, where undefined and NaN
// behave alike; a bail otherwise.
func (b *builder) chooseOOB() {
	bail := make(map[*ir.Value]bool)

	b.eachUse(func(user *ir.Value, index int, a *ir.Value) {
		if a.Op == ir.OpArrayLoad && !coercingUse(user, index) {
			bail[a] = true
		}
	})

	for _, blk := range b.f.Blocks {
		for _, v := range blk.Insts {
			if v.Op != ir.OpArrayLoad {
				continue
			}

			v.OOB = ir.OOBNaN
			if bail[v] || b.forced[v] {
				v.OOB = ir.OOBBail
			}
		}
	}
}

// coercingUse reports whether operand index of user converts its operand
// with ToNumber or ToBoolean. user is nil for terminator uses, which do not.
// The rule mirrors the OOBNaN legality check of ir.Verify.
func coercingUse(user *ir.Value, index int) bool {
	if user == nil {
		return false
	}

	switch user.Op {
	case ir.OpAdd, ir.OpSub, ir.OpMul, ir.OpDiv, ir.OpMod, ir.OpPow, ir.OpNeg,
		ir.OpAnd, ir.OpOr, ir.OpXor, ir.OpShl, ir.OpSar, ir.OpShr, ir.OpBitNot,
		ir.OpLt, ir.OpLe, ir.OpGt, ir.OpGe, ir.OpToBool:
		return true
	case ir.OpNewArray:
		return index == 0
	case ir.OpArrayStore:
		return index == 2
	case ir.OpMath:
		return user.Aux != int64(ir.MathIsNaN) && user.Aux != int64(ir.MathIsFinite)
	default:
		return false
	}
}
