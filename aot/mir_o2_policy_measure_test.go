package aot

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
)

// TestMIRO2CostCauses breaks the speculative modules' bytes and Cranelift
// time of an O2 load (run it with QNGG_MIR_O2_ALL=1 for O2 everywhere)
// down by cause, against a Tier 1.5 load of the same workload. Every
// Cranelift time is the least of three compiles of the module after the
// fact. Per batch of the O2 load:
//
//   - exits: the batch compiled again with every deopt exit a trap
//     (codegen.MeasureStripDeoptExits): the difference is what the exits
//     and their deopt counts cost;
//   - fast: the batch compiled again without O2 fast-ABI entries;
//   - per O2 function, compiled alone by O2 (without its fast entry):
//     recompiles after invalidation, and functions Tier 1.5 (compiled
//     alone too) would decline.
//
// It only runs with QNGG_MIR_O2_MEASURE=1; QNGG_MIR_MEASURE_ONLY selects
// workloads (default: Web Tooling and RayTrace); QNGG_MIR_O2_COST_TSV
// names a file to which it appends a row per O2 function.
func TestMIRO2CostCauses(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_MEASURE") == "" {
		t.Skip("set QNGG_MIR_O2_MEASURE=1")
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	var tsv *os.File

	if p := os.Getenv("QNGG_MIR_O2_COST_TSV"); p != "" {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}

		defer f.Close()

		tsv = f
	}

	defer mirOverride.Store(0)
	defer func() { specBatchObserver = nil }()

	var tot causeCost

	var t15tot loadCost

	for _, w := range mirMeasureWorkloads(t) {
		switch {
		case len(only) > 0 && !only[w.name]:
			continue
		case len(only) == 0 && !strings.HasPrefix(w.name, "wt/") && w.name != "raytrace":
			continue
		}

		// The batches are recorded during the loads and measured after
		// them, so that the measurement does not hold up the worker.
		var t15Rec, o2Rec batchRecorder

		specBatchObserver = t15Rec.observe
		t15Load := o2MeasureLoad(t, w, -1, true)

		specBatchObserver = o2Rec.observe
		ex := &codegen.MeasureDeoptExits
		e0, s0, st0, c0, r0 := ex.Exits.Load(), ex.Shared.Load(), ex.Stubs.Load(), ex.Counts.Load(), ex.Redundant.Load()
		o2 := o2MeasureLoad(t, w, mirO2, true)
		specBatchObserver = nil

		t.Logf("%-14s exits %d: %d branch to %d shared stubs; %d deopt counts in the shared exit; %d redundant guards",
			w.name, ex.Exits.Load()-e0, ex.Shared.Load()-s0, ex.Stubs.Load()-st0, ex.Counts.Load()-c0,
			ex.Redundant.Load()-r0)

		var t15 loadCost
		for _, b := range t15Rec.batches {
			t15.observe(b.m, b.group, b.items, b.out, b.d)
		}

		t15.live = t15Load.spec.Cranelift

		c := causeCost{workload: w.name, tsv: tsv}
		for _, b := range o2Rec.batches {
			c.observe(b)
		}

		c.full.live = o2.spec.Cranelift
		c.inval, c.recomp, c.deopts = o2.o2.Invalidations, o2.o2.Recompiles, int(o2.deopts())
		c.log(t, w.name, &t15)
		tot.add(&c)

		t15tot.add(&t15)
	}

	tot.log(t, "total", &t15tot)
}

// causeCost sums an O2 load's modules and their breakdown.
type causeCost struct {
	mu       sync.Mutex
	workload string
	tsv      *os.File

	full, noExits, noFast loadCost

	// The O2 functions compiled alone: all, recompiles, those Tier 1.5
	// declines; their guards.
	solo, rec, decl          soloSum
	funcs, recFuncs, declFns int
	guards                   int

	inval, recomp, deopts int
	// fastInBatch and fastCellOnly count the O2 functions with fast-ABI
	// entries their batch calls directly, and the others with an entry
	// for their fast cell only.
	fastInBatch, fastCellOnly int
}

type soloSum struct {
	bytes int
	cl    time.Duration
}

func (s *soloSum) add(b int, cl time.Duration) {
	s.bytes += b
	s.cl += cl
}

func (c *causeCost) add(o *causeCost) {
	c.full.add(&o.full)
	c.noExits.add(&o.noExits)
	c.noFast.add(&o.noFast)
	c.solo.add(o.solo.bytes, o.solo.cl)
	c.rec.add(o.rec.bytes, o.rec.cl)
	c.decl.add(o.decl.bytes, o.decl.cl)
	c.funcs += o.funcs
	c.recFuncs += o.recFuncs
	c.declFns += o.declFns
	c.guards += o.guards
	c.inval += o.inval
	c.recomp += o.recomp
	c.deopts += o.deopts
	c.fastInBatch += o.fastInBatch
	c.fastCellOnly += o.fastCellOnly
}

func (c *causeCost) log(t *testing.T, name string, t15 *loadCost) {
	t.Helper()

	ms := func(d time.Duration) string { return d.Round(100 * time.Microsecond).String() }
	pct := func(a, b float64) string {
		if b == 0 {
			return "-"
		}

		return fmt.Sprintf("%+.0f%%", 100*(a/b-1))
	}
	share := func(a, b float64) string {
		if b == 0 {
			return "-"
		}

		return fmt.Sprintf("%.0f%%", 100*a/b)
	}

	t.Logf("%-14s T1.5 %d mods %d funcs %d B %s (live %s) | O2 %d mods %d funcs (%d O2) %d B %s (live %s) "+
		"(%s B, %s Cranelift, %s live)",
		name, t15.mods, t15.funcs, t15.size, ms(t15.clMin), ms(t15.live), c.full.mods, c.full.funcs, c.full.altFuncs,
		c.full.size, ms(c.full.clMin), ms(c.full.live),
		pct(float64(c.full.size), float64(t15.size)), pct(float64(c.full.clMin), float64(t15.clMin)),
		pct(float64(c.full.live), float64(t15.live)))

	exB, exCl := c.full.size-c.noExits.size, c.full.clMin-c.noExits.clMin
	fB, fCl := c.full.size-c.noFast.size, c.full.clMin-c.noFast.clMin

	t.Logf("%-14s   exits (%d guards) %d B (%s) %s (%s); fast entries %d B (%s) %s (%s)",
		"", c.guards, exB, share(float64(exB), float64(c.full.size)), ms(exCl), share(float64(exCl), float64(c.full.clMin)),
		fB, share(float64(fB), float64(c.full.size)), ms(fCl), share(float64(fCl), float64(c.full.clMin)))
	t.Logf("%-14s   alone: %d O2 funcs %d B %s; recompiles %d: %d B (%s) %s (%s); Tier 1.5 declines %d: %d B (%s) %s (%s)",
		"", c.funcs, c.solo.bytes, ms(c.solo.cl),
		c.recFuncs, c.rec.bytes, share(float64(c.rec.bytes), float64(c.solo.bytes)), ms(c.rec.cl),
		share(float64(c.rec.cl), float64(c.solo.cl)),
		c.declFns, c.decl.bytes, share(float64(c.decl.bytes), float64(c.solo.bytes)), ms(c.decl.cl),
		share(float64(c.decl.cl), float64(c.solo.cl)))
	t.Logf("%-14s   deopts %d, invalidations %d, recompiles %d; fast entries: batch targets %d, fast cell only %d",
		"", c.deopts, c.inval, c.recomp, c.fastInBatch, c.fastCellOnly)
}

// recordedBatch is a batch module compiled during a load.
type recordedBatch struct {
	m     *specManager
	group []specJob
	// recompiles are the jobs' entries' recompiles when compiled.
	recompiles []int
	items      []baseline.SpecBatchItem
	out        *baseline.SpecBatchOutput
	d          time.Duration
}

type batchRecorder struct {
	mu      sync.Mutex
	batches []recordedBatch
}

func (r *batchRecorder) observe(
	m *specManager, group []specJob, items []baseline.SpecBatchItem, out *baseline.SpecBatchOutput, d time.Duration,
) {
	rec := make([]int, len(group))
	for i, job := range group {
		if job.entry != nil {
			rec[i] = job.entry.o2.recompiles
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.batches = append(r.batches, recordedBatch{
		m: m, group: slices.Clone(group), recompiles: rec, items: slices.Clone(items), out: out, d: d,
	})
}

// observe measures batch b of the O2 load.
func (c *causeCost) observe(b recordedBatch) {
	m, group, items, out, d := b.m, b.group, b.items, b.out, b.d
	c.full.observe(m, group, items, out, d)

	// Fast-ABI entries: of functions their batch calls directly, or only
	// for their fast cell (callers in other batches).
	targets := directCallTargets(group)

	for _, it := range out.Items {
		if it.FastExport == "" && !targets[group[it.ItemIndex].bcPtr] || !it.Alt {
			continue
		}

		c.mu.Lock()
		if targets[group[it.ItemIndex].bcPtr] {
			c.fastInBatch++
		} else {
			c.fastCellOnly++
		}
		c.mu.Unlock()
	}

	codegen.MeasureStripDeoptExits.Store(true)
	stripped, err := baseline.CompileSpeculativeBatch(items, m.abi)
	codegen.MeasureStripDeoptExits.Store(false)

	if err == nil {
		c.noExits.observe(m, group, items, stripped, d)
	}

	noFast := make([]baseline.SpecBatchItem, len(items))
	copy(noFast, items)

	for i := range noFast {
		noFast[i].AltFast, noFast[i].AltFastCell = nil, 0
	}

	if out2, err := baseline.CompileSpeculativeBatch(noFast, m.abi); err == nil {
		c.noFast.observe(m, group, noFast, out2, d)
	}

	for _, it := range out.Items {
		if !it.Alt {
			continue
		}

		job := group[it.ItemIndex]
		base := items[it.ItemIndex]
		base.Alt, base.AltFast, base.AltFastCell = nil, nil, 0

		p := m.o2Prepare(job.fn, job.o2, job.fb, job.opt)
		if p == nil {
			continue
		}

		guards := countGuards(p.f)

		withAlt := base
		withAlt.Alt = p.alt(&m.abi, job.opt)

		o2Bytes, o2Cl, ok1 := soloCompile(m, withAlt)
		t15Bytes, t15Cl, ok2 := soloCompile(m, base)

		t15Out, err := baseline.CompileSpeculativeBatch([]baseline.SpecBatchItem{base}, m.abi)
		// A function Tier 1.5 does not compile alone counts as declined.
		declines := err != nil || len(t15Out.Items) == 0 || !isBatchItemProfitable(t15Out.Items[0])

		if !ok1 || !ok2 {
			continue
		}

		c.mu.Lock()
		c.funcs++
		c.guards += guards
		c.solo.add(o2Bytes, o2Cl)

		rec := b.recompiles[it.ItemIndex]
		if rec > 0 {
			c.recFuncs++
			c.rec.add(o2Bytes, o2Cl)
		}

		if declines {
			c.declFns++
			c.decl.add(o2Bytes, o2Cl)
		}

		if c.tsv != nil {
			st := &p.spec
			poly := 0
			if p.bfb != nil {
				poly = len(p.bfb.PolyDirectCalls)
			}

			var t15 baseline.SpecBatchFuncOutput
			if err == nil && len(t15Out.Items) > 0 {
				t15 = t15Out.Items[0]
			}

			// Columns: workload, function, bytecode instructions, MIR
			// values, guards, speculated property sites, values GVN
			// removed, constant globals, unboxed gets, pruned calls,
			// inlined calls, intrinsic calls, versioned loops, virtual
			// objects, recompiles, O2 bytes and Cranelift us alone,
			// whether Tier 1.5 keeps it, its bytes, direct call
			// feedback, recompiles, has direct targets; Tier 1.5's
			// inlined, intrinsic, unboxed field and global constant
			// sites; the bytecode's address, source line, Tier 1.5 Cranelift us,
			// inlined values, polymorphic direct call sites and gets.
			fmt.Fprintf(c.tsv, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%t\t%d\t%d\t%d\t%t"+
				"\t%d\t%d\t%d\t%d\t%#x\t%d\t%d\t%d\t%d\t%d\n",
				c.workload, p.f.Name, len(job.fn.Insts), p.f.NumValues, guards,
				st.Gets+st.Puts, p.shapeReuse+p.gvn.Values, st.GConsts, st.Unboxed, st.Pruned,
				p.inl.Sites, p.topIntrinsics, p.loops.Versioned, p.esc.Virtual, rec, o2Bytes, o2Cl.Microseconds(),
				!declines, t15Bytes, directCallCount(p.bfb), rec, hasDirectTargets(p.bfb),
				t15.InlinedSites, t15.IntrinsicSites, t15.SpecUnboxedFields, t15.GlobalConstSites, job.bcPtr,
				p.fn.Line, t15Cl.Microseconds(), p.inl.Values, poly, st.PolyGets)
		}

		c.mu.Unlock()
	}
}

// countGuards counts f's deopt exits.
func countGuards(f *mir.Func) int {
	n := 0

	for _, b := range f.Blocks {
		if b.Term.Kind == mir.TermDeopt {
			n++
		}

		for _, v := range b.Insts {
			if v.Info().Flags&mir.FMayDeopt != 0 {
				n++
			}
		}
	}

	return n
}

func directCallCount(fb *baseline.SpecFeedback) int {
	if fb == nil {
		return 0
	}

	return len(fb.DirectCalls) + len(fb.PolyDirectCalls)
}

// TestMIRO2PolicyMeasure compares O2 admission and recompile policies
// (QNGG_MIR_O2_POLICY values) against Tier 1.5 on one binary: per
// workload, a Tier 1.5 load and an O2 load per policy, run interleaved
// (QNGG_MIR_MEASURE_ROUNDS rounds, order rotated), with the median time
// ratio to Tier 1.5 and the speculative modules' bytes and Cranelift time
// of each load. QNGG_MIR_POLICY_AB lists the policies, separated by ";"
// (default "old;": the old policy and the default). It only runs with
// QNGG_MIR_O2_MEASURE=1 (QNGG_MIR_MEASURE_ONLY selects workloads); run it
// with QNGG_MIR_O2_ALL=1 for O2 everywhere.
func TestMIRO2PolicyMeasure(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_MEASURE") == "" {
		t.Skip("set QNGG_MIR_O2_MEASURE=1")
	}

	rounds := 7
	if n, err := strconv.Atoi(os.Getenv("QNGG_MIR_MEASURE_ROUNDS")); err == nil {
		rounds = n
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	policies := []string{"old", ""}
	if s, ok := os.LookupEnv("QNGG_MIR_POLICY_AB"); ok {
		policies = strings.Split(s, ";")
	}

	defer mirOverride.Store(0)
	defer func(p o2Policy) { o2PolicyKnob = p }(o2PolicyKnob)

	logs := make([][]float64, len(policies))

	var (
		t15Bytes, t15Cl int64
		bytes, cl       = make([]int64, len(policies)), make([]int64, len(policies))
	)

	for _, w := range mirMeasureWorkloads(t) {
		if len(only) > 0 && !only[w.name] {
			continue
		}

		t15 := o2MeasureLoad(t, w, -1, true)
		loads := []*o2Load{t15}

		for _, p := range policies {
			o2PolicyKnob = parseO2PolicyLines(p)
			loads = append(loads, o2MeasureLoad(t, w, mirO2, true))
		}

		reps := max(1, int(150*time.Millisecond/max(t15.once, time.Microsecond)))
		ratios := make([][]float64, len(policies))

		for i := range rounds {
			order := slices.Clone(loads)
			k := i % len(order)
			order = append(order[k:], order[:k]...)

			d := map[*o2Load]time.Duration{}

			for _, l := range order {
				t0 := time.Now()
				for range reps {
					l.run()
				}

				d[l] = time.Since(t0)
			}

			for j := range policies {
				ratios[j] = append(ratios[j], float64(d[loads[j+1]])/float64(d[t15]))
			}
		}

		line := fmt.Sprintf("%-14s T1.5 %8d B %6v |", w.name, t15.spec.WasmBytes, t15.spec.Cranelift.Round(time.Millisecond))
		t15Bytes += int64(t15.spec.WasmBytes)
		t15Cl += int64(t15.spec.Cranelift)

		for j, p := range policies {
			slices.Sort(ratios[j])
			r := ratios[j][len(ratios[j])/2]
			logs[j] = append(logs[j], math.Log(r))
			l := loads[j+1]
			bytes[j] += int64(l.spec.WasmBytes)
			cl[j] += int64(l.spec.Cranelift)
			line += fmt.Sprintf(" [%s] %.3f (%.2f-%.2f) %8d B %6v (%d O2, inval %d, recomp %d, generic %d) |", policyName(p),
				r, ratios[j][0], ratios[j][len(ratios[j])-1], l.spec.WasmBytes, l.spec.Cranelift.Round(time.Millisecond),
				l.spec.AltFuncs, l.o2.Invalidations, l.o2.Recompiles, l.o2.Generic)
		}

		t.Log(line)
	}

	if len(logs[0]) == 0 {
		return
	}

	for j, p := range policies {
		s := 0.0
		for _, x := range logs[j] {
			s += x
		}

		t.Logf("[%s] geomean O2/T1.5 %.3f; bytes %d (T1.5 %d, %+.0f%%), Cranelift %v (T1.5 %v, %+.0f%%)", policyName(p),
			math.Exp(s/float64(len(logs[j]))), bytes[j], t15Bytes, 100*(float64(bytes[j])/float64(t15Bytes)-1),
			time.Duration(cl[j]).Round(time.Millisecond), time.Duration(t15Cl).Round(time.Millisecond),
			100*(float64(cl[j])/float64(t15Cl)-1))
	}
}

// parseO2PolicyLines is parseO2Policy with the measurement tokens
// force=L:L... and decline=L:L... (source lines).
func parseO2PolicyLines(s string) o2Policy {
	p := parseO2Policy(s)

	for f := range strings.SplitSeq(s, ",") {
		switch strings.TrimSpace(f) {
		case "t15decl":
			p.t15Declined = true
		case "t15giveup":
			p.t15GiveUp = true
		}
		k, v, ok := strings.Cut(strings.TrimSpace(f), "=")
		if !ok || k != "force" && k != "decline" {
			continue
		}

		m := map[int]bool{}

		for l := range strings.SplitSeq(v, ":") {
			if n, err := strconv.Atoi(l); err == nil {
				m[n] = true
			}
		}

		if k == "force" {
			p.force = m
		} else {
			p.decline = m
		}
	}

	return p
}

func policyName(p string) string {
	if p == "" {
		return "default"
	}

	return p
}

// TestMIRO2PolicyCost compares the speculative modules' bytes and
// Cranelift time (least of three compiles per module, loadCost) of O2
// loads under the policies QNGG_MIR_POLICY_AB lists (as for
// TestMIRO2PolicyMeasure) with a Tier 1.5 load's, per workload and summed.
// It only runs with QNGG_MIR_O2_MEASURE=1; QNGG_MIR_MEASURE_ONLY selects
// workloads (default: Web Tooling and RayTrace).
func TestMIRO2PolicyCost(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_MEASURE") == "" {
		t.Skip("set QNGG_MIR_O2_MEASURE=1")
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	policies := []string{"old", ""}
	if s, ok := os.LookupEnv("QNGG_MIR_POLICY_AB"); ok {
		policies = strings.Split(s, ";")
	}

	defer mirOverride.Store(0)
	defer func(p o2Policy) { o2PolicyKnob = p }(o2PolicyKnob)
	defer func() { specBatchObserver = nil }()

	sums := make([]loadCost, len(policies)+1)

	for _, w := range mirMeasureWorkloads(t) {
		switch {
		case len(only) > 0 && !only[w.name]:
			continue
		case len(only) == 0 && !strings.HasPrefix(w.name, "wt/") && w.name != "raytrace":
			continue
		}

		lc := make([]loadCost, len(policies)+1)

		specBatchObserver = lc[0].observe
		o2MeasureLoad(t, w, -1, true)

		for i, p := range policies {
			o2PolicyKnob = parseO2PolicyLines(p)
			specBatchObserver = lc[i+1].observe
			o2MeasureLoad(t, w, mirO2, true)
		}

		specBatchObserver = nil

		for i := range lc {
			name := "T1.5"
			if i > 0 {
				name = policyName(policies[i-1])
			}

			t.Logf("%-14s %-12s %s", w.name, name, lc[i].String(&lc[0]))
			sums[i].add(&lc[i])
		}
	}

	for i := range sums {
		name := "T1.5"
		if i > 0 {
			name = policyName(policies[i-1])
		}

		t.Logf("%-14s %-12s %s", "total", name, sums[i].String(&sums[0]))
	}
}
