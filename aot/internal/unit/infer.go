package unit

import (
	"errors"
	"fmt"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
)

// pkind is the inferred kind of a parameter while solving.
type pkind uint8

const (
	pkUnknown pkind = iota // no constraining use seen yet
	pkNumber
	pkArray   // Float64Array
	pkIgnored // final: never read
)

func (k pkind) irType() ir.Type {
	switch k {
	case pkNumber:
		return ir.Number
	case pkArray:
		return ir.ArrayOf(ir.ElemFloat64)
	default:
		return ir.Ignored
	}
}

// retKind is the inferred return kind; retBottom means "no return seen".
type retKind uint8

const (
	retBottom retKind = iota
	retNumber
	retBool
	retUndef
)

func (k retKind) irType() ir.Type {
	switch k {
	case retNumber:
		return ir.Number
	case retBool:
		return ir.Bool
	default:
		return ir.Undef
	}
}

func retKindOf(k ir.Kind) retKind {
	switch k {
	case ir.KindNumber:
		return retNumber
	case ir.KindBool:
		return retBool
	default:
		return retUndef
	}
}

// Parameters that meet in one variable must have the same kind; they are
// kept in a union-find so a constraint on one applies to all.

func (c *candidate) initParams() {
	c.group = make([]int, c.fn.ArgCount)
	c.pk = make([]pkind, c.fn.ArgCount)

	for i := range c.group {
		c.group[i] = i
	}
}

func (c *candidate) find(i int) int {
	for c.group[i] != i {
		c.group[i] = c.group[c.group[i]]
		i = c.group[i]
	}

	return i
}

func (c *candidate) paramKind(i int) pkind { return c.pk[c.find(i)] }

func (c *candidate) setParamKind(i int, k pkind) { c.pk[c.find(i)] = k }

// union merges the groups of two parameters of unknown kind.
func (c *candidate) union(i, j int) {
	ri, rj := c.find(i), c.find(j)
	if ri != rj {
		c.group[rj] = ri
	}
}

func (c *candidate) finalizeParams() {
	for i := range c.pk {
		if c.pk[i] == pkUnknown {
			c.pk[i] = pkIgnored
		}
	}
}

// solver runs the interprocedural inference: it solves the strongly
// connected components of the call graph callees first, each to a fixed
// point, so every function is finally built against concrete signatures.
type solver struct {
	r    *resolver
	opts Options
}

// references lists the live candidates c may call: every candidate it reads
// through a global or a module binding. It is a superset of the calls in
// the final IR and is only used to order the solving.
func (s *solver) references(c *candidate) []*candidate {
	var out []*candidate

	seen := make(map[*candidate]bool)

	for i := range c.fn.Insts {
		in := &c.fn.Insts[i]

		var rf ref

		switch in.Op {
		case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
			rf = s.r.lookupGlobal(in.Atom)
		case qjsbc.OpGetVarRef, qjsbc.OpGetVarRefCheck:
			rf = s.r.lookupVarRef(c.fn, int(in.A))
		default:
			continue
		}

		if rf.kind == refFunc && rf.cand.skip == nil && !seen[rf.cand] {
			seen[rf.cand] = true
			out = append(out, rf.cand)
		}
	}

	return out
}

// components returns the strongly connected components of the reference
// graph in reverse topological order (callees before callers), using
// Tarjan's algorithm with an explicit stack.
func (s *solver) components() [][]*candidate {
	n := len(s.r.cands)
	index := make([]int, n)
	low := make([]int, n)
	onStack := make([]bool, n)
	refs := make([][]*candidate, n)

	var (
		next  = 1
		stack []*candidate
		out   [][]*candidate
	)

	type frame struct {
		c    *candidate
		edge int
	}

	for _, root := range s.r.cands {
		if root.skip != nil || index[root.id] != 0 {
			continue
		}

		work := []frame{{c: root}}

		for len(work) > 0 {
			fr := &work[len(work)-1]
			c := fr.c

			if fr.edge == 0 {
				index[c.id], low[c.id] = next, next
				next++

				stack = append(stack, c)
				onStack[c.id] = true
				refs[c.id] = s.references(c)
			}

			if fr.edge < len(refs[c.id]) {
				callee := refs[c.id][fr.edge]
				fr.edge++

				if index[callee.id] == 0 {
					work = append(work, frame{c: callee})
				} else if onStack[callee.id] {
					low[c.id] = min(low[c.id], index[callee.id])
				}

				continue
			}

			work = work[:len(work)-1]
			if len(work) > 0 {
				parent := work[len(work)-1].c
				low[parent.id] = min(low[parent.id], low[c.id])
			}

			if low[c.id] != index[c.id] {
				continue
			}

			var scc []*candidate

			for {
				m := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[m.id] = false
				scc = append(scc, m)

				if m == c {
					break
				}
			}

			sortCandidates(scc)
			out = append(out, scc)
		}
	}

	return out
}

func (s *solver) solve() error {
	for _, c := range s.r.cands {
		if c.skip == nil {
			c.initParams()
		}
	}

	for _, scc := range s.components() {
		if err := s.solveSCC(scc); err != nil {
			return err
		}
	}

	return nil
}

// solveSCC infers and builds the functions of one component.
func (s *solver) solveSCC(scc []*candidate) error {
	// Least fixed point: a call to a function without a known return kind
	// does not return, so base cases determine the kinds first.
	if err := s.probe(scc); err != nil {
		return err
	}

	// A function that still has no return kind never returns normally
	// (it loops, bails or recurses forever); any kind is sound for it.
	for {
		c := firstBottom(scc)
		if c == nil {
			break
		}

		c.ret = retNumber

		if err := s.probe(scc); err != nil {
			return err
		}
	}

	for _, c := range scc {
		if c.skip == nil {
			c.finalizeParams()
		}
	}

	// Final builds; a function skipped here makes its callers in the
	// component skip too, so repeat until no new skip appears.
	for {
		skipped := false

		for _, c := range scc {
			if c.skip != nil {
				continue
			}

			if err := s.buildFinal(c); err != nil {
				return err
			}

			skipped = skipped || c.skip != nil
		}

		if !skipped {
			break
		}
	}

	s.summarize(scc)

	return nil
}

func firstBottom(scc []*candidate) *candidate {
	for _, c := range scc {
		if c.skip == nil && c.ret == retBottom {
			return c
		}
	}

	return nil
}

// probe rebuilds the component until no parameter kind, return kind or
// skip changes. Every change is monotone, which bounds the rounds.
func (s *solver) probe(scc []*candidate) error {
	limit := 8

	for _, c := range scc {
		limit += 2*c.fn.ArgCount + 4
	}

	for round := 0; ; round++ {
		if round > limit {
			return fmt.Errorf("unit: internal error: inference of %s did not converge", scc[0].debug)
		}

		changed := false

		for _, c := range scc {
			if c.skip != nil {
				continue
			}

			ch, err := s.buildProbe(c)
			if err != nil {
				return err
			}

			changed = changed || ch
		}

		if !changed {
			return nil
		}
	}
}

// buildProbe builds c to collect constraints. It reports whether the
// candidate's parameter kinds, return kind or skip state changed.
func (s *solver) buildProbe(c *candidate) (changed bool, err error) {
	for attempt := 0; attempt <= 2*c.fn.ArgCount+2; attempt++ {
		b := newBuilder(s.r, c, false)
		b.run()

		if errors.Is(b.err, errRestart) {
			changed = true

			continue
		}

		if b.err == nil {
			b.checkReturns()
		}

		if b.err != nil {
			return true, s.fail(c, b.err)
		}

		if k := b.returnKind(); k != retBottom && c.ret == retBottom {
			c.ret = k
			changed = true
		}

		return changed, nil
	}

	return false, fmt.Errorf("unit: internal error: parameter inference of %s did not converge", c.debug)
}

// fail records a skip, or returns an internal error.
func (s *solver) fail(c *candidate, err error) error {
	var se *skipError
	if !errors.As(err, &se) {
		return err
	}

	c.skip = &Skip{Name: c.debug, Code: se.code, PC: se.pc, Detail: se.detail}
	c.irf, c.facts = nil, nil

	return nil
}

// buildFinal builds the IR of c against final signatures.
func (s *solver) buildFinal(c *candidate) error {
	b := newBuilder(s.r, c, true)
	b.run()

	if b.err == nil {
		b.checkReturns()
	}

	if b.err == nil && b.provisional {
		b.internal("final build depends on an unsolved callee signature")
	}

	if b.err == nil {
		b.finish()
	}

	if b.err == nil && s.opts.StrictTranscendentals {
		b.checkStrict()
	}

	if b.err == nil {
		b.checkEngineLimits()
	}

	if b.err != nil {
		return s.fail(c, b.err)
	}

	c.irf, c.facts = b.f, &b.facts

	return nil
}

// checkReturns enforces a single return kind.
func (b *builder) checkReturns() {
	want := b.c.ret

	for _, r := range b.rets {
		k := retKindOf(r.kind)
		if want == retBottom {
			want = k
		}

		if k != want {
			b.pc = r.pc
			b.skip(SkipMixedReturn, "returns values of different kinds on different paths")

			return
		}
	}
}

// returnKind is the kind of the returns seen in this build, if any.
func (b *builder) returnKind() retKind {
	if len(b.rets) == 0 {
		return retBottom
	}

	return retKindOf(b.rets[0].kind)
}

// checkEngineLimits skips a function the back end could not emit because
// it would exceed Wasmtime's per-function parameter or local limits.
func (b *builder) checkEngineLimits() {
	b.pc = 0

	if n := wasmgen.WasmParams(b.f); n > wasmgen.MaxParams {
		b.skip(SkipTooLarge, "%d Wasm parameters exceed the engine limit of %d", n, wasmgen.MaxParams)

		return
	}

	if n := wasmgen.LocalBound(b.f); n > wasmgen.MaxLocals {
		b.skip(SkipTooLarge, "up to %d Wasm locals exceed the engine limit of %d", n, wasmgen.MaxLocals)
	}
}

// checkStrict rejects transcendental math under StrictTranscendentals.
func (b *builder) checkStrict() {
	for _, blk := range b.f.Blocks {
		for _, v := range blk.Insts {
			switch {
			case v.Op == ir.OpMath && ir.MathFns[v.Aux].Transcendental:
				b.pc = v.PC
				b.skip(SkipTranscendentalStrict, "uses Math.%s", ir.MathFns[v.Aux].Name)

				return
			case v.Op == ir.OpPow && !exactExponent(v.Args[1]):
				b.pc = v.PC
				b.skip(SkipTranscendentalStrict, "uses ** with an exponent other than a constant 0, 1 or 2")

				return
			}
		}
	}
}

func exactExponent(v *ir.Value) bool {
	return v.Op == ir.OpConstNum && (v.Num == 0 || v.Num == 1 || v.Num == 2)
}
