package opt

import (
	"fmt"
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// GuardMode says where a speculation guard goes when it fails.
type GuardMode uint8

// Guard modes.
const (
	// GuardSlow: to the generic op the guard speculated about (its inline
	// cache and runtime helper), joining the fast path after it.
	GuardSlow GuardMode = iota
	// GuardDeopt: to a TermDeopt at the generic op's frame state, so the
	// facts a guard checked hold everywhere it dominates.
	GuardDeopt
)

// SpecOptions configures Speculate.
type SpecOptions struct {
	Mode GuardMode
	// NoSpec lists the bytecode offsets of instructions to leave generic
	// (where earlier O2 code deopted).
	NoSpec map[int32]bool
	// Prune turns calls that never ran in Tier 1 code into deopts
	// (GuardDeopt only).
	Prune bool
	// Stats, if set, receives what was speculated.
	Stats *SpecStats
}

// SpecStats counts what Speculate did.
type SpecStats struct {
	// Gets and Puts count speculated property sites; PolyGets and
	// ProtoWays the polymorphic sites and the prototype ways among the
	// gets; Deopting the sites whose guards deopt.
	Gets, Puts, PolyGets, ProtoWays, Deopting int
	// GConsts counts global variable reads compiled as constants.
	GConsts int
	// Pruned counts the calls turned into deopts.
	Pruned int
}

// Add adds o to s.
func (s *SpecStats) Add(o SpecStats) {
	s.Gets += o.Gets
	s.Puts += o.Puts
	s.PolyGets += o.PolyGets
	s.ProtoWays += o.ProtoWays
	s.Deopting += o.Deopting
	s.GConsts += o.GConsts
	s.Pruned += o.Pruned
}

// Sites is the number of sites speculated.
func (s *SpecStats) Sites() int { return s.Gets + s.Puts + s.GConsts + s.Pruned }

// Speculate is plan §5 step 3 for M4a: it lowers the IC ops of a
// Finalize'd function whose feedback is precise enough into guards and
// concrete ops (see the package documentation), then Finalizes f.
func Speculate(f *mir.Func, fb *Feedback, o SpecOptions) error {
	if o.Stats == nil {
		o.Stats = &SpecStats{}
	}

	var cands []*mir.Value

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			switch v.Op {
			case mir.OpGetField, mir.OpPutField, mir.OpGetGlobal, mir.OpCall:
				if v.Site >= 0 {
					cands = append(cands, v)
				}
			default:
			}
		}
	}

	s := &speculator{f: f, o: o}

	for _, v := range cands {
		if v.Block == nil || o.NoSpec[v.PC] {
			continue
		}

		sf := fb.Site(v.Site)

		switch v.Op {
		case mir.OpGetField:
			s.getField(v, sf)
		case mir.OpPutField:
			s.putField(v, sf)
		case mir.OpGetGlobal:
			s.globalConst(v, sf)
		case mir.OpCall:
			s.prune(v, sf)
		default:
		}
	}

	if err := mir.Finalize(f); err != nil {
		return fmt.Errorf("speculate: %w", err)
	}

	return nil
}

type speculator struct {
	f *mir.Func
	o SpecOptions
}

// deopts reports whether a failed guard of v deopts at v's state.
func (s *speculator) deopts(v *mir.Value) bool {
	st := v.State

	return s.o.Mode == GuardDeopt && st != nil && st.Mode == mir.ResumeAt && st.Outer == nil
}

// usableWays returns the ways of a property site that a guard can check
// (own data properties, and for gets prototype ones with an epoch cell),
// or nil if some way cannot be (then the site stays generic).
func usableWays(sf *SiteFeedback, put bool) []Way {
	if sf.State != SiteWays || len(sf.Ways) == 0 {
		return nil
	}

	for _, w := range sf.Ways {
		switch {
		case w.Shape == 0 || w.Shape >= rtabi.StringICShapeID:
			return nil
		case w.Holder == 0:
		case put || w.Holder == 1 || w.EpochCell == 0:
			return nil
		default:
		}
	}

	return sf.Ways
}

// isolate splits v's block around v and returns the block before v
// (ending in a jump to v's block, whose edge the caller replaces), v's
// block and the block after it.
func (s *speculator) isolate(v *mir.Value) (pre, at, post *mir.Block) {
	pre = v.Block
	at = splitBefore(s.f, pre, slices.Index(pre.Insts, v))
	post = splitAfter(s.f, at, v)

	clearTerm(pre)

	return pre, at, post
}

// failBlock returns where v's failed guards go: v's own block (the slow
// path), or a new deopt block at v's state.
func (s *speculator) failBlock(v *mir.Value, at *mir.Block) *mir.Block {
	if !s.deopts(v) {
		return at
	}

	s.o.Stats.Deopting++

	d := s.f.NewBlock()
	d.PC = v.PC
	d.SetTerm(mir.Term{Kind: mir.TermDeopt, State: v.State, PC: v.PC, Site: -1})

	return d
}

// dispatch emits the shape dispatch of a property access of x with ways,
// starting in pre, and calls arm for each way with the block it starts in;
// arm returns the block it ends in (which then jumps to post). The last
// way's miss goes to fail.
func (s *speculator) dispatch(
	v *mir.Value, pre, fail, post *mir.Block, ways []Way, arm func(*mir.Block, Way) *mir.Block,
) {
	sid := s.newValue(pre, mir.OpShapeOf, 0, v, v.Args[0])
	cur := pre

	for k, w := range ways {
		cond := s.newValue(cur, mir.OpWordEq, int64(w.Shape), v, sid)
		hit := s.f.NewBlock()

		next := fail
		if k < len(ways)-1 {
			next = s.f.NewBlock()
		}

		setBranch(cur, cond, hit, next, v.PC)
		setJump(arm(hit, w), post)

		cur = next
	}
}

func (s *speculator) newValue(b *mir.Block, op mir.Op, aux int64, at *mir.Value, args ...*mir.Value) *mir.Value {
	x := b.NewValue(op, aux, args...)
	x.PC = at.PC

	return x
}

// getField speculates x.atom (get_field, get_field2).
func (s *speculator) getField(v *mir.Value, sf *SiteFeedback) {
	ways := usableWays(sf, false)
	if ways == nil || v.Args[0].Type&mir.TObject == 0 {
		return
	}

	x := v.Args[0]
	pre, at, post := s.isolate(v)
	fail := s.failBlock(v, at)

	var vals []*mir.Value

	s.dispatch(v, pre, fail, post, ways, func(hit *mir.Block, w Way) *mir.Block {
		if w.Holder == 0 {
			vals = append(vals, s.newValue(hit, mir.OpLoadSlot, int64(w.SlotOff), v, x))

			return hit
		}

		s.o.Stats.ProtoWays++

		g := len(s.f.EpochGuards)
		s.f.EpochGuards = append(s.f.EpochGuards, mir.EpochGuard{
			Cell: w.EpochCell, Holder: w.Holder, SlotOff: w.SlotOff, PC: v.PC,
		})

		ok := s.newValue(hit, mir.OpEpochOK, int64(g), v, x)
		load := s.f.NewBlock()
		setBranch(hit, ok, load, fail, v.PC)
		vals = append(vals, s.newValue(load, mir.OpLoadHolderSlot, int64(w.Holder)|int64(w.SlotOff)<<32, v, x))

		return load
	})

	// post's predecessors: v's block (the slow path, unreachable when the
	// guards deopt), then the ways in order.
	phi := post.NewPhi(mir.RepTagged, append([]*mir.Value{v}, vals...)...)
	phi.Type = v.Type
	replaceUses(v, phi, phi)

	s.o.Stats.Gets++

	if len(ways) > 1 {
		s.o.Stats.PolyGets++
	}
}

// putField speculates x.atom = val on own writable data properties.
func (s *speculator) putField(v *mir.Value, sf *SiteFeedback) {
	ways := usableWays(sf, true)
	if ways == nil || v.Args[0].Type&mir.TObject == 0 {
		return
	}

	x, val := v.Args[0], v.Args[1]
	pre, at, post := s.isolate(v)
	fail := s.failBlock(v, at)

	s.dispatch(v, pre, fail, post, ways, func(hit *mir.Block, w Way) *mir.Block {
		s.newValue(hit, mir.OpStoreSlot, int64(w.SlotOff), v, x, val)

		return hit
	})

	s.o.Stats.Puts++
}

// globalConst compiles a global variable read whose variable holds a
// constant number or boolean to the constant, guarded by the variable's
// cell when it can change.
func (s *speculator) globalConst(v *mir.Value, sf *SiteFeedback) {
	gc := sf.GConst
	if gc == nil {
		return
	}

	op, aux, ok := constOf(gc.Value)
	if !ok {
		return
	}

	s.o.Stats.GConsts++

	if gc.Cell == 0 {
		b := v.Block
		try := isTryOp(v)
		k := b.InsertValueAt(slices.Index(b.Insts, v), op, aux)
		v.ReplaceAllUsesWith(k)
		_ = s.f.RemoveValue(v)

		if try {
			endTry(b)
		}

		return
	}

	pre, at, post := s.isolate(v)
	fail := s.failBlock(v, at)
	valid := s.newValue(pre, mir.OpCellValid, int64(gc.Cell), v)
	hit := s.f.NewBlock()
	setBranch(pre, valid, hit, fail, v.PC)

	k := hit.NewValue(op, aux)
	setJump(hit, post)

	phi := post.NewPhi(mir.RepTagged, v, k)
	phi.Type = v.Type
	replaceUses(v, phi, phi)
}

// constOf returns the constant op of a NaN-boxed int32, boolean or
// float64.
func constOf(bits uint64) (mir.Op, int64, bool) {
	switch int32(uint32(bits >> 32)) {
	case rtabi.TagInt:
		return mir.OpConstInt32, int64(int32(uint32(bits))), true
	case rtabi.TagBool:
		return mir.OpConstBool, int64(bits & 1), true
	}

	if bits+rtabi.Float64AddShift < rtabi.Float64Threshold {
		return mir.OpInvalid, 0, false
	}

	d := math.Float64frombits(bits + rtabi.Float64TagAddend<<32)

	return mir.OpConstFloat64, int64(math.Float64bits(d)), true
}

// prune turns a call that never ran in Tier 1 code into a deopt: what
// follows it in its block, and whatever only it reaches, is not compiled.
func (s *speculator) prune(v *mir.Value, sf *SiteFeedback) {
	if !s.o.Prune || sf.State != SiteEmpty || !s.deopts(v) {
		return
	}

	b := v.Block
	splitBefore(s.f, b, slices.Index(b.Insts, v))
	clearTerm(b)
	b.SetTerm(mir.Term{Kind: mir.TermDeopt, State: v.State, PC: v.PC, Site: -1})

	s.o.Stats.Pruned++
}
