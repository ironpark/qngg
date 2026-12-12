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

// O2 admission and recompile policy (docs/mir-plan.md M4f, M4h).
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
// would not exist. The rule is O2's own, not Tier 1.5's. Calls (inlined,
// intrinsic, direct) count once per callDiv instructions in a function
// without loops, and a direct call only to a function of the batch.
//
// Recompiles: the budget an invalidation re-arms doubles with each
// recompile, so only functions that stay hot are compiled again; a
// recompile prunes the calls that did not deopt (it used to prune none);
// a function whose deopts all come from megamorphic sites is compiled
// once more with them slow (genOnce), then left generic (Tier 1); and a
// function of recSize instructions or more is given up after one
// recompile. Large functions without inlines stop at the first invalidation.
//
// An admitted caller can also call a fast-ABI companion directly.
// The earlier Crypto slowdown came from countdown fills falling back
// to descending stores at low interrupt budgets (codegen.preExtend).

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
	// noCompanions: O2 code calls directly only the functions compiled
	// in its batch, not companions (baseline.BatchCalls.AvoidCompanions);
	// O2 everywhere only (nocompanions for measurements).
	noCompanions bool
	// memberDirect: a direct call is a benefit only to a function of the
	// batch (o2DirectCalls; anydirect turns it off).
	memberDirect bool
	// callDiv scales the call benefits with size: a function without
	// loops is worth an O2 compile for its inlined, intrinsic and direct
	// calls only with at least max(1, instructions/callDiv) of them; 0
	// takes one (o2CallsWorth; calldiv=N).
	callDiv int
	// maxRec, if positive, replaces o2MaxRecompiles (measurements:
	// maxrec=N).
	maxRec int
	// recSize, if positive, makes O2 everywhere give a function of that
	// many bytecode instructions or more up after one recompile
	// (maxRecompiles; recsize=N, 0 off).
	recSize int
	// noRecSize caps large functions without inlines at the initial compile in O2
	// everywhere (norecsize=N, 0 off).
	noRecSize int
	// numberHints lets numeric fields change representation without
	// invalidating the function (O2 everywhere, narrowhints to disable).
	numberHints bool
	// genInlined: genOnce only for code that inlined calls (geninl).
	genInlined bool
	// t15Declined: a function admission declines goes to Tier 1.5 rather
	// than staying in Tier 1 (measurements: t15decl).
	t15Declined bool
	// t15GiveUp: a function O2 gives up (o2GiveUp) goes to Tier 1.5
	// rather than staying in Tier 1 (measurements: t15giveup).
	t15GiveUp bool
	// genOnce: in O2 everywhere with admission, the first invalidation
	// from megamorphic sites compiles the function again with them slow
	// (admission then judges what is left) instead of leaving it in
	// Tier 1 (o2KeepUnstable; nogenonce turns it off).
	genOnce bool
	// force admits the functions starting at these source lines whatever
	// their benefit (measurements, set by tests).
	force map[int]bool
	// decline: O2 everywhere leaves the functions starting at these
	// source lines in Tier 1 (measurements, set by tests).
	decline map[int]bool
}

// o2Only excludes the mixed-tier configurations used by the line bisect,
// admission and legacy interop tests. None are environment options.
func (k *specKnobs) o2Only() bool {
	return k.o2All && k.o2Lines == nil && !k.o2Policy.t15Declined && !k.o2Policy.t15GiveUp
}

// stayTier1 also covers missing inputs and rejected builds, which have
// no prepared function for admission to mark as declined.
func (e *specEntry) stayTier1(in *o2Input) bool {
	return e.o2.only || in != nil && in.declined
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
	p := o2Policy{
		admit: true, backoff: true, prune: true, generic: true, genOnce: true,
		memberDirect: true, callDiv: o2InstsPerCall, recSize: o2RecompileSize,
		noRecSize: o2NoRecompileSize, numberHints: true,
		remMin: o2MinRemoved, remDiv: o2InstsPerRemoved,
	}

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
			case "calldiv":
				p.callDiv = n
			case "maxrec":
				p.maxRec = n
			case "norecsize":
				p.noRecSize = n
			case "recsize":
				p.recSize = n
			}

			continue
		}

		switch f {
		case "old":
			p = o2Policy{remMin: o2MinRemoved, remDiv: o2InstsPerRemoved}
		case "narrowhints":
			p.numberHints = false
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
		case "nocompanions":
			p.noCompanions = true
		case "companions":
			p.noCompanions = false
		case "memberdirect":
			p.memberDirect = true
		case "anydirect":
			p.memberDirect = false
		case "geninl":
			p.genOnce, p.genInlined = true, true
		case "genonce":
			p.genOnce = true
		case "nogenonce":
			p.genOnce = false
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

// o2InstsPerCall is the default callDiv and o2RecompileSize the default
// recSize (M4h, 16 workloads x 7-11 rounds, Web Tooling + RayTrace
// Cranelift least of three per module, against Tier 1.5): taking a
// function for one call whatever its size and recompiling every function
// three times cost +17% Cranelift; callDiv 25 +9.5-12%, with recSize 50
// +2-10% (acorn +22-28%; runs vary with load), at the same speed
// (DeltaBlue 1.01, RayTrace 1.00-1.01).
// recSize 100: +7%; one recompile for every function (maxrec=1): +3%,
// but RayTrace 1.07.
const (
	o2InstsPerCall  = 25
	o2RecompileSize = 50
	// Large parser functions account for a disproportionate share of
	// acorn's Cranelift time on recompiles.
	o2NoRecompileSize = 120
)

// o2Benefit returns what makes p worth an O2 compile in O2 everywhere, or
// "" if nothing does: calls it inlines, makes intrinsic or calls directly
// in its batch, objects it scalar-replaces, loops it versions, numeric gets
// whose uses know their type, global constants, or enough values removed
// for its size. A speculated get or put alone is about as fast as Tier
// 1's inline cache and costs a whole compile.
func (p *o2Prepared) o2Benefit(pol o2Policy) string {
	st := &p.spec
	removed := max(p.shapeReuse, p.gvn.Values)

	calls := p.o2CallsWorth(pol)

	switch {
	case calls && p.inl.Sites > 0:
		return "inlined calls"
	case calls && p.intrinsicSites > 0:
		return "intrinsic calls"
	case calls && p.o2DirectCalls(p.in):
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

// o2Declined reports whether the policy's decline lines leave p in Tier
// 1 (measurements), marking in as declined.
func (p *o2Prepared) o2Declined(in *o2Input) bool {
	if !in.admit || !in.policy.decline[p.fn.Line] {
		return false
	}

	in.declined, in.held = true, p

	o2Counters.reject("admission: declined by line")

	return true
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
			if job.entry.stayTier1(job.o2) && (i >= len(preps) || preps[i] == nil) {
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

// o2CallsWorth reports whether p's calls (inlined, intrinsic, direct) are
// enough for its size by pol.callDiv: one in a function with a loop (the
// loop runs them many times per call) or with callDiv 0, else one per
// callDiv instructions.
func (p *o2Prepared) o2CallsWorth(pol o2Policy) bool {
	if pol.callDiv <= 0 || p.loops.Loops > 0 {
		return true
	}

	n := p.inl.Sites + p.intrinsicSites + p.o2DirectSites(p.in)

	return n >= max(1, len(p.fn.Insts)/pol.callDiv)
}

// o2DirectSites counts p's call instructions with a direct call target
// that counts as a benefit (o2DirectCalls).
func (p *o2Prepared) o2DirectSites(in *o2Input) int {
	fb := p.bfb
	if fb == nil {
		return 0
	}

	counts := func(bc uint32) bool {
		return in == nil || !in.policy.memberDirect || in.members == nil || in.members[bc]
	}

	n := 0

	for idx, dt := range fb.DirectCalls {
		if !p.topInlinedAt[idx] && counts(dt.CalleeBC) {
			n++
		}
	}

	for idx, arms := range fb.PolyDirectCalls {
		if p.topInlinedAt[idx] {
			continue
		}

		for _, dt := range arms {
			if counts(dt.CalleeBC) {
				n++

				break
			}
		}
	}

	return n
}

// maxRecompiles is the number of recompiles after which O2 gives the
// function of entry up; all: O2 everywhere (recSize applies there only).
func (p o2Policy) maxRecompiles(entry *specEntry, all bool) int {
	if all && (p.recSize > 0 || p.noRecSize > 0) {
		if fn := entry.fn(); fn != nil {
			if p.noRecSize > 0 && len(fn.Insts) >= p.noRecSize {
				// A deopt in an inlinee is charged to the outer call.
				// Give the caller one chance to keep its other sites.
				if p.admit && entry.readyStats.inlined > 0 {
					return 1
				}

				return 0
			}

			if p.recSize > 0 && len(fn.Insts) >= p.recSize {
				return 1
			}
		}
	}

	if p.maxRec > 0 {
		return p.maxRec
	}

	return o2MaxRecompiles
}

// o2DirectCalls reports whether p calls a function directly that counts
// as a benefit: with memberDirect one of the batch O2 prepared it in
// (with noCompanions the others are not called directly), else any
// direct call target of its feedback.
func (p *o2Prepared) o2DirectCalls(in *o2Input) bool {
	if in == nil || !in.policy.memberDirect || in.members == nil {
		return hasDirectTargets(p.bfb)
	}

	for _, bc := range directCalleeBCs(p.bfb) {
		if in.members[bc] {
			return true
		}
	}

	return false
}

// groupBCs returns the bytecodes of group's functions.
func groupBCs(group []specJob) map[uint32]bool {
	bcs := make(map[uint32]bool, len(group))
	for _, job := range group {
		bcs[job.bcPtr] = true
	}

	return bcs
}

// avoidCompanions reports whether O2 code compiled from in leaves out
// the companion targets of its direct calls (noCompanions).
func (p o2Policy) avoidCompanions(in *o2Input) bool {
	return p.noCompanions && in.all
}

// o2KeepUnstable reports whether O2 compiles the function of entry again
// although its deopts all came from megamorphic sites (o2Unstable), with
// those sites slow: in O2 everywhere with admission once, since giving it
// up leaves it in Tier 1 with all it gained elsewhere (inlined calls,
// direct calls) lost (DeltaBlue's Planner.incrementalAdd and
// addConstraintsConsumingTo: 1.09x Tier 1.5 given up, 1.00x compiled
// again). Admission judges the new compile; a second such invalidation
// gives the function up.
func (m *specManager) o2KeepUnstable(entry *specEntry) bool {
	pol := &m.knobs.o2Policy
	if !m.knobs.o2All || !pol.admit || !pol.genOnce || entry.o2.unstable ||
		pol.genInlined && entry.readyStats.inlined == 0 {
		return false
	}

	entry.o2.unstable = true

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

	if entry.o2.only || m.knobs.o2All && m.knobs.o2Policy.admit && !m.knobs.o2Policy.t15GiveUp {
		entry.state = specDone
	}
}

// retryInstall gives a hot O2 replacement one more chance if the
// asynchronous result failed live checks (e.g. the prototype epoch
// changed during compilation). Never reuse its targets or generation.
// The higher budget limits duplicate compilation of cold functions.
func (e *o2EntryState) retryInstall() bool {
	if !e.only || !e.ready || e.recompiles == 0 || e.retriedInstall {
		return false
	}

	e.retriedInstall = true

	return true
}
