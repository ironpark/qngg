package unit

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/irinterp"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// The differential harness compares the IR built for a JavaScript function,
// run on the reference interpreter, against QuickJS running the function
// itself: result type and exact bits (Object.is), and the bytes of every
// array argument after the call.
//
// QuickJS runs the function with its array arguments (and every typed array
// it allocates) wrapped in a Proxy that records reads at an invalid index.
// That is the independent witness for BailOutOfBounds: by the OOB rules a
// load that flows into a phi, a call or a return bails as soon as it is out
// of bounds, even on paths where JavaScript never looks at the undefined,
// so "bail implies undefined result" would be wrong; "bail implies an
// invalid-index read happened" is exact.

const harnessJS = `
globalThis.__harness = (function () {
  const F64 = Float64Array;
  let oob = false, quirk = false;
  function check(t, k) {
    if (typeof k !== "string") return;
    const n = Number(k);
    if (k !== "-0" && String(n) !== k) return; // not a canonical numeric string
    if (k === "-0" || !Number.isInteger(n) || n < 0 || n >= t.length) oob = true;
  }
  function wrap(t) {
    return new Proxy(t, {
      get(t, k) { check(t, k); return Reflect.get(t, k, t); },
      set(t, k, v) { if (k === "NaN") quirk = true; t[k] = v; return true; },
    });
  }
  for (const name of ["Int8Array", "Uint8Array", "Uint8ClampedArray", "Int16Array", "Uint16Array",
                      "Int32Array", "Uint32Array", "Float32Array", "Float64Array"]) {
    const C = globalThis[name];
    globalThis[name] = new Proxy(C, { construct(T, args) { return wrap(new T(...args)); } });
  }
  const buf = new F64(1), bits = new BigUint64Array(buf.buffer);
  function hex(x) { if (x !== x) return "nan"; buf[0] = x; return bits[0].toString(16); }
  function unhex(h) { if (h === "nan") return NaN; bits[0] = BigInt("0x" + h); return buf[0]; }
  function enc(v) {
    switch (typeof v) {
      case "number": return "n:" + hex(v);
      case "boolean": return "b:" + v;
      case "undefined": return "u";
      default: return "o:" + typeof v;
    }
  }
  return function (fn, tuples) {
    const out = [];
    for (const tuple of tuples) {
      const raw = tuple.arrays.map((a) => F64.from(a, unhex));
      const wrapped = raw.map(wrap);
      const args = tuple.args.map((a) => (typeof a === "number" ? wrapped[a] : unhex(a)));
      oob = false; quirk = false;
      let r;
      try { r = enc(fn(...args)); } catch (e) {
        r = "throw:" + (e && e.name);
        if (e instanceof RangeError && /call stack/.test(e.message)) r = "stack";
      }
      out.push(r + "|" + (oob ? 1 : 0) + (quirk ? "q" : "") + "|" + raw.map((a) => Array.from(a, hex).join(",")).join(";"));
    }
    return out.join("\n");
  };
})();
`

// targ is one argument of a tuple: a number, or the index of one of the
// tuple's arrays (the same index twice aliases two parameters).
type targ struct {
	isArr bool
	num   float64
	arr   int
}

type tuple struct {
	args   []targ
	arrays [][]float64
}

func (tp tuple) String() string {
	parts := make([]string, len(tp.args))
	for i, a := range tp.args {
		if a.isArr {
			parts[i] = fmt.Sprintf("arr%d%v", a.arr, tp.arrays[a.arr])
		} else {
			parts[i] = strconv.FormatFloat(a.num, 'g', -1, 64)
			if a.num == 0 && math.Signbit(a.num) {
				parts[i] = "-0"
			}
		}
	}

	return "(" + strings.Join(parts, ", ") + ")"
}

func hexNum(x float64) string {
	if math.IsNaN(x) {
		return "nan"
	}

	return strconv.FormatUint(math.Float64bits(x), 16)
}

func unhexNum(s string) (float64, error) {
	if s == "nan" {
		return math.NaN(), nil
	}

	u, err := strconv.ParseUint(s, 16, 64)

	return math.Float64frombits(u), err
}

func hexArray(a []float64) string {
	parts := make([]string, len(a))
	for i, x := range a {
		parts[i] = hexNum(x)
	}

	return strings.Join(parts, ",")
}

// js renders the tuple as a JavaScript literal for the harness.
func (tp tuple) js() string {
	var sb strings.Builder

	sb.WriteString("{args:[")

	for i, a := range tp.args {
		if i > 0 {
			sb.WriteByte(',')
		}

		if a.isArr {
			sb.WriteString(strconv.Itoa(a.arr))
		} else {
			sb.WriteString(`"` + hexNum(a.num) + `"`)
		}
	}

	sb.WriteString("],arrays:[")

	for i, arr := range tp.arrays {
		if i > 0 {
			sb.WriteByte(',')
		}

		sb.WriteByte('[')

		for j, x := range arr {
			if j > 0 {
				sb.WriteByte(',')
			}

			sb.WriteString(`"` + hexNum(x) + `"`)
		}

		sb.WriteByte(']')
	}

	sb.WriteString("]}")

	return sb.String()
}

// Boundary pools.

var negZero = math.Copysign(0, -1)

var numPool = []float64{
	0, negZero, 1, -1, 2, 3, 5, 10, 0.5, -0.5, 0.49999999999999994, 1.5, 255.5,
	math.NaN(), math.Inf(1), math.Inf(-1),
	0x1p31, 0x1p32, 0x1p52 + 1, 0x1p63, 1e20, 1e22, -0x1p31 - 1,
}

var arrPool = [][]float64{
	{},
	{1},
	{1.5, -2, 3},
	{0, negZero, math.NaN(), math.Inf(1), 5, 6, 7, 8},
}

const maxTuples = 320

// seedOf derives a deterministic PRNG seed from a name.
func seedOf(name string) uint64 {
	sum := sha256.Sum256([]byte(name))

	return binary.LittleEndian.Uint64(sum[:8])
}

// genTuples builds the argument tuples for a signature: the full cross
// product of the pools when it is small, otherwise a deterministic sample
// in which every pool value still appears for every parameter. Functions
// with several array parameters also get tuples that alias them.
func genTuples(params []ParamInfo, seed string) []tuple {
	rng := rand.New(rand.NewPCG(seedOf(seed), 0x9e3779b97f4a7c15))

	size := func(p ParamInfo) int {
		if p.Kind == ParamFloat64Array {
			return len(arrPool)
		}

		return len(numPool)
	}

	build := func(choice []int, alias bool) tuple {
		var tp tuple

		for i, p := range params {
			if p.Kind != ParamFloat64Array {
				tp.args = append(tp.args, targ{num: numPool[choice[i]]})

				continue
			}

			if alias && len(tp.arrays) > 0 {
				tp.args = append(tp.args, targ{isArr: true, arr: 0})

				continue
			}

			tp.args = append(tp.args, targ{isArr: true, arr: len(tp.arrays)})
			tp.arrays = append(tp.arrays, append([]float64(nil), arrPool[choice[i]]...))
		}

		return tp
	}

	total := 1
	for _, p := range params {
		total *= size(p)
		if total > maxTuples {
			break
		}
	}

	var out []tuple

	choice := make([]int, len(params))

	if total <= maxTuples {
		for n := range total {
			k := n
			for i, p := range params {
				choice[i] = k % size(p)
				k /= size(p)
			}

			out = append(out, build(choice, false))
		}
	} else {
		for n := range maxTuples {
			for i, p := range params {
				choice[i] = rng.IntN(size(p))
				if n < size(p) {
					choice[i] = n // every pool value appears at least once
				}
			}

			out = append(out, build(choice, false))
		}
	}

	arrays := 0

	for _, p := range params {
		if p.Kind == ParamFloat64Array {
			arrays++
		}
	}

	if arrays >= 2 {
		for n := range 24 {
			for i, p := range params {
				choice[i] = rng.IntN(size(p))
				if p.Kind == ParamFloat64Array {
					choice[i] = n % len(arrPool)
				}
			}

			out = append(out, build(choice, true))
		}
	}

	return out
}

// program is one compiled JavaScript source with a QuickJS runtime that has
// evaluated the same source.
type program struct {
	t      *testing.T
	src    string
	module bool
	rt     *qngg.Runtime
	file   *qjsbc.File
	res    *Result
	loaded bool
}

const importedModule = "export const k = 1; export function ext(x) { return x + 1 }"

// compileJS compiles src with QuickJS, decodes it and runs unit.Compile.
func compileJS(t *testing.T, src string, module bool, opts Options) *program {
	t.Helper()

	rt, err := qngg.New(qngg.WithMaxStackSize(
		// With the default stack size, a few hundred nested JavaScript calls
		// overflow the Wasm stack of the QuickJS build and crash the process
		// (a qngg issue noted in the design review). A small limit makes
		// QuickJS throw "Maximum call stack size exceeded" instead, which
		// the harness treats as "no verdict".
		40<<10), qngg.WithModuleLoader(func(_ context.Context, name string) (string, error) {
		if name == "dep" {
			return importedModule, nil
		}

		return "", fmt.Errorf("unknown module %q", name)
	}),
	)
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}

	t.Cleanup(func() { _ = rt.Close() })

	p := &program{t: t, src: src, module: module, rt: rt}

	evalOpts := []qngg.EvalOption{qngg.WithFilename("under_test.js")}
	if module {
		evalOpts = append(evalOpts, qngg.WithModule())
	}

	prog, err := rt.Compile(src, evalOpts...)
	if err != nil {
		t.Fatalf("Compile: %v\n%s", err, src)
	}

	p.file, err = qjsbc.Decode(prog.Bytes(), qjsbc.Limits{})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	p.res, err = Compile(p.file, opts)
	if err != nil {
		t.Fatalf("unit.Compile: %v\n%s", err, src)
	}

	if len(p.res.Funcs) != len(p.res.Module.Funcs) {
		t.Fatalf("%d metas for %d functions", len(p.res.Funcs), len(p.res.Module.Funcs))
	}

	for i, f := range p.res.Module.Funcs {
		if err := ir.Verify(f, p.res.Module); err != nil {
			t.Fatalf("Verify: %v", err)
		}

		if p.res.Funcs[i].Index != i || f.Index != i {
			t.Fatalf("function %d has index %d / meta index %d", i, f.Index, p.res.Funcs[i].Index)
		}
	}

	return p
}

func (p *program) ctx() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	p.t.Cleanup(cancel)

	return ctx
}

// load evaluates the source and installs the harness in the runtime.
func (p *program) load() {
	p.t.Helper()

	if p.loaded {
		return
	}

	p.loaded = true
	ctx := p.ctx()

	if p.module {
		if err := p.rt.LoadModule(ctx, "under_test", p.src); err != nil {
			p.t.Fatalf("LoadModule: %v", err)
		}

		v, err := p.rt.Eval(ctx,
			`import * as m from "under_test"; globalThis.__m = m;`, qngg.WithFilename("glue.js"), qngg.WithModule())
		if err != nil {
			p.t.Fatalf("module glue: %v", err)
		}

		v.Free()
	} else {
		v, err := p.rt.Eval(ctx, p.src, qngg.WithFilename("under_test.js"))
		if err != nil {
			p.t.Fatalf("Eval: %v\n%s", err, p.src)
		}

		v.Free()
	}

	v, err := p.rt.Eval(ctx, harnessJS, qngg.WithFilename("harness.js"))
	if err != nil {
		p.t.Fatalf("harness: %v", err)
	}

	v.Free()
}

// meta returns the compiled function with the given public or debug name.
func (p *program) meta(name string) (FuncMeta, bool) {
	for _, m := range p.res.Funcs {
		if m.Name == name || (m.Name == "" && m.DebugName == name) {
			return m, true
		}
	}

	return FuncMeta{}, false
}

func (p *program) skipOf(name string) (Skip, bool) {
	for _, s := range p.res.Skipped {
		if s.Name == name {
			return s, true
		}
	}

	return Skip{}, false
}

// jsObs is what QuickJS observed for one tuple.
type jsObs struct {
	result string // n:<hex>, b:true, b:false, u, o:<type> or throw:<Name>
	oob    bool   // an invalid-index typed-array read happened
	// nanStore: the function stored to a[NaN]. QuickJS-NG then creates an
	// ordinary "NaN" property on the typed array (ECMAScript ignores the
	// store), which later a[NaN] reads see. The IR follows ECMAScript, so
	// such a run has no verdict.
	nanStore bool
	arrays   []string
}

// runJS calls the JavaScript function for every tuple in one Eval.
func (p *program) runJS(m FuncMeta, tuples []tuple) []jsObs {
	p.t.Helper()
	p.load()

	if len(tuples) == 0 {
		return nil
	}

	ref := m.Name
	if p.module {
		ref = "__m[" + strconv.Quote(m.Name) + "]"
	}

	parts := make([]string, len(tuples))
	for i, tp := range tuples {
		parts[i] = tp.js()
	}

	v, err := p.rt.Eval(p.ctx(), "__harness("+ref+", ["+strings.Join(parts, ",")+"])", qngg.WithFilename("call.js"))
	if err != nil {
		p.t.Fatalf("calling %s in QuickJS: %v", m.DebugName, err)
	}

	defer v.Free()

	lines := strings.Split(v.String(), "\n")
	if len(lines) != len(tuples) {
		p.t.Fatalf("harness returned %d results for %d tuples", len(lines), len(tuples))
	}

	out := make([]jsObs, len(lines))

	for i, line := range lines {
		f := strings.Split(line, "|")
		if len(f) != 3 {
			p.t.Fatalf("malformed harness line %q", line)
		}

		out[i] = jsObs{result: f[0], oob: strings.HasPrefix(f[1], "1"), nanStore: strings.HasSuffix(f[1], "q")}
		if f[2] != "" || len(tuples[i].arrays) > 0 {
			out[i].arrays = strings.Split(f[2], ";")
		}
	}

	return out
}

// interpObs is what the reference interpreter observed for one tuple.
type interpObs struct {
	result  string
	bail    ir.BailCode
	limit   bool // step or depth limit: no verdict
	arrays  []string
	numeric []float64 // the numeric arguments, to bound QuickJS run time
}

func (p *program) runInterp(m FuncMeta, tp tuple) interpObs {
	p.t.Helper()

	arrays := make([][]float64, len(tp.arrays))
	for i, a := range tp.arrays {
		arrays[i] = append([]float64(nil), a...)
	}

	args := make([]irinterp.Arg, len(tp.args))

	var obs interpObs

	for i, a := range tp.args {
		if a.isArr {
			args[i] = irinterp.Array(arrays[a.arr])
		} else {
			args[i] = irinterp.Num(a.num)
			obs.numeric = append(obs.numeric, a.num)
		}
	}

	r, err := irinterp.Run(p.res.Module, m.Index, args, irinterp.Limits{MaxSteps: 200_000, MaxDepth: 150})

	var bail *irinterp.BailError

	switch {
	case err == nil:
		switch r.Kind {
		case ir.KindNumber:
			obs.result = "n:" + hexNum(r.Num)
		case ir.KindBool:
			obs.result = "b:" + strconv.FormatBool(r.Bool)
		default:
			obs.result = "u"
		}
	case errors.As(err, &bail):
		obs.bail = bail.Code
	case errors.Is(err, irinterp.ErrStepLimit), errors.Is(err, irinterp.ErrDepthLimit):
		obs.limit = true
	default:
		p.t.Fatalf("irinterp.Run(%s%v): %v", m.DebugName, tp, err)
	}

	for k, a := range arrays {
		obs.arrays = append(obs.arrays, hexArray(a))

		// The reference interpreter writes through any array parameter, so
		// ParamInfo.Mutated is checked here: an array whose bytes changed
		// (even in a run that bailed later) must be passed in at least one
		// parameter reported as mutated, or the caller would not copy the
		// writes back.
		if obs.arrays[k] != hexArray(tp.arrays[k]) && !mutatedParam(m, tp, k) {
			p.t.Errorf("%s%v: array %d was written, but no parameter holding it is reported as Mutated (%s)",
				m.DebugName, tp, k, paramString(m.Params))
		}
	}

	return obs
}

// mutatedParam reports whether array k of the tuple is passed in a
// parameter that the metadata reports as mutated.
func mutatedParam(m FuncMeta, tp tuple, k int) bool {
	for i, a := range tp.args {
		if a.isArr && a.arr == k && i < len(m.Params) && m.Params[i].Mutated {
			return true
		}
	}

	return false
}

// sameNum compares two hex-encoded numbers bit-exactly ("nan" for any NaN).
// Host math is bit-identical to QuickJS (package jsmath), so no op needs a
// tolerance.
func sameNum(a, b string) bool { return a == b }

func sameResult(a, b string) bool {
	if strings.HasPrefix(a, "n:") && strings.HasPrefix(b, "n:") {
		return sameNum(a[2:], b[2:])
	}

	return a == b
}

func sameArrays(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		xs, ys := strings.Split(a[i], ","), strings.Split(b[i], ",")
		if len(xs) != len(ys) {
			return false
		}

		for j := range xs {
			if !sameNum(xs[j], ys[j]) {
				return false
			}
		}
	}

	return true
}

// boundedArgs reports whether QuickJS is sure to finish quickly on the
// tuple even though the interpreter stopped early at a bail.
func boundedArgs(nums []float64) bool {
	for _, x := range nums {
		if !math.IsNaN(x) && math.Abs(x) > 4096 {
			return false
		}
	}

	return true
}

// diffStats counts what a differential run covered.
type diffStats struct {
	compared, bails, limits int
}

// diff runs the differential comparison for one compiled function.
func (p *program) diff(m FuncMeta, tuples []tuple) diffStats {
	p.t.Helper()

	var (
		stats   diffStats
		kept    []tuple
		interps []interpObs
	)

	for _, tp := range tuples {
		obs := p.runInterp(m, tp)

		switch {
		case obs.limit, obs.bail == ir.BailMemoryLimit:
			stats.limits++

			continue
		case obs.bail == ir.BailOutOfBounds && !boundedArgs(obs.numeric):
			stats.limits++

			continue
		}

		kept = append(kept, tp)
		interps = append(interps, obs)
	}

	for i, js := range p.runJS(m, kept) {
		got, tp := interps[i], kept[i]
		where := fmt.Sprintf("%s%v", m.DebugName, tp)

		if js.nanStore || js.result == "stack" {
			stats.limits++

			continue
		}

		switch got.bail {
		case ir.BailNone:
			stats.compared++

			if !sameResult(got.result, js.result) {
				p.t.Errorf("%s: IR returns %s, QuickJS %s", where, got.result, js.result)
			} else if !sameArrays(got.arrays, js.arrays) {
				p.t.Errorf("%s: arrays after the call: IR %v, QuickJS %v", where, got.arrays, js.arrays)
			}
		case ir.BailRangeError:
			stats.bails++

			if js.result != "throw:RangeError" {
				p.t.Errorf("%s: IR bails with RangeError, QuickJS gives %s", where, js.result)
			}
		case ir.BailTDZ:
			stats.bails++

			if js.result != "throw:ReferenceError" {
				p.t.Errorf("%s: IR bails with TDZ, QuickJS gives %s", where, js.result)
			}
		case ir.BailOutOfBounds:
			stats.bails++

			if !js.oob {
				p.t.Errorf("%s: IR bails out of bounds, but QuickJS (%s) read no invalid index", where, js.result)
			}
		default:
			p.t.Errorf("%s: unexpected bail code %d", where, got.bail)
		}
	}

	return stats
}

// diffAll runs diff for every compiled function that JavaScript can call.
func (p *program) diffAll() diffStats {
	p.t.Helper()

	var total diffStats

	for _, m := range p.res.Funcs {
		if m.Binding == BindInternal {
			continue
		}

		s := p.diff(m, genTuples(m.Params, m.DebugName))
		total.compared += s.compared
		total.bails += s.bails
		total.limits += s.limits
	}

	return total
}

// Expected outcomes.

type want struct {
	skip    SkipCode // non-zero: must be skipped with this code
	params  string   // one letter per parameter: N number, A array, M mutated array, I ignored
	result  ir.Kind
	binding BindingKind
	anyBind bool
}

func compiled(params string, result ir.Kind) want {
	return want{params: params, result: result, anyBind: true}
}

func compiledAs(binding BindingKind, params string, result ir.Kind) want {
	return want{params: params, result: result, binding: binding}
}

func skipped(code SkipCode) want { return want{skip: code} }

func paramString(ps []ParamInfo) string {
	var sb strings.Builder

	for _, p := range ps {
		switch {
		case p.Kind == ParamNumber:
			sb.WriteByte('N')
		case p.Kind == ParamIgnored:
			sb.WriteByte('I')
		case p.Mutated:
			sb.WriteByte('M')
		default:
			sb.WriteByte('A')
		}
	}

	return sb.String()
}

// check asserts the exact compile outcome of every named function.
func (p *program) check(wants map[string]want) {
	p.t.Helper()

	for name, w := range wants {
		m, isCompiled := p.meta(name)
		s, isSkipped := p.skipOf(name)

		switch {
		case w.skip != 0:
			if isCompiled {
				p.t.Errorf("%s: compiled (%s -> kind %d), want skip code %d", name, paramString(m.Params), m.Result, w.skip)
			} else if !isSkipped {
				p.t.Errorf("%s: neither compiled nor reported as skipped", name)
			} else if s.Code != w.skip {
				p.t.Errorf("%s: skipped with code %d (%s), want code %d", name, s.Code, s.Detail, w.skip)
			}
		case !isCompiled:
			if isSkipped {
				p.t.Errorf("%s: skipped with code %d at pc %d (%s), want compiled", name, s.Code, s.PC, s.Detail)
			} else {
				p.t.Errorf("%s: not a candidate, want compiled", name)
			}
		default:
			if got := paramString(m.Params); got != w.params {
				p.t.Errorf("%s: params %s, want %s", name, got, w.params)
			}

			if m.Result != w.result {
				p.t.Errorf("%s: result kind %d, want %d", name, m.Result, w.result)
			}

			if !w.anyBind && m.Binding != w.binding {
				p.t.Errorf("%s: binding %d, want %d", name, m.Binding, w.binding)
			}
		}
	}

	// Nothing else may be exposed: a name that is not expected (the inner
	// name of a function expression, a nested function) is a failure.
	for _, m := range p.res.Funcs {
		name := m.Name
		if name == "" {
			name = m.DebugName // internal functions have no public name
		}

		if _, ok := wants[name]; !ok {
			p.t.Errorf("%s: compiled (%s -> kind %d), but not expected at all", name, paramString(m.Params), m.Result)
		}

		for _, pi := range m.Params {
			if pi.Kind == ParamFloat64Array && !m.UsesMemory {
				p.t.Errorf("%s: has an array parameter but UsesMemory is false", m.Name)
			}
		}
	}

	for _, s := range p.res.Skipped {
		if _, ok := wants[s.Name]; !ok {
			p.t.Errorf("%s: reported as skipped (code %d: %s), but not expected at all", s.Name, s.Code, s.Detail)
		}
	}
}

// irText renders the whole module, for failure messages.
func (p *program) irText() string {
	var sb strings.Builder

	for _, f := range p.res.Module.Funcs {
		sb.WriteString(ir.Format(f))
	}

	for _, s := range p.res.Skipped {
		fmt.Fprintf(&sb, "skipped %s: code %d at pc %d: %s\n", s.Name, s.Code, s.PC, s.Detail)
	}

	return sb.String()
}

// progCase is one table entry: a source, the exact outcomes it must have,
// and (unless noDiff) a differential run of everything that compiled.
type progCase struct {
	name   string
	src    string
	module bool
	opts   Options
	want   map[string]want
	noDiff bool
}

func runCases(t *testing.T, cases []progCase) {
	t.Helper()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := compileJS(t, tc.src, tc.module, tc.opts)
			p.check(tc.want)

			if !tc.noDiff {
				stats := p.diffAll()
				t.Logf("differential: %d compared, %d bails checked, %d without verdict",
					stats.compared, stats.bails, stats.limits)

				if stats.compared+stats.bails == 0 && len(p.res.Funcs) > 0 {
					t.Errorf("the differential run checked nothing")
				}
			}

			if t.Failed() {
				t.Logf("source:\n%s\nIR:\n%s", tc.src, p.irText())
			}
		})
	}
}
