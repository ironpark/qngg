package seamtest

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/irinterp"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/unit"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
)

// program is one corpus entry: a script (or ES module) whose compiled
// functions are executed through both Wasmtime and irinterp.
type program struct {
	name   string
	src    string
	module bool
}

// corpus covers the shapes the seam must agree on: every parameter and
// result kind, ignored parameters, Bool and array phis, calls with every
// result kind, (self and mutual) tail calls, bails, allocation in loops,
// every element kind, Math, and module-level bindings.
var corpus = []program{
	{name: "arith", src: `
		function add(a, b) { return a + b; }
		function poly(x) { return ((3 * x - 2) * x + 7) / (x - 1.5); }
		function ints(a, b) { return ((a | 0) + (b >>> 3)) ^ (a << 2) ^ ~b; }
		function rem(a, b) { return a % b; }
		function powr(a, b) { return a ** b; }
		function neg(a) { return -a; }`},
	{name: "compare", src: `
		function lt(a, b) { return a < b; }
		function eq(a, b) { return a === b; }
		function ne(a, b) { return a != b; }
		function notx(a) { return !a; }
		function nan(a) { return Number.isNaN(a); }
		function fin(a) { return Number.isFinite(a); }
		function sel(a, b) { return (a > b) ? a : b; }
		function boolphi(a) { let f = a > 0; if (a > 10) f = a < 20; return f; }`},
	{name: "undefRet", src: `
		function nothing(a) { if (a > 0) return; }
		function fill(arr, v) { for (let i = 0; i < arr.length; i++) arr[i] = v; }
		function callsNothing(a) { nothing(a); return a + 1; }`},
	{name: "ignored", src: `
		function first(a, b, c) { return a; }
		function third(a, b, c) { return c * 2; }
		function useFirst(x) { return first(x, 1, 2) + third(9, 9, x); }`},
	{name: "loops", src: `
		function sum(n) { let s = 0; for (let i = 0; i < n; i++) s += i; return s; }
		function swap(n) { let a = 1, b = 2; for (let i = 0; i < n; i++) { const t = a; a = b; b = t; } return a * 10 + b; }
		function rot3(n) { let a = 1, b = 2, c = 3; for (let i = 0; i < n; i++) { const t = a; a = b; b = c; c = t; } return a * 100 + b * 10 + c; }
		function nested(n, m) {
			let s = 0;
			outer: for (let i = 0; i < n; i++) {
				for (let j = 0; j < m; j++) {
					if (j > i) continue outer;
					if (i * j > 50) break outer;
					s += i * j;
				}
			}
			return s;
		}
		function whileDo(n) { let i = 0, s = 0; do { s += i; i++; } while (i < n && s < 1000); return s; }
		function collatz(n) { let c = 0; while (n > 1 && c < 1000) { n = (n % 2 === 0) ? n / 2 : 3 * n + 1; c++; } return c; }`},
	{name: "recursion", src: `
		function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2); }
		function fact(n, acc) { if (n <= 1) return acc; return fact(n - 1, acc * n); }
		function isEven(n) { if (n <= 0) return n === 0; return isOdd(n - 1); }
		function isOdd(n) { if (n <= 0) return false; return isEven(n - 1); }
		function gcd(a, b) { return b === 0 ? a : gcd(b, a % b); }
		function ack(m, n) { if (m === 0) return n + 1; if (n === 0) return ack(m - 1, 1); return ack(m - 1, ack(m, n - 1)); }`},
	{name: "math", src: `
		function hyp(a, b) { return Math.sqrt(a * a + b * b); }
		function rnd(a) { return Math.round(a) + Math.floor(a) * 2 + Math.ceil(a) * 4 + Math.trunc(a) * 8; }
		function mm(a, b, c) { return Math.max(a, b, c) - Math.min(a, b); }
		function misc(a, b) { return Math.abs(a) + Math.sign(b) + Math.fround(a) + Math.imul(a, b) + Math.clz32(b); }
		function trig(a) { return Math.sin(a) + Math.cos(a) * Math.atan2(a, 2) + Math.exp(a / 100) + Math.log(Math.abs(a) + 1); }
		function rounding(a) { return Math.round(a); }`},
	{name: "arrays", src: `
		function sumArr(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s; }
		function scale(a, k) { for (let i = 0; i < a.length; i++) a[i] *= k; return a.length; }
		function dot(a, b) { let s = 0; const n = Math.min(a.length, b.length); for (let i = 0; i < n; i++) s += a[i] * b[i]; return s; }
		function oob(a, i) { return a[i] + 1; }
		function oobRet(a, i) { return a[i]; }
		function store(a, i, v) { a[i] = v; return a[0]; }
		function pick(a, b, f) { const t = f > 0 ? a : b; return t[0]; }
		function copyInto(dst, src) { for (let i = 0; i < dst.length && i < src.length; i++) dst[i] = src[i] * 2; }`},
	{name: "alloc", src: `
		function mk(n) { const a = new Float64Array(n); for (let i = 0; i < n; i++) a[i] = i * 0.5; let s = 0; for (let i = 0; i < n; i++) s += a[i]; return s; }
		function loopAlloc(n) { let s = 0; for (let k = 0; k < n; k++) { const t = new Float64Array(1024); t[k & 1023] = k; s += t[k & 1023]; } return s; }
		function kinds(x) {
			const a = new Int8Array(1), b = new Uint8Array(1), c = new Uint8ClampedArray(1);
			const d = new Int16Array(1), e = new Uint16Array(1), f = new Int32Array(1);
			const g = new Uint32Array(1), h = new Float32Array(1), i = new Float64Array(1);
			a[0] = x; b[0] = x; c[0] = x; d[0] = x; e[0] = x; f[0] = x; g[0] = x; h[0] = x; i[0] = x;
			return a[0] + b[0] * 2 + c[0] * 3 + d[0] * 5 + e[0] * 7 + f[0] * 11 + g[0] * 13 + h[0] * 17 + i[0] * 19;
		}
		function clamp(x) { const c = new Uint8ClampedArray(1); c[0] = x; return c[0]; }
		function badLen(n) { const a = new Float64Array(n); return a.length; }
		function sieve(n) {
			if (n > 100000) return -1;
			const p = new Uint8Array(n + 1); let c = 0;
			for (let i = 2; i <= n; i++) { if (p[i] === 0) { c++; for (let j = i * 2; j <= n; j += i) p[j] = 1; } }
			return c;
		}`},
	{name: "tdz", src: `
		function tdz(a) { if (a > 0) { return x + 1; } let x = a; return x; }`},
	{name: "consts", src: `
		const K = 3;
		const NEG = -2.5;
		function useK(a) { return a * K + NEG; }
		const helper = function inner(a) { return a * 2; };
		function useHelper(a) { return helper(a) + 1; }`},
	{name: "esm", module: true, src: `
		function sq(x) { return x * x; }
		export function sumSq(a, b) { return sq(a) + sq(b); }
		function tri(n) { let s = 0; for (let i = 1; i <= n; i++) s += i; return s; }
		export { tri as triangle };`},
}

var numPool = []float64{
	0, math.Copysign(0, -1), math.NaN(), math.Inf(1), math.Inf(-1),
	-0.5, 0.49999999999999994, 1.5, 2.5, -1, 1, 2, 3, 7, 10, 25, -7.25,
	1 << 31, 1 << 32, 1<<52 + 1, 1 << 63, 1e20, 1e22, 1e-300, 1023, 1024,
}

var arrPool = [][]float64{
	{},
	{1, 2, 3},
	{math.Copysign(0, -1), math.NaN(), math.Inf(1), 0.5, -3},
	{1.5, -2.25, 1e20, 4, 5, 6, 7, 8},
}

// limits for the interpreter; a step or depth limit there means no verdict.
var interpLimits = irinterp.Limits{MaxSteps: 300_000, MaxDepth: 2_000}

const memoryLimitBytes = 64 << 20

// stats counts verdicts across the whole run.
type stats struct {
	compared, noVerdict, skipped, compiled int
}

func TestSeam(t *testing.T) {
	if err := wasmtime.LoadError(); err != nil {
		t.Skipf("wasmtime unavailable: %v", err)
	}

	rt, err := qngg.New()
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	eng, linker := newEngine(t)

	var st stats

	for _, p := range corpus {
		t.Run(p.name, func(t *testing.T) { runProgram(t, rt, eng, linker, p, &st) })
	}

	t.Logf("compiled %d functions, skipped %d; %d executions compared, %d without verdict",
		st.compiled, st.skipped, st.compared, st.noVerdict)

	if st.compared == 0 {
		t.Fatal("no execution was compared")
	}
}

func newEngine(t *testing.T) (*wasmtime.Engine, *wasmtime.Linker) {
	t.Helper()

	cfg := wasmengine.NewConfig()
	cfg.SetEpochInterruption(true)
	cfg.SetWasmBulkMemory(true)
	cfg.SetWasmTailCall(true)
	eng := wasmtime.NewEngineWithConfig(cfg)
	linker := wasmtime.NewLinker(eng)

	f64 := wasmtime.NewValType(wasmtime.KindF64)
	i32 := wasmtime.NewValType(wasmtime.KindI32)

	for _, h := range wasmgen.Hosts {
		var (
			ft *wasmtime.FuncType
			fn func(*wasmtime.Caller, []wasmtime.ValRaw) *wasmtime.Trap
		)

		switch {
		case h.F1 != nil:
			f := h.F1
			ft = wasmtime.NewFuncType([]*wasmtime.ValType{f64}, []*wasmtime.ValType{f64})
			fn = func(_ *wasmtime.Caller, v []wasmtime.ValRaw) *wasmtime.Trap {
				v[0] = rawF64(f(getF64(v[0])))
				return nil
			}
		case h.F2 != nil:
			f := h.F2
			ft = wasmtime.NewFuncType([]*wasmtime.ValType{f64, f64}, []*wasmtime.ValType{f64})
			fn = func(_ *wasmtime.Caller, v []wasmtime.ValRaw) *wasmtime.Trap {
				v[0] = rawF64(f(getF64(v[0]), getF64(v[1])))
				return nil
			}
		case h.I1 != nil:
			f := h.I1
			ft = wasmtime.NewFuncType([]*wasmtime.ValType{f64}, []*wasmtime.ValType{i32})
			fn = func(_ *wasmtime.Caller, v []wasmtime.ValRaw) *wasmtime.Trap {
				v[0] = wasmtime.ValRawI32(f(getF64(v[0])))
				return nil
			}
		default:
			t.Fatalf("host %s has no implementation", h.Name)
		}

		if err := linker.FuncNewUnchecked(wasmgen.ImportModule, h.Name, ft, fn); err != nil {
			t.Fatalf("define host %s: %v", h.Name, err)
		}
	}

	return eng, linker
}

func rawF64(x float64) wasmtime.ValRaw { return wasmtime.ValRawI64(int64(math.Float64bits(x))) }

func getF64(v wasmtime.ValRaw) float64 { return math.Float64frombits(uint64(v.I64())) }

func runProgram(t *testing.T, rt *qngg.Runtime, eng *wasmtime.Engine, linker *wasmtime.Linker, p program, st *stats) {
	opts := []qngg.EvalOption{qngg.WithFilename(p.name + ".js")}
	if p.module {
		opts = append(opts, qngg.WithModule())
	}

	prog, err := rt.Compile(p.src, opts...)
	if err != nil {
		t.Fatalf("qngg compile: %v", err)
	}

	file, err := qjsbc.Decode(prog.Bytes(), qjsbc.Limits{})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	res, err := unit.Compile(file, unit.Options{})
	if err != nil {
		t.Fatalf("unit.Compile: %v", err)
	}

	for _, s := range res.Skipped {
		t.Logf("skipped %s: code %d pc %d: %s", s.Name, s.Code, s.PC, s.Detail)
	}

	st.skipped += len(res.Skipped)

	if res.Module == nil || len(res.Module.Funcs) == 0 {
		return
	}

	st.compiled += len(res.Funcs)

	out, err := wasmgen.Emit(res.Module)
	if err != nil {
		t.Fatalf("wasmgen.Emit: %v", err)
	}

	mod, err := wasmtime.NewModule(eng, out.Wasm)
	if err != nil {
		t.Fatalf("wasmtime rejects the generated module: %v", err)
	}
	defer mod.Close()

	for _, fm := range res.Funcs {
		t.Run(fm.Name, func(t *testing.T) {
			if fm.Index < 0 || fm.Index >= len(res.Module.Funcs) {
				t.Fatalf("FuncMeta.Index %d out of range", fm.Index)
			}

			f := res.Module.Funcs[fm.Index]
			if f.Index != fm.Index {
				t.Fatalf("Module.Funcs[%d].Index = %d", fm.Index, f.Index)
			}

			checkMeta(t, fm, f)

			h := newHarness(t, eng, linker, mod)
			for _, args := range argTuples(f, fm.Name) {
				compareOne(t, h, res.Module, f, args, st)
			}
		})
	}
}

// checkMeta checks that FuncMeta agrees with the IR signature it describes.
func checkMeta(t *testing.T, fm unit.FuncMeta, f *ir.Func) {
	t.Helper()

	if len(fm.Params) != len(f.Params) {
		t.Fatalf("FuncMeta has %d params, IR has %d", len(fm.Params), len(f.Params))
	}

	for i, p := range fm.Params {
		want := map[unit.ParamKind]ir.Kind{
			unit.ParamNumber:       ir.KindNumber,
			unit.ParamFloat64Array: ir.KindArray,
			unit.ParamIgnored:      ir.KindIgnored,
		}[p.Kind]

		if f.Params[i].Kind != want {
			t.Errorf("param %d: FuncMeta kind %d, IR type %v", i, p.Kind, f.Params[i])
		}

		if want == ir.KindArray && f.Params[i].Elem != ir.ElemFloat64 {
			t.Errorf("param %d: array param of element %v", i, f.Params[i].Elem)
		}
	}

	if fm.Result != f.Result.Kind {
		t.Errorf("FuncMeta result %v, IR result %v", fm.Result, f.Result)
	}
}

// argTuples returns argument lists for f: every pool value in every Number
// position at once, plus a deterministic random sample, plus an aliased
// tuple when f has two or more array parameters.
func argTuples(f *ir.Func, seedName string) [][]any {
	var seed uint64
	for _, c := range seedName {
		seed = seed*131 + uint64(c)
	}

	r := rand.New(rand.NewPCG(seed, 0x5eed))

	pick := func(uniform int) []any {
		args := make([]any, len(f.Params))

		for i, p := range f.Params {
			switch p.Kind {
			case ir.KindNumber:
				if uniform >= 0 {
					args[i] = numPool[uniform%len(numPool)]
				} else {
					args[i] = numPool[r.IntN(len(numPool))]
				}
			case ir.KindArray:
				args[i] = slices.Clone(arrPool[r.IntN(len(arrPool))])
			default:
				args[i] = nil
			}
		}

		return args
	}

	var out [][]any
	for i := range numPool {
		out = append(out, pick(i))
	}

	for range 60 {
		out = append(out, pick(-1))
	}

	arrays := 0
	for _, p := range f.Params {
		if p.Kind == ir.KindArray {
			arrays++
		}
	}

	if arrays >= 2 {
		args := pick(-1)
		shared := slices.Clone(arrPool[3])

		for i, p := range f.Params {
			if p.Kind == ir.KindArray {
				args[i] = shared
			}
		}

		out = append(out, args)
	}

	return out
}

// harness is one Wasmtime instance of a generated module.
type harness struct {
	store *wasmtime.Store
	inst  *wasmtime.Instance
	mem   *wasmtime.Memory
	heap  *wasmtime.Global
	bail  *wasmtime.Global
	eng   *wasmtime.Engine
}

func newHarness(t *testing.T, eng *wasmtime.Engine, linker *wasmtime.Linker, mod *wasmtime.Module) *harness {
	t.Helper()

	store := wasmtime.NewStore(eng)
	store.Limiter(memoryLimitBytes, -1, -1, -1, -1)
	store.SetEpochDeadline(1)
	store.SetEpochDeadlineCallback(func() (uint64, error) {
		return 0, errors.New("seamtest: watchdog: execution took too long")
	})

	inst, err := linker.Instantiate(store, mod)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}

	get := func(name string) *wasmtime.Extern {
		ex := inst.GetExport(store, name)
		if ex == nil {
			t.Fatalf("missing export %s", name)
		}

		return ex
	}

	return &harness{
		store: store, inst: inst, eng: eng,
		mem:  get(wasmgen.ExportMemory).Memory(),
		heap: get(wasmgen.ExportHeap).Global(),
		bail: get(wasmgen.ExportBail).Global(),
	}
}

// wasmOutcome is the observable result of one Wasm call.
type wasmOutcome struct {
	num      float64
	boolean  bool
	trapped  bool
	bail     int32
	overflow bool
	arrays   [][]float64
}

// call stages args (arrays at HeapBase, identical slices aliased), calls
// export f<idx> and returns the outcome with the arrays read back.
func (h *harness) call(t *testing.T, f *ir.Func, args []any) wasmOutcome {
	t.Helper()

	if err := h.heap.Set(h.store, wasmtime.ValI32(wasmgen.HeapBase)); err != nil {
		t.Fatal(err)
	}

	if err := h.bail.Set(h.store, wasmtime.ValI32(0)); err != nil {
		t.Fatal(err)
	}

	type staged struct {
		ptr int32
		arr []float64
	}

	var (
		raws   []wasmtime.ValRaw
		stages []staged
	)

	next := int64(wasmgen.HeapBase)

	for i, p := range f.Params {
		switch p.Kind {
		case ir.KindNumber:
			raws = append(raws, rawF64(args[i].(float64)))
		case ir.KindArray:
			arr := args[i].([]float64)
			ptr := int32(-1)

			for _, s := range stages {
				if len(arr) > 0 && len(s.arr) > 0 && &s.arr[0] == &arr[0] {
					ptr = s.ptr
				}
			}

			if ptr < 0 {
				ptr = int32(next)
				stages = append(stages, staged{ptr: ptr, arr: arr})
				next += int64(len(arr)) * 8
			}

			raws = append(raws, wasmtime.ValRawI32(ptr), wasmtime.ValRawI32(int32(len(arr))))
		}
	}

	for int64(h.mem.DataSize(h.store)) < next {
		if _, err := h.mem.Grow(h.store, 1); err != nil {
			t.Fatal(err)
		}
	}

	data := h.mem.UnsafeData(h.store)
	for _, s := range stages {
		for j, x := range s.arr {
			putF64(data[int(s.ptr)+8*j:], x)
		}
	}

	if err := h.heap.Set(h.store, wasmtime.ValI32(int32(next))); err != nil {
		t.Fatal(err)
	}

	if len(raws) == 0 {
		raws = make([]wasmtime.ValRaw, 1)
	}

	fn := h.inst.GetFunc(h.store, wasmgen.FuncExportName(f.Index))
	if fn == nil {
		t.Fatalf("missing export %s", wasmgen.FuncExportName(f.Index))
	}

	watchdog := time.AfterFunc(10*time.Second, h.eng.IncrementEpoch)
	err := fn.CallUnchecked(h.store, raws)
	watchdog.Stop()

	var out wasmOutcome

	if err != nil {
		var tr *wasmtime.Trap
		if !errors.As(err, &tr) {
			t.Fatalf("%s: call failed without a trap: %v", describeArgs(args), err)
		}

		if c := tr.Code(); c != nil && *c == wasmtime.StackOverflow {
			out.overflow = true
		}

		if strings.Contains(err.Error(), "watchdog") {
			t.Fatalf("Wasm call did not finish within 10s")
		}

		out.trapped = true
		out.bail = h.bail.Get(h.store).I32()

		return out
	}

	switch f.Result.Kind {
	case ir.KindNumber:
		out.num = getF64(raws[0])
	case ir.KindBool:
		v := raws[0].I32()
		if v != 0 && v != 1 {
			t.Errorf("Bool result is %d, not 0 or 1", v)
		}

		out.boolean = v != 0
	}

	data = h.mem.UnsafeData(h.store)
	for i, p := range f.Params {
		if p.Kind != ir.KindArray {
			continue
		}

		arr := args[i].([]float64)
		ptr := int32(-1)

		for _, s := range stages {
			if len(arr) > 0 && len(s.arr) > 0 && &s.arr[0] == &arr[0] {
				ptr = s.ptr
			}
		}

		got := make([]float64, len(arr))
		for j := range got {
			got[j] = getF64le(data[int(ptr)+8*j:])
		}

		out.arrays = append(out.arrays, got)
	}

	return out
}

func putF64(b []byte, x float64) {
	u := math.Float64bits(x)
	for i := range 8 {
		b[i] = byte(u >> (8 * i))
	}
}

func getF64le(b []byte) float64 {
	var u uint64
	for i := range 8 {
		u |= uint64(b[i]) << (8 * i)
	}

	return math.Float64frombits(u)
}

// sameValue is Object.is on numbers: NaNs are equal, ±0 differ.
func sameValue(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}

	return math.Float64bits(a) == math.Float64bits(b)
}

// cloneArgs deep-copies args, preserving aliasing between identical slices.
func cloneArgs(args []any) []any {
	out := make([]any, len(args))
	seen := map[*float64][]float64{}

	for i, a := range args {
		arr, ok := a.([]float64)
		if !ok {
			out[i] = a
			continue
		}

		if len(arr) == 0 {
			out[i] = []float64{}
			continue
		}

		if c, ok := seen[&arr[0]]; ok {
			out[i] = c
			continue
		}

		c := slices.Clone(arr)
		seen[&arr[0]] = c
		out[i] = c
	}

	return out
}

func compareOne(t *testing.T, h *harness, mod *ir.Module, f *ir.Func, args []any, st *stats) {
	t.Helper()

	interpArgs := cloneArgs(args)
	iargs := make([]irinterp.Arg, len(interpArgs))

	for i, a := range interpArgs {
		switch v := a.(type) {
		case float64:
			iargs[i] = irinterp.Num(v)
		case []float64:
			iargs[i] = irinterp.Array(v)
		default:
			iargs[i] = irinterp.Num(0)
		}
	}

	want, ierr := irinterp.Run(mod, f.Index, iargs, interpLimits)

	if errors.Is(ierr, irinterp.ErrStepLimit) || errors.Is(ierr, irinterp.ErrDepthLimit) {
		st.noVerdict++
		return
	}

	var bail *irinterp.BailError
	if ierr != nil && !errors.As(ierr, &bail) {
		t.Fatalf("irinterp rejects the module: %v\n%s", ierr, ir.Format(f))
	}

	// irinterp never reclaims arena space, so its memory-limit bail is no
	// verdict: Wasm resets the arena per loop iteration and may legitimately
	// run on (forever, for an unbounded allocating loop).
	if bail != nil && bail.Code == ir.BailMemoryLimit {
		st.noVerdict++
		return
	}

	wasmArgs := cloneArgs(args)
	got := h.call(t, f, wasmArgs)

	desc := describeArgs(args)

	if got.overflow && bail == nil {
		st.noVerdict++
		return
	}

	if bail != nil {
		if !got.trapped || got.bail != int32(bail.Code) {
			t.Errorf("%s: irinterp bails with code %d, Wasm trapped=%v bail=%d", desc, bail.Code, got.trapped, got.bail)
		} else {
			st.compared++
		}

		return
	}

	if got.trapped {
		t.Errorf("%s: irinterp returns %v, Wasm traps with bail=%d overflow=%v\n%s", desc, want, got.bail, got.overflow, ir.Format(f))
		return
	}

	switch want.Kind {
	case ir.KindNumber:
		if !sameValue(want.Num, got.num) {
			t.Errorf("%s: irinterp %v (%#x), Wasm %v (%#x)\n%s", desc, want.Num, math.Float64bits(want.Num),
				got.num, math.Float64bits(got.num), ir.Format(f))
		}
	case ir.KindBool:
		if want.Bool != got.boolean {
			t.Errorf("%s: irinterp %v, Wasm %v", desc, want.Bool, got.boolean)
		}
	}

	ai := 0

	for i, p := range f.Params {
		if p.Kind != ir.KindArray {
			continue
		}

		w := interpArgs[i].([]float64)
		g := got.arrays[ai]
		ai++

		for j := range w {
			if !sameValue(w[j], g[j]) {
				t.Errorf("%s: array param %d element %d: irinterp %v, Wasm %v", desc, i, j, w[j], g[j])
				break
			}
		}
	}

	st.compared++
}

func describeArgs(args []any) string {
	parts := make([]string, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case nil:
			parts[i] = "_"
		default:
			parts[i] = fmt.Sprint(v)
		}
	}

	return "(" + strings.Join(parts, ", ") + ")"
}
