package aot

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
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
// Tier 1 stays baseline's, and the speculation manager compiles the
// functions whose Tier 1 budget runs out with MIR O2 instead of baseline's
// Tier 1.5: the function is built from bytecode, its IC ops are lowered
// into guards and concrete ops from the feedback in b->aot_ic
// (opt.Speculate, fed by o2Feedback), GVN removes the guards and loads a
// dominating one makes redundant, and the RC pass and mir/codegen finish
// it inside the speculation batch's module (baseline.SpecBatchItem.Alt).
// A function MIR does not build, or whose site numbering differs from
// baseline's (the feedback is baseline's), is compiled by baseline's Tier
// 1.5 as before. The Tier 1 slot stays the fallback (aot_fallback_slot).

// o2Mode is the guard mode O2 compiles with: guards fall back to the
// generic op (opt.GuardSlow) until MIR code can take deopt exits.
var o2Mode = opt.GuardSlow

// o2GVN configures GVN (tests set the mutation).
var o2GVN opt.GVNOptions

// o2Poison, if set, perturbs decoded feedback (tests).
var o2Poison func(*opt.Feedback)

// o2Stats counts what MIR O2 compiled, for tests and reports.
type o2Stats struct {
	mu sync.Mutex
	// Funcs counts the functions offered to O2; Compiled those it
	// compiled; Rejects the rest by reason; SiteMismatch the functions
	// whose MIR site numbering differed from baseline's.
	Funcs, Compiled, SiteMismatch int
	Rejects                       map[string]int
	Spec                          opt.SpecStats
	GVN                           opt.GVNStats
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
	fn    *qjsbc.Func
	f     *mir.Func
	res   *rc.Result
	spec  opt.SpecStats
	gvn   opt.GVNStats
	build time.Duration
	pass  time.Duration
	// shapeReuse counts the shape loads GVN removed (a dominating guard
	// covered them).
	shapeReuse int
}

// funcStats maps p's statistics onto Tier 1.5's: speculated property
// sites are its constant-shape sites, guards GVN removed its reused shape
// checks. O2 inlines nothing yet (M4b).
func (p *o2Prepared) funcStats() specFuncStats {
	return specFuncStats{constShape: p.spec.Gets + p.spec.Puts, shapeReuse: p.shapeReuse}
}

// o2Profitable reports whether p speculated enough to replace Tier 1
// code.
func (p *o2Prepared) o2Profitable() bool { return p.spec.Sites() > 0 }

// mirO2Prepare builds fn in MIR and runs the O2 passes with feedback fb,
// or returns nil when MIR does not take the function. sm is baseline's
// site map of fn, which the MIR sites must match.
func mirO2Prepare(fn *qjsbc.Func, fb *opt.Feedback, sm *baseline.FuncSiteMap, noSpec map[int32]bool) *o2Prepared {
	s := o2Counters

	s.mu.Lock()
	s.Funcs++
	s.mu.Unlock()

	t0 := time.Now()

	// Mapped arguments alias the frame's arguments, which a resumed
	// interpreter frame could not (build.Options.MappedArguments): only
	// code without deopt exits takes them.
	f, rej := build.Build(fn, build.Options{MappedArguments: o2Mode != opt.GuardDeopt})
	if rej != nil {
		s.reject("build: " + rej.Key())

		return nil
	}

	if !sitesMatch(f, sm) {
		s.mu.Lock()
		s.SiteMismatch++
		s.mu.Unlock()
		s.reject("site numbering")

		return nil
	}

	t1 := time.Now()
	p := &o2Prepared{fn: fn, f: f, build: t1.Sub(t0)}

	res, err := o2Passes(p, fb, noSpec)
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
func o2Passes(p *o2Prepared, fb *opt.Feedback, noSpec map[int32]bool) (*rc.Result, error) {
	f, fn := p.f, p.fn

	types := mir.Pass{Name: "types", Run: func(f *mir.Func) error {
		opt.InferTypes(f, fn)

		return nil
	}}

	var passes []mir.Pass

	if o2Mode != opt.GuardDeopt {
		// Without deopt exits no state is resumed at.
		passes = append(passes, opt.DropStateValuesPass)
	}

	passes = append(passes,
		mir.Pass{Name: "dce", Run: opt.DCE},
		types,
		mir.Pass{Name: "speculate", Run: func(f *mir.Func) error {
			return opt.Speculate(f, fb, opt.SpecOptions{
				Mode: o2Mode, NoSpec: noSpec, Prune: o2Mode == opt.GuardDeopt, Stats: &p.spec,
			})
		}},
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

	return res, nil
}

// alt returns the baseline.SpecBatchItem.Alt hook generating p's code.
func (p *o2Prepared) alt(abi *rtabi.ABI, bo baseline.Options) func(*wasmmod.Module, string) (wasmmod.Func, bool) {
	cgOpt := codegen.Options{
		DisableInterrupts:   bo.DisableInterrupts,
		DisableStackCheck:   bo.DisableStackCheck,
		EnableICFastPath:    bo.EnableICFastPath,
		EnableArrayFastPath: bo.EnableArrayFastPath,
	}

	return func(m *wasmmod.Module, exportName string) (wasmmod.Func, bool) {
		t0 := time.Now()

		wf, err := codegen.Compile(codegen.Input{
			Module: m, ABI: abi, Fn: p.fn, F: p.f, Unwind: p.res, Options: cgOpt, Name: exportName,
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
		s.Build += p.build
		s.Passes += p.pass
		s.Spec.Add(p.spec)
		s.GVN.Add(p.gvn)
		s.WasmBytes += wf.Body.Len()

		if mirTrace != nil {
			mirTrace(exportName, p.f)
		}

		return wf, true
	}
}

// o2Input is what MIR O2 compiles a function from, read on the JS thread.
type o2Input struct {
	fb      *opt.Feedback
	siteMap *baseline.FuncSiteMap
	noSpec  map[int32]bool // bytecode positions not to speculate on
}

// o2Input decodes the O2 input of the function at bcPtr, or returns nil
// when O2 is off or the function has no inline caches.
func (rc *specReadCtx) o2Input(bcPtr uint32, entry *specEntry) *o2Input {
	if !mirO2Enabled() || entry == nil {
		return nil
	}

	fb := rc.o2Feedback(bcPtr, entry)
	if fb == nil {
		return nil
	}

	if o2Poison != nil {
		o2Poison(fb)
	}

	return &o2Input{fb: fb, siteMap: entry.siteMap}
}

// withO2Feedback returns Tier 1.5's feedback fb, or empty feedback when it
// has nothing (nil) but O2 has something to speculate on.
func withO2Feedback(fb *baseline.SpecFeedback, in *o2Input) *baseline.SpecFeedback {
	if fb == nil && in != nil && o2Speculative(in.fb) {
		return &baseline.SpecFeedback{}
	}

	return fb
}

// o2Prepare prepares fn for O2, or returns nil when MIR does not take it
// or it has nothing to speculate on (baseline's Tier 1.5 then compiles
// it).
func o2Prepare(fn *qjsbc.Func, in *o2Input) *o2Prepared {
	if in == nil || fn == nil || !o2Speculative(in.fb) {
		return nil
	}

	p := mirO2Prepare(fn, in.fb, in.siteMap, in.noSpec)
	if p == nil || !p.o2Profitable() {
		return nil
	}

	return p
}

// attachO2 sets the O2 hook of the batch items of group's jobs (the first
// len(group) items, see buildBatchItems) and returns what O2 prepared, by
// item.
func (m *specManager) attachO2(items []baseline.SpecBatchItem, group []specJob) []*o2Prepared {
	var preps []*o2Prepared

	for i, job := range group {
		if p := o2Prepare(job.fn, job.o2); p != nil {
			if preps == nil {
				preps = make([]*o2Prepared, len(items))
			}

			preps[i] = p
			items[i].Alt = p.alt(&m.abi, job.opt)
		}
	}

	return preps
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
