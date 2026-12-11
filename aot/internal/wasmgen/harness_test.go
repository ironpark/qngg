package wasmgen_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/irinterp"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// The execution harness: Emit → Wasmtime (the engine features the runtime
// enables, every Host defined once with FuncNewUnchecked) → CallUnchecked,
// compared with irinterp.Run on the same IR.

var (
	engineOnce sync.Once
	engineErr  error
	testEng    *wasmtime.Engine
	testLinker *wasmtime.Linker
)

// epochTick is the watchdog period; a call may run for callTicks ticks.
const (
	epochTick = 10 * time.Millisecond
	callTicks = 3000 // 30 s
)

func engine(t testing.TB) (*wasmtime.Engine, *wasmtime.Linker) {
	t.Helper()

	engineOnce.Do(func() {
		if engineErr = wasmtime.LoadError(); engineErr != nil {
			return
		}

		cfg := wasmengine.NewConfig()
		cfg.SetEpochInterruption(true)
		cfg.SetWasmBulkMemory(true)
		cfg.SetWasmTailCall(true)
		cfg.SetWasmSIMD(true)
		// The contract promises single-result blocks and functions only.
		cfg.SetWasmMultiValue(false)
		testEng = wasmtime.NewEngineWithConfig(cfg)
		testLinker = wasmtime.NewLinker(testEng)

		for _, h := range wasmgen.Hosts {
			if err := defineHost(testLinker, h); err != nil {
				engineErr = err

				return
			}
		}

		// Watchdog: a miscompiled infinite loop fails instead of hanging.
		go func() {
			for range time.Tick(epochTick) {
				testEng.IncrementEpoch()
			}
		}()
	})

	if engineErr != nil {
		t.Fatalf("engine: %v", engineErr)
	}

	return testEng, testLinker
}

func valTypes(ts []wasmgen.ValType) []*wasmtime.ValType {
	out := make([]*wasmtime.ValType, len(ts))

	for i, v := range ts {
		switch v {
		case wasmgen.I32:
			out[i] = wasmtime.NewValType(wasmtime.KindI32)
		case wasmgen.I64:
			out[i] = wasmtime.NewValType(wasmtime.KindI64)
		case wasmgen.F32:
			out[i] = wasmtime.NewValType(wasmtime.KindF32)
		default:
			out[i] = wasmtime.NewValType(wasmtime.KindF64)
		}
	}

	return out
}

func rawF64(x float64) wasmtime.ValRaw  { return wasmtime.ValRawI64(int64(math.Float64bits(x))) }
func fromRaw(v wasmtime.ValRaw) float64 { return math.Float64frombits(uint64(v.I64())) }

func defineHost(l *wasmtime.Linker, h wasmgen.Host) error {
	ty := wasmtime.NewFuncType(valTypes(h.Sig.Params), valTypes(h.Sig.Results))

	var fn func(*wasmtime.Caller, []wasmtime.ValRaw) *wasmtime.Trap

	switch {
	case h.F1 != nil:
		f := h.F1
		fn = func(_ *wasmtime.Caller, a []wasmtime.ValRaw) *wasmtime.Trap {
			a[0] = rawF64(f(fromRaw(a[0])))

			return nil
		}
	case h.F2 != nil:
		f := h.F2
		fn = func(_ *wasmtime.Caller, a []wasmtime.ValRaw) *wasmtime.Trap {
			a[0] = rawF64(f(fromRaw(a[0]), fromRaw(a[1])))

			return nil
		}
	case h.I1 != nil:
		f := h.I1
		fn = func(_ *wasmtime.Caller, a []wasmtime.ValRaw) *wasmtime.Trap {
			a[0] = wasmtime.ValRawI32(f(fromRaw(a[0])))

			return nil
		}
	default:
		return fmt.Errorf("host %s has no implementation", h.Name)
	}

	return l.FuncNewUnchecked(wasmgen.ImportModule, h.Name, ty, fn)
}

// instance is one instantiated module.
type instance struct {
	mod   *ir.Module
	out   *wasmgen.Output
	store *wasmtime.Store
	mem   *wasmtime.Memory
	heap  *wasmtime.Global
	bail  *wasmtime.Global
	funcs []*wasmtime.Func
	enter *wasmtime.Func
}

// defaultMemLimit is the Store.Limiter memory budget of instantiate.
const defaultMemLimit = 256 << 20

func instantiate(t testing.TB, mod *ir.Module) *instance {
	t.Helper()

	return instantiateLimit(t, mod, defaultMemLimit)
}

func instantiateLimit(t testing.TB, mod *ir.Module, memLimit int64) *instance {
	t.Helper()

	out, err := wasmgen.Emit(mod)
	if err != nil {
		t.Fatalf("Emit: %v\n%s", err, formatModule(mod))
	}

	return instantiateOutput(t, mod, out, memLimit)
}

func instantiateOutput(t testing.TB, mod *ir.Module, out *wasmgen.Output, memLimit int64) *instance {
	t.Helper()

	eng, linker := engine(t)

	wm, err := wasmtime.NewModule(eng, out.Wasm)
	if err != nil {
		t.Fatalf("Wasmtime rejected the module: %v\n%s", err, formatModule(mod))
	}

	checkABI(t, wm, out)

	store := wasmtime.NewStore(eng)
	store.Limiter(memLimit, -1, -1, -1, -1)

	wi, err := linker.Instantiate(store, wm)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}

	in := &instance{
		mod:   mod,
		out:   out,
		store: store,
		mem:   wi.GetExport(store, wasmgen.ExportMemory).Memory(),
		heap:  wi.GetExport(store, wasmgen.ExportHeap).Global(),
		bail:  wi.GetExport(store, wasmgen.ExportBail).Global(),
		enter: wi.GetFunc(store, wasmgen.ExportEnter),
	}

	for i := range mod.Funcs {
		in.funcs = append(in.funcs, wi.GetFunc(store, wasmgen.FuncExportName(i)))
	}

	return in
}

// checkABI asserts what the runtime's cache layer verifies: the imports
// are Manifest.Imports in order, and the exports are exactly $mem, $heap,
// $bail, $enter and f<i> with the manifest signatures.
func checkABI(t testing.TB, wm *wasmtime.Module, out *wasmgen.Output) {
	t.Helper()

	imps := wm.Imports()
	if len(imps) != len(out.Manifest.Imports) {
		t.Fatalf("%d imports, manifest lists %d", len(imps), len(out.Manifest.Imports))
	}

	for i, imp := range imps {
		want := out.Manifest.Imports[i]
		if imp.Module() != wasmgen.ImportModule || imp.Name() == nil || *imp.Name() != want.Name {
			t.Fatalf("import %d is %s.%v, want env.%s", i, imp.Module(), imp.Name(), want.Name)
		}

		if h, ok := wasmgen.HostByName(want.Name); !ok || !sameSig(h.Sig, want.Sig) {
			t.Fatalf("import %s: manifest signature %v is not the Host's", want.Name, want.Sig)
		}

		checkFuncType(t, "import "+want.Name, imp.Type().FuncType(), want.Sig)
	}

	want := map[string]bool{
		wasmgen.ExportMemory: true, wasmgen.ExportHeap: true, wasmgen.ExportBail: true, wasmgen.ExportEnter: true,
	}
	sigs := map[string]wasmgen.FuncSig{wasmgen.ExportEnter: wasmgen.EnterSig()}

	for i, fe := range out.Manifest.Funcs {
		if fe.Index != i || fe.Name != wasmgen.FuncExportName(i) {
			t.Fatalf("manifest func %d is %+v", i, fe)
		}

		want[fe.Name] = true
		sigs[fe.Name] = fe.Sig
	}

	exps := wm.Exports()
	if len(exps) != len(want) {
		t.Fatalf("%d exports, want %d", len(exps), len(want))
	}

	for _, ex := range exps {
		name := ex.Name()
		if !want[name] {
			t.Fatalf("unexpected export %q", name)
		}

		delete(want, name)

		switch name {
		case wasmgen.ExportMemory:
			mt := ex.Type().MemoryType()
			if hasMax, maxPages := mt.Maximum(); mt.Minimum() != 1 || !hasMax || maxPages != wasmgen.MaxPages {
				t.Fatalf("memory limits %d..%d", mt.Minimum(), maxPages)
			}
		case wasmgen.ExportHeap, wasmgen.ExportBail:
			gt := ex.Type().GlobalType()
			if gt.Content().Kind() != wasmtime.KindI32 || !gt.Mutable() {
				t.Fatalf("global %s is not a mutable i32", name)
			}
		default:
			checkFuncType(t, "export "+name, ex.Type().FuncType(), sigs[name])
		}
	}
}

func sameSig(a, b wasmgen.FuncSig) bool {
	return fmt.Sprint(a.Params) == fmt.Sprint(b.Params) && fmt.Sprint(a.Results) == fmt.Sprint(b.Results)
}

func checkFuncType(t testing.TB, what string, ft *wasmtime.FuncType, sig wasmgen.FuncSig) {
	t.Helper()

	if ft == nil {
		t.Fatalf("%s is not a function", what)
	}

	same := func(got []*wasmtime.ValType, want []wasmgen.ValType) bool {
		if len(got) != len(want) {
			return false
		}

		for i, g := range got {
			if g.Kind() != valTypes(want[i : i+1])[0].Kind() {
				return false
			}
		}

		return true
	}

	if !same(ft.Params(), sig.Params) || !same(ft.Results(), sig.Results) {
		t.Fatalf("%s has a different signature than the manifest's %v", what, sig)
	}
}

// arg is a call argument: a number, or a Float64Array.
type arg struct {
	num     float64
	arr     []float64
	isArray bool
}

func num(x float64) arg        { return arg{num: x} }
func f64s(xs ...float64) arg   { return arg{arr: xs, isArray: true} }
func nums(xs ...float64) []arg { return mapSlice(xs, num) }

func mapSlice[T, U any](xs []T, f func(T) U) []U {
	out := make([]U, len(xs))
	for i, x := range xs {
		out[i] = f(x)
	}

	return out
}

func (a arg) String() string {
	if a.isArray {
		return fmt.Sprint(a.arr)
	}

	return fmt.Sprint(a.num)
}

// outcome is the observable result of one call.
type outcome struct {
	kind   outcomeKind
	res    irinterp.Result
	bail   ir.BailCode
	arrays [][]float64 // array arguments after the call
	err    error
}

type outcomeKind uint8

const (
	outResult outcomeKind = iota + 1
	outBail
	outLimit // a resource limit: irinterp steps/depth (no verdict), Wasm epoch deadline or stack
	outTrap  // any other Wasm trap without a bail code: never correct
)

func (o outcome) String() string {
	switch o.kind {
	case outResult:
		return fmt.Sprintf("result %v arrays %v", o.res, o.arrays)
	case outBail:
		return fmt.Sprintf("bail %d arrays %v", o.bail, o.arrays)
	case outLimit:
		return "limit: " + o.err.Error()
	default:
		return "trap: " + o.err.Error()
	}
}

func copyArgs(args []arg) []arg {
	out := make([]arg, len(args))
	for i, a := range args {
		out[i] = a
		if a.isArray {
			out[i].arr = append([]float64(nil), a.arr...)
		}
	}

	return out
}

func arraysOf(args []arg) [][]float64 {
	var out [][]float64

	for _, a := range args {
		if a.isArray {
			out = append(out, a.arr)
		}
	}

	return out
}

// interp runs the oracle.
func interp(mod *ir.Module, fn int, args []arg, lim irinterp.Limits) outcome {
	args = copyArgs(args)
	iargs := make([]irinterp.Arg, len(args))

	for i, a := range args {
		if a.isArray {
			iargs[i] = irinterp.Array(a.arr)
		} else {
			iargs[i] = irinterp.Num(a.num)
		}
	}

	res, err := irinterp.Run(mod, fn, iargs, lim)

	var be *irinterp.BailError

	switch {
	case err == nil:
		return outcome{kind: outResult, res: res, arrays: arraysOf(args)}
	case errors.As(err, &be):
		return outcome{kind: outBail, bail: be.Code, arrays: arraysOf(args), err: err}
	case errors.Is(err, irinterp.ErrStepLimit), errors.Is(err, irinterp.ErrDepthLimit):
		return outcome{kind: outLimit, err: err}
	default:
		panic(fmt.Sprintf("irinterp: %v", err))
	}
}

// call runs mod.Funcs[fn] in the instance the way the runtime does: reset
// $heap and $bail, copy array arguments into the arena, call, read back.
func (in *instance) call(t testing.TB, fn int, args []arg) outcome {
	t.Helper()

	args = copyArgs(args)
	f := in.mod.Funcs[fn]
	heap := uint64(wasmgen.HeapBase)
	vals := make([]wasmtime.ValRaw, 0, 2*len(args)+1)

	type placed struct {
		addr uint64
		arr  []float64
	}

	var arrays []placed

	for i, p := range f.Params {
		a := args[i]

		switch p.Kind {
		case ir.KindNumber:
			vals = append(vals, rawF64(a.num))
		case ir.KindArray:
			heap = (heap + 7) &^ 7
			arrays = append(arrays, placed{addr: heap, arr: a.arr})
			vals = append(vals, wasmtime.ValRawI32(int32(uint32(heap))), wasmtime.ValRawI32(int32(len(a.arr))))
			heap += 8 * uint64(len(a.arr))
		}
	}

	if size := in.mem.DataSize(in.store); uint64(size) < heap {
		pages := (heap - uint64(size) + wasmgen.PageBytes - 1) / wasmgen.PageBytes
		if _, err := in.mem.Grow(in.store, pages); err != nil {
			t.Fatalf("grow for arguments: %v", err)
		}
	}

	data := in.mem.UnsafeData(in.store)
	for _, a := range arrays {
		for k, x := range a.arr {
			binary.LittleEndian.PutUint64(data[a.addr+8*uint64(k):], math.Float64bits(x))
		}
	}

	in.setGlobal(t, in.heap, int32(uint32(heap)))
	in.setGlobal(t, in.bail, 0)

	if len(vals) == 0 {
		vals = append(vals, wasmtime.ValRaw{})
	}

	in.store.SetEpochDeadline(callTicks)
	err := in.funcs[fn].CallUnchecked(in.store, vals)

	data = in.mem.UnsafeData(in.store)
	for _, a := range arrays {
		for k := range a.arr {
			a.arr[k] = math.Float64frombits(binary.LittleEndian.Uint64(data[a.addr+8*uint64(k):]))
		}
	}

	if err != nil {
		code := ir.BailCode(in.bail.Get(in.store).I32())
		if code == ir.BailNone {
			return outcome{kind: trapKind(err), err: err}
		}

		return outcome{kind: outBail, bail: code, arrays: arraysOf(args), err: err}
	}

	o := outcome{kind: outResult, arrays: arraysOf(args), res: irinterp.Result{Kind: f.Result.Kind}}

	switch f.Result.Kind {
	case ir.KindNumber:
		o.res.Num = fromRaw(vals[0])
	case ir.KindBool:
		b := vals[0].I32()
		if b != 0 && b != 1 {
			t.Fatalf("bool result %d is not 0 or 1", b)
		}

		o.res.Bool = b == 1
	}

	return o
}

func (in *instance) setGlobal(t testing.TB, g *wasmtime.Global, v int32) {
	t.Helper()

	if err := g.Set(in.store, wasmtime.ValI32(v)); err != nil {
		t.Fatalf("set global: %v", err)
	}
}

func (in *instance) heapTop() uint32 { return uint32(in.heap.Get(in.store).I32()) }

// sameNumber is SameValue with every NaN equal (ir.go excepts payloads).
func sameNumber(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}

	return math.Float64bits(a) == math.Float64bits(b)
}

func sameArrays(a, b [][]float64) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}

		for k := range a[i] {
			if !sameNumber(a[i][k], b[i][k]) {
				return false
			}
		}
	}

	return true
}

// verdict compares a Wasm outcome with the oracle's. It returns "" when
// they agree (or there is no verdict), else a description.
// trapKind classifies a Wasm trap that set no bail code: running out of
// time (the epoch deadline) or stack is a resource limit, anything else a
// trap the generated code must never raise.
func trapKind(err error) outcomeKind {
	if trap, ok := errors.AsType[*wasmtime.Trap](err); ok {
		if c := trap.Code(); c != nil && (*c == wasmtime.Interrupt || *c == wasmtime.StackOverflow) {
			return outLimit
		}
	}

	return outTrap
}

func verdict(want, got outcome) string {
	switch {
	case want.kind == outLimit:
		return ""
	case want.kind == outBail && want.bail == ir.BailMemoryLimit:
		// The oracle's arena never reclaims and has its own budget: the
		// back end may get further, to a result, any later bail or a
		// resource limit, but never to a trap.
		if got.kind != outTrap {
			return ""
		}
	case got.kind == outBail && got.bail == ir.BailMemoryLimit:
		return fmt.Sprintf("Wasm hit the memory limit where the oracle did not: want %v", want)
	}

	switch {
	case want.kind != got.kind:
	case want.kind == outBail:
		if want.bail == got.bail && sameArrays(want.arrays, got.arrays) {
			return ""
		}
	case want.res.Kind == got.res.Kind && want.res.Bool == got.res.Bool &&
		sameNumber(want.res.Num, got.res.Num) && sameArrays(want.arrays, got.arrays):
		return ""
	}

	return fmt.Sprintf("want %v, got %v", want, got)
}

var testLimits = irinterp.Limits{MaxSteps: 2_000_000, MaxDepth: 2000, MaxArenaBytes: 32 << 20}

// diff runs fn on args in both the oracle and the instance and fails on
// any difference. It returns the Wasm outcome.
func (in *instance) diff(t testing.TB, fn int, args ...arg) outcome {
	t.Helper()

	return in.diffLimits(t, testLimits, fn, args...)
}

func (in *instance) diffLimits(t testing.TB, lim irinterp.Limits, fn int, args ...arg) outcome {
	t.Helper()

	want := interp(in.mod, fn, args, lim)
	if want.kind == outLimit {
		// No verdict; the program may not terminate at all.
		return want
	}

	got := in.call(t, fn, args)

	if msg := verdict(want, got); msg != "" {
		t.Fatalf("f%d%v: %s\n%s", fn, args, msg, formatModule(in.mod))
	}

	return got
}

func formatModule(mod *ir.Module) string {
	var sb strings.Builder

	for _, f := range mod.Funcs {
		sb.WriteString(ir.Format(f))
	}

	return sb.String()
}
