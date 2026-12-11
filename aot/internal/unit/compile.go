package unit

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// compile implements Compile.
func compile(f *qjsbc.File, opts Options) (res *Result, err error) {
	if f == nil || f.Root == nil {
		return nil, errors.New("unit: nil file")
	}

	// Compile must never panic. A panic here is a bug in this package; it
	// is reported like any other broken invariant.
	defer func() {
		if p := recover(); p != nil {
			res, err = nil, fmt.Errorf("unit: internal error: panic: %v", p)
		}
	}()

	r := newResolver(f)
	r.captureReads = opts.CaptureReads
	r.staticClosures = opts.StaticClosures
	r.captureKeys = opts.CaptureKeys
	r.resolve()

	s := &solver{r: r, opts: opts}
	if err := s.solve(); err != nil {
		return nil, err
	}

	return s.assemble()
}

// facts are the direct (non-transitive) properties of one built function.
type facts struct {
	calls       map[int]bool // candidate ids called
	namedCalls  map[int]bool // the ones called through a global or module name
	globals     map[string]bool
	mathProps   map[string]bool
	numberProps map[string]bool
	consts      map[string]float64
	allocates   bool
}

func newFacts() facts {
	return facts{
		calls:       make(map[int]bool),
		namedCalls:  make(map[int]bool),
		globals:     make(map[string]bool),
		mathProps:   make(map[string]bool),
		numberProps: make(map[string]bool),
		consts:      make(map[string]float64),
	}
}

// summary is the transitive closure of facts over the call graph.
type summary struct {
	funcs       map[string]bool // BindGlobalFunc names reachable through calls
	globals     map[string]bool
	mathProps   map[string]bool
	numberProps map[string]bool
	consts      map[string]float64
	usesMemory  bool
	mutated     []bool // per parameter
}

// absorb merges o into s and reports whether s grew.
func (s *summary) absorb(o *summary) bool {
	before := len(s.funcs) + len(s.globals) + len(s.mathProps) + len(s.numberProps) + len(s.consts)

	maps.Copy(s.funcs, o.funcs)
	maps.Copy(s.globals, o.globals)
	maps.Copy(s.mathProps, o.mathProps)
	maps.Copy(s.numberProps, o.numberProps)
	maps.Copy(s.consts, o.consts)

	grew := before != len(s.funcs)+len(s.globals)+len(s.mathProps)+len(s.numberProps)+len(s.consts)

	if o.usesMemory && !s.usesMemory {
		s.usesMemory, grew = true, true
	}

	return grew
}

// summarize computes the transitive summaries of a solved component.
// Callees outside the component are already summarized.
func (s *solver) summarize(scc []*candidate) {
	sums := make(map[*candidate]*summary)

	for _, c := range scc {
		if c.skip != nil {
			continue
		}

		sum := &summary{
			funcs:       make(map[string]bool),
			globals:     maps.Clone(c.facts.globals),
			mathProps:   maps.Clone(c.facts.mathProps),
			numberProps: maps.Clone(c.facts.numberProps),
			consts:      maps.Clone(c.facts.consts),
			usesMemory:  c.facts.allocates,
			mutated:     make([]bool, c.fn.ArgCount),
		}

		for i := range sum.mutated {
			sum.usesMemory = sum.usesMemory || c.paramKind(i) == pkArray
		}

		sums[c] = sum
		c.sum = sum
	}

	for changed := true; changed; {
		changed = false

		for _, c := range scc {
			sum := sums[c]
			if sum == nil {
				continue
			}

			for id := range c.facts.calls {
				callee := s.r.cands[id]
				if callee.binding == BindGlobalFunc && c.facts.namedCalls[id] && !sum.funcs[callee.name] {
					sum.funcs[callee.name] = true
					changed = true
				}

				changed = sum.absorb(callee.sum) || changed
			}

			changed = s.propagateWrites(c) || changed
		}
	}
}

// propagateWrites marks the parameters of c whose elements c may store
// into: directly, through a local alias or phi, or by passing them to a
// callee parameter that is mutated. It reports whether anything changed.
func (s *solver) propagateWrites(c *candidate) bool {
	changed := false

	mark := func(arr *ir.Value) {
		for _, p := range paramOrigins(arr) {
			if !c.sum.mutated[p] {
				c.sum.mutated[p] = true
				changed = true
			}
		}
	}

	markCall := func(callee *candidate, args []*ir.Value) {
		for j, a := range args {
			if a != nil && a.Type.Kind == ir.KindArray && callee.sum.mutated[j] {
				mark(a)
			}
		}
	}

	for _, blk := range c.irf.Blocks {
		for _, v := range blk.Insts {
			switch v.Op {
			case ir.OpArrayStore:
				mark(v.Args[0])
			case ir.OpCall:
				markCall(s.r.cands[v.Aux], v.Args)
			}
		}

		if blk.Term.Kind == ir.TermTailCall {
			markCall(s.r.cands[blk.Term.Callee], blk.Term.Args)
		}
	}

	return changed
}

// paramOrigins returns the parameters an array value may alias, following
// phis back to their sources. Arrays allocated in the function have none.
func paramOrigins(v *ir.Value) []int {
	var out []int

	seen := map[*ir.Value]bool{}
	work := []*ir.Value{v}

	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]

		if v == nil || seen[v] {
			continue
		}

		seen[v] = true

		switch v.Op {
		case ir.OpParam:
			out = append(out, int(v.Aux))
		case ir.OpPhi:
			work = append(work, v.Args...)
		}
	}

	return out
}

// assemble numbers the compiled functions, verifies them and builds the
// Result.
func (s *solver) assemble() (*Result, error) {
	res := &Result{Module: &ir.Module{}}

	for _, c := range s.r.cands {
		if c.skip != nil {
			res.Skipped = append(res.Skipped, *c.skip)

			continue
		}

		c.index = len(res.Module.Funcs)
		c.irf.Index = c.index
		res.Module.Funcs = append(res.Module.Funcs, c.irf)
	}

	for _, c := range s.r.cands {
		if c.skip != nil {
			continue
		}

		s.renumberCalls(c.irf)
		res.Funcs = append(res.Funcs, s.meta(c))
	}

	for _, f := range res.Module.Funcs {
		if err := ir.Verify(f, res.Module); err != nil {
			return nil, fmt.Errorf("unit: internal error: %w\n%s", err, ir.Format(f))
		}
	}

	return res, nil
}

// renumberCalls rewrites call targets from candidate ids to module indexes.
func (s *solver) renumberCalls(f *ir.Func) {
	for _, blk := range f.Blocks {
		for _, v := range blk.Insts {
			if v.Op == ir.OpCall {
				v.Aux = int64(s.r.cands[v.Aux].index)
			}
		}

		if blk.Term.Kind == ir.TermTailCall {
			blk.Term.Callee = s.r.cands[blk.Term.Callee].index
		}
	}
}

func (s *solver) meta(c *candidate) FuncMeta {
	m := FuncMeta{
		Name:            c.name,
		DebugName:       c.debug,
		Index:           c.index,
		Binding:         c.binding,
		DefinedArgCount: c.fn.DefinedArgCount,
		Params:          make([]ParamInfo, c.fn.ArgCount),
		Result:          c.irf.Result.Kind,
		UsesMemory:      c.sum.usesMemory,
		Deps: Deps{
			Funcs:       sortedKeys(c.sum.funcs),
			Globals:     sortedKeys(c.sum.globals),
			MathProps:   sortedKeys(c.sum.mathProps),
			NumberProps: sortedKeys(c.sum.numberProps),
		},
	}

	if c.binding == BindInternal {
		m.Name = ""
	}

	for _, cp := range c.captures {
		m.Captures = append(m.Captures, cp.path[0])
		m.CapturePaths = append(m.CapturePaths, slices.Clone(cp.path))
	}

	for i := range m.Params {
		switch c.paramKind(i) {
		case pkNumber:
			m.Params[i].Kind = ParamNumber
		case pkArray:
			m.Params[i] = ParamInfo{Kind: ParamFloat64Array, Mutated: c.sum.mutated[i]}
		default:
			m.Params[i].Kind = ParamIgnored
		}
	}

	for _, name := range slices.Sorted(maps.Keys(c.sum.consts)) {
		m.Deps.Consts = append(m.Deps.Consts, ConstDep{Name: name, Value: c.sum.consts[name]})
	}

	return m
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}

	return slices.Sorted(maps.Keys(m))
}
