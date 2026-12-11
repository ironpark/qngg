package aot

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// o2CallMicro is a microbenchmark of calls (TestMIRO2CallEntryMeasure):
// a caller and a callee, at known source lines, that O2 may take each.
type o2CallMicro struct {
	name           string
	src            string
	caller, callee int // source lines
}

// o2ColdBlock returns statements Tier 1.5 does not inline past (over
// baseline's 64 instructions) that never run: t stays 0.
func o2ColdBlock(cond string) string {
	var b strings.Builder

	b.WriteString("  let t = 0;\n  if (" + cond + ") {")

	for range 20 {
		b.WriteString(" t = (t * 3 + 1) | 0;")
	}

	b.WriteString(" }\n")

	return b.String()
}

// lineOf returns the line of src starting with prefix.
func lineOf(src, prefix string) int {
	for i, l := range strings.Split(src, "\n") {
		if strings.HasPrefix(l, prefix) {
			return i + 1
		}
	}

	return -1
}

// o2CallMicros builds the microbenchmarks: method calls with 0..6
// arguments, a plain call with 6, and self-recursion.
func o2CallMicros() []o2CallMicro {
	var ms []o2CallMicro

	method := func(name string, n int, plain bool) {
		params := make([]string, n)
		args := make([]string, n)
		sum := "this.x"

		for i := range n {
			params[i] = "a" + strconv.Itoa(i)
			args[i] = "(i + " + strconv.Itoa(i) + ")"
			sum += " + " + params[i]
		}

		cond := "this.y === -7"
		if n > 0 {
			cond = "a0 === -7"
		}

		lines := []string{"function O(x) { this.x = x; this.y = 0; }", "const o = new O(1);"}

		var callee, caller int

		if plain {
			lines = append(lines, "function m(p"+strings.Repeat(", ", min(n, 1))+strings.Join(params, ", ")+") {")
			callee = len(lines)
			lines = append(lines, strings.ReplaceAll(o2ColdBlock(cond), "this.", "p."),
				"  return ("+strings.ReplaceAll(sum, "this.", "p.")+" + t) | 0;", "}",
				"function loop() {")
			caller = len(lines)
			lines = append(lines, "  let s = 0;",
				"  for (let i = 0; i < 20000; i++) s = (s + m(o"+strings.Repeat(", ", min(n, 1))+strings.Join(args, ", ")+")) | 0;",
				"  return s;", "}")
		} else {
			lines = append(lines, "O.prototype.m = function m("+strings.Join(params, ", ")+") {")
			callee = len(lines)
			lines = append(lines, o2ColdBlock(cond), "  return ("+sum+" + t) | 0;", "};", "function loop() {")
			caller = len(lines)
			lines = append(lines, "  let s = 0;",
				"  for (let i = 0; i < 20000; i++) s = (s + o.m("+strings.Join(args, ", ")+")) | 0;",
				"  return s;", "}")
		}

		lines = append(lines, "function run() { return loop(); }")
		src := strings.Join(lines, "\n")
		ms = append(ms, o2CallMicro{
			name: name, src: src, caller: lineOf(src, lines[caller-1]), callee: lineOf(src, lines[callee-1]),
		})
	}

	for _, n := range []int{0, 1, 2, 3, 4, 6} {
		method("method"+strconv.Itoa(n), n, false)
	}

	method("plain6", 6, true)

	// Strict mode: no ToThis on entry.
	for _, n := range []int{0, 2, 6} {
		m := ms[slices.IndexFunc(ms, func(m o2CallMicro) bool { return m.name == "method"+strconv.Itoa(n) })]
		m.name, m.src, m.caller, m.callee = "strict"+strconv.Itoa(n), "\"use strict\";\n"+m.src, m.caller+1, m.callee+1
		ms = append(ms, m)
	}

	rec := []string{
		"function O(x) { this.x = x; }", "const o = new O(1);",
		"function fib(n, p) {",
		"  if (n < 2) return p.x;",
		"  return (fib(n - 1, p) + fib(n - 2, p)) | 0;", "}",
		// run's one call is noise; fib's self-calls are the measure (a
		// loop calling fib would call a Tier 1.5 companion copy of it).
		"function run() { return fib(18, o); }",
	}
	ms = append(ms, o2CallMicro{name: "selfrec", src: strings.Join(rec, "\n"), caller: 7, callee: 3})

	return ms
}

// TestMIRO2CallEntryMeasure times calls into O2 code against calls into
// Tier 1.5 code (QNGG_MIR_O2_ENTRY_MEASURE=1; QNGG_MIR_MEASURE_ROUNDS,
// QNGG_MIR_MEASURE_ONLY): the caller in Tier 1.5 and the callee in O2
// (O2-callee), both in O2, and the caller alone in O2, each against both
// in Tier 1.5, interleaved.
func TestMIRO2CallEntryMeasure(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_ENTRY_MEASURE") == "" {
		t.Skip("set QNGG_MIR_O2_ENTRY_MEASURE=1")
	}

	rounds := 5
	if n, err := strconv.Atoi(os.Getenv("QNGG_MIR_MEASURE_ROUNDS")); err == nil {
		rounds = n
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	defer mirOverride.Store(0)

	type variant struct {
		name  string
		lines func(m o2CallMicro) map[int]bool
	}

	variants := []variant{
		{"T1.5", nil},
		{"O2-callee", func(m o2CallMicro) map[int]bool { return map[int]bool{m.callee: true} }},
		{"O2-both", func(m o2CallMicro) map[int]bool { return map[int]bool{m.callee: true, m.caller: true} }},
		{"O2-caller", func(m o2CallMicro) map[int]bool { return map[int]bool{m.caller: true} }},
		{"T1.5-nofast", nil},
	}

	if sel := os.Getenv("QNGG_MIR_O2_VARIANTS"); sel != "" {
		keep := strings.Split(sel, ",")
		variants = slices.DeleteFunc(variants, func(v variant) bool {
			return v.name != "T1.5" && !slices.Contains(keep, v.name)
		})
	}

	logs := make([][]float64, len(variants))

	for _, m := range o2CallMicros() {
		if len(only) > 0 && !only[m.name] {
			continue
		}

		w := mirWorkload{name: m.name, file: m.name + ".js", src: m.src}
		loads := make([]*o2Load, len(variants))

		for i, v := range variants {
			if v.lines == nil {
				specNoFastABI = v.name == "T1.5-nofast"
				loads[i] = o2MeasureLoad(t, w, -1, true)
				specNoFastABI = false

				continue
			}

			oldDefer, oldLines := o2DeferToTier15, o2OnlyLines
			o2DeferToTier15, o2OnlyLines = false, v.lines(m)
			loads[i] = o2MeasureLoad(t, w, mirO2, true)
			o2DeferToTier15, o2OnlyLines = oldDefer, oldLines
		}

		reps := max(1, int(150*time.Millisecond/max(loads[0].once, time.Microsecond)))
		ratios := make([][]float64, len(variants))

		for r := range rounds {
			d := make([]time.Duration, len(loads))

			for k := range loads {
				i := (k + r) % len(loads)
				t0 := time.Now()

				for range reps {
					loads[i].run()
				}

				d[i] = time.Since(t0)
			}

			for i := range loads {
				ratios[i] = append(ratios[i], float64(d[i])/float64(d[0]))
			}
		}

		line := fmt.Sprintf("%-8s T1.5 %6.1fus/run", m.name, float64(loads[0].once.Nanoseconds())/1e3)

		for i, v := range variants[1:] {
			r := ratios[i+1]
			slices.Sort(r)
			med := r[len(r)/2]
			logs[i+1] = append(logs[i+1], math.Log(med))
			o := &loads[i+1].o2
			line += fmt.Sprintf(" | %s %.3f (%d/%d O2, direct %d, inlined %d)", v.name, med, loads[i+1].spec.AltFuncs, loads[i+1].spec.Funcs,
				o.DirectCalls, o.Inlined)
		}

		t.Log(line)

		if os.Getenv("QNGG_MIR_O2_REJECTS") != "" {
			for i, v := range variants[1:] {
				t.Logf("  %s rejects: %v", v.name, loads[i+1].rejects)
			}
		}
	}

	line := "geomean:"

	for i, v := range variants[1:] {
		if len(logs[i+1]) == 0 {
			continue
		}

		s := 0.0
		for _, x := range logs[i+1] {
			s += x
		}

		line += fmt.Sprintf(" %s=%.3f", v.name, math.Exp(s/float64(len(logs[i+1]))))
	}

	t.Log(line)
}
