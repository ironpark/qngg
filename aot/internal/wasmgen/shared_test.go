package wasmgen_test

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// Mock QuickJS-NG NaN-boxing helpers and linear-memory layout for testing
// EmitShared guards end-to-end without requiring a live qjs.wasm instance.
const (
	mockFloat64Addend uint64 = 0x7ff8000a
	mockJSFalse       uint64 = 1 << 32
	mockJSTrue        uint64 = 1<<32 | 1
	mockJSNull        uint64 = 2 << 32
	mockJSUndefined   uint64 = 3 << 32
	mockJSUninit      uint64 = 4 << 32
	mockJSException   uint64 = 6 << 32
	mockJSNaN         uint64 = 0xfffffff600000000
	mockObjTag        uint64 = 0xffffffff00000000

	mockCtxAddr     uint32 = 0x100
	mockRTAddr      uint32 = 0x200
	mockSFAddr      uint32 = 0x300
	mockIntFlagAddr uint32 = 0x400
	mockArgvAddr    uint32 = 0x500
	mockObjBase     uint32 = 0x1000
	mockDataBase    uint32 = 0x2000
)

func mockSharedABI() wasmgen.SharedABI {
	return wasmgen.SharedABI{
		OffCtxRuntime:            8,
		OffRTCurStackFrame:       40,
		OffStackFrameIsCtorByte:  24,
		MaskStackFrameIsCtor:     1,
		OffObjClassID:            10,
		OffObjFastArrayByte:      8,
		MaskObjFastArray:         1 << 4,
		OffObjArrayPtr:           28,
		OffObjArrayCount:         32,
		OffObjArrayTypedArray:    24,
		OffObjArrayBuffer:        24,
		OffTypedArrayBuffer:      16,
		OffArrayBufferDetached:   20,
		OffArrayBufferImmutable:  21,
		OffArrayBufferMaxByteLen: 24,
		ClassFloat64Array:        31,
	}
}

func mockBoxInt(v int32) uint64 { return uint64(uint32(v)) }

func mockBoxFloat(f float64) uint64 {
	if math.IsNaN(f) {
		return mockJSNaN
	}

	return math.Float64bits(f) - (mockFloat64Addend << 32)
}

func mockUnboxNum(t *testing.T, v uint64) float64 {
	t.Helper()

	if v < 1<<32 {
		return float64(int32(uint32(v)))
	}

	return math.Float64frombits(v + (mockFloat64Addend << 32))
}

func writeMockFloat64Array(
	mem []byte,
	abi wasmgen.SharedABI,
	objAddr, dataAddr uint32,
	vals []float64,
	detached, immutable bool,
	maxByteLen int32,
) uint64 {
	taAddr := objAddr + 0x40
	abObjAddr := objAddr + 0x60
	abAddr := objAddr + 0x90

	binary.LittleEndian.PutUint16(mem[objAddr+abi.OffObjClassID:], uint16(abi.ClassFloat64Array))
	mem[objAddr+abi.OffObjFastArrayByte] = byte(abi.MaskObjFastArray)
	binary.LittleEndian.PutUint32(mem[objAddr+abi.OffObjArrayTypedArray:], taAddr)
	binary.LittleEndian.PutUint32(mem[objAddr+abi.OffObjArrayPtr:], dataAddr)
	binary.LittleEndian.PutUint32(mem[objAddr+abi.OffObjArrayCount:], uint32(len(vals)))

	binary.LittleEndian.PutUint32(mem[taAddr+abi.OffTypedArrayBuffer:], abObjAddr)
	binary.LittleEndian.PutUint32(mem[abObjAddr+abi.OffObjArrayBuffer:], abAddr)

	if detached {
		mem[abAddr+abi.OffArrayBufferDetached] = 1
	} else {
		mem[abAddr+abi.OffArrayBufferDetached] = 0
	}

	if immutable {
		mem[abAddr+abi.OffArrayBufferImmutable] = 1
	} else {
		mem[abAddr+abi.OffArrayBufferImmutable] = 0
	}

	binary.LittleEndian.PutUint32(mem[abAddr+abi.OffArrayBufferMaxByteLen:], uint32(maxByteLen))

	for i, f := range vals {
		binary.LittleEndian.PutUint64(mem[dataAddr+uint32(i)*8:], math.Float64bits(f))
	}

	return mockObjTag | uint64(objAddr)
}

func buildTestSharedIRModule(t *testing.T) *ir.Module {
	t.Helper()

	f64Arr := ir.Type{Kind: ir.KindArray, Elem: ir.ElemFloat64}

	// f0: add(a, b) -> a + b
	f0 := irtest.New(0, "add", []ir.Type{ir.Number, ir.Number}, ir.Number)
	{
		e := f0.Block()
		irtest.Return(e, f0.Op(e, ir.OpAdd, f0.Param(e, 0), f0.Param(e, 1)))
	}

	// f1: hyp(a, b) -> Math.sqrt(Math.pow(a, 2) + b*b) (uses libm "pow")
	f1 := irtest.New(1, "hyp", []ir.Type{ir.Number, ir.Number}, ir.Number)
	{
		e := f1.Block()
		a, p := f1.Param(e, 0), f1.Param(e, 1)
		a2 := f1.Op(e, ir.OpPow, a, f1.Num(e, 2))
		p2 := f1.Op(e, ir.OpMul, p, p)
		sum := f1.Op(e, ir.OpAdd, a2, p2)
		irtest.Return(e, f1.Math(e, ir.MathSqrt, sum))
	}

	// f2: scale(arr, k) -> for (i = 0; i < arr.length; i++) arr[i] = arr[i] * k
	f2 := irtest.New(2, "scale", []ir.Type{f64Arr, ir.Number}, ir.Undef)
	{
		entry := f2.Block()
		hdr := f2.Block()
		body := f2.Block()
		exit := f2.Block()

		arr, k := f2.Param(entry, 0), f2.Param(entry, 1)
		zero := f2.Num(entry, 0)
		one := f2.Num(entry, 1)
		length := f2.Len(entry, arr)
		irtest.Jump(entry, hdr)

		iPhi := f2.Phi(hdr, ir.Number, zero, nil)
		cond := f2.Op(hdr, ir.OpLt, iPhi, length)
		irtest.Branch(hdr, cond, body, exit)

		val := f2.Load(body, arr, iPhi, ir.OOBNaN)
		prod := f2.Op(body, ir.OpMul, val, k)
		f2.Store(body, arr, iPhi, prod)
		next := f2.Op(body, ir.OpAdd, iPhi, one)
		iPhi.Args[1] = next
		irtest.Jump(body, hdr)

		irtest.Return(exit, nil)
	}

	// f3: at(arr, idx) -> arr[idx] (OOBBail; read-only -> eligible!)
	f3 := irtest.New(3, "at", []ir.Type{f64Arr, ir.Number}, ir.Number)
	{
		e := f3.Block()
		irtest.Return(e, f3.Load(e, f3.Param(e, 0), f3.Param(e, 1), ir.OOBBail))
	}

	// f4: incThen(arr, idx) -> arr[0] = arr[0] + 1; return arr[idx] (OOBBail after store -> INELIGIBLE!)
	f4 := irtest.New(4, "incThen", []ir.Type{f64Arr, ir.Number}, ir.Number)
	{
		e := f4.Block()
		arr, idx := f4.Param(e, 0), f4.Param(e, 1)
		zero := f4.Num(e, 0)
		v0 := f4.Load(e, arr, zero, ir.OOBNaN)
		v1 := f4.Op(e, ir.OpAdd, v0, f4.Num(e, 1))
		f4.Store(e, arr, zero, v1)
		irtest.Return(e, f4.Load(e, arr, idx, ir.OOBBail))
	}

	// f5: mk(n) -> new Float64Array(n).length (OpNewArray -> INELIGIBLE!)
	f5 := irtest.New(5, "mk", []ir.Type{ir.Number}, ir.Number)
	{
		e := f5.Block()
		a := f5.NewArray(e, ir.ElemFloat64, f5.Param(e, 0))
		irtest.Return(e, f5.Len(e, a))
	}

	// f6: rec(n) -> n <= 0 ? 0 : 1 + rec(n - 1) (non-tail recursive -> eligible with $rec_depth!)
	f6 := irtest.New(6, "rec", []ir.Type{ir.Number}, ir.Number)
	{
		entry := f6.Block()
		base := f6.Block()
		step := f6.Block()

		n := f6.Param(entry, 0)
		zero := f6.Num(entry, 0)
		one := f6.Num(entry, 1)
		irtest.Branch(entry, f6.Op(entry, ir.OpLe, n, zero), base, step)
		irtest.Return(base, zero)

		n1 := f6.Op(step, ir.OpSub, n, one)
		sub := f6.Call(step, f6.F, n1)
		irtest.Return(step, f6.Op(step, ir.OpAdd, one, sub))
	}

	// f7: setAt(arr, idx, v) -> arr[idx] = v (single store, bail before store -> ELIGIBLE!)
	f7 := irtest.New(7, "setAt", []ir.Type{f64Arr, ir.Number, ir.Number}, ir.Undef)
	{
		e := f7.Block()
		f7.Store(e, f7.Param(e, 0), f7.Param(e, 1), f7.Param(e, 2))
		irtest.Return(e, nil)
	}

	builders := []*irtest.Builder{f0, f1, f2, f3, f4, f5, f6, f7}
	funcs := make([]*ir.Func, len(builders))

	for i, b := range builders {
		if err := b.Finalize(); err != nil {
			t.Fatalf("Finalize f%d: %v", i, err)
		}

		funcs[i] = b.F
	}

	return irtest.NewModule(funcs...)
}

func TestEmitSharedGuardsZeroCopyDeoptAndInterrupt(t *testing.T) {
	t.Parallel()

	irMod := buildTestSharedIRModule(t)
	abi := mockSharedABI()

	out, err := wasmgen.EmitShared(irMod, abi, wasmgen.SharedConfig{
		Funcs: []wasmgen.SharedFuncSpec{
			{FuncIndex: 0},
			{FuncIndex: 1},
			{FuncIndex: 2, Mutated: []bool{true, false}},
			{FuncIndex: 3, Mutated: []bool{false, false}},
			{FuncIndex: 4, Mutated: []bool{true, false}},
			{FuncIndex: 5},
			{FuncIndex: 6},
			{FuncIndex: 7, Mutated: []bool{true, false, false}},
		},
	})
	if err != nil {
		t.Fatalf("EmitShared: %v", err)
	}

	// Verify eligibility: f0, f1, f2, f3, f6, f7 eligible; f4 (store-then-OOBBail) and f5 (OpNewArray) skipped.
	if len(out.Funcs) != 6 {
		t.Fatalf("eligible count = %d (%+v), want 6", len(out.Funcs), out.Funcs)
	}

	if len(out.Skipped) != 2 || out.Skipped[0] != 4 || out.Skipped[1] != 5 {
		t.Fatalf("skipped = %v, want [4 5]", out.Skipped)
	}

	if !out.NeedPollInt {
		t.Fatalf("expected NeedPollInt = true for module with loops/recursion")
	}

	eng, _ := engine(t)

	mod, err := wasmtime.NewModule(eng, out.Wasm)
	if err != nil {
		t.Fatalf("wasmtime.NewModule(shared): %v", err)
	}
	defer mod.Close()

	store := wasmtime.NewStore(eng)
	store.SetEpochDeadline(callTicks)

	linker := wasmtime.NewLinker(eng)

	memType, err := wasmtime.NewMemoryType(1, false, 0, false)
	if err != nil {
		t.Fatalf("NewMemoryType: %v", err)
	}

	mem, err := wasmtime.NewMemory(store, memType)
	if err != nil {
		t.Fatalf("NewMemory: %v", err)
	}

	if err := linker.Define(store, wasmgen.SharedQJSModule, wasmgen.SharedMemoryName, mem); err != nil {
		t.Fatalf("define memory: %v", err)
	}

	pollCalls := 0
	pollFn := wasmtime.WrapFunc(store, func(_ int32) int32 {
		pollCalls++

		return -1
	})

	if err := linker.Define(store, wasmgen.SharedQJSModule, "qjs_rt_poll_interrupt", pollFn); err != nil {
		t.Fatalf("define poll_interrupt: %v", err)
	}

	for _, name := range out.LibmImports {
		h, ok := wasmgen.HostByName(name)
		if !ok {
			t.Fatalf("unknown libm import %q", name)
		}

		fn := wasmtime.WrapFunc(store, h.F2)
		if err := linker.Define(store, wasmgen.SharedLibmModule, name, fn); err != nil {
			t.Fatalf("define libm.%s: %v", name, err)
		}
	}

	inst, err := linker.Instantiate(store, mod)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}

	data := mem.UnsafeData(store)
	// Wire ctx->rt->cur_stack_frame.
	binary.LittleEndian.PutUint32(data[mockCtxAddr+abi.OffCtxRuntime:], mockRTAddr)
	binary.LittleEndian.PutUint32(data[mockRTAddr+abi.OffRTCurStackFrame:], mockSFAddr)

	setIntFlag := inst.GetFunc(store, wasmgen.SharedExportSetIntFlag)
	if _, err := setIntFlag.Call(store, int32(mockIntFlagAddr)); err != nil {
		t.Fatalf("$set_int_flag: %v", err)
	}

	callGuard := func(idx int, args ...uint64) uint64 {
		t.Helper()

		for i, a := range args {
			binary.LittleEndian.PutUint64(data[mockArgvAddr+uint32(i)*8:], a)
		}

		fn := inst.GetFunc(store, wasmgen.SharedFuncExportName(idx))
		if fn == nil {
			t.Fatalf("missing guard export for f%d", idx)
		}

		res, err := fn.Call(store, int32(mockCtxAddr), int64(0), int64(mockJSUndefined),
			int32(len(args)), int32(mockArgvAddr), int32(0))
		if err != nil {
			t.Fatalf("guard f%d trapped unexpectedly: %v", idx, err)
		}

		return uint64(res.(int64))
	}

	getStat := func(name string) int64 {
		return inst.GetExport(store, name).Global().Get(store).I64()
	}

	// 1. Numeric add: int32 + int32 -> int32; float + float -> float; -0 preserved; NaN canonical.
	if got := callGuard(0, mockBoxInt(17), mockBoxInt(25)); got != mockBoxInt(42) {
		t.Fatalf("add(17, 25) = %#x, want int32(42)", got)
	}

	if got := mockUnboxNum(t, callGuard(0, mockBoxFloat(1.5), mockBoxFloat(2.25))); got != 3.75 {
		t.Fatalf("add(1.5, 2.25) = %v, want 3.75", got)
	}

	negZero := math.Copysign(0, -1)
	if got := callGuard(0, mockBoxFloat(negZero), mockBoxFloat(negZero)); got != mockBoxFloat(negZero) {
		t.Fatalf("add(-0, -0) = %#x, want JSNegZero %#x", got, mockBoxFloat(negZero))
	}

	if got := callGuard(0, mockBoxFloat(math.NaN()), mockBoxInt(1)); got != mockJSNaN {
		t.Fatalf("add(NaN, 1) = %#x, want canonical JSNaN %#x", got, mockJSNaN)
	}

	// Extra arguments are accepted; missing/non-number/constructor calls decline.
	if got := callGuard(0, mockBoxInt(3), mockBoxInt(4), mockJSNull); got != mockBoxInt(7) {
		t.Fatalf("add(3, 4, null) = %#x, want 7", got)
	}

	if got := callGuard(0, mockBoxInt(3)); got != mockJSUninit {
		t.Fatalf("add(3) missing arg = %#x, want JSUninitialized", got)
	}

	if got := callGuard(0, mockBoxInt(3), mockJSNull); got != mockJSUninit {
		t.Fatalf("add(3, null) = %#x, want JSUninitialized", got)
	}

	data[mockSFAddr+abi.OffStackFrameIsCtorByte] = byte(abi.MaskStackFrameIsCtor)
	if got := callGuard(0, mockBoxInt(3), mockBoxInt(4)); got != mockJSUninit {
		t.Fatalf("new add(3, 4) = %#x, want JSUninitialized", got)
	}
	data[mockSFAddr+abi.OffStackFrameIsCtorByte] = 0

	// 2. libm import: hyp(3, 4) == 5.
	if got := callGuard(1, mockBoxInt(3), mockBoxInt(4)); got != mockBoxInt(5) {
		t.Fatalf("hyp(3, 4) = %#x, want 5", got)
	}

	// 3. Zero-copy Float64Array mutation (scale) and read (at).
	arrObj := writeMockFloat64Array(data, abi, mockObjBase, mockDataBase, []float64{1, 2, 3, 4}, false, false, -1)
	if got := callGuard(2, arrObj, mockBoxFloat(2.5)); got != mockJSUndefined {
		t.Fatalf("scale = %#x, want undefined", got)
	}

	for i, want := range []float64{2.5, 5, 7.5, 10} {
		got := math.Float64frombits(binary.LittleEndian.Uint64(data[mockDataBase+uint32(i)*8:]))
		if got != want {
			t.Fatalf("zero-copy scale arr[%d] = %v, want %v", i, got, want)
		}
	}

	// Immutable buffer: read (at) succeeds, write (scale) declines!
	immObj := writeMockFloat64Array(data, abi, mockObjBase+0x100, mockDataBase+0x100, []float64{9, 8}, false, true, -1)
	if got := callGuard(3, immObj, mockBoxInt(1)); got != mockBoxInt(8) {
		t.Fatalf("at(imm, 1) = %#x, want 8", got)
	}

	if got := callGuard(2, immObj, mockBoxInt(2)); got != mockJSUninit {
		t.Fatalf("scale(imm, 2) = %#x, want JSUninitialized decline", got)
	}

	// Detached & resizable buffers decline cleanly.
	detObj := writeMockFloat64Array(data, abi, mockObjBase+0x200, mockDataBase+0x200, []float64{1}, true, false, -1)
	if got := callGuard(3, detObj, mockBoxInt(0)); got != mockJSUninit {
		t.Fatalf("at(detached, 0) = %#x, want JSUninitialized", got)
	}

	rabObj := writeMockFloat64Array(data, abi, mockObjBase+0x300, mockDataBase+0x300, []float64{1}, false, false, 64)
	if got := callGuard(3, rabObj, mockBoxInt(0)); got != mockJSUninit {
		t.Fatalf("at(resizable, 0) = %#x, want JSUninitialized", got)
	}

	// 4. Trap-free deopts: OOB read (at), NaN store (setAt), deep recursion (rec).
	deoptsBefore := getStat(wasmgen.SharedExportDeoptBailouts)
	if got := callGuard(3, arrObj, mockBoxInt(99)); got != mockJSUninit {
		t.Fatalf("at(arr, 99) = %#x, want JSUninitialized deopt", got)
	}

	if got := callGuard(7, arrObj, mockBoxFloat(math.NaN()), mockBoxInt(1)); got != mockJSUninit {
		t.Fatalf("setAt(arr, NaN, 1) = %#x, want JSUninitialized deopt", got)
	}

	if got := callGuard(6, mockBoxInt(10)); got != mockBoxInt(10) {
		t.Fatalf("rec(10) = %#x, want 10", got)
	}

	if got := callGuard(6, mockBoxInt(5000)); got != mockJSUninit {
		t.Fatalf("rec(5000) = %#x, want JSUninitialized stack deopt", got)
	}

	if got := getStat(wasmgen.SharedExportDeoptBailouts) - deoptsBefore; got != 3 {
		t.Fatalf("deopt delta = %d, want 3", got)
	}

	// 5. Fast loop interruption: returns JSException without bumping stats.
	nativeBefore := getStat(wasmgen.SharedExportNativeCalls)
	declinesBefore := getStat(wasmgen.SharedExportGuardDeclines)
	deoptsBefore = getStat(wasmgen.SharedExportDeoptBailouts)

	binary.LittleEndian.PutUint32(data[mockIntFlagAddr:], 1)
	if got := callGuard(2, arrObj, mockBoxInt(3)); got != mockJSException {
		t.Fatalf("interrupted scale = %#x, want JSException %#x", got, mockJSException)
	}
	binary.LittleEndian.PutUint32(data[mockIntFlagAddr:], 0)

	if pollCalls != 1 {
		t.Fatalf("qjs_rt_poll_interrupt calls = %d, want 1", pollCalls)
	}

	if getStat(wasmgen.SharedExportNativeCalls) != nativeBefore ||
		getStat(wasmgen.SharedExportGuardDeclines) != declinesBefore ||
		getStat(wasmgen.SharedExportDeoptBailouts) != deoptsBefore {
		t.Fatalf("interrupted call must not change BindStats counters")
	}

	// Sanity check positive call & decline totals.
	if getStat(wasmgen.SharedExportNativeCalls) != 9 || getStat(wasmgen.SharedExportGuardDeclines) != 6 {
		t.Fatalf("unexpected stats: native=%d declines=%d deopts=%d",
			getStat(wasmgen.SharedExportNativeCalls),
			getStat(wasmgen.SharedExportGuardDeclines),
			getStat(wasmgen.SharedExportDeoptBailouts))
	}
}
