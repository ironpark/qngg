package aot

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/aot/internal/mir/rc"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// MIR O2 (docs/mir-plan.md M4a): with
//
//	QNGG_AOT_MIR=o2
//
// Tier 1 stays baseline's (O0 by default). The speculation manager compiles the
// functions whose Tier 1 budget runs out with MIR O2 instead of baseline's
// Tier 1.5: the function is built from bytecode, its IC ops are lowered
// into guards and concrete ops from the feedback in b->aot_ic
// (opt.Speculate, fed by o2Feedback), GVN removes the guards and loads a
// dominating one makes redundant, and the RC pass and mir/codegen finish
// it inside the speculation batch's module (baseline.SpecBatchItem.Alt).
// A function MIR does not build, or whose site numbering differs from
// baseline's (both tiers share IC numbering), is compiled by baseline's Tier
// 1.5 as before. The Tier 1 slot stays the fallback (aot_fallback_slot).

// o2Mode is the guard mode O2 compiles with (tests switch it; a
// specManager captures it when it is made).
var o2Mode = opt.GuardDeopt

// Invalidation policy (plan §6.4): the o2DeoptLimit-th deopt of a
// function's O2 code reverts it to Tier 1 and re-arms its speculation
// budget; the next compile gives the instructions that deopted slow-path
// guards. After o2MaxRecompiles invalidations O2 gives the function up:
// it speculates once more, with baseline's Tier 1.5. Sites with o2SlowWays ways or more get slow-path guards from the
// start: a site that saw that many shapes is likely to see another.
const (
	o2DeoptLimit    = 8
	o2MaxRecompiles = 3
	o2SlowWays      = 3
)

// o2EntryState is the O2 state of a specEntry.
type o2EntryState struct {
	live       bool // the installed speculative code is O2's
	ready      bool // the compiled, not yet installed code is O2's
	recompiles int  // invalidations so far
	only       bool // O2 is the only speculative tier for this binding.
	off        bool // Tier 1.5 only (legacy binding or O2 gave up)
	// genCell and readyGen are the generation cells of the live and of
	// the compiled, not yet installed O2 code (baseline.SpecBatchItem.
	// AltGenCell), 0 if none.
	genCell, readyGen uint32
	// fast is the function's fast cell (mir_o2_fastabi.go), 0 if none;
	// readyFast the table slot of the fast-ABI entry of the compiled, not
	// yet installed O2 code, 0 if none. fastUsed: a fast-ABI entry of the
	// function was installed (callers may use the cell).
	fast, readyFast uint32
	fastUsed        bool
	// directTarget: another function's feedback calls this one directly
	// (it gets a fast cell).
	directTarget bool
	// slow holds the pcs of the instructions that deopted, again those
	// that deopted after a recompile had made them slow (only loop
	// versions still guard a slow instruction); counts the runtime's
	// cumulative per-site counts at the last invalidation.
	slow, again map[int32]bool
	counts      map[int32]uint32
	// unstable: an invalidation came from megamorphic sites only, and O2
	// compiled the function again with them slow (o2KeepUnstable).
	unstable bool
	// retriedInstall limits retries after a replacement failed live checks.
	retriedInstall bool
}

// o2GVN configures GVN (tests set the mutation).
var o2GVN opt.GVNOptions

// o2StressGuards adds the deopt stress mode's guards to O2 code (tests;
// the runtime's stress state decides when they fire).
var o2StressGuards bool

// o2Poison, if set, perturbs decoded feedback (tests).
var o2Poison func(*opt.Feedback)

// o2DropDeoptFree is a mutation for tests: the first Free of each deopt
// block is dropped (dropDeoptFree).
var (
	o2DropDeoptFree    bool
	o2DroppedDeoptFree atomic.Int64
)

// dropDeoptFree removes the first Free of every block of f that ends in a
// deopt. The RC pass releases what a guard's deopt block holds but its
// frame state does not take with Frees in the block (the values die on
// the edge), so a TermDeopt's own free list (rc.DeoptExit.Free) stays
// empty; these Frees are what an O2 deopt releases.
func dropDeoptFree(f *mir.Func) {
	for _, b := range f.Blocks {
		if b.Term.Kind != mir.TermDeopt {
			continue
		}

		for _, v := range b.Insts {
			if v.Op == mir.OpFree {
				_ = f.RemoveValue(v)

				o2DroppedDeoptFree.Add(1)

				break
			}
		}
	}
}

// o2Stats counts what MIR O2 compiled, for tests and reports.
type o2Stats struct {
	mu sync.Mutex
	// Funcs counts the functions offered to O2; Compiled those it
	// compiled; Rejects the rest by reason; SiteMismatch the functions
	// whose MIR site numbering differed from baseline's.
	Funcs, Compiled, SiteMismatch int
	// Invalidations counts O2 functions reverted to Tier 1 by their
	// deopts, Recompiles those compiled again, NoSpec the instructions
	// recompiles gave slow-path guards.
	Invalidations, Recompiles, NoSpec int
	// DirectCalls counts the call sites of O2 code calling functions of
	// their batch directly (baseline.BatchCalls).
	DirectCalls int
	// Inlined counts the calls O2 code inlined, InlinedValues the values
	// of their bodies.
	Inlined, InlinedValues int
	// Intrinsics counts the intrinsic calls of O2 code (inlined bodies'
	// included).
	Intrinsics int
	// Ctors counts the new expressions O2 code allocates the objects of
	// (inlined bodies' included); Escape what escape analysis did.
	Ctors  int
	Escape opt.EscapeStats
	// ThrowDeopts counts the throws of inlined bodies made deopts.
	ThrowDeopts int
	// M4aCallDefers counts the functions M4a's policy would have left to
	// Tier 1.5 for its call site speculation (o2CountM4aCallDefer).
	M4aCallDefers int
	// Installed counts O2 code installed; Unverified O2 code dropped
	// because a callee it pinned failed its live check.
	Installed, Unverified int
	// Capped counts functions O2 gave up to Tier 1.5 after
	// o2MaxRecompiles invalidations; Generic those it gave up because
	// their deopts came from megamorphic sites (mir_o2_policy.go).
	Capped, Generic int
	// FastEntries counts the fast-ABI entries of O2 code compiled
	// (mir_o2_fastabi.go).
	FastEntries int

	Rejects map[string]int
	Spec    opt.SpecStats
	GVN     opt.GVNStats
	Loops   opt.LoopStats
	// Build, Passes and Codegen sum the time O2 spent; WasmBytes the
	// code bytes of the functions it compiled.
	Build, Passes, Codegen time.Duration
	WasmBytes              int
	Errors                 []string
}

var o2Counters = &o2Stats{Rejects: map[string]int{}}

func (s *o2Stats) reject(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.Rejects[key]++
}

// o2Prepared is a function O2 has built and optimized, ready for code
// generation in a batch module.
type o2Prepared struct {
	fn *qjsbc.Func
	// inlined are the bytecodes of the callees inlined (at any depth),
	// which the code pins (baseline.BatchCalls.Pin).
	inlined []uint32
	inl     opt.InlineStats
	// topInlined counts the calls of the function itself inlined,
	// topIntrinsics its intrinsic calls; intrinsicSites counts those of
	// the inlined bodies too.
	topInlined, topIntrinsics, intrinsicSites int
	// topInlinedAt are the call instructions of the function's own calls
	// inlined.
	topInlinedAt map[int]bool
	// ctorSites counts the new expressions allocated (inlined bodies'
	// included), topCtors the function's own; esc what escape analysis
	// did.
	ctorSites, topCtors int
	esc                 opt.EscapeStats
	// throwDeopts counts the throws of inlined bodies made deopts.
	throwDeopts int
	// body counts the generic ops of bodies to inline made guarded.
	body opt.BodyStats
	in   *o2Input
	bfb  *baseline.SpecFeedback // Tier 1.5's feedback: call targets
	// t15 are the calls Tier 1.5 inlines with bfb (baseline.InlinedCalls).
	t15   map[int]baseline.InlinedCall
	f     *mir.Func
	res   *rc.Result
	spec  opt.SpecStats
	gvn   opt.GVNStats
	loops opt.LoopStats
	build time.Duration
	pass  time.Duration
	// shapeReuse counts the shape loads GVN removed (a dominating guard
	// covered them).
	shapeReuse int
	// direct caches the direct call helpers of the module being compiled.
	direct o2DirectCalls
}

// funcStats maps p's statistics onto Tier 1.5's: speculated property
// sites are its constant-shape sites, guards GVN removed its reused shape
// checks, tag-checked numeric gets its unboxed fields, inlined calls its
// inlined sites.
func (p *o2Prepared) funcStats() specFuncStats {
	return specFuncStats{
		constShape: p.spec.Gets + p.spec.Puts, shapeReuse: p.shapeReuse, unboxed: p.spec.Unboxed,
		inlined: p.inl.Sites,
	}
}

// o2MinRemoved is the number of loads and guards GVN must remove for a
// function to be worth an O2 compile on that alone; o2PrunedAlone makes
// a pruned call enough (M4a's gate was 1 and true; measurements).
var (
	o2MinRemoved  = 2
	o2PrunedAlone = false
)

// o2Profitable reports whether p gains enough over Tier 1 code to be
// worth a compile, by Tier 1.5's measure (isFeedbackProfitable): two
// shape guards or slot loads GVN removed, two constant global reads, or
// two numeric gets whose uses know their type, or a versioned loop. A
// speculated get or put alone is about as fast as Tier 1's inline cache,
// and a pruned call (an unexecuted call site turned into a deopt) gains
// nothing on the paths that run. Nearly all the functions O2 takes are
// ones Tier 1.5 would not install (TestMIRO2CostBreakdown), so each
// costs its whole Cranelift compile: on Web Tooling the functions
// admitted for one removed value or for pruned calls alone were about a
// third of O2's bytes.
func (p *o2Prepared) o2Profitable(in *o2Input) bool {
	if p.o2Declined(in) {
		return false
	}

	// As Tier 1.5's isBatchItemProfitable, when O2 does at the call
	// sites what Tier 1.5 would. Not by policy: a function taken for its
	// calls alone was 2-7% slower than Tier 1.5's (chai, babylon).
	if in.all && p.coversCalls() && (p.o2DirectCalls(in) || p.inl.Sites > 0 || p.topIntrinsics > 0) &&
		p.o2CallsWorth(in.policy) {
		return true
	}

	if in.all {
		// A missed inline does not erase the benefit of the other sites.
		if !p.coversInlines() {
			inlineMiss(p.fn.Line, -1, -1, "incomplete coverage")

			if !in.calls.allInlines {
				o2Counters.reject("all: tier 1.5 inlines more")

				return false
			}
		}

		if in.admit {
			return p.o2Admit(in)
		}

		return p.spec.Sites() > 0
	}

	// Where Tier 1.5 compiles constructor calls, only when O2 allocates
	// them all and scalar-replaces some (M4d): its allocations call the
	// runtime, where Tier 1.5 fills the object inline.
	if p.bfb != nil && len(p.bfb.Ctors) > 0 && (p.esc.Virtual == 0 || !p.coversCtors(p.bfb)) {
		o2Counters.reject("tier 1.5 constructors")

		return false
	}

	st := &p.spec

	// Not for its versioned loops: Tier 1.5 versions them as well, and as
	// fast (Crypto's am3 taken for its loop ran 1.06-1.15x Tier 1.5).
	return max(p.shapeReuse, p.gvn.Values) >= o2MinRemoved || st.GConsts >= minGlobalConstSites || st.Unboxed >= 2 ||
		p.esc.Virtual > 0 ||
		o2PrunedAlone && st.Pruned > 0
}

// mirO2Prepare builds fn in MIR and runs the O2 passes with feedback fb,
// or returns nil when MIR does not take the function. sm is baseline's
// site map of fn, which the MIR sites must match.
func mirO2Prepare(fn *qjsbc.Func, in *o2Input, fb *baseline.SpecFeedback, abi *rtabi.ABI) *o2Prepared {
	s := o2Counters

	s.mu.Lock()
	s.Funcs++
	s.mu.Unlock()

	t0 := time.Now()

	// Mapped arguments alias the frame's arguments, which a resumed
	// interpreter frame could not (build.Options.MappedArguments): only
	// code without deopt exits takes them.
	f, rej := build.Build(fn, build.Options{MappedArguments: in.mode != opt.GuardDeopt})
	if rej != nil {
		s.reject("build: " + rej.Key())

		return nil
	}

	if !sitesMatch(f, in.siteMap) {
		s.mu.Lock()
		s.SiteMismatch++
		s.mu.Unlock()
		s.reject("site numbering")

		return nil
	}

	t1 := time.Now()
	p := &o2Prepared{fn: fn, in: in, f: f, build: t1.Sub(t0), bfb: fb, t15: t15Inlines(fn, in, fb, abi)}

	res, err := o2Passes(p, in)
	if err != nil {
		s.reject("passes")
		s.mu.Lock()
		s.Errors = append(s.Errors, fmt.Sprintf("%s: %v", f.Name, err))
		s.mu.Unlock()

		return nil
	}

	p.res = res
	p.pass = time.Since(t1)

	return p
}

// sitesMatch reports whether every IC site of baseline's site map is a
// site of f with the same kind and instruction (the hidden coupling of plan §10 M4: the
// feedback is recorded by baseline's Tier 1 code).
func sitesMatch(f *mir.Func, sm *baseline.FuncSiteMap) bool {
	if sm == nil || sm.ICCount != f.ICCount {
		return false
	}

	type key struct {
		kind mir.SiteKind
		inst int
	}

	sites := make(map[int]key, len(f.Sites))
	for _, s := range f.Sites {
		sites[s.Index] = key{s.Kind, s.InstIdx}
	}

	for _, s := range sm.Sites {
		if k, ok := sites[s.ICIndex]; !ok || k != (key{s.Kind, s.InstIdx}) {
			return false
		}
	}

	return true
}

// o2Passes runs the O2 pipeline: DCE and types, speculation, GVN and
// DCE, types again, then the RC pass.
func o2Passes(p *o2Prepared, in *o2Input) (*rc.Result, error) {
	f, fn := p.f, p.fn

	types := mir.Pass{Name: passTypes, Run: func(f *mir.Func) error {
		opt.InferTypes(f, fn)

		return nil
	}}

	// Tail calls O2 makes intrinsic become calls, and ones it inlines
	// when no closure captures the function's variables: a deopt in the
	// body then returns the body's result as the function's (see
	// qjs_deopt_resume_inlined), with no variable references to close.
	captured := hasVarRefs(fn)
	passes := []mir.Pass{{Name: "untail", Run: func(f *mir.Func) error {
		opt.Untail(f, func(idx int) bool {
			return in.intr[idx] != nil && in.callees[idx] == nil || in.callees[idx] != nil && !captured ||
				in.callees[idx] == nil && p.directTarget(idx)
		})

		return nil
	}}}

	if in.mode != opt.GuardDeopt {
		// Without deopt exits no state is resumed at.
		passes = append(passes, opt.DropStateValuesPass)
	}

	passes = append(passes,
		mir.Pass{Name: passDCE, Run: opt.DCE},
		types,
		mir.Pass{Name: "speculate", Run: func(f *mir.Func) error {
			in.pairMinMax(f)

			return opt.Speculate(f, in.fb, opt.SpecOptions{
				Mode: in.mode, SlowPCs: in.slowPCs, SlowWays: o2SlowWays, Prune: !in.noPrune, Stats: &p.spec,
				NumberHints:      in.numberHints(),
				SlowArrayFields:  in.admit,
				SlowLengthFields: in.admit && in.policy.noRecSize > 0 && len(fn.Insts) >= in.policy.noRecSize,
				DeoptLimit:       o2DeoptLimit, Rearm: max(in.rearm, 1),
			})
		}},
		mir.Pass{Name: "ctors", Run: func(f *mir.Func) error { return p.ctorTemplates(f, in.fb, in, 0) }},
		mir.Pass{Name: "inline", Run: func(f *mir.Func) error { return p.inline(f, in) }},
		mir.Pass{Name: "intrinsics", Run: func(f *mir.Func) error { return p.intrinsics(f, in) }},
		mir.Pass{Name: "gvn", Run: func(f *mir.Func) error {
			o := o2GVN
			o.Stats = &p.gvn
			before := countOp(f, mir.OpShapeOf)
			err := opt.GVN(f, o)
			p.shapeReuse = before - countOp(f, mir.OpShapeOf)

			return err //nolint:wrapcheck // the pipeline names the pass
		}},
		types,
	)

	if o2Mode == opt.GuardDeopt && o2LoopVersioning {
		passes = append(passes,
			mir.Pass{Name: "loops", Run: func(f *mir.Func) error {
				o := o2Loops
				o.SlowPCs, o.AgainPCs, o.Stats = in.slowPCs, in.againPCs, &p.loops
				o.DeoptLimit, o.Rearm = o2DeoptLimit, max(in.rearm, 1)

				return opt.Loops(f, o)
			}},
			mir.Pass{Name: "gvn", Run: func(f *mir.Func) error {
				o := o2GVN
				o.Stats = &p.gvn

				return opt.GVN(f, o)
			}},
			types,
		)
	}

	passes = append(passes,
		mir.Pass{Name: "escape", Run: func(f *mir.Func) error { return p.escape(f, in) }},
		mir.Pass{Name: passDCE, Run: opt.DCE},
		types,
	)

	if o2StressGuards {
		// Deopt stress (tests): a stress guard at every state O2 code
		// can resume at.
		passes = append(passes, mir.DeoptStressPass(mir.DeoptStressOptions{Terminators: true, Inlined: true}))
	}

	if err := mir.NewPipeline(passes...).Run(f); err != nil {
		return nil, err //nolint:wrapcheck // names the pass
	}

	res, err := rc.Insert(f)
	if err != nil {
		return nil, fmt.Errorf("rc: %w", err)
	}

	if mirVerifyOwnership {
		if err := rc.VerifyOwnership(f, res); err != nil {
			return nil, fmt.Errorf("rc verify: %w", err)
		}
	}

	if o2DropDeoptFree {
		dropDeoptFree(f)
	}

	return res, nil
}

// alt returns the baseline.SpecBatchItem.Alt hook generating p's code.
func (p *o2Prepared) alt(
	abi *rtabi.ABI, bo baseline.Options,
) func(*wasmmod.Module, string, *baseline.BatchCalls) (wasmmod.Func, bool) {
	cgOpt := codegen.Options{
		DisableInterrupts:   bo.DisableInterrupts,
		DisableStackCheck:   bo.DisableStackCheck,
		EnableICFastPath:    bo.EnableICFastPath,
		EnableArrayFastPath: bo.EnableArrayFastPath,
	}

	return func(m *wasmmod.Module, exportName string, calls *baseline.BatchCalls) (wasmmod.Func, bool) {
		t0 := time.Now()

		if !p.pinInlined(calls) {
			o2Counters.reject("codegen: too many pinned callees")

			return wasmmod.Func{}, false
		}

		calls.NoteSpecialized(p.inl.Sites, p.intrinsicSites)

		wf, err := codegen.Compile(codegen.Input{
			Module: m, ABI: abi, Fn: p.fn, F: p.f, Unwind: p.res, Options: cgOpt, Name: exportName,
			DirectCall: p.directCall(calls),
		})

		s := o2Counters
		s.mu.Lock()
		defer s.mu.Unlock()

		s.Codegen += time.Since(t0)

		if err != nil {
			switch {
			case errors.Is(err, codegen.ErrTooLarge):
				s.Rejects["codegen: too-large"]++
			case errors.Is(err, codegen.ErrUnsupported):
				s.Rejects["codegen: unsupported"]++
			default:
				s.Rejects["codegen: error"]++
				s.Errors = append(s.Errors, fmt.Sprintf("%s: %v", p.f.Name, err))
			}

			return wasmmod.Func{}, false
		}

		s.Compiled++
		s.DirectCalls += calls.Sites()
		s.Inlined += p.inl.Sites
		s.InlinedValues += p.inl.Values
		s.Intrinsics += p.intrinsicSites
		s.Ctors += p.ctorSites
		s.ThrowDeopts += p.throwDeopts
		s.Escape.Add(p.esc)
		o2VirtualObjects.Add(int64(p.esc.Virtual))
		o2DeadAllocs.Add(int64(p.esc.Dead))
		s.Build += p.build
		s.Passes += p.pass
		s.Spec.Add(p.spec)
		s.GVN.Add(p.gvn)
		s.Loops.Add(p.loops)
		s.WasmBytes += wf.Body.Len()

		if mirTrace != nil {
			mirTrace(exportName, p.f)
		}

		if o2CompiledHook != nil {
			o2CompiledHook(p.fn.Line, p.f)
		}

		return wf, true
	}
}

// o2Input is what MIR O2 compiles a function from, read on the JS thread.
type o2Input struct {
	fb       *opt.Feedback
	siteMap  *baseline.FuncSiteMap
	slowPCs  map[int32]bool    // bytecode positions whose guards take the slow path
	againPCs map[int32]bool    // slow positions that deopted again
	noPrune  bool              // a recompile: no call pruning
	rearm    uint32            // the speculation budget invalidation re-arms
	genCell  uint32            // the generation cell of the code compiled from this input, 0 if none
	fastCell uint32            // the function's fast cell, 0 if none
	fastUsed bool              // modules may call the function through its fast cell
	callees  map[int]*o2Callee // the callees to inline, by call instruction (mir_o2_inline.go)
	external map[uint32]baseline.FastTarget
	// calleeMisses are Tier 1.5's inline targets not in callees, by call
	// instruction: why (measurements).
	calleeMisses map[int]string
	intr         map[int]*opt.IntrinsicCall // the intrinsic calls, by call instruction
	mode         opt.GuardMode              // the guard mode (o2Mode when the manager was made)
	all          bool                       // O2 takes every function it can (o2DeferToTier15 was off)
	calls        o2CallPolicy               // the deferrals for calls (mir_o2_fastabi.go)
	// admit: O2 everywhere takes the function only for its benefit
	// (mir_o2_policy.go); declined: it did not, and the function stays in
	// Tier 1; forceAdmit: its batch calls it directly, take it anyway.
	admit, declined, forceAdmit bool
	policy                      o2Policy
	// prepared: o2Prepare ran, with result prep; held is the function
	// admission declined (o2Prepare returns it if forceAdmit is set).
	prepared   bool
	prep, held *o2Prepared
	// members are the bytecodes of the functions of the batch O2 first
	// prepared the function in (o2MemberDirect).
	members map[uint32]bool
}

// numberHints enables widening numeric field guards in O2 everywhere.
// In inlinees this applies only to fields feeding arithmetic.
func (in *o2Input) numberHints() bool {
	return in.admit && in.policy.numberHints
}

// o2Input decodes the O2 input of the function at bcPtr, or returns nil
// when O2 is off or the function has no inline caches.
func (rc *specReadCtx) o2Input(bcPtr uint32, entry *specEntry, tfb *baseline.SpecFeedback) *o2Input {
	if !rc.m.o2 || entry == nil || entry.o2.off {
		return nil
	}

	fb := rc.o2Feedback(bcPtr, entry)
	if fb == nil {
		return nil
	}

	if o2Poison != nil {
		o2Poison(fb)
	}

	fb.Ctors = rc.o2Ctors(tfb)

	callees, misses := rc.o2Callees(tfb, 0)

	return &o2Input{
		fb: fb, siteMap: entry.siteMap, slowPCs: entry.o2.slow, againPCs: entry.o2.again,
		noPrune: entry.o2.recompiles > 0 && !rc.m.knobs.o2Policy.prune,
		rearm:   rc.m.knobs.o2Policy.o2Rearm(rc.m.threshold, entry.o2.recompiles),
		admit:   rc.m.knobs.o2All && rc.m.knobs.o2Policy.admit, policy: rc.m.knobs.o2Policy,
		mode: rc.m.knobs.o2Mode, all: rc.m.knobs.o2All, genCell: rc.genCell(bcPtr), fastCell: rc.fastCell(bcPtr, entry),
		external: rc.external, fastUsed: entry.o2.fastUsed, calls: rc.m.knobs.o2Calls,
		callees: callees, calleeMisses: misses,
		intr: o2Intrinsics(tfb, &rc.m.abi),
	}
}

// o2DeferToTier15 makes O2 leave to Tier 1.5 the functions where Tier
// 1.5 has what O2 lacks (o2Defer) and the functions where O2 gains too
// little (o2Profitable); off, O2 takes every function it can speculate on
// and Tier 1.5 is not used (strict O2, the default since M4o).
var o2DeferToTier15 = o2DeferDefault(os.Getenv("QNGG_MIR_O2_ALL"), os.Getenv("QNGG_AOT_MIR"))

// o2DeferDefault resolves o2DeferToTier15 from QNGG_MIR_O2_ALL and
// QNGG_AOT_MIR: "1" selects strict O2 and "0" the policy mode with Tier
// 1.5 fallback; unset, the default compilers (QNGG_AOT_MIR unset) use
// strict O2 and an explicit QNGG_AOT_MIR mode keeps the policy mode.
func o2DeferDefault(all, mode string) bool {
	switch all {
	case "1":
		return false
	case "0":
		return true
	}

	return mode != ""
}

// o2Defer returns why baseline should compile fn instead of O2, or "":
// Tier 1.5 inlines or uses intrinsics at its sites (O2 calls the functions
// of its batch directly as Tier 1.5 does, see baseline.BatchCalls), or baseline versions a loop of it and O2's
// loop versioning is off (such a loop runs several times slower without
// it; with it on, o2Prepare defers the functions where O2 left a loop
// unversioned).
func o2Defer(fn *qjsbc.Func, in *o2Input, fb *baseline.SpecFeedback, abi *rtabi.ABI, bo baseline.Options) string {
	if in.all {
		return ""
	}

	if why := tier15Only(fb); why != "" {
		return why
	}

	if why := in.calls.left(fb); why != "" {
		return why
	}

	if !o2LoopVersioning && baseline.HasVersionedLoops(fn, abi, bo) {
		return "versioned loop"
	}

	return ""
}

// o2AllOverInlines allows partial inline coverage in O2 everywhere.
// QNGG_MIR_O2_ALL_INLINES=0 leaves those functions in Tier 1.
var o2AllOverInlines = os.Getenv("QNGG_MIR_O2_ALL_INLINES") != "0"

// o2LoopVersioning turns on O2's loop versioning (M4c; tests and
// measurements switch it off with QNGG_MIR_O2_LOOPS=0).
var o2LoopVersioning = os.Getenv("QNGG_MIR_O2_LOOPS") != "0"

// o2Loops configures opt.Loops (tests set the mutations).
var o2Loops opt.LoopOptions

// loopsCovered reports whether O2 versioned every loop of p it could
// have: a function where baseline versions a loop and O2 rejected one
// (for a reason other than having nothing to gain) stays with Tier 1.5,
// whose loop version would run several times faster than the plain loop.
func (p *o2Prepared) loopsCovered() bool {
	rejected := 0

	for why, n := range p.loops.Rejects {
		if why != "no gain" {
			rejected += n
		}
	}

	return rejected == 0
}

// withO2Feedback returns Tier 1.5's feedback fb, or empty feedback when it
// has nothing (nil) but O2 has something to speculate on.
func withO2Feedback(fb *baseline.SpecFeedback, in *o2Input) *baseline.SpecFeedback {
	if fb == nil && in != nil && o2Speculative(in.fb) {
		return &baseline.SpecFeedback{}
	}

	return fb
}

// o2PrepareFresh prepares fn for O2, or returns nil when MIR does not
// take it or it has nothing to speculate on. o2Prepare caches it.
func (m *specManager) o2PrepareFresh(
	fn *qjsbc.Func, in *o2Input, fb *baseline.SpecFeedback, bo baseline.Options,
) *o2Prepared {
	if in == nil || fn == nil ||
		!o2Speculative(in.fb) && !hasDirectTargets(fb) && len(in.callees) == 0 && len(in.intr) == 0 {
		return nil
	}

	o2CountM4aCallDefer(in, fb)

	if why := o2Defer(fn, in, fb, &m.abi, bo); why != "" {
		o2Counters.reject("deferred: " + why)

		return nil
	}

	p := mirO2Prepare(fn, in, fb, &m.abi)
	if p == nil {
		return nil
	}

	// Tier 1.5 would inline calls O2 did not (rejected bodies), or make
	// intrinsic calls O2 did not.
	if !in.all && !p.coversCalls() {
		o2Counters.reject("deferred: tier 1.5 does more at calls")

		return nil
	}

	if !in.all && !p.loopsCovered() && baseline.HasVersionedLoops(fn, &m.abi, bo) {
		o2Counters.reject("deferred: versioned loop")

		return nil
	}

	if !p.o2Profitable(in) {
		return nil
	}

	return p
}

// attachO2 sets the O2 hook of the batch items of group's jobs (the first
// len(group) items, see buildBatchItems) and returns what O2 prepared, by
// item.
func (m *specManager) attachO2(items []baseline.SpecBatchItem, group []specJob) []*o2Prepared {
	var preps []*o2Prepared

	targets := directCallTargets(group)

	for i, job := range group {
		if m.knobs.o2Lines != nil && (job.fn == nil || !m.knobs.o2Lines[job.fn.Line]) {
			continue
		}

		if !m.knobs.o2All && o2LoopVersioning && targets[job.bcPtr] && job.o2 != nil && job.o2.calls.directLoop &&
			baseline.HasVersionedLoops(job.fn, &m.abi, job.opt) {
			// A function with a loop baseline versions, which O2 now
			// takes when it versions the loops too (M4c), stays with
			// Tier 1.5 when its batch calls it directly. This came
			// from the missing fast-ABI entry of O2 code (Crypto's am3
			// in O2 behind its Tier 1.5 callers ran 1.33x Tier 1.5),
			// but with the entry (M4e) the policy taking such functions
			// still ran Crypto 1.07-1.13x: the loop bodies are the
			// rest (am3's ran 1.25x Tier 1.5's in O2 everywhere). With
			// am3's loop at parity (mir-v9) taking them still ran
			// Crypto 1.06-1.14x against 0.98-1.00x deferring them.
			o2Counters.reject("deferred: direct call target with a versioned loop")

			continue
		}

		if job.o2 != nil && job.o2.members == nil {
			job.o2.members = groupBCs(group)
		}

		if p := m.o2Prepare(job.fn, job.o2, job.fb, job.opt); p != nil {
			if preps == nil {
				preps = make([]*o2Prepared, len(items))
			}

			preps[i] = p
			items[i].AltOnly = job.entry.o2.only
			items[i].Alt = p.alt(&m.abi, job.opt)
			items[i].AltGenCell = p.in.genCell

			if m.knobs.o2Fast {
				items[i].AltFast = p.altFast(&m.abi, job.opt)
				if targets[job.bcPtr] || p.in.fastUsed {
					items[i].AltFastCell = p.in.fastCell
				}
			}
		}
	}

	return preps
}

// directCallTargets returns the bytecode of the functions group's jobs
// call directly.
func directCallTargets(group []specJob) map[uint32]bool {
	targets := map[uint32]bool{}

	for _, job := range group {
		if job.fb == nil {
			continue
		}

		for _, dt := range job.fb.DirectCalls {
			targets[dt.CalleeBC] = true
		}

		for _, arms := range job.fb.PolyDirectCalls {
			for _, dt := range arms {
				targets[dt.CalleeBC] = true
			}
		}
	}

	return targets
}

// itemStats returns the statistics of batch output item it.
func itemStats(it baseline.SpecBatchFuncOutput, preps []*o2Prepared) specFuncStats {
	if it.Alt && it.ItemIndex < len(preps) && preps[it.ItemIndex] != nil {
		return preps[it.ItemIndex].funcStats()
	}

	return specStatsOf(it)
}

// itemGlobalConsts returns the global variable reads batch output item it
// compiled as constants.
func itemGlobalConsts(it baseline.SpecBatchFuncOutput, preps []*o2Prepared) int {
	if it.Alt && it.ItemIndex < len(preps) && preps[it.ItemIndex] != nil {
		return preps[it.ItemIndex].spec.GConsts
	}

	return it.GlobalConstSites
}

func countOp(f *mir.Func, op mir.Op) int {
	n := 0

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.Op == op {
				n++
			}
		}
	}

	return n
}

// report writes what O2 compiled to w and returns whether it met errors.
func (s *o2Stats) report(w io.Writer) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	fmt.Fprintf(w, "MIR O2: %d/%d functions (%d site mismatches), %d wasm bytes; build %v, passes %v, codegen %v\n",
		s.Compiled, s.Funcs, s.SiteMismatch, s.WasmBytes, s.Build, s.Passes, s.Codegen)
	fmt.Fprintf(w, "  speculation %+v, gvn %+v\n", s.Spec, s.GVN)
	ls := &s.Loops
	fmt.Fprintf(w, "  loops %d, versioned %d (int32 %d, in-loop guards %d, hoisted %d, elements %d, ranges %d, "+
		"pre-extends %d)\n", ls.Loops, ls.Versioned, ls.Int32, ls.Guards, ls.Hoisted, ls.Elems, ls.Ranges, ls.PreExtends)

	for _, k := range slices.Sorted(maps.Keys(s.Loops.Rejects)) {
		fmt.Fprintf(w, "  loop reject %-35s %d\n", k, s.Loops.Rejects[k])
	}

	fmt.Fprintf(w, "  allocations %d, escape %+v, throw deopts %d\n", s.Ctors, s.Escape, s.ThrowDeopts)
	fmt.Fprintf(w, "  invalidations %d, recompiles %d, given up %d (megamorphic %d), instructions with slow guards %d\n",
		s.Invalidations, s.Recompiles, s.Capped, s.Generic, s.NoSpec)
	fmt.Fprintf(w, "  fast-ABI entries %d\n", s.FastEntries)

	for _, k := range slices.Sorted(maps.Keys(s.Rejects)) {
		fmt.Fprintf(w, "  reject %-40s %d\n", k, s.Rejects[k])
	}

	for i, e := range s.Errors {
		if i == 10 {
			break
		}

		fmt.Fprintf(w, "  error: %s\n", e)
	}

	return len(s.Errors) > 0
}

// o2Invalidated handles a function whose O2 code reverted it to Tier 1:
// unless it was recompiled o2MaxRecompiles times already, the instructions
// that deopted (by the runtime's per-site counts) get slow-path guards and
// the function may speculate again; after that, it may speculate once
// more with Tier 1.5 in mixed mode only.
func (m *specManager) o2Invalidated(bcPtr uint32, entry *specEntry) {
	entry.o2.live = false
	m.retireGenCell(entry)

	s := o2Counters
	s.mu.Lock()
	s.Invalidations++
	s.mu.Unlock()

	if entry.o2.recompiles >= m.knobs.o2Policy.maxRecompiles(entry, m.knobs.o2All) {
		s.mu.Lock()
		s.Capped++
		s.mu.Unlock()

		m.o2GiveUp(entry)

		return
	}

	if m.deoptState == 0 {
		return
	}

	counts, err := deoptSiteCounts(m.host, m.deoptState)
	if err != nil {
		return
	}

	slow := maps.Clone(entry.o2.slow)
	if slow == nil {
		slow = map[int32]bool{}
	}

	again, seen := maps.Clone(entry.o2.again), map[int32]uint32{}

	var deopted []int32

	for _, c := range counts {
		if c.Bytecode != bcPtr || c.Count == 0 {
			continue
		}

		pc := int32(c.PC)
		seen[pc] = c.Count

		if c.Count > entry.o2.counts[pc] {
			deopted = append(deopted, pc)
		}

		if slow[pc] && c.Count > entry.o2.counts[pc] {
			if again == nil {
				again = map[int32]bool{}
			}

			again[pc] = true
		}

		slow[pc] = true
	}

	if m.knobs.o2Policy.generic && m.o2Unstable(bcPtr, entry, deopted) && !m.o2KeepUnstable(entry) {
		s.mu.Lock()
		s.Generic++
		s.mu.Unlock()

		m.o2GiveUp(entry)

		return
	}

	s.mu.Lock()
	s.Recompiles++
	s.NoSpec += len(slow) - len(entry.o2.slow)
	s.mu.Unlock()

	entry.o2.slow, entry.o2.again, entry.o2.counts = slow, again, seen
	entry.o2.recompiles++
	entry.state = specIdle
}

// specCompiles counts the speculative modules compiled (Tier 1.5 and O2
// alike), for measurements.
var specCompiles specCompileStats

type specCompileStats struct {
	mu sync.Mutex
	// Modules counts the modules, Funcs their exported functions, of
	// which AltFuncs O2's; WasmBytes their size; Cranelift the time
	// Wasmtime took to compile them; Rejected the modules Wasmtime
	// rejected (their whole batch is declined: a bug).
	Modules, Funcs, AltFuncs, WasmBytes, Rejected int
	Cranelift                                     time.Duration
}

func (s *specCompileStats) add(out *baseline.SpecBatchOutput, d time.Duration, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err != nil {
		s.Rejected++
	}

	s.Modules++
	s.Funcs += len(out.Items)
	s.WasmBytes += len(out.Wasm)
	s.Cranelift += d

	for _, it := range out.Items {
		if it.Alt {
			s.AltFuncs++
		}
	}
}

func (s *specCompileStats) snapshot() specCompileStats {
	s.mu.Lock()
	defer s.mu.Unlock()

	return specCompileStats{
		Modules: s.Modules, Funcs: s.Funcs, AltFuncs: s.AltFuncs, WasmBytes: s.WasmBytes, Cranelift: s.Cranelift,
		Rejected: s.Rejected,
	}
}

// hasVarRefs reports whether frames of fn may have variable references:
// closures capture its variables, or it builds a mapped arguments object
// (whose elements are references to its arguments).
func hasVarRefs(fn *qjsbc.Func) bool {
	if fn.VarRefCount > 0 {
		return true
	}

	for i := range fn.Insts {
		if in := &fn.Insts[i]; in.Op == qjsbc.OpSpecialObject && in.A == rtabi.SpecialObjectMappedArguments {
			return true
		}
	}

	return false
}
