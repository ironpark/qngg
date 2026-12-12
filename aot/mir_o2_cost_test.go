package aot

import (
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// TestMIRO2CostBreakdown breaks down what O2's speculative modules cost
// over Tier 1.5's (bytes and Cranelift time) by cause: O2 function bodies
// against the Tier 1.5 bodies of the same functions, functions Tier 1.5
// would not have compiled, recompiles after invalidation, and per-module
// overhead. It only runs with QNGG_MIR_O2_MEASURE=1 (QNGG_MIR_MEASURE_ONLY
// selects workloads).
func TestMIRO2CostBreakdown(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_MEASURE") == "" {
		t.Skip("set QNGG_MIR_O2_MEASURE=1")
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	defer mirOverride.Store(0)
	defer func() { specBatchObserver = nil }()

	var (
		tot  o2Cost
		sums [3]loadCost
	)

	gates := []struct {
		name    string
		removed int
		pruned  bool
	}{{"m4a gate", 1, true}, {"new gate", o2MinRemoved, o2PrunedAlone}}

	defer func(r int, p bool) { o2MinRemoved, o2PrunedAlone = r, p }(o2MinRemoved, o2PrunedAlone)

	for _, w := range mirMeasureWorkloads(t) {
		if len(only) > 0 && !only[w.name] {
			continue
		}

		var lc [3]loadCost

		specBatchObserver = lc[0].observe
		o2MeasureLoad(t, w, -1, true)

		for i, g := range gates {
			o2MinRemoved, o2PrunedAlone = g.removed, g.pruned

			var c o2Cost

			specBatchObserver = func(m *specManager, group []specJob, items []baseline.SpecBatchItem,
				out *baseline.SpecBatchOutput, d time.Duration,
			) {
				lc[i+1].observe(m, group, items, out, d)
				c.observe(m, group, items, out, d)
			}
			o2 := o2MeasureLoad(t, w, mirO2, true)
			specBatchObserver = nil

			if i == 0 {
				c.mu.Lock()
				c.o2Bytes, c.o2Cl, c.o2Mods, c.o2Funcs = o2.spec.WasmBytes, o2.spec.Cranelift, o2.spec.Modules, o2.spec.Funcs
				c.log(t, w.name+" ("+g.name+")")
				tot.addTotals(&c)
				c.mu.Unlock()
			}
		}

		for i, name := range []string{"T1.5", "O2 " + gates[0].name, "O2 " + gates[1].name} {
			t.Logf("  %-16s %s", name, lc[i].String(&lc[0]))
			sums[i].add(&lc[i])
		}
	}

	tot.log(t, "total (m4a gate)")

	for i, name := range []string{"T1.5", "O2 " + gates[0].name, "O2 " + gates[1].name} {
		t.Logf("  total %-16s %s", name, sums[i].String(&sums[0]))
	}
}

// loadCost sums the speculative modules of one load, with each module's
// Cranelift time the least of three compiles (the load's own compile
// runs while JS runs and other compiles share the machine).
type loadCost struct {
	mu                          sync.Mutex
	mods, funcs, altFuncs, size int
	clMin                       time.Duration
	// live is the Cranelift time of the load's own compiles (set by the
	// caller), 0 if not known.
	live time.Duration
}

func (l *loadCost) observe(m *specManager, _ []specJob, _ []baseline.SpecBatchItem, out *baseline.SpecBatchOutput, _ time.Duration) {
	cl, ok := minCompile(m, out.Wasm)

	l.mu.Lock()
	defer l.mu.Unlock()

	l.mods++
	l.funcs += len(out.Items)
	l.size += len(out.Wasm)

	for _, it := range out.Items {
		if it.Alt {
			l.altFuncs++
		}
	}

	if ok {
		l.clMin += cl
	}
}

func (l *loadCost) add(o *loadCost) {
	l.mods += o.mods
	l.funcs += o.funcs
	l.altFuncs += o.altFuncs
	l.size += o.size
	l.clMin += o.clMin
	l.live += o.live
}

func (l *loadCost) String(base *loadCost) string {
	pct := func(a, b float64) float64 {
		if b == 0 {
			return 0
		}

		return 100 * (a/b - 1)
	}

	return strconv.Itoa(l.mods) + " mods, " + strconv.Itoa(l.funcs) + " funcs (" + strconv.Itoa(l.altFuncs) + " O2), " +
		strconv.Itoa(l.size) + " B (" + strconv.FormatFloat(pct(float64(l.size), float64(base.size)), 'f', 1, 64) + "%), " +
		"Cranelift " + l.clMin.Round(100*time.Microsecond).String() +
		" (" + strconv.FormatFloat(pct(float64(l.clMin), float64(base.clMin)), 'f', 1, 64) + "%)"
}

// o2Cost accumulates the breakdown of one workload.
type o2Cost struct {
	mu sync.Mutex

	// Whole loads, from specCompiles.
	t15Bytes, o2Bytes, t15Mods, o2Mods, t15Funcs, o2Funcs int
	t15Cl, o2Cl                                           time.Duration

	// Batches of the O2 load: modules with an O2 function, bytes of
	// their O2 bodies, Tier 1.5 bodies, helpers and the rest (imports,
	// types, tables, names).
	batches, altBatches                      int
	altBody, t15Body, helperBody, overheadSz int

	// The O2 functions, each also compiled alone by O2 and by Tier 1.5:
	// first compiles and recompiles, whether Tier 1.5 would have
	// installed it, and the deopt exits of its O2 code.
	alt, recompiled, t15Declines   int
	soloO2Bytes, soloT15Bytes      int
	soloO2Cl, soloT15Cl            time.Duration
	recO2Bytes                     int
	recO2Cl                        time.Duration
	declO2Bytes                    int
	declO2Cl                       time.Duration
	deoptExits, guards             int
	soloO2Funcs, soloT15FuncBodies int
	bigO2                          []string

	// reasons buckets the O2 functions Tier 1.5 declines by what made
	// them profitable to O2 (o2Profitable), with their solo O2 bytes and
	// Cranelift time.
	reasons map[string]*o2Bucket
	// recJobs counts the recompile jobs, recAlt those O2 compiled.
	recJobs, recAlt int
	// fns records each O2 function alone: bytecode instructions, guards
	// (deopt exits), O2 and Tier 1.5 module bytes.
	fns [][4]float64
	// seen counts the compiles of each (bytecode, recompiles) pair in O2
	// functions: more than one is the same code compiled again.
	seen map[[2]uint32]int
	// dupBytes, dupCl sum the solo cost of those repeated compiles.
	dups, dupBytes int
	dupCl          time.Duration
}

// fitExitBytes fits O2 bytes = a + b*insts + c*guards over fns by least
// squares and returns b and c.
func fitExitBytes(fns [][4]float64) (perInst, perGuard float64) {
	var m [3][4]float64

	for _, r := range fns {
		x := [3]float64{1, r[0], r[1]}
		for i := range 3 {
			for j := range 3 {
				m[i][j] += x[i] * x[j]
			}

			m[i][3] += x[i] * r[2]
		}
	}

	for i := range 3 {
		if m[i][i] == 0 {
			return 0, 0
		}

		for k := range 3 {
			if k == i {
				continue
			}

			f := m[k][i] / m[i][i]
			for j := range 4 {
				m[k][j] -= f * m[i][j]
			}
		}
	}

	return m[1][3] / m[1][1], m[2][3] / m[2][2]
}

type o2Bucket struct {
	n, bytes int
	cl       time.Duration
}

// o2Reason names the strongest reason p is profitable to O2.
func o2Reason(p *o2Prepared) string {
	st := &p.spec
	removed := p.shapeReuse + p.gvn.Values

	switch {
	case st.Unboxed >= 2:
		return "unboxed>=2"
	case st.GConsts >= minGlobalConstSites:
		return "gconsts>=2"
	case st.Pruned > 0 && removed == 0:
		return "pruned only"
	case removed == 1:
		return "1 removed"
	case removed <= 3:
		return "2-3 removed"
	default:
		return "4+ removed"
	}
}

func (c *o2Cost) addTotals(o *o2Cost) {
	c.t15Bytes += o.t15Bytes
	c.o2Bytes += o.o2Bytes
	c.t15Cl += o.t15Cl
	c.o2Cl += o.o2Cl
	c.t15Mods += o.t15Mods
	c.o2Mods += o.o2Mods
	c.t15Funcs += o.t15Funcs
	c.o2Funcs += o.o2Funcs
	c.batches += o.batches
	c.altBatches += o.altBatches
	c.altBody += o.altBody
	c.t15Body += o.t15Body
	c.helperBody += o.helperBody
	c.overheadSz += o.overheadSz
	c.alt += o.alt
	c.recompiled += o.recompiled
	c.t15Declines += o.t15Declines
	c.soloO2Bytes += o.soloO2Bytes
	c.soloT15Bytes += o.soloT15Bytes
	c.soloO2Cl += o.soloO2Cl
	c.soloT15Cl += o.soloT15Cl
	c.recO2Bytes += o.recO2Bytes
	c.recO2Cl += o.recO2Cl
	c.declO2Bytes += o.declO2Bytes
	c.declO2Cl += o.declO2Cl
	c.deoptExits += o.deoptExits
	c.guards += o.guards
	c.recJobs += o.recJobs
	c.recAlt += o.recAlt
	c.dups += o.dups
	c.dupBytes += o.dupBytes
	c.dupCl += o.dupCl
	c.fns = append(c.fns, o.fns...)

	for k, b := range o.reasons {
		c.bucket(k, b.bytes, b.cl, b.n)
	}
}

func (c *o2Cost) bucket(k string, bytes int, cl time.Duration, n int) {
	if c.reasons == nil {
		c.reasons = map[string]*o2Bucket{}
	}

	b := c.reasons[k]
	if b == nil {
		b = &o2Bucket{}
		c.reasons[k] = b
	}

	b.n += n
	b.bytes += bytes
	b.cl += cl
}

func (c *o2Cost) log(t *testing.T, name string) {
	t.Helper()

	ms := func(d time.Duration) string { return d.Round(100 * time.Microsecond).String() }

	t.Logf("%s: O2 %d mods/%d funcs %d B %s", name, c.o2Mods, c.o2Funcs, c.o2Bytes, ms(c.o2Cl))
	t.Logf("  O2 load batches %d (%d with O2 code): bodies O2 %d B, T1.5 %d B, helpers %d B, other %d B",
		c.batches, c.altBatches, c.altBody, c.t15Body, c.helperBody, c.overheadSz)
	t.Logf("  O2 funcs %d (%d recompiles, %d Tier 1.5 would decline); alone: O2 %d B %s vs T1.5 %d B %s",
		c.alt, c.recompiled, c.t15Declines, c.soloO2Bytes, ms(c.soloO2Cl), c.soloT15Bytes, ms(c.soloT15Cl))
	t.Logf("  of which recompiles O2 %d B %s; T1.5-declined O2 %d B %s; deopt exits %d, guards %d",
		c.recO2Bytes, ms(c.recO2Cl), c.declO2Bytes, ms(c.declO2Cl), c.deoptExits, c.guards)

	t.Logf("  recompile jobs %d, compiled by O2 %d; same O2 function compiled again %d times, %d B %s",
		c.recJobs, c.recAlt, c.dups, c.dupBytes, ms(c.dupCl))

	if len(c.fns) >= 8 {
		pi, pg := fitExitBytes(c.fns)
		t15 := make([][4]float64, len(c.fns))

		for i, r := range c.fns {
			t15[i] = [4]float64{r[0], r[1], r[3]}
		}

		ti, tg := fitExitBytes(t15)
		t.Logf("  fit over %d O2 funcs: O2 %.0f B/inst + %.0f B/guard; T1.5 %.0f B/inst + %.0f B/guard",
			len(c.fns), pi, pg, ti, tg)
	}

	for _, k := range slices.Sorted(maps.Keys(c.reasons)) {
		b := c.reasons[k]
		t.Logf("  T1.5-declined by reason %-12s %3d funcs %8d B %s", k, b.n, b.bytes, ms(b.cl))
	}

	if os.Getenv("QNGG_MIR_O2_COST_BIG") != "" {
		for _, s := range c.bigO2 {
			t.Logf("  big: %s", s)
		}
	}
}

// observe is specBatchObserver: it records batch out of the O2 load and
// compiles each of its O2 functions alone, by O2 and by Tier 1.5.
func (c *o2Cost) observe(
	m *specManager, group []specJob, items []baseline.SpecBatchItem, out *baseline.SpecBatchOutput, _ time.Duration,
) {
	sizes := wasmBodySizes(out.Wasm)

	c.mu.Lock()
	c.batches++

	altExport := map[string]bool{}
	hasAlt := false

	for _, it := range out.Items {
		if it.Alt {
			altExport[it.ExportName] = true
			hasAlt = true
		}
	}

	if hasAlt {
		c.altBatches++
	}

	sum := 0

	for i, n := range out.FuncNames {
		if i >= len(sizes) {
			break
		}

		sum += sizes[i]

		switch {
		case strings.HasPrefix(n, "$"):
			c.helperBody += sizes[i]
		case altExport[strings.TrimSuffix(n, ".fast")]:
			c.altBody += sizes[i]
		default:
			c.t15Body += sizes[i]
		}
	}

	c.overheadSz += len(out.Wasm) - sum

	for _, it := range out.Items {
		if job := group[it.ItemIndex]; job.entry != nil && job.entry.o2.recompiles > 0 {
			c.recJobs++

			if it.Alt {
				c.recAlt++
			}
		}
	}

	c.mu.Unlock()

	for _, it := range out.Items {
		if !it.Alt {
			continue
		}

		job := group[it.ItemIndex]
		base := items[it.ItemIndex]
		base.Alt = nil

		p := m.o2Prepare(job.fn, job.o2, job.fb, job.opt)
		if p == nil {
			continue
		}

		exits := 0

		for _, b := range p.f.Blocks {
			if b.Term.Kind == mir.TermDeopt {
				exits++
			}

			for _, v := range b.Insts {
				if v.Info().Flags&mir.FMayDeopt != 0 {
					exits++
				}
			}
		}

		withAlt := base
		withAlt.Alt = p.alt(&m.abi, job.opt)

		o2Bytes, o2Cl, ok1 := soloCompile(m, withAlt)
		t15Bytes, t15Cl, ok2 := soloCompile(m, base)

		t15Out, err := baseline.CompileSpeculativeBatch([]baseline.SpecBatchItem{base}, m.abi)
		declines := err == nil && len(t15Out.Items) > 0 && !isBatchItemProfitable(t15Out.Items[0])

		if !ok1 || !ok2 {
			continue
		}

		c.mu.Lock()
		c.alt++
		c.soloO2Bytes += o2Bytes
		c.soloO2Cl += o2Cl
		c.soloT15Bytes += t15Bytes
		c.soloT15Cl += t15Cl
		c.deoptExits += exits
		c.fns = append(c.fns, [4]float64{float64(len(job.fn.Insts)), float64(exits), float64(o2Bytes), float64(t15Bytes)})
		c.guards += p.spec.Deopting

		if c.seen == nil {
			c.seen = map[[2]uint32]int{}
		}

		key := [2]uint32{job.bcPtr, uint32(job.entry.o2.recompiles)}
		c.seen[key]++

		if c.seen[key] > 1 {
			c.dups++
			c.dupBytes += o2Bytes
			c.dupCl += o2Cl
		}

		if job.entry.o2.recompiles > 0 {
			c.recompiled++
			c.recO2Bytes += o2Bytes
			c.recO2Cl += o2Cl
		}

		if declines {
			c.t15Declines++
			c.declO2Bytes += o2Bytes
			c.declO2Cl += o2Cl
			c.bucket(o2Reason(p), o2Bytes, o2Cl, 1)
		}

		if o2Bytes > 20000 || o2Bytes > 3*t15Bytes {
			c.bigO2 = append(c.bigO2, p.f.Name+": O2 "+itoa(o2Bytes)+" B "+o2Cl.Round(100*time.Microsecond).String()+
				", T1.5 "+itoa(t15Bytes)+" B "+t15Cl.Round(100*time.Microsecond).String()+
				", insts "+itoa(len(job.fn.Insts))+", exits "+itoa(exits)+", recompile "+itoa(job.entry.o2.recompiles))
		}

		c.mu.Unlock()
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// soloCompile compiles item alone into a module and returns its size and
// the least of three Wasmtime compile times.
func soloCompile(m *specManager, item baseline.SpecBatchItem) (int, time.Duration, bool) {
	out, err := baseline.CompileSpeculativeBatch([]baseline.SpecBatchItem{item}, m.abi)
	if err != nil || out == nil || len(out.Items) == 0 || len(out.Wasm) == 0 {
		return 0, 0, false
	}

	d, ok := minCompile(m, out.Wasm)

	return len(out.Wasm), d, ok
}

// minCompile returns the least of three Wasmtime compile times of wasm.
func minCompile(m *specManager, wasm []byte) (time.Duration, bool) {
	best := time.Duration(0)

	for range 3 {
		t0 := time.Now()

		mod, err := wasmtime.NewModule(m.engine, wasm)
		if err != nil {
			return 0, false
		}

		d := time.Since(t0)
		mod.Close()

		if best == 0 || d < best {
			best = d
		}
	}

	return best, true
}

// wasmBodySizes returns the code section's function body sizes, by
// defined function index.
func wasmBodySizes(b []byte) []int {
	uleb := func(i int) (uint64, int) {
		var v uint64

		for shift := 0; i < len(b); shift += 7 {
			c := b[i]
			i++
			v |= uint64(c&0x7f) << shift

			if c < 0x80 {
				break
			}
		}

		return v, i
	}

	i := 8
	for i < len(b) {
		id := b[i]

		n, j := uleb(i + 1)
		end := j + int(n)

		if id == 10 {
			cnt, k := uleb(j)
			sizes := make([]int, 0, cnt)

			for range cnt {
				sz, k2 := uleb(k)
				sizes = append(sizes, int(sz)+(k2-k))
				k = k2 + int(sz)
			}

			return sizes
		}

		i = end
	}

	return nil
}
