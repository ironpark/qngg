package aot

import (
	"encoding/binary"
	"os"
	"strconv"
	"strings"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// O2 admission and recompile policy (docs/mir-plan.md M4f).
//
// With O2 everywhere (QNGG_MIR_O2_ALL=1) O2 used to take every function
// it could speculate on. Its modules then cost Web Tooling 1.45 times
// Tier 1.5's Cranelift time (TestMIRO2CostCauses): three quarters of O2's
// code were functions Tier 1.5 would not have installed (a speculated get
// or two, which run about as fast as Tier 1's inline caches), a quarter
// recompiles after invalidation, 4% deopt exits.
//
// Admission: in O2 everywhere O2 takes a function only for a gain that
// scales with its size (o2Benefit), and leaves the others in Tier 1 (after
// baseline's deletion, MIR O0): it does not hand them to Tier 1.5, which
// would not exist. The rule is O2's own, not Tier 1.5's.
//
// Recompiles: the budget an invalidation re-arms doubles with each
// recompile, so only functions that stay hot are compiled again; a
// recompile prunes the calls that did not deopt (it used to prune none);
// and a function whose deopts all come from megamorphic sites is left
// generic (Tier 1) rather than compiled again.

// o2Policy is the admission and recompile policy (QNGG_MIR_O2_POLICY: a
// comma-separated list of noadmit, nobackoff, noprune, nogeneric, or old
// for none of it).
type o2Policy struct {
	// admit: O2 everywhere takes a function only for its benefit.
	admit bool
	// backoff: an invalidation re-arms the budget exponentially.
	backoff bool
	// prune: a recompile prunes unexecuted calls that did not deopt.
	prune bool
	// generic: a function whose deopts come from megamorphic sites stays
	// in Tier 1 instead of being compiled again.
	generic bool
	// remMin and remDiv set the values a function must have removed to be
	// admitted for that alone: max(remMin, instructions/remDiv); remDiv 0
	// admits none for it (measurements: remmin=N, remdiv=N, noremoved).
	remMin, remDiv int
	// t15Declined: a function admission declines goes to Tier 1.5 rather
	// than staying in Tier 1 (measurements: t15decl).
	t15Declined bool
	// t15GiveUp: a function O2 gives up (o2GiveUp) goes to Tier 1.5
	// rather than staying in Tier 1 (measurements: t15giveup).
	t15GiveUp bool
	// force admits the functions starting at these source lines whatever
	// their benefit (measurements, set by tests).
	force map[int]bool
}

// o2AdmitHook, if set, sees every admission decision: why is "" for a
// function declined (measurements).
var o2AdmitHook func(p *o2Prepared, why string)

// o2GiveUpHook, if set, sees every function O2 gives up (measurements).
var o2GiveUpHook func(entry *specEntry)

// o2PolicyKnob is the policy a specManager captures when it is made (tests
// switch it).
var o2PolicyKnob = parseO2Policy(os.Getenv("QNGG_MIR_O2_POLICY"))

func parseO2Policy(s string) o2Policy {
	p := o2Policy{admit: true, backoff: true, prune: true, generic: true, remMin: o2MinRemoved, remDiv: o2InstsPerRemoved}

	for f := range strings.SplitSeq(s, ",") {
		f = strings.TrimSpace(f)

		if k, v, ok := strings.Cut(f, "="); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				continue
			}

			switch k {
			case "remmin":
				p.remMin = n
			case "remdiv":
				p.remDiv = n
			}

			continue
		}

		switch f {
		case "old":
			p = o2Policy{remMin: o2MinRemoved, remDiv: o2InstsPerRemoved}
		case "noremoved":
			p.remDiv = 0
		case "noadmit":
			p.admit = false
		case "nobackoff":
			p.backoff = false
		case "noprune":
			p.prune = false
		case "nogeneric":
			p.generic = false
		case "t15decl":
			p.t15Declined = true
		case "t15giveup":
			p.t15GiveUp = true
		default:
		}
	}

	return p
}

// o2InstsPerRemoved is the number of bytecode instructions for which O2
// everywhere wants a value removed (a guard or load GVN made redundant):
// a function is worth an O2 compile for its removed values alone when it
// has at least max(o2MinRemoved, instructions/o2InstsPerRemoved).
//
// At 50, chai's long assertion helpers (130-238 instructions, 3-4 values
// removed each) were taken and chai's Cranelift time was 1.5x Tier 1.5's;
// at 20 it is 0.6x, and the 7-round A/B (Octane and Web Tooling) ran
// 1.014 geomean against Tier 1.5 for both (1.012 taking every function).
const o2InstsPerRemoved = 20

// o2Benefit returns what makes p worth an O2 compile in O2 everywhere, or
// "" if nothing does: calls it inlines, makes intrinsic or calls directly
// in its batch, objects it scalar-replaces, loops it versions, numeric gets
// whose uses know their type, global constants, or enough values removed
// for its size. A speculated get or put alone is about as fast as Tier
// 1's inline cache and costs a whole compile.
func (p *o2Prepared) o2Benefit(pol o2Policy) string {
	st := &p.spec
	removed := max(p.shapeReuse, p.gvn.Values)

	switch {
	case p.inl.Sites > 0:
		return "inlined calls"
	case p.intrinsicSites > 0:
		return "intrinsic calls"
	case hasDirectTargets(p.bfb):
		return "direct calls"
	case p.esc.Virtual > 0:
		return "virtual objects"
	case p.loops.Versioned > 0:
		return "versioned loops"
	case st.Unboxed >= 2:
		return "unboxed gets"
	case st.GConsts >= minGlobalConstSites:
		return "global constants"
	case pol.remDiv > 0 && removed >= max(pol.remMin, len(p.fn.Insts)/pol.remDiv):
		return "removed values"
	}

	return ""
}

// o2Admit reports whether O2 everywhere takes p (o2Profitable). A
// function it declines stays in Tier 1: in.declined tells the batch to
// drop it rather than give it to Tier 1.5.
func (p *o2Prepared) o2Admit(in *o2Input) bool {
	why := p.o2Benefit(in.policy)
	if why == "" && in.policy.force[p.fn.Line] {
		why = "forced"
	}

	if o2AdmitHook != nil {
		o2AdmitHook(p, why)
	}

	if why == "" {
		if in.policy.t15Declined {
			o2Counters.reject("admission: declined to tier 1.5")

			return false
		}

		in.declined, in.held = true, p

		o2Counters.reject("admission: declined")

		return false
	}

	o2Counters.reject("admission: " + why)

	return true
}

// o2ForceCallees admits the declined direct call targets of group's
// admitted members, to a fixed point, and reports whether it admitted any.
func o2ForceCallees(group []specJob, preps []*o2Prepared) bool {
	byBC := make(map[uint32]int, len(group))
	for i, job := range group {
		byBC[job.bcPtr] = i
	}

	admitted := func(i int) bool { return i < len(preps) && preps[i] != nil || group[i].o2.forceAdmit }
	forced := false

	for changed := true; changed; {
		changed = false

		for i, job := range group {
			if job.o2 == nil || !admitted(i) || job.fb == nil {
				continue
			}

			for _, bc := range directCalleeBCs(job.fb) {
				if j, ok := byBC[bc]; ok && group[j].o2 != nil && group[j].o2.declined && !group[j].o2.forceAdmit {
					group[j].o2.forceAdmit, group[j].o2.declined = true, false
					changed, forced = true, true
				}
			}
		}
	}

	return forced
}

// o2Prepare is o2PrepareFresh, once per input: a batch attaches O2 to its
// jobs again after dropping some (o2BatchItems, compileBatchAsync), and
// the result does not change. A function admission declined is returned
// when its batch has set forceAdmit since.
func (m *specManager) o2Prepare(
	fn *qjsbc.Func, in *o2Input, fb *baseline.SpecFeedback, bo baseline.Options,
) *o2Prepared {
	if in == nil {
		return nil
	}

	if !in.prepared {
		in.prep, in.prepared = m.o2PrepareFresh(fn, in, fb, bo), true
	}

	if in.prep == nil && in.held != nil && in.forceAdmit {
		in.prep, in.held, in.declined = in.held, nil, false

		o2Counters.reject("admission: direct call target")
	}

	return in.prep
}

// o2BatchItems returns group's batch items with O2 attached (attachO2),
// without the jobs O2 everywhere's admission declined, and those jobs'
// entries. A declined function that an admitted one of the group calls
// directly is admitted after all (Tier 1.5 keeps such callees too: the
// call is a direct one only to a member of the batch).
func (m *specManager) o2BatchItems(
	group []specJob,
) ([]specJob, []baseline.SpecBatchItem, []*o2Prepared, []*specEntry) {
	items := m.buildBatchItems(group)
	preps := m.attachO2(items, group)

	declined := func() []int {
		var idx []int

		for i, job := range group {
			if job.o2 != nil && job.o2.declined && (i >= len(preps) || preps[i] == nil) {
				idx = append(idx, i)
			}
		}

		return idx
	}

	idx := declined()
	if len(idx) == 0 {
		return group, items, preps, nil
	}

	if o2ForceCallees(group, preps) {
		items = m.buildBatchItems(group)
		preps = m.attachO2(items, group)
		idx = declined()
	}

	if len(idx) == 0 {
		return group, items, preps, nil
	}

	var (
		kept    = make([]specJob, 0, len(group)-len(idx))
		dropped = make([]*specEntry, 0, len(idx))
		k       = 0
	)

	for i, job := range group {
		if k < len(idx) && idx[k] == i {
			dropped = append(dropped, job.entry)
			k++

			continue
		}

		kept = append(kept, job)
	}

	if len(kept) == 0 {
		return nil, nil, nil, dropped
	}

	items = m.buildBatchItems(kept)
	preps = m.attachO2(items, kept)

	return kept, items, preps, dropped
}

// directCalleeBCs returns the bytecode of the functions fb calls directly.
func directCalleeBCs(fb *baseline.SpecFeedback) []uint32 {
	var bcs []uint32

	for _, dt := range fb.DirectCalls {
		bcs = append(bcs, dt.CalleeBC)
	}

	for _, arms := range fb.PolyDirectCalls {
		for _, dt := range arms {
			bcs = append(bcs, dt.CalleeBC)
		}
	}

	return bcs
}

// o2MaxRearmShift bounds the backoff: the budget an invalidation re-arms
// is at most the threshold times 1<<o2MaxRearmShift.
const o2MaxRearmShift = 6

// o2Rearm returns the budget an invalidation re-arms when the code was
// compiled after the given number of recompiles: the threshold, doubled
// for each compile with the backoff.
func (p o2Policy) o2Rearm(threshold uint32, recompiles int) uint32 {
	if !p.backoff {
		return threshold
	}

	r := uint64(threshold) << min(recompiles+1, o2MaxRearmShift)

	return uint32(min(r, 1<<30))
}

// o2Unstable reports whether every instruction of the function at bcPtr
// that deopted since its last compile (pcs) is a property site the
// runtime now sees megamorphic or with o2SlowWays shapes or more: such a
// function would be compiled again for sites that go on changing.
func (m *specManager) o2Unstable(bcPtr uint32, entry *specEntry, pcs []int32) bool {
	sm := entry.siteMap
	if len(pcs) == 0 || sm == nil {
		return false
	}

	icPtr, ok := m.readU32(bcPtr + m.abi.OffFuncBCAOTIC)
	if !ok || icPtr == 0 {
		return false
	}

	for _, pc := range pcs {
		unstable := false

		for _, s := range sm.Sites {
			if int32(s.PC) != pc || s.ICIndex < 0 {
				continue
			}

			switch s.Kind {
			case rtabi.SiteGetField, rtabi.SiteGetField2, rtabi.SitePutField:
			default:
				continue
			}

			ic, err := m.host.Memory().Read(icPtr+uint32(s.ICIndex)*rtabi.PropICSize, rtabi.PropICSize)
			if err == nil && megamorphicIC(ic) {
				unstable = true
			}
		}

		if !unstable {
			return false
		}
	}

	return true
}

// megamorphicIC reports whether property cache ic is megamorphic or has
// o2SlowWays ways or more.
func megamorphicIC(ic []byte) bool {
	ways := 0

	for w := range int(rtabi.PropICSize / rtabi.PropICEntrySize) {
		sid := binary.LittleEndian.Uint32(ic[w*int(rtabi.PropICEntrySize):])

		switch sid {
		case 0:
			return ways >= o2SlowWays
		case 0xFFFFFFFF:
			return true
		}

		ways++
	}

	return ways >= o2SlowWays
}

// o2GiveUp makes O2 give the function of entry up: by policy it may
// speculate once more with Tier 1.5; in O2 everywhere with admission it
// stays in Tier 1 (there is no Tier 1.5 to give it to).
func (m *specManager) o2GiveUp(entry *specEntry) {
	entry.o2.off = true
	entry.state = specIdle

	if o2GiveUpHook != nil {
		o2GiveUpHook(entry)
	}

	if m.knobs.o2All && m.knobs.o2Policy.admit && !m.knobs.o2Policy.t15GiveUp {
		entry.state = specDone
	}
}
