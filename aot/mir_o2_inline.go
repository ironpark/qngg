package aot

import (
	"fmt"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// specKnobs are the settings a specManager compiles with, captured when
// it is made, so that interleaved measurements of runtimes in different
// settings keep each runtime's (compiles run in the background, after the
// globals may have changed).
type specKnobs struct {
	// noCall, noInline, noDirect and noIntrinsic make Tier 1.5 compile
	// without what it does at call sites (all of it, inlining and
	// constructor templates, direct and polymorphic direct calls,
	// intrinsics): docs/mir-plan.md M4b step 0 compares O2 with that
	// Tier 1.5. noFastABI keeps direct calls but not the fast ABI.
	noCall, noInline, noDirect, noIntrinsic, noFastABI bool
	// o2All: O2 takes every function it can (o2DeferToTier15 off).
	o2All bool
	// o2Mode is O2's guard mode.
	o2Mode opt.GuardMode
	// o2Lines, if set, limits O2 to the functions starting at these
	// source lines (o2OnlyLines).
	o2Lines map[int]bool
	// o2Fast: O2 code gets fast-ABI entries (o2FastEntries).
	o2Fast bool
	// o2FastCells: they get fast cells (o2FastCells).
	o2FastCells bool
	// o2Calls: the deferrals for calls (o2CallDeferrals).
	o2Calls o2CallPolicy
	// o2Policy: admission and recompiles (o2PolicyKnob).
	o2Policy o2Policy
}

// Measurement knobs (tests), captured by captureSpecKnobs.
var specNoCallSpec, specNoInline, specNoDirect, specNoIntrinsic, specNoFastABI bool

func captureSpecKnobs() specKnobs {
	return specKnobs{
		noCall: specNoCallSpec, noInline: specNoInline, noDirect: specNoDirect, noIntrinsic: specNoIntrinsic,
		noFastABI: specNoFastABI, o2All: !o2DeferToTier15, o2Mode: o2Mode, o2Lines: o2OnlyLines,
		o2Fast: o2FastEntries, o2FastCells: o2FastCells, o2Calls: o2CallDeferrals(), o2Policy: o2PolicyKnob,
	}
}

// stripCallSpec drops fb's call site feedback (and rc's direct call
// companions) as the manager's knobs say.
func (rc *specReadCtx) stripCallSpec(fb *baseline.SpecFeedback) {
	k := &rc.m.knobs

	if fb == nil {
		return
	}

	if k.noInline || k.noCall {
		fb.Inlines, fb.Ctors = nil, nil
	}

	if k.noDirect || k.noCall {
		fb.DirectCalls, fb.PolyDirectCalls = nil, nil
		rc.companions, rc.directCallees = nil, nil
	}

	if k.noIntrinsic || k.noCall {
		fb.Intrinsics = nil
	}
}

// buildBatchItems is buildBatchItems with the manager's knobs applied.
func (m *specManager) buildBatchItems(group []specJob) []baseline.SpecBatchItem {
	items := buildBatchItems(group)

	if m.knobs.noFastABI {
		for i := range items {
			items[i].Opt.DisableFastABI = true
		}
	}

	return items
}

// Generation cells (baseline.SpecBatchItem.AltGenCell): a function O2
// compiles may be compiled again after an invalidation, and code that
// calls it directly (a $call helper of BatchCalls or of Tier 1.5) must
// then call the new code, not the module's copy of the old: each compile
// gets a word, 1 while its code is the one to call, which Go clears when
// the function's code changes.

// genCell allocates the generation cell of a compile of the function at
// bcPtr (an epoch cell of its own), or returns 0.
func (rc *specReadCtx) genCell(bcPtr uint32) uint32 {
	rc.m.genCells++

	addr := rc.epochCell(epochCellKey{calleeBC: bcPtr, expected: 1<<63 | rc.m.genCells})
	if addr == 0 || !rc.m.writeU32(addr, 1) {
		return 0
	}

	return addr
}

// o2Unverified drops entry's compiled code, which failed its live checks.
func (m *specManager) o2Unverified(entry *specEntry) {
	if entry.o2.ready {
		o2Counters.mu.Lock()
		o2Counters.Unverified++
		o2Counters.mu.Unlock()
	}

	m.dropGenCell(entry.o2.readyGen)
	entry.o2.readyGen = 0
}

// dropGenCell invalidates a generation cell.
func (m *specManager) dropGenCell(cell uint32) {
	if cell != 0 {
		_ = m.writeU32(cell, 0)
	}
}

// installedGen records that entry's live code is now the code of
// the generation cell at address cell (0: not O2's), invalidating the previous one.
func (m *specManager) installedGen(entry *specEntry, cell uint32) {
	if entry.o2.live {
		o2Counters.mu.Lock()
		o2Counters.Installed++
		o2Counters.mu.Unlock()
	}

	if entry.o2.genCell != cell {
		m.dropGenCell(entry.o2.genCell)
	}

	entry.o2.genCell = cell
	entry.o2.readyGen = 0

	if cell != 0 {
		m.setFastCell(entry, entry.specSlot, entry.o2.readyFast)
		entry.o2.fastUsed = entry.o2.fastUsed || entry.o2.readyFast != 0
	} else {
		m.setFastCell(entry, 0, 0)
	}

	entry.o2.readyFast = 0
}

// retireGenCell invalidates entry's live generation (its O2 code was
// reverted to Tier 1).
func (m *specManager) retireGenCell(entry *specEntry) {
	m.dropGenCell(entry.o2.genCell)
	entry.o2.genCell = 0
	m.setFastCell(entry, 0, 0)
}

// itemGenCell returns the generation cell of batch output item it of job.
func itemGenCell(it baseline.SpecBatchFuncOutput, job specJob) uint32 {
	if it.Alt && job.o2 != nil {
		return job.o2.genCell
	}

	return 0
}

// directCall returns the codegen.Input.DirectCall hook of p: a call whose
// Tier 1.5 feedback has direct call targets calls them through calls.
func (p *o2Prepared) directCall(calls *baseline.BatchCalls) func(*mir.Value, int) (uint32, bool) {
	if calls == nil || p.bfb == nil || len(p.bfb.DirectCalls)+len(p.bfb.PolyDirectCalls) == 0 {
		return nil
	}

	if p.in != nil {
		calls.SetFastTargets(p.in.external)

		if p.in.policy.avoidCompanions(p.in) {
			calls.AvoidCompanions()
		}
	}

	// The export and the fast-ABI entry of p share the helpers.
	if p.direct.calls != calls {
		p.direct = o2DirectCalls{calls: calls, helpers: map[o2DirectKey]o2DirectHelper{}}
	}

	return func(v *mir.Value, n int) (uint32, bool) {
		if h, ok := p.direct.helpers[o2DirectKey{v, n}]; ok {
			return h.idx, h.ok
		}

		var h o2DirectHelper

		if idx, ok := p.f.CallInst[v]; ok {
			targets := p.bfb.PolyDirectCalls[idx]
			if dt, ok := p.bfb.DirectCalls[idx]; ok && len(targets) == 0 {
				targets = []baseline.SpecDirectCallTarget{dt}
			}

			if len(targets) > 0 {
				h.idx, h.ok = calls.DirectCall(targets, n)
			}
		}

		p.direct.helpers[o2DirectKey{v, n}] = h

		return h.idx, h.ok
	}
}

// directTarget reports whether Tier 1.5's feedback has direct call
// targets at call instruction idx: O2 untails a tail call there, which
// then calls them directly (the fast-ABI entries of a batch's functions
// take calls, not tail calls).
func (p *o2Prepared) directTarget(idx int) bool {
	fb := p.bfb

	return fb != nil && (fb.DirectCalls[idx].CalleeBC != 0 || len(fb.PolyDirectCalls[idx]) > 0)
}

// t15Inlines returns the calls Tier 1.5 inlines with fb
// (baseline.InlinedCalls) when O2 compares its inlining with them: when O2
// takes every function, or for measurements.
func t15Inlines(fn *qjsbc.Func, in *o2Input, fb *baseline.SpecFeedback, abi *rtabi.ABI) map[int]baseline.InlinedCall {
	if !in.all && o2InlineMisses == nil {
		return nil
	}

	return baseline.InlinedCalls(fn, fb, abi)
}

// hasDirectTargets reports whether Tier 1.5's feedback fb has direct call
// targets, which O2 calls directly too.
func hasDirectTargets(fb *baseline.SpecFeedback) bool {
	return fb != nil && len(fb.DirectCalls)+len(fb.PolyDirectCalls) > 0
}

// tier15Only returns what Tier 1.5's feedback fb specializes at call sites
// that O2 does not (intrinsics, constructors, polymorphic inlining), or "".
// O2 inlines monomorphic calls itself; when it inlines fewer than Tier 1.5
// would, o2Prepare defers too.
func tier15Only(fb *baseline.SpecFeedback) string {
	switch {
	case fb == nil:
		return ""
	case o2IntrinsicKinds(fb) < len(fb.Intrinsics):
		return "tier 1.5 intrinsics"
	case len(fb.Ctors) > 0 && !o2TemplatesCtors(fb):
		return "tier 1.5 constructors"
	}

	for _, arms := range fb.Inlines {
		if len(arms) > 1 && !o2PolyInline {
			return "tier 1.5 polymorphic inlines"
		}
	}

	return ""
}

// Inlining (opt.Inline): the callees of Tier 1.5's inline targets, read on
// the JS thread with their own O2 feedback, and built, speculated and
// inlined by the worker.

// o2InlineDepth bounds the depth of inlined calls.
const o2InlineDepth = 3

// o2Callee is a callee to inline at a call site.
type o2Callee struct {
	fn       *qjsbc.Func
	bc       uint32
	expected uint64
	cell     uint32
	fb       *opt.Feedback
	siteMap  *baseline.FuncSiteMap
	// arms, if set, are the callees of a polymorphic site (the rest of
	// the o2Callee is unset).
	arms    []*o2Callee
	callees map[int]*o2Callee // its own, by call instruction
	misses  map[int]string    // its Tier 1.5 inline targets not offered, by call instruction: why
	intr    map[int]*opt.IntrinsicCall
}

// o2InlineMisses, if set, receives each Tier 1.5 inline target O2 does not
// inline (measurements): the caller's and callee's source lines, the
// depth of the call (0: the compiled function's own) and why.
var o2InlineMisses func(callerLine, calleeLine, depth int, why string)

// o2CompiledHook, if set, receives the source line and MIR of each
// function O2 compiles (measurements).
var o2CompiledHook func(line int, f *mir.Func)

// inlineMiss reports a Tier 1.5 inline target of the function at
// callerLine that O2 does not inline.
func inlineMiss(callerLine, calleeLine, depth int, why string) {
	if o2InlineMisses != nil {
		o2InlineMisses(callerLine, calleeLine, depth, why)
	}
}

// o2Callees returns the callees of Tier 1.5's inline targets of tfb, by
// call instruction, with their O2 feedback.
func (rc *specReadCtx) o2Callees(tfb *baseline.SpecFeedback, depth int) (map[int]*o2Callee, map[int]string) {
	if tfb == nil || len(tfb.Inlines) == 0 || depth >= o2InlineDepth || rc.m.knobs.noInline ||
		rc.m.knobs.o2Mode != opt.GuardDeopt {
		return nil, nil
	}

	var (
		out    map[int]*o2Callee
		misses map[int]string
	)

	miss := func(idx int, why string) {
		if misses == nil {
			misses = map[int]string{}
		}

		misses[idx] = why
	}

	for idx, arms := range tfb.Inlines {
		var (
			c   *o2Callee
			why string
		)

		if len(arms) == 1 {
			c, why = rc.o2CalleeOf(&arms[0], depth)
		} else {
			c, why = rc.o2PolyCallee(arms, depth)
		}

		if c == nil {
			miss(idx, why)

			continue
		}

		if out == nil {
			out = map[int]*o2Callee{}
		}

		out[idx] = c
	}

	return out, misses
}

// o2PolyCallee returns the callee of a polymorphic inline site of Tier
// 1.5 (arms t, at most maxPolyArms functions: arms of the same function
// for different receivers are one), or nil and why not.
func (rc *specReadCtx) o2PolyCallee(t []baseline.SpecInlineTarget, depth int) (*o2Callee, string) {
	if !o2PolyInline {
		return nil, "polymorphic"
	}

	c := &o2Callee{}
	seen := map[uint64]bool{}

	for i := range t {
		if seen[t[i].ExpectedFunc] {
			continue
		}

		seen[t[i].ExpectedFunc] = true

		a, why := rc.o2CalleeOf(&t[i], depth)
		if a == nil {
			return nil, "polymorphic: " + why
		}

		c.arms = append(c.arms, a)
	}

	switch {
	case len(c.arms) > o2MaxPolyArms:
		return nil, "polymorphic: too many arms"
	case len(c.arms) == 1:
		return c.arms[0], ""
	}

	return c, ""
}

// o2CalleeOf returns the callee of Tier 1.5's inline target t, or nil
// and why not.
func (rc *specReadCtx) o2CalleeOf(t *baseline.SpecInlineTarget, depth int) (*o2Callee, string) {
	if t.Callee == nil || t.CalleeBC == 0 || t.EpochCell == 0 || t.ExpectedFunc < rtabi.ObjectTagThreshold {
		return nil, "target"
	}

	slot, ok := rc.m.readU32(t.CalleeBC + rc.m.abi.OffFuncBCAOTSlot)
	if !ok {
		return nil, "no slot"
	}

	entry := rc.m.bySlot[slot]
	if entry == nil || entry.owner.isClosed() {
		return nil, "no entry"
	}

	cfb := rc.o2Feedback(t.CalleeBC, entry)
	if sm := entry.ensureSiteMap(); cfb == nil && sm != nil && sm.ICCount == 0 {
		cfb = &opt.Feedback{} // no IC sites
	}

	if cfb == nil {
		return nil, "no feedback"
	}

	cfb.Ctors = rc.o2Ctors(t.CalleeFeedback)
	callees, cmisses := rc.o2Callees(t.CalleeFeedback, depth+1)

	return &o2Callee{
		fn: t.Callee, bc: t.CalleeBC, expected: t.ExpectedFunc, cell: t.EpochCell,
		fb: cfb, siteMap: entry.siteMap, callees: callees, misses: cmisses,
		intr: o2Intrinsics(t.CalleeFeedback, &rc.m.abi),
	}, ""
}

// o2InlineRetry inlines again once at a call where an inlined body
// deopted (measurements switch it off).
var o2InlineRetry = true

// o2InlineMissCalls makes a call to the function of none of the callees
// O2 inlines at a call a call, not a deopt (opt.InlineOptions.MissCalls;
// tests and measurements switch it off).
var o2InlineMissCalls = true

// Mutations for tests (opt.InlineOptions.PolyMissLastArm,
// opt.BodyOptions.NoArrayCheck).
var o2PolyMissLastArm, o2BodyNoArrayCheck bool

// o2PolyInline inlines polymorphic call sites (tests switch it off), of at
// most o2MaxPolyArms functions (Tier 1.5's maxPolyInlineArms).
var o2PolyInline = true

const o2MaxPolyArms = 4

// inline is the O2 pipeline's inlining pass.
func (p *o2Prepared) inline(f *mir.Func, in *o2Input) error {
	if in.mode != opt.GuardDeopt || len(in.callees) == 0 && (o2InlineMisses == nil || len(in.calleeMisses) == 0) {
		return nil
	}

	return p.inlineInto(f, p.fn, in.callees, in.calleeMisses, p.t15, in, 0)
}

// inlineInto inlines callees (by call instruction) into f; misses are
// the Tier 1.5 inline targets of f not offered (measurements).
func (p *o2Prepared) inlineInto(
	f *mir.Func, fn *qjsbc.Func, callees map[int]*o2Callee, misses map[int]string,
	t15 map[int]baseline.InlinedCall, in *o2Input, depth int,
) error {
	line := fn.Line
	seen := map[int]bool{}

	// The misses, marked by whether Tier 1.5 inlines the call.
	miss := func(idx, callee int, why string) {
		if _, ok := t15[idx]; ok {
			why = "T1.5 " + why
		} else {
			why = "cand " + why
		}

		inlineMiss(line, callee, depth, why)
	}

	if o2InlineMisses != nil {
		for idx, why := range misses {
			miss(idx, 0, why)
		}

		defer func() {
			for idx, c := range callees {
				if !seen[idx] {
					miss(idx, c.line(), "call not in the graph")
				}
			}
		}()
	}

	return opt.Inline(f, opt.InlineOptions{ //nolint:wrapcheck // the pipeline names the pass
		Callee: func(v *mir.Value) *opt.InlineCallee {
			idx, ok := f.CallInst[v]
			if !ok {
				return nil
			}

			c := callees[idx]
			if c == nil {
				return nil
			}

			seen[idx] = true

			// A call where an inlined body deopted (counted at the
			// outermost call) is inlined again, with the callees'
			// feedback since (o2InlineRetry), once: the interpreter's
			// frames make it after a second. With admission enabled,
			// another failure may exhaust the caller's size budget.
			// Leave the offending call out of the replacement.
			if depth == 0 && in.slowPCs[v.PC] && (!o2InlineRetry || in.admit || in.againPCs[v.PC]) {
				miss(idx, c.line(), "slow pc")

				return nil
			}

			ic, why := p.inlineCallee(c, in, t15[idx], depth)
			if ic == nil {
				miss(idx, c.line(), why)

				return nil
			}

			if depth == 0 {
				p.topInlined++

				if p.topInlinedAt == nil {
					p.topInlinedAt = map[int]bool{}
				}

				p.topInlinedAt[idx] = true
			}

			return ic
		},
		DeoptLimit: o2DeoptLimit, Rearm: max(in.rearm, 1), Stats: &p.inl, PolyMissLastArm: o2PolyMissLastArm,
		MissCalls: depth == 0 && o2InlineMissCalls,
	})
}

// line is the source line of c's function (0 for a polymorphic site).
func (c *o2Callee) line() int {
	if c.fn == nil {
		return 0
	}

	return c.fn.Line
}

// inlineCallee builds c (each arm of a polymorphic c) to inline at a call
// of a function at depth (t15: what Tier 1.5 inlines there), or returns
// nil and why not: a polymorphic site inlines all its arms or none.
func (p *o2Prepared) inlineCallee(
	c *o2Callee, in *o2Input, t15 baseline.InlinedCall, depth int,
) (*opt.InlineCallee, string) {
	arms := c.arms
	if len(arms) == 0 {
		arms = []*o2Callee{c}
	}

	out := make([]*opt.InlineCallee, 0, len(arms))

	for _, a := range arms {
		cf, why := p.buildInlinee(a, in, t15Nested(t15, a.bc), depth+1)
		if cf == nil {
			if len(c.arms) > 0 {
				why = fmt.Sprintf("polymorphic arm L%d: %s", a.line(), why)
			}

			return nil, why
		}

		out = append(out, &opt.InlineCallee{F: cf, Expected: a.expected, Cell: a.cell, CalleeBC: a.bc})
	}

	for _, a := range arms {
		p.inlined = append(p.inlined, a.bc)
	}

	if len(c.arms) == 0 {
		return out[0], ""
	}

	return &opt.InlineCallee{Poly: out}, ""
}

// t15Nested returns the calls Tier 1.5 inlines in the arm of c that
// inlines the callee at bc.
func t15Nested(c baseline.InlinedCall, bc uint32) map[int]baseline.InlinedCall {
	for _, a := range c.Arms {
		if a.CalleeBC == bc {
			return a.Nested
		}
	}

	return nil
}

// buildInlinee returns the MIR of callee c ready to inline, or nil and
// why not.
func (p *o2Prepared) buildInlinee(
	c *o2Callee, in *o2Input, t15 map[int]baseline.InlinedCall, depth int,
) (*mir.Func, string) {
	cf, rej := build.Build(c.fn, build.Options{})
	if rej != nil {
		o2Counters.reject("inline build: " + rej.Key())

		return nil, "build: " + rej.Key()
	}

	if !sitesMatch(cf, c.siteMap) {
		o2Counters.reject("inline: site numbering")

		return nil, "site numbering"
	}

	var st opt.SpecStats

	types := mir.Pass{Name: passTypes, Run: func(f *mir.Func) error {
		opt.InferTypes(f, c.fn)

		return nil
	}}

	err := mir.NewPipeline(
		mir.Pass{Name: "untail", Run: func(f *mir.Func) error {
			opt.Untail(f, nil)

			return nil
		}},
		mir.Pass{Name: passDCE, Run: opt.DCE},
		types,
		mir.Pass{Name: "speculate", Run: func(f *mir.Func) error {
			return opt.Speculate(f, c.fb, opt.SpecOptions{
				// Every way deopts: a slow path would keep the generic
				// op, which an inlined body may not hold.
				Mode: opt.GuardDeopt, SlowWays: o2InlineeSlowWays, Prune: true, Stats: &st,
				ArithmeticHints: in.numberHints(),
				DeoptLimit:      o2DeoptLimit, Rearm: max(in.rearm, 1),
			})
		}},
		types,
		mir.Pass{Name: "ctors", Run: func(f *mir.Func) error { return p.ctorTemplates(f, c.fb, in, depth) }},
		mir.Pass{Name: "intrinsics", Run: func(f *mir.Func) error {
			return p.intrinsicsIn(f, c.intr, in, depth)
		}},
		mir.Pass{Name: "body ops", Run: func(f *mir.Func) error {
			if !o2InlineBodyOps {
				return nil
			}

			return opt.InlineBodyOps(f, opt.BodyOptions{
				Feedback: c.fb, DeoptLimit: o2DeoptLimit, Rearm: max(in.rearm, 1), Stats: &p.body,
				NoArrayCheck: o2BodyNoArrayCheck,
			})
		}},
		types,
		mir.Pass{Name: "inline", Run: func(f *mir.Func) error {
			if len(c.callees) == 0 && (o2InlineMisses == nil || len(c.misses) == 0) {
				return nil
			}

			return p.inlineInto(f, c.fn, c.callees, c.misses, t15, in, depth)
		}},
		mir.Pass{Name: "throws", Run: func(f *mir.Func) error {
			if !o2DeoptThrows {
				return nil
			}

			n, err := opt.DeoptThrows(f, opt.ThrowOptions{DeoptLimit: o2DeoptLimit, Rearm: max(in.rearm, 1)})
			p.throwDeopts += n

			return err //nolint:wrapcheck // the pipeline names the pass
		}},
		mir.Pass{Name: "numeric", Run: func(f *mir.Func) error {
			opt.InlineNumericGuards(f, c.fn)

			return nil
		}},
		mir.Pass{Name: passDCE, Run: opt.DCE},
	).Run(cf)
	if err != nil {
		o2Counters.reject("inline: passes")

		return nil, "passes"
	}

	if why := opt.Inlinable(cf); why != "" {
		o2Counters.reject("inline: " + why)

		return nil, why
	}

	return cf, ""
}

// o2InlineBodyOps rewrites the generic array ops and the cold property
// sites of bodies to inline (opt.InlineBodyOps; tests switch it off), and
// o2InlineeSlowWays is the SlowWays of their speculation (0: every way
// deopts).
var (
	o2InlineBodyOps   = true
	o2InlineeSlowWays = 0
)

// o2DeoptThrows makes the throws of inlined bodies deopts
// (opt.DeoptThrows, M4d; tests switch it off).
var o2DeoptThrows = true

// pinInlined pins the bytecodes of the callees p inlined; false if the
// function cannot pin them all.
func (p *o2Prepared) pinInlined(calls *baseline.BatchCalls) bool {
	for _, bc := range p.inlined {
		if !calls.Pin(bc) {
			return false
		}
	}

	return true
}

// o2Intrinsics returns the intrinsic calls O2 makes of Tier 1.5's
// intrinsic targets of tfb, by call instruction.
func o2Intrinsics(tfb *baseline.SpecFeedback, abi *rtabi.ABI) map[int]*opt.IntrinsicCall {
	if tfb == nil || len(tfb.Intrinsics) == 0 || !abi.HasIntrinsicGuards() {
		return nil
	}

	var out map[int]*opt.IntrinsicCall

	for idx, t := range tfb.Intrinsics {
		ic := o2Intrinsic(&t)
		if ic == nil || t.ExpectedFunc < rtabi.ObjectTagThreshold ||
			ic.Kind == opt.IntrinsicCharCodeAt && !abi.HasStringCharCodeAtIntrinsic() ||
			ic.Kind == opt.IntrinsicFuncCall && !abi.HasDirectCall() ||
			ic.IsArray() && (!o2ArrayIntrinsics || !abi.HasFastArrayIntrinsic()) {
			continue
		}

		if out == nil {
			out = map[int]*opt.IntrinsicCall{}
		}

		out[idx] = ic
	}

	return out
}

// o2Intrinsic returns the intrinsic call O2 makes of t, nil if none.
func o2Intrinsic(t *baseline.SpecIntrinsicTarget) *opt.IntrinsicCall {
	ops := map[baseline.SpecIntrinsicKind]mir.MathOp{
		baseline.IntrinsicMathSqrt: mir.MathSqrt, baseline.IntrinsicMathAbs: mir.MathAbs,
		baseline.IntrinsicMathFloor: mir.MathFloor, baseline.IntrinsicMathCeil: mir.MathCeil,
		baseline.IntrinsicMathTrunc: mir.MathTrunc, baseline.IntrinsicMathMin: mir.MathMin,
		baseline.IntrinsicMathMax: mir.MathMax,
	}

	ic := &opt.IntrinsicCall{Expected: t.ExpectedFunc, CFunc: t.ExpectedCFunc}

	switch {
	case ops[t.Kind] != 0:
		ic.Op = ops[t.Kind]
		ic.Arity = ic.Op.Arity()
	case t.Kind == baseline.IntrinsicStringCharCodeAt:
		ic.Kind, ic.Arity = opt.IntrinsicCharCodeAt, 1
	case t.Kind == baseline.IntrinsicFuncCall:
		ic.Kind = opt.IntrinsicFuncCall
	case t.Kind == baseline.IntrinsicArrayPush:
		ic.Kind, ic.Arity = opt.IntrinsicArrayPush, 1
	case t.Kind == baseline.IntrinsicArrayPop:
		ic.Kind, ic.Arity = opt.IntrinsicArrayPop, 0
	case t.Kind == baseline.IntrinsicCFuncFF || t.Kind == baseline.IntrinsicCFuncFFF:
		// The call_indirect type must be the C function's.
		proto, arity := baseline.CProtoFF, 1
		if t.Kind == baseline.IntrinsicCFuncFFF {
			proto, arity = baseline.CProtoFFF, 2
		}

		if baseline.CFuncSigProto(t.ExpectedCFunc) != proto || baseline.CFuncSigFunc(t.ExpectedCFunc) == 0 {
			return nil
		}

		ic.Op, ic.Arity = mir.MathCFuncOp(baseline.CFuncSigFunc(t.ExpectedCFunc)), arity
	default:
		return nil
	}

	return ic
}

// o2ArrayIntrinsics makes Array.prototype.push and pop intrinsic in O2
// code (tests switch it off).
var o2ArrayIntrinsics = true

// o2IntrinsicKinds counts Tier 1.5's intrinsic targets of fb O2 makes too.
func o2IntrinsicKinds(fb *baseline.SpecFeedback) int {
	n := 0

	for _, t := range fb.Intrinsics {
		if ic := o2Intrinsic(&t); ic != nil && (!ic.IsArray() || o2ArrayIntrinsics) {
			n++
		}
	}

	return n
}

// intrinsics is the O2 pipeline's intrinsics pass.
func (p *o2Prepared) intrinsics(f *mir.Func, in *o2Input) error {
	if in.mode != opt.GuardDeopt {
		return nil
	}

	return p.intrinsicsIn(f, in.intr, in, 0)
}

// intrinsicsIn makes the intrinsic calls of intr (by call instruction) in f.
func (p *o2Prepared) intrinsicsIn(f *mir.Func, intr map[int]*opt.IntrinsicCall, in *o2Input, depth int) error {
	if len(intr) == 0 {
		return nil
	}

	var n int

	err := opt.Intrinsics(f, opt.IntrinsicOptions{
		Call: func(v *mir.Value) *opt.IntrinsicCall {
			idx, ok := f.CallInst[v]
			if !ok || depth == 0 && in.slowPCs[v.PC] {
				return nil
			}

			return intr[idx]
		},
		DeoptLimit: o2DeoptLimit, Rearm: max(int(in.rearm), 1), Sites: &n,
	})

	p.intrinsicSites += n
	if depth == 0 {
		p.topIntrinsics += n
	}

	return err //nolint:wrapcheck // the pipeline names the pass
}

// coversCalls reports whether p does at its call sites what Tier 1.5
// would: the same inlining and intrinsic calls, and nothing Tier 1.5 does
// that O2 cannot.
func (p *o2Prepared) coversCalls() bool {
	fb := p.bfb

	return fb == nil || tier15Only(fb) == "" && p.topInlined >= len(fb.Inlines) && p.topIntrinsics >= len(fb.Intrinsics)
}

// coversInlines reports whether p inlines the calls Tier 1.5 would: when
// O2 takes every function, those Tier 1.5 inlines (t15), else every
// candidate of its feedback.
func (p *o2Prepared) coversInlines() bool {
	fb := p.bfb
	if fb == nil {
		return true
	}

	if p.in != nil && p.in.all {
		for idx := range p.t15 {
			if !p.topInlinedAt[idx] {
				return false
			}
		}

		return true
	}

	for _, arms := range fb.Inlines {
		if len(arms) > 1 && !o2PolyInline {
			return false
		}
	}

	return p.topInlined >= len(fb.Inlines)
}

// Pass names the O2 pipelines share.
const (
	passDCE   = "dce"
	passTypes = "types"
)

// o2CountM4aCallDefer counts a function the deferral policy of M4a would
// have left to Tier 1.5 for its call sites (any inlining, intrinsic,
// direct call or constructor target), for comparison with M4b's
// (o2Stats.M4aCallDefers against the "deferred: tier 1.5 ..." rejects).
func o2CountM4aCallDefer(in *o2Input, fb *baseline.SpecFeedback) {
	if in.all || !o2Speculative(in.fb) || fb == nil {
		return
	}

	if len(fb.Inlines) > 0 || len(fb.Intrinsics) > 0 || len(fb.DirectCalls) > 0 ||
		len(fb.PolyDirectCalls) > 0 || len(fb.Ctors) > 0 {
		o2Counters.mu.Lock()
		o2Counters.M4aCallDefers++
		o2Counters.mu.Unlock()
	}
}

// pairMinMax follows the SSA callee across branches before Speculate
// replaces the lookup by a guarded slot load.
func (in *o2Input) pairMinMax(f *mir.Func) {
	for v, idx := range f.CallInst {
		if v.Op != mir.OpCallMethod || len(v.Args) != 2+3 || v.Args[0].Op != mir.OpGetField {
			continue
		}

		ic := in.fb.Site(v.Args[0].Site).MinMax
		if ic == nil {
			continue
		}

		if in.intr == nil {
			in.intr = map[int]*opt.IntrinsicCall{}
		}

		in.intr[idx] = ic
	}
}
