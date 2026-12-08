package aot

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"unsafe"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// InstanceConfig configures an Instance.
type InstanceConfig struct {
	// MaxMemoryBytes limits the linear memory of the instance: the arrays
	// passed to a call plus everything the call allocates. Zero selects
	// DefaultMaxMemoryBytes; a value above MaxAllowedMemoryBytes or below
	// one WebAssembly page (64 KiB) is an error. A call that needs more
	// fails with a *TrapError of kind TrapMemoryLimit.
	MaxMemoryBytes int64

	// TrimAboveBytes, when positive, returns memory to the host: if a call
	// leaves the linear memory larger than this, the instance is recreated
	// before the next call. Func handles stay valid.
	//
	// Measuring the memory costs a small allocation after every call of a
	// function that uses linear memory; leave it zero where CallFloat64 and
	// CallBool must not allocate at all.
	TrimAboveBytes int64
}

// Instance runs the functions of a Module. It owns their linear memory.
//
// An Instance is not safe for concurrent use: a call made while another one
// is running on the same Instance fails with ErrConcurrentUse. Create one
// Instance per goroutine; they are cheap and share the compiled code. An
// Instance of a Module that uses Math functions also holds the 64 KiB
// memory of the libm module they run in.
//
// A call that is interrupted, traps or fails leaves the Instance usable.
type Instance struct {
	mod       *Module
	maxMem    int64
	trimAbove int64

	busy   atomic.Bool // held for the duration of every call and of Close
	closed atomic.Bool

	// Everything below is only touched while busy is held.

	store *wasmtime.Store // nil when the module has no compiled function
	mem   *wasmtime.Memory
	heap  *wasmtime.Global // read by tests only: the runtime writes it through $enter
	bail  *wasmtime.Global // read after a trap
	fns   []*wasmtime.Func // indexed by function index
	funcs []Func           // handles, indexed by function index

	// $enter(heap) sets $heap and clears $bail. It is called raw with a
	// reused buffer: unlike setting a global through the binding, that
	// does not allocate.
	enterFn   *wasmtime.Func
	enterVals []wasmtime.ValRaw

	// dirty says that $heap or $bail may differ from their reset values
	// (wasmgen.HeapBase and 0). They are reset on entry and on exit of
	// every call that may have changed them; a call of a function that
	// uses no memory and does not fail cannot, and skips both resets.
	dirty bool
	// memUsed says that the running call staged arrays or runs a function
	// that uses linear memory, so that the memory may have grown.
	memUsed  bool
	needTrim bool

	callCtx     context.Context // the context of the running call, for onEpoch
	interrupted bool            // onEpoch interrupted the running call
	epochCalls  int             // how often onEpoch ran; tests assert that foreign cancellations do not wake an instance
	onEpochFn   func() (uint64, error)

	spanPtr   []uint32 // arena address of each staged span of the running call
	spanDirty []bool
	stage     sliceStage
}

// Instantiate creates an Instance. At most one InstanceConfig may be given.
//
// A Module in which no function was compiled still instantiates; every Func
// lookup on the Instance then fails with ErrNotCompiled.
func (m *Module) Instantiate(cfg ...InstanceConfig) (*Instance, error) {
	var c InstanceConfig

	switch len(cfg) {
	case 0:
	case 1:
		c = cfg[0]
	default:
		return nil, errors.New("aot: more than one InstanceConfig")
	}

	if c.MaxMemoryBytes == 0 {
		c.MaxMemoryBytes = DefaultMaxMemoryBytes
	}

	if c.MaxMemoryBytes < wasmgen.PageBytes || c.MaxMemoryBytes > MaxAllowedMemoryBytes {
		return nil, fmt.Errorf("aot: MaxMemoryBytes %d is outside [%d, %d]",
			c.MaxMemoryBytes, wasmgen.PageBytes, MaxAllowedMemoryBytes)
	}

	if c.TrimAboveBytes < 0 {
		return nil, fmt.Errorf("aot: negative TrimAboveBytes %d", c.TrimAboveBytes)
	}

	if err := m.acquire(); err != nil {
		return nil, err
	}

	in := &Instance{mod: m, maxMem: c.MaxMemoryBytes, trimAbove: c.TrimAboveBytes}
	in.onEpochFn = in.onEpoch
	in.enterVals = make([]wasmtime.ValRaw, 1)
	in.stage.fillFn = in.stage.fill
	in.stage.commitFn = in.stage.commit

	in.funcs = make([]Func, len(m.funcs))
	for i := range m.funcs {
		meta := &m.funcs[i]
		in.funcs[i] = Func{
			inst: in,
			meta: meta,
			vals: make([]wasmtime.ValRaw, max(len(meta.sig.Params), len(meta.sig.Results), 1)),
		}
	}

	if m.eng != nil {
		if err := in.build(); err != nil {
			m.release()

			return nil, err
		}
	}

	return in, nil
}

// Close releases the instance. It is idempotent. Closing an instance while
// a call is running on it fails with ErrConcurrentUse.
func (in *Instance) Close() error {
	if !in.busy.CompareAndSwap(false, true) {
		return ErrConcurrentUse
	}
	defer in.busy.Store(false)

	if in.closed.Swap(true) {
		return nil
	}

	if in.store != nil {
		in.store.Close()
		in.store, in.mem, in.heap, in.bail, in.fns, in.enterFn = nil, nil, nil, nil, nil, nil
	}

	in.mod.release()

	return nil
}

// Func returns the handle of the compiled public function name. It fails
// with ErrNotCompiled if the module has no such compiled function (see
// Module.Skipped for the reason) and with ErrClosed after Close.
func (in *Instance) Func(name string) (*Func, error) {
	if in.closed.Load() {
		return nil, ErrClosed
	}

	idx, ok := in.mod.byName[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNotCompiled, name)
	}

	return &in.funcs[idx], nil
}

// Call is shorthand for Func(name) followed by Func.Call.
func (in *Instance) Call(ctx context.Context, name string, args ...Arg) (Result, error) {
	f, err := in.Func(name)
	if err != nil {
		return Result{}, err
	}

	return f.Call(ctx, args...)
}

// build creates the store and instantiates the module in it, replacing the
// current store if there is one.
func (in *Instance) build() error {
	m := in.mod

	store := wasmtime.NewStore(m.eng.engine)
	store.Limiter(in.maxMem, -1, -1, -1, -1)

	if m.interruptible {
		store.SetEpochDeadline(1)
		store.SetEpochDeadlineCallback(in.onEpochFn)
	}

	fail := func(err error) error {
		store.Close()

		return &InternalError{Stage: instantiateStage, Cause: err}
	}

	// The functions the module imports come from an instance of libm.wasm
	// in the same store, which only modules that use them need.
	var imports []wasmtime.AsExtern

	if len(m.manifest.Imports) > 0 {
		lm, err := wasmtime.NewInstance(store, m.eng.libm, nil)
		if err != nil {
			return fail(err)
		}

		imports = make([]wasmtime.AsExtern, len(m.manifest.Imports))
		for i, im := range m.manifest.Imports {
			f := lm.GetFunc(store, im.Name)
			if f == nil {
				return fail(fmt.Errorf("libm.wasm has no %s", im.Name))
			}

			imports[i] = f
		}
	}

	inst, err := wasmtime.NewInstance(store, m.native, imports)
	if err != nil {
		return fail(err)
	}

	var (
		mem        *wasmtime.Memory
		heap, bail *wasmtime.Global
	)

	if ex := inst.GetExport(store, wasmgen.ExportMemory); ex != nil {
		mem = ex.Memory()
	}

	if ex := inst.GetExport(store, wasmgen.ExportHeap); ex != nil {
		heap = ex.Global()
	}

	if ex := inst.GetExport(store, wasmgen.ExportBail); ex != nil {
		bail = ex.Global()
	}

	enter := inst.GetFunc(store, wasmgen.ExportEnter)

	if mem == nil || heap == nil || bail == nil || enter == nil {
		return fail(errors.New("missing memory or arena exports"))
	}

	fns := make([]*wasmtime.Func, len(m.funcs))
	for i := range m.funcs {
		if fns[i] = inst.GetFunc(store, wasmgen.FuncExportName(m.funcs[i].index)); fns[i] == nil {
			return fail(fmt.Errorf("missing export %s", wasmgen.FuncExportName(m.funcs[i].index)))
		}
	}

	if in.store != nil {
		in.store.Close()
	}

	in.store, in.mem, in.heap, in.bail, in.fns, in.enterFn = store, mem, heap, bail, fns, enter
	in.dirty, in.memUsed, in.needTrim = false, false, false

	return nil
}

// Func is a resolved handle of one compiled function of an Instance. It is
// valid until the Instance is closed.
type Func struct {
	inst *Instance
	meta *funcMeta
	vals []wasmtime.ValRaw // argument and result buffer; written only while inst.busy is held
}

// Info describes the function.
func (f *Func) Info() FuncInfo { return cloneInfo(&f.meta.info) }

// Arg is one argument of Func.Call: a number or a Float64Array.
type Arg struct {
	s     []float64
	num   float64
	slice bool
}

// Num is a JavaScript number argument.
func Num(v float64) Arg { return Arg{num: v} }

// Float64s is a Float64Array argument viewing s: the function sees the
// elements of s and, if the parameter is Mutated, s holds the function's
// writes when the call returns successfully. A call that fails for any
// reason leaves s untouched.
//
// Slices that overlap in memory alias inside the call exactly as they do in
// Go: f(Float64s(x), Float64s(x)) and f(Float64s(x[:4]), Float64s(x[2:]))
// behave like the same calls on Float64Arrays sharing one buffer.
func Float64s(s []float64) Arg { return Arg{s: s, slice: true} }

// Result is the value a compiled function returned.
type Result struct {
	kind ValueKind
	num  float64
	b    bool
}

// UndefinedResult returns the result of a function returning undefined.
func UndefinedResult() Result { return Result{kind: KindUndefined} }

// BoolResult returns a boolean result.
func BoolResult(v bool) Result { return Result{kind: KindBool, b: v} }

// NumberResult returns a number result.
func NumberResult(v float64) Result { return Result{kind: KindNumber, num: v} }

// Kind returns the kind of the result.
func (r Result) Kind() ValueKind { return r.kind }

// IsUndefined reports whether the result is undefined.
func (r Result) IsUndefined() bool { return r.kind == KindUndefined }

// Float64 returns the number, and whether the result is a number.
func (r Result) Float64() (float64, bool) { return r.num, r.kind == KindNumber }

// Bool returns the boolean, and whether the result is a boolean.
func (r Result) Bool() (bool, bool) { return r.b, r.kind == KindBool }

// Call calls the function. It takes one Arg per formal parameter: Num for a
// ParamNumber, Float64s for a ParamFloat64Array and anything for a
// ParamIgnored; any other count or kind fails with ErrSignatureMismatch.
//
// A function that stops with a JavaScript exception QuickJS would throw, or
// that reads an array element out of bounds where the resulting undefined
// would be observable, fails with a *TrapError. If ctx is done while the
// function runs, Call fails with an error wrapping qngg.ErrInterrupted and
// the context's cause. In every failure the slices passed with Float64s are
// left untouched.
func (f *Func) Call(ctx context.Context, args ...Arg) (Result, error) {
	in := f.inst
	if err := in.enter(ctx); err != nil {
		return Result{}, err
	}
	defer in.leave()

	params := f.meta.info.Params
	if len(args) != len(params) {
		return Result{}, f.mismatch(fmt.Sprintf("takes %d arguments, got %d", len(params), len(args)))
	}

	st := &in.stage
	defer st.release()

	st.ctx = ctx

	for i, arg := range args {
		switch params[i].Kind {
		case ParamNumber:
			if arg.slice {
				return Result{}, f.mismatch(fmt.Sprintf("argument %d must be a number", i))
			}

			st.nums = append(st.nums, arg.num)
		case ParamFloat64Array:
			if !arg.slice {
				return Result{}, f.mismatch(fmt.Sprintf("argument %d must be a Float64Array", i))
			}

			s := arg.s
			if uint64(len(s)) > math.MaxUint32 {
				return Result{}, &TrapError{Func: f.name(), Kind: TrapMemoryLimit}
			}

			st.ranges = append(st.ranges, addrRange{
				addr: uint64(uintptr(unsafe.Pointer(unsafe.SliceData(s)))),
				size: uint64(len(s)) * 8,
			})
			st.refs = append(st.refs, arrayRef{n: uint32(len(s))})
		case ParamIgnored:
		}
	}

	st.sizes = st.co.coalesce(st.ranges, st.refs, st.sizes)

	// The address of a span is only ever used to relate slices to each
	// other; its bytes are reached through the slice that starts it.
	st.bases = append(st.bases, make([]*float64, len(st.sizes))...)

	k := 0

	for i, arg := range args {
		if params[i].Kind != ParamFloat64Array {
			continue
		}

		if ref := st.refs[k]; ref.span >= 0 && ref.off == 0 {
			st.bases[ref.span] = unsafe.SliceData(arg.s)
		}

		k++
	}

	return f.execLocked(ctx, st.nums, st.refs, st.sizes, st.fillFn, st.commitFn)
}

// CallFloat64 calls a function whose parameters are all numbers (or
// ignored) and that returns a number, without allocating. It takes one
// float64 per formal parameter. Any other function, or argument count,
// fails with ErrSignatureMismatch.
//
// The call does not allocate when ctx can never be done (ctx.Done() is nil,
// as for context.Background) or the module was compiled with
// Config.DisableInterruption. (With InstanceConfig.TrimAboveBytes set, a
// function that uses linear memory costs one small allocation per call.)
func (f *Func) CallFloat64(ctx context.Context, args ...float64) (float64, error) {
	v, err := f.callNumeric(ctx, KindNumber, args)
	if err != nil {
		return 0, err
	}

	return rawToF64(v), nil
}

// CallBool is CallFloat64 for a function that returns a boolean.
func (f *Func) CallBool(ctx context.Context, args ...float64) (bool, error) {
	v, err := f.callNumeric(ctx, KindBool, args)
	if err != nil {
		return false, err
	}

	return v.I32() != 0, nil
}

// name is the function's name in errors.
func (f *Func) name() string {
	if f.meta.info.Name != "" {
		return f.meta.info.Name
	}

	return f.meta.debugName
}

func (f *Func) callNumeric(ctx context.Context, want ValueKind, args []float64) (wasmtime.ValRaw, error) {
	in := f.inst
	if err := in.enter(ctx); err != nil {
		return wasmtime.ValRaw{}, err
	}
	defer in.leave()

	m := f.meta
	if !m.numeric || m.info.ReturnKind != want {
		return wasmtime.ValRaw{}, f.mismatch("is not a function of numbers returning a " + want.String())
	}

	if len(args) != len(m.info.Params) {
		return wasmtime.ValRaw{}, f.mismatch(fmt.Sprintf("takes %d arguments, got %d", len(m.info.Params), len(args)))
	}

	w := 0

	for i, p := range m.info.Params {
		if p.Kind == ParamNumber {
			f.vals[w] = rawF64(args[i])
			w++
		}
	}

	if err := in.run(ctx, f); err != nil {
		return wasmtime.ValRaw{}, err
	}

	return f.vals[0], nil
}

func (f *Func) mismatch(detail string) error {
	return fmt.Errorf("%w: %q %s", ErrSignatureMismatch, f.name(), detail)
}

// ─────────────────────────────────────────────────────────────────────────
// The staged call: the hook Bind builds on
//
// Func.Call (Go slices) and Bind (JavaScript Float64Arrays) run a function
// that takes arrays through the same two pieces.
//
// 1. coalescer.coalesce(ranges, refs, spans) turns the byte ranges
//    [addr, addr+size) the array arguments occupy in ONE address space (Go
//    memory for slices; the QuickJS linear memory, TypedArrayInfo.Addr, for
//    typed arrays) into disjoint spans: ranges that overlap or are equal
//    share a span, so they alias inside the call exactly as they do outside.
//    It returns the byte size of each span and sets refs[i].span and
//    refs[i].off (the byte offset of range i in its span); the caller sets
//    refs[i].n, the element count. An empty range gets span -1. Ranges whose
//    offsets in a span are not multiples of 8 cannot be passed to compiled
//    code: the caller must check ref.off%8 == 0 and decline otherwise.
//
// 2. (*Func).exec(ctx, numbers, arrays, spanSizes, fill, commit) runs the
//    call:
//
//      numbers    the values of the ParamNumber parameters, in order
//      arrays     one arrayRef per ParamFloat64Array parameter, in order
//      spanSizes  the byte size of each span
//      fill       fill(i, dst) writes the current bytes of span i into dst
//                 (len(dst) == spanSizes[i]), which is linear memory of the
//                 instance; little-endian float64s
//      commit     commit(i, src) copies the bytes of span i after the call
//                 back to where they came from; nil if nothing is to be
//                 written back
//
//    exec takes the instance (ErrConcurrentUse, ErrClosed, a done ctx),
//    reserves every span in the arena and grows the memory once (a refused
//    grow is a *TrapError of kind TrapMemoryLimit), and only then calls fill
//    for each span, in order. It runs the function, checks ctx one last
//    time and then, for each span holding a Mutated parameter, calls commit
//    with a fresh view of the memory. Any error, trap or interruption
//    before that point means commit is not called at all: nothing outside
//    the instance has been written. An error returned by fill or commit is
//    returned as is.
//
//    The dst and src slices are views of the instance's memory: they are
//    only valid during the callback and must not be retained.
//
// A function without array parameters is called with nil arrays, spanSizes,
// fill and commit.
// ─────────────────────────────────────────────────────────────────────────

// addrRange is the half-open byte range [addr, addr+size) of an address
// space.
type addrRange struct {
	addr uint64
	size uint64
}

// arrayRef locates the elements of one array argument in the staged spans.
type arrayRef struct {
	span int    // index of the span holding the elements, -1 for an array without elements
	off  uint64 // byte offset of the first element in the span, a multiple of 8
	n    uint32 // number of elements
}

// coalescer merges address ranges into spans. The zero value is ready to
// use; it only keeps scratch memory between calls.
type coalescer struct {
	order []int
}

// coalesce merges the non-empty ranges that overlap into spans. It appends
// the byte size of each span, in address order, to sizes[:0] and returns
// it, and sets the span and off fields of refs[i] for ranges[i]. Ranges
// that merely touch stay separate.
func (c *coalescer) coalesce(ranges []addrRange, refs []arrayRef, sizes []uint64) []uint64 {
	sizes = sizes[:0]
	c.order = c.order[:0]

	for i, r := range ranges {
		refs[i].span, refs[i].off = -1, 0

		if r.size == 0 {
			continue
		}

		// Insertion sort by address: there are few ranges.
		j := len(c.order)
		c.order = append(c.order, i)

		for ; j > 0 && ranges[c.order[j-1]].addr > r.addr; j-- {
			c.order[j] = c.order[j-1]
		}

		c.order[j] = i
	}

	var start, end uint64 // the span being built

	for _, i := range c.order {
		r := ranges[i]

		rEnd := r.addr + r.size
		if rEnd < r.addr {
			rEnd = math.MaxUint64
		}

		if len(sizes) == 0 || r.addr >= end {
			start, end = r.addr, rEnd

			sizes = append(sizes, 0)
		} else if rEnd > end {
			end = rEnd
		}

		sizes[len(sizes)-1] = end - start
		refs[i].span, refs[i].off = len(sizes)-1, r.addr-start
	}

	return sizes
}

// sliceStage is the staging source of Func.Call: Go float64 slices.
type sliceStage struct {
	ctx    context.Context
	nums   []float64
	ranges []addrRange
	refs   []arrayRef
	sizes  []uint64
	bases  []*float64 // the first element of each span
	co     coalescer

	fillFn   func(int, []byte) error
	commitFn func(int, []byte) error
}

// release drops every reference to the caller's memory.
func (st *sliceStage) release() {
	st.ctx = nil
	clear(st.bases)
	st.nums, st.ranges, st.refs, st.bases = st.nums[:0], st.ranges[:0], st.refs[:0], st.bases[:0]
}

// stageChunkBytes is how much is copied into the instance between two
// checks of the context.
const stageChunkBytes = 16 << 20

// hostLittleEndian reports whether float64s are stored in memory as
// WebAssembly stores them, so that slices can be copied as bytes.
var hostLittleEndian = func() bool {
	x := uint16(1)

	return *(*byte)(unsafe.Pointer(&x)) == 1
}()

func (st *sliceStage) fill(span int, dst []byte) error {
	base := st.bases[span]

	for off := 0; off < len(dst); off += stageChunkBytes {
		if off > 0 {
			if err := st.ctx.Err(); err != nil {
				return interruptedError(st.ctx)
			}
		}

		chunk := dst[off:min(off+stageChunkBytes, len(dst))]

		if hostLittleEndian {
			copy(chunk, unsafe.Slice((*byte)(unsafe.Pointer(base)), len(dst))[off:])

			continue
		}

		for i, v := range unsafe.Slice(base, len(dst)/8)[off/8 : (off+len(chunk))/8] {
			binary.LittleEndian.PutUint64(chunk[i*8:], math.Float64bits(v))
		}
	}

	return nil
}

// commit copies a span back in one go: once the call has passed its commit
// point the write-back is not interruptible, so a slice is never left half
// written.
func (st *sliceStage) commit(span int, src []byte) error {
	base := st.bases[span]

	if hostLittleEndian {
		copy(unsafe.Slice((*byte)(unsafe.Pointer(base)), len(src)), src)

		return nil
	}

	dst := unsafe.Slice(base, len(src)/8)
	for i := range dst {
		dst[i] = math.Float64frombits(binary.LittleEndian.Uint64(src[i*8:]))
	}

	return nil
}

// exec runs the function with staged arrays. See the comment block above
// for the contract.
func (f *Func) exec(
	ctx context.Context,
	numbers []float64,
	arrays []arrayRef,
	spanSizes []uint64,
	fill, commit func(span int, mem []byte) error,
) (Result, error) {
	in := f.inst
	if err := in.enter(ctx); err != nil {
		return Result{}, err
	}
	defer in.leave()

	return f.execLocked(ctx, numbers, arrays, spanSizes, fill, commit)
}

// execLocked is exec for a caller that already holds the instance.
func (f *Func) execLocked(
	ctx context.Context,
	numbers []float64,
	arrays []arrayRef,
	spanSizes []uint64,
	fill, commit func(span int, mem []byte) error,
) (Result, error) {
	in, m := f.inst, f.meta

	if len(numbers) != m.numbers || len(arrays) != m.arrays {
		return Result{}, f.mismatch(fmt.Sprintf("takes %d numbers and %d arrays, got %d and %d",
			m.numbers, m.arrays, len(numbers), len(arrays)))
	}

	for i, ref := range arrays {
		switch {
		case ref.span < 0 && ref.n == 0:
		case ref.span >= 0 && ref.span < len(spanSizes) && ref.off%8 == 0 &&
			ref.off <= spanSizes[ref.span] && uint64(ref.n)*8 <= spanSizes[ref.span]-ref.off:
		default:
			return Result{}, f.mismatch(fmt.Sprintf("array %d lies outside its span", i))
		}
	}

	if len(spanSizes) > 0 {
		if fill == nil {
			return Result{}, &InternalError{Func: f.name(), Stage: execStage, Cause: errors.New("spans without a fill function")}
		}

		if err := in.stageSpans(f, spanSizes, fill); err != nil {
			return Result{}, err
		}
	}

	w, ni, ai := 0, 0, 0

	for _, p := range m.info.Params {
		switch p.Kind {
		case ParamNumber:
			f.vals[w] = rawF64(numbers[ni])
			ni++
			w++
		case ParamFloat64Array:
			ref := arrays[ai]
			ai++

			// An array without elements still needs a non-null pointer.
			ptr := uint32(wasmgen.HeapBase)
			if ref.span >= 0 {
				ptr = in.spanPtr[ref.span] + uint32(ref.off)
			}

			f.vals[w] = wasmtime.ValRawI32(int32(ptr))
			f.vals[w+1] = wasmtime.ValRawI32(int32(ref.n))
			w += 2
		case ParamIgnored:
		}
	}

	if err := in.run(ctx, f); err != nil {
		return Result{}, err
	}

	// The commit point: the call succeeded and ctx was not done.
	if m.mutates && commit != nil && len(spanSizes) > 0 {
		if err := in.commitSpans(m, arrays, spanSizes, commit); err != nil {
			return Result{}, err
		}
	}

	switch m.info.ReturnKind {
	case KindNumber:
		return NumberResult(rawToF64(f.vals[0])), nil
	case KindBool:
		return BoolResult(f.vals[0].I32() != 0), nil
	default:
		return UndefinedResult(), nil
	}
}

// stageSpans reserves the spans at the start of the arena, grows the memory
// to hold them, fills them and moves $heap past them.
func (in *Instance) stageSpans(f *Func, spanSizes []uint64, fill func(int, []byte) error) error {
	limit := uint64(in.maxMem)
	cursor := uint64(wasmgen.HeapBase)
	in.spanPtr = in.spanPtr[:0]

	for _, size := range spanSizes {
		if size > limit-cursor {
			return &TrapError{Func: f.name(), Kind: TrapMemoryLimit}
		}

		in.spanPtr = append(in.spanPtr, uint32(cursor))

		cursor = (cursor + size + 7) &^ 7
		if cursor > limit {
			return &TrapError{Func: f.name(), Kind: TrapMemoryLimit}
		}
	}

	in.dirty, in.memUsed = true, true

	if have := uint64(in.mem.DataSize(in.store)); cursor > have {
		pages := (cursor - have + wasmgen.PageBytes - 1) / wasmgen.PageBytes
		if _, err := in.mem.Grow(in.store, pages); err != nil {
			return &TrapError{Func: f.name(), Kind: TrapMemoryLimit, Cause: err}
		}
	}

	// All growth is done: views of the memory stay valid until the call.
	data := in.mem.UnsafeData(in.store)

	for i, size := range spanSizes {
		ptr := uint64(in.spanPtr[i])
		if err := fill(i, data[ptr:ptr+size:ptr+size]); err != nil {
			return err
		}
	}

	return in.setArena(uint32(cursor))
}

// commitSpans hands every span holding a Mutated parameter to commit.
func (in *Instance) commitSpans(
	m *funcMeta, arrays []arrayRef, spanSizes []uint64, commit func(int, []byte) error,
) error {
	in.spanDirty = append(in.spanDirty[:0], make([]bool, len(spanSizes))...)

	ai := 0

	for _, p := range m.info.Params {
		if p.Kind != ParamFloat64Array {
			continue
		}

		if ref := arrays[ai]; p.Mutated && ref.span >= 0 {
			in.spanDirty[ref.span] = true
		}

		ai++
	}

	// The call may have grown, and so moved, the memory.
	data := in.mem.UnsafeData(in.store)

	for i, dirty := range in.spanDirty {
		if !dirty {
			continue
		}

		ptr, size := uint64(in.spanPtr[i]), spanSizes[i]
		if err := commit(i, data[ptr:ptr+size:ptr+size]); err != nil {
			return err
		}
	}

	return nil
}

// enter takes the instance for one call and brings it to a clean state.
// Every successful enter is paired with leave.
func (in *Instance) enter(ctx context.Context) error {
	if !in.busy.CompareAndSwap(false, true) {
		return ErrConcurrentUse
	}

	if err := in.prepare(ctx); err != nil {
		in.busy.Store(false)

		return err
	}

	return nil
}

func (in *Instance) prepare(ctx context.Context) error {
	if in.closed.Load() || in.store == nil {
		return ErrClosed
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errContextDone, context.Cause(ctx))
	}

	if in.needTrim {
		if err := in.build(); err != nil {
			return err
		}
	}

	// Normally a no-op: leave already reset the arena of the previous call.
	return in.resetArena()
}

// leave resets the arena and the bail code, whatever the call did, and
// releases the instance.
func (in *Instance) leave() {
	in.callCtx = nil

	if in.memUsed {
		in.memUsed = false

		if in.trimAbove > 0 && int64(in.mem.DataSize(in.store)) > in.trimAbove {
			in.needTrim = true
		}
	}

	// A failed reset leaves the dirty flag set; the next enter retries.
	_ = in.resetArena()

	in.busy.Store(false)
}

// resetArena resets $heap to wasmgen.HeapBase and $bail to 0 if they may
// hold anything else.
func (in *Instance) resetArena() error {
	if !in.dirty {
		return nil
	}

	if err := in.setArena(wasmgen.HeapBase); err != nil {
		return err
	}

	in.dirty = false

	return nil
}

// setArena sets $heap to heap and $bail to 0 by calling $enter. No context
// is attached to the call, so onEpoch never interrupts it.
func (in *Instance) setArena(heap uint32) error {
	in.enterVals[0] = wasmtime.ValRawI32(int32(heap))

	if err := in.enterFn.CallUnchecked(in.store, in.enterVals); err != nil {
		return &InternalError{Func: wasmgen.ExportEnter, Stage: execStage, Cause: err}
	}

	return nil
}

// execStage is the InternalError stage of a failure while running compiled
// code.
const execStage = "exec"

// errContextDone marks the failure of a call whose context was done before
// it started: nothing ran. Bind tells it apart from other failures by it.
var errContextDone = errors.New("aot: context done before call")

// errEpochInterrupt is what onEpoch tells Wasmtime; run reports the
// interruption from the context instead.
var errEpochInterrupt = errors.New("aot: interrupted")

// onEpoch runs on the calling goroutine when the engine's epoch passes the
// store's deadline. Every instance of the engine sees every epoch tick, so
// it only interrupts when the context of its own running call is done;
// otherwise the deadline moves one tick ahead.
func (in *Instance) onEpoch() (uint64, error) {
	in.epochCalls++

	if ctx := in.callCtx; ctx != nil && ctx.Err() != nil {
		in.interrupted = true

		return 0, errEpochInterrupt
	}

	return 1, nil
}

// run calls the function with the arguments in f.vals and classifies its
// failure. The caller holds the instance.
func (in *Instance) run(ctx context.Context, f *Func) error {
	if f.meta.info.UsesMemory {
		in.dirty, in.memUsed = true, true
	}

	fn := in.fns[f.meta.index]
	in.interrupted = false

	var err error

	if in.mod.interruptible {
		in.callCtx = ctx

		if ctx.Done() != nil {
			// The watch lives exactly as long as the call: a context
			// cancelled after the call returned wakes nobody.
			stop := context.AfterFunc(ctx, in.mod.eng.bump)
			err = fn.CallUnchecked(in.store, f.vals)

			stop()
		} else {
			err = fn.CallUnchecked(in.store, f.vals)
		}

		in.callCtx = nil
	} else {
		err = fn.CallUnchecked(in.store, f.vals)
	}

	if err != nil {
		return in.classify(ctx, f, err)
	}

	if ctx.Err() != nil {
		return interruptedError(ctx)
	}

	return nil
}

// classify turns the failure of a call into the error reported to the
// caller.
func (in *Instance) classify(ctx context.Context, f *Func, err error) error {
	in.dirty = true

	if in.interrupted {
		in.interrupted = false
		// Re-arm the deadline so that the instance stays usable.
		in.store.SetEpochDeadline(1)

		return interruptedError(ctx)
	}

	switch code := ir.BailCode(in.bail.Get(in.store).I32()); code {
	case ir.BailNone:
	case ir.BailRangeError:
		return &TrapError{Func: f.name(), Kind: TrapRangeError}
	case ir.BailMemoryLimit:
		return &TrapError{Func: f.name(), Kind: TrapMemoryLimit}
	case ir.BailOutOfBounds:
		return &TrapError{Func: f.name(), Kind: TrapOutOfBounds}
	case ir.BailTDZ:
		return &TrapError{Func: f.name(), Kind: TrapUninitialized}
	default:
		return &InternalError{Func: f.name(), Stage: execStage, Cause: fmt.Errorf("unknown bail code %d: %w", code, err)}
	}

	if trap, ok := errors.AsType[*wasmtime.Trap](err); ok {
		if code := trap.Code(); code != nil && *code == wasmtime.StackOverflow {
			return &TrapError{Func: f.name(), Kind: TrapStackOverflow, Cause: err}
		}
	}

	return &InternalError{Func: f.name(), Stage: execStage, Cause: err}
}

// interruptedError reports that ctx was done during a call.
func interruptedError(ctx context.Context) error {
	return fmt.Errorf("aot: %w: %w", qngg.ErrInterrupted, context.Cause(ctx))
}
