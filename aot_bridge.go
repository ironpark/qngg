package qngg

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const maxABIOffsetsFields = 1024

var _ = aotbridge.RegisterHostResolver(resolveAOTHost)

func resolveAOTHost(v any) (aotbridge.Host, error) {
	rt, ok := v.(*Runtime)
	if !ok || rt == nil {
		return nil, errors.New("qngg: expected non-nil *qngg.Runtime")
	}

	if err := rt.interruptErr(); err != nil {
		return nil, err
	}

	return aotHost{rt: rt}, nil
}

// aotState tracks a Runtime's dynamic __indirect_function_table slot allocator
// and cached QJS_GetABIOffsets metadata.
type aotState struct {
	table         *wasmtime.Table
	activeCaller  *wasmtime.Caller // non-nil only inside synchronous AOT host imports
	tierUpHandler aotbridge.TierUpHandler
	specHandler   aotbridge.SpeculateHandler
	regexpHandler aotbridge.RegExpCompileHandler
	regexpPoll    aotbridge.RegExpPollHandler
	definedMods   map[string]bool
	baseSlot      uint32 // initial qjs.wasm table size; never overwritten
	grownEnd      uint32 // current table size (>= baseSlot)
	nextSlot      uint32 // bump cursor in [baseSlot, grownEnd]
	freeSlots     []uint32
	live          []bool // indexed by slot - baseSlot; prevents double-free
	allocated     int
	cap           int
	gen           uint64 // monotonic generation, bumped on Snapshot/Restore

	abiLoaded      bool
	abi            aotbridge.ABIOffsets
	builtinsLoaded bool
	builtins       []uint64
}

func (s *aotState) clearOnRelease() {
	s.table = nil
	s.activeCaller = nil
	s.tierUpHandler = nil
	s.specHandler = nil
	s.regexpHandler = nil
	s.regexpPoll = nil
	s.definedMods = nil
	s.baseSlot = 0
	s.grownEnd = 0
	s.nextSlot = 0
	s.freeSlots = nil
	s.live = nil
	s.allocated = 0
	s.abiLoaded = false
	s.abi = aotbridge.ABIOffsets{}
	s.builtinsLoaded = false
	s.builtins = nil
	s.gen++
}

func (r *Runtime) storelike() wasmtime.Storelike {
	if r.aot.activeCaller != nil {
		return r.aot.activeCaller
	}

	if r.store == nil {
		return nil
	}

	return r.store
}

// resetAOTSlots nulls every dynamically installed __indirect_function_table
// entry, resets the slot allocator so existing table capacity is reused,
// detaches any active tier-up callback, and bumps the generation counter.
// Called on Snapshot (after QJS_PrepareSnapshot) and on Restore.
func (r *Runtime) resetAOTSlots() {
	s := &r.aot
	if s.table != nil && !r.closed && r.store != nil {
		nullRef := wasmtime.ValFuncref(nil)

		for slot := s.baseSlot; slot < s.nextSlot; slot++ {
			_ = s.table.Set(r.store, uint64(slot), nullRef)
		}
	}

	s.tierUpHandler = nil
	s.specHandler = nil
	s.regexpHandler = nil
	s.regexpPoll = nil
	s.nextSlot = s.baseSlot
	s.freeSlots = s.freeSlots[:0]
	clear(s.live)
	s.allocated = 0
	s.builtinsLoaded = false
	s.builtins = nil
	s.gen++
}

// handleTierUp services the env.jsHostTierUp host import synchronously from
// inside JS_CallInternal without re-entering qjs.wasm.
func (r *Runtime) handleTierUp(
	caller *wasmtime.Caller, bcBuf, bcLen, slotsPtr, icCountsPtr, funcCount uint32,
) int32 {
	handler := r.aot.tierUpHandler
	if handler == nil || bcLen == 0 || funcCount == 0 || r.mem == nil {
		return 0
	}

	bcView, ok := r.mem.viewStore(caller, bcBuf, bcLen)
	if !ok {
		return -1
	}

	bcCopy := bytes.Clone(bcView)

	tableBytes := funcCount * 4

	slotsView, ok := r.mem.viewStore(caller, slotsPtr, tableBytes)
	if !ok {
		return -1
	}

	existing := make([]uint32, funcCount)
	for i := range funcCount {
		existing[i] = binary.LittleEndian.Uint32(slotsView[4*i:])
	}

	r.aot.activeCaller = caller
	defer func() { r.aot.activeCaller = nil }()

	newSlots, icCounts := handler(bcCopy, existing)

	// Re-acquire linear memory slices after handler (in case anything grew).
	slotsView, ok = r.mem.viewStore(caller, slotsPtr, tableBytes)
	if !ok {
		return -1
	}

	icView, ok := r.mem.viewStore(caller, icCountsPtr, tableBytes)
	if !ok {
		return -1
	}

	var bound int32

	for i := range funcCount {
		var slot, ic uint32

		if int(i) < len(newSlots) {
			slot = newSlots[i]
		}

		if int(i) < len(icCounts) {
			ic = icCounts[i]
		}

		binary.LittleEndian.PutUint32(slotsView[4*i:], slot)
		binary.LittleEndian.PutUint32(icView[4*i:], ic)

		if slot != 0 && existing[i] == 0 {
			bound++
		}
	}

	return bound
}

// handleSpeculate services the env.jsHostSpeculate host import synchronously
// from inside qjs_rt_speculate without re-entering qjs.wasm.
func (r *Runtime) handleSpeculate(
	caller *wasmtime.Caller, ctxPtr, bcPtr, inlinedBufPtr, maxInlined uint32,
) uint32 {
	handler := r.aot.specHandler
	if handler == nil || ctxPtr == 0 || bcPtr == 0 || r.mem == nil {
		return 0
	}

	r.aot.activeCaller = caller
	defer func() { r.aot.activeCaller = nil }()

	newSlot, inlinedBCs := handler(ctxPtr, bcPtr)
	if newSlot == 0 {
		return 0
	}

	if inlinedBufPtr != 0 && maxInlined > 0 {
		n := min(uint32(len(inlinedBCs)), maxInlined)
		if view, ok := r.mem.viewStore(caller, inlinedBufPtr, (n+1)*4); ok {
			binary.LittleEndian.PutUint32(view[0:4], n)

			for i := range n {
				binary.LittleEndian.PutUint32(view[4+4*i:], inlinedBCs[i])
			}
		}
	}

	return newSlot
}

// handleCompileRegExp services the env.jsHostCompileRegExp host import
// synchronously from inside qjs_lre_exec_jit without re-entering qjs.wasm.
func (r *Runtime) handleCompileRegExp(
	caller *wasmtime.Caller, bcBuf, bcLen, evictedSlotPtr uint32,
) uint32 {
	handler := r.aot.regexpHandler
	if handler == nil || bcBuf == 0 || bcLen == 0 || r.mem == nil {
		return 0
	}

	bcView, ok := r.mem.viewStore(caller, bcBuf, bcLen)
	if !ok {
		return 0
	}

	bcCopy := bytes.Clone(bcView)

	r.aot.activeCaller = caller
	defer func() { r.aot.activeCaller = nil }()

	slot, evictedSlot := handler(bcCopy)
	if evictedSlot != 0 && evictedSlotPtr != 0 {
		if view, ok := r.mem.viewStore(caller, evictedSlotPtr, 4); ok {
			binary.LittleEndian.PutUint32(view, evictedSlot)
		}
	}

	return slot
}

// handleRegExpPoll services the qngg.regexp_poll import that pending RegExp
// JIT stand-ins call while their code compiles in the background.
func (r *Runtime) handleRegExpPoll(caller *wasmtime.Caller) {
	handler := r.aot.regexpPoll
	if handler == nil {
		return
	}

	prev := r.aot.activeCaller
	r.aot.activeCaller = caller

	defer func() { r.aot.activeCaller = prev }()

	handler()
}

func (r *Runtime) ensureAOTTable() (*wasmtime.Table, error) {
	if err := r.interruptErr(); err != nil {
		return nil, err
	}

	if r.aot.table != nil {
		return r.aot.table, nil
	}

	st := r.storelike()

	ext := r.instance.GetExport(st, aotbridge.IndirectTableExport)
	if ext == nil {
		return nil, aotbridge.ErrNotSupported
	}

	tbl := ext.Table()
	if tbl == nil {
		return nil, aotbridge.ErrNotSupported
	}

	size := tbl.Size(st)
	if size == 0 || size > uint64(^uint32(0)) {
		return nil, fmt.Errorf("%w: unexpected table size %d", aotbridge.ErrNotSupported, size)
	}

	base := uint32(size)
	r.aot.table = tbl
	r.aot.baseSlot = base
	r.aot.grownEnd = base
	r.aot.nextSlot = base

	return tbl, nil
}

func (r *Runtime) ensureAOTLinker() (*wasmtime.Linker, error) {
	if err := r.interruptErr(); err != nil {
		return nil, err
	}

	if r.aotLinker != nil {
		return r.aotLinker, nil
	}

	linker := wasmtime.NewLinker(r.engine)
	if err := linker.DefineInstance(r.storelike(), aotbridge.QJSImportModule, r.instance); err != nil {
		linker.Close()

		return nil, fmt.Errorf("qngg: define %q instance for AOT linking: %w", aotbridge.QJSImportModule, err)
	}

	pollType := wasmtime.NewFuncType(nil, nil)
	if err := linker.FuncNewUnchecked(aotbridge.RegExpPollModule, aotbridge.RegExpPollFunc, pollType,
		func(caller *wasmtime.Caller, _ []wasmtime.ValRaw) *wasmtime.Trap {
			r.handleRegExpPoll(caller)

			return nil
		}); err != nil {
		linker.Close()

		return nil, fmt.Errorf("qngg: define %s.%s for AOT linking: %w",
			aotbridge.RegExpPollModule, aotbridge.RegExpPollFunc, err)
	}

	r.aotLinker = linker

	return linker, nil
}

func (r *Runtime) hasExport(x export) bool {
	if r.funcs[x] != nil {
		return true
	}

	return r.instance != nil && r.instance.GetFunc(r.store, x.String()) != nil
}

// aotHost implements aotbridge.Host for a *Runtime.
type aotHost struct {
	rt *Runtime
}

// Engine returns the Wasmtime engine backing the runtime.
func (h aotHost) Engine() *wasmtime.Engine { return h.rt.engine }

// Store returns the active Wasmtime Storelike backing the runtime.
func (h aotHost) Store() wasmtime.Storelike { return h.rt.storelike() }

// Interruptible reports whether the runtime uses Wasmtime epoch interruption.
func (h aotHost) Interruptible() bool { return h.rt.config.epochInterruption() }

// Cache returns the runtime's configured Cache (if any) for automatic
// inheritance by package aot.
func (h aotHost) Cache() any { return h.rt.config.cache }

// ABIOffsets reads and caches QJS_GetABIOffsets from qjs.wasm.
func (h aotHost) ABIOffsets() (_ aotbridge.ABIOffsets, err error) {
	r := h.rt
	if err := r.interruptErr(); err != nil {
		return aotbridge.ABIOffsets{}, err
	}

	if r.aot.abiLoaded {
		return r.aot.abi, nil
	}

	if !r.hasExport(xGetABIOffsets) {
		return aotbridge.ABIOffsets{}, aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	count := int(r.call(xGetABIOffsets, 0, 0))
	if count <= 0 || count > maxABIOffsetsFields {
		return aotbridge.ABIOffsets{}, fmt.Errorf("%w: invalid field count %d", aotbridge.ErrABIMismatch, count)
	}

	byteLen := uint32(count) * 4

	buf := r.alloc(byteLen)
	defer r.drop(buf)

	got := int(r.call(xGetABIOffsets, uint64(buf.ptr), uint64(count)))
	if got != count {
		return aotbridge.ABIOffsets{}, fmt.Errorf("%w: wrote %d fields, expected %d", aotbridge.ErrABIMismatch, got, count)
	}

	view := r.view(buf.ptr, byteLen)
	raw := make([]uint32, count)

	for i := range count {
		raw[i] = binary.LittleEndian.Uint32(view[4*i:])
	}

	abi, err := aotbridge.ParseABIOffsets(raw)
	if err != nil {
		return aotbridge.ABIOffsets{}, fmt.Errorf("qngg: parse ABI offsets: %w", err)
	}

	r.aot.abi = abi
	r.aot.abiLoaded = true

	return abi, nil
}

// ContextPtr returns the wasm address of the runtime's JSContext.
func (h aotHost) ContextPtr() uint32 { return uint32(h.rt.jsCtx) }

// OnClose registers fn to run when the runtime closes, while its memory is
// still readable.
func (h aotHost) OnClose(fn func()) {
	h.rt.extCleanups = append(h.rt.extCleanups, func() error {
		fn()

		return nil
	})
}

// DeoptStressState returns the wasm address of qjs.wasm's deopt stress
// state, or 0 if qjs.wasm has none.
// It must not be called from a host callback (it calls into qjs.wasm).
func (h aotHost) DeoptStressState() (ptr uint32) {
	r := h.rt
	if r.interruptErr() != nil || !r.hasExport(xDeoptStressState) {
		return 0
	}

	var err error

	defer recoverInterrupt(r, &err)

	return uint32(r.call(xDeoptStressState))
}

// BuiltinFuncs queries and caches QJS_GetBuiltinFuncs from qjs.wasm.
// Safe to call inside synchronous host callbacks once pre-warmed by setHotHook.
func (h aotHost) BuiltinFuncs() (res []uint64, ok bool) {
	r := h.rt
	if err := r.interruptErr(); err != nil {
		return nil, false
	}

	if r.aot.builtinsLoaded {
		return slices.Clone(r.aot.builtins), true
	}

	if r.aot.activeCaller != nil || r.instance == nil || r.store == nil {
		return nil, false
	}

	if r.instance.GetFunc(r.store, "QJS_GetBuiltinFuncs") == nil {
		return nil, false
	}

	defer func() {
		var err error
		recoverInterrupt(r, &err)

		if err != nil {
			res = nil
			ok = false
		}
	}()

	fn := r.lookup("QJS_GetBuiltinFuncs")

	countU64, err := r.invoke(fn, r.jsCtx, 0, 0)
	if err != nil {
		return nil, false
	}

	count := int(uint32(countU64))
	if count <= 0 || count > maxABIOffsetsFields {
		return nil, false
	}

	byteLen := uint32(count) * 8

	buf := r.alloc(byteLen)
	defer r.drop(buf)

	gotU64, err := r.invoke(fn, r.jsCtx, uint64(buf.ptr), uint64(count))
	if err != nil {
		return nil, false
	}

	got := min(int(uint32(gotU64)), count)
	view := r.view(buf.ptr, uint32(got)*8)
	out := make([]uint64, got)

	for i := range got {
		out[i] = binary.LittleEndian.Uint64(view[8*i:])
	}

	r.aot.builtins = out
	r.aot.builtinsLoaded = true

	return slices.Clone(out), true
}

// CompileModule compiles Wasm bytes on the runtime's shared engine.
func (h aotHost) CompileModule(wasm []byte) (*wasmtime.Module, error) {
	r := h.rt
	if err := r.interruptErr(); err != nil {
		return nil, err
	}

	mod, err := wasmtime.NewModule(r.engine, wasm)
	if err != nil {
		return nil, fmt.Errorf("qngg: compile AOT module: %w", err)
	}

	r.profiles.compiled(mod, wasm)

	return mod, nil
}

// ProfilingEnabled reports whether the runtime records its modules for
// profiles and perf maps (WithProfiling, WithPerfMap).
func (h aotHost) ProfilingEnabled() bool { return h.rt.profiles != nil }

// DescribeModule records what mod holds for profiles.
func (h aotHost) DescribeModule(mod *wasmtime.Module, info aotbridge.ModuleInfo) {
	h.rt.profiles.describe(mod, info)
}

// Instantiate links mod against qjs.wasm ("qjs") in the runtime's Store.
func (h aotHost) Instantiate(mod *wasmtime.Module) (*wasmtime.Instance, error) {
	if mod == nil {
		return nil, errors.New("qngg: nil AOT module")
	}

	linker, err := h.rt.ensureAOTLinker()
	if err != nil {
		return nil, err
	}

	inst, err := linker.Instantiate(h.rt.storelike(), mod)
	if err != nil {
		return nil, fmt.Errorf("qngg: instantiate AOT module: %w", err)
	}

	h.rt.profiles.add(mod, "aot")

	return inst, nil
}

// Table returns the runtime's indirect function table allocator.
func (h aotHost) Table() aotbridge.Table { return aotTable(h) }

// Binder returns the runtime's QuickJS bytecode AOT binder.
func (h aotHost) Binder() aotbridge.Binder { return aotBinder(h) }

// Memory returns direct access to qjs.wasm's shared linear memory.
func (h aotHost) Memory() aotbridge.Memory { return aotMemory(h) }

// Loader returns the runtime's un-evaluated script/module loader.
func (h aotHost) Loader() aotbridge.Loader { return aotLoader(h) }

// aotTable implements aotbridge.Table for a *Runtime.
type aotTable struct {
	rt *Runtime
}

// Cap returns the maximum number of dynamic AOT slots permitted.
func (t aotTable) Cap() int { return t.rt.aot.cap }

// SetCap updates the dynamic AOT table slot cap.
func (t aotTable) SetCap(limit int) error {
	if limit <= 0 {
		return fmt.Errorf("qngg: invalid AOT table cap %d", limit)
	}

	if limit < t.rt.aot.allocated {
		return fmt.Errorf("qngg: AOT table cap %d is below currently allocated %d slots", limit, t.rt.aot.allocated)
	}

	t.rt.aot.cap = limit

	return nil
}

// Base returns the initial __indirect_function_table size owned by qjs.wasm.
func (t aotTable) Base() (uint32, error) {
	if _, err := t.rt.ensureAOTTable(); err != nil {
		return 0, err
	}

	return t.rt.aot.baseSlot, nil
}

// Allocated returns the number of currently live dynamic AOT table slots.
func (t aotTable) Allocated() int { return t.rt.aot.allocated }

// Available returns the remaining dynamic AOT slots before Cap.
func (t aotTable) Available() int { return max(0, t.rt.aot.cap-t.rt.aot.allocated) }

// Generation returns the monotonic AOT table generation counter.
func (t aotTable) Generation() uint64 { return t.rt.aot.gen }

// InstallFuncs atomically installs funcs into __indirect_function_table.
func (t aotTable) InstallFuncs(funcs []*wasmtime.Func) ([]uint32, uint64, error) {
	r := t.rt

	tbl, err := r.ensureAOTTable()
	if err != nil {
		return nil, 0, err
	}

	n := len(funcs)
	if n == 0 {
		return nil, r.aot.gen, nil
	}

	for i, fn := range funcs {
		if fn == nil {
			return nil, 0, fmt.Errorf("qngg: nil wasm function at index %d", i)
		}
	}

	s := &r.aot
	if s.allocated+n > s.cap {
		return nil, 0, fmt.Errorf("%w: need %d slots, %d/%d used", aotbridge.ErrTableCapReached, n, s.allocated, s.cap)
	}

	fromFree := min(n, len(s.freeSlots))
	rem := n - fromFree
	availGrown := int(s.grownEnd - s.nextSlot)
	fromBump := min(rem, availGrown)
	needGrow := rem - fromBump

	st := r.storelike()

	if needGrow > 0 {
		oldSize, err := tbl.Grow(st, uint64(needGrow), wasmtime.ValFuncref(nil))
		if err != nil {
			return nil, 0, fmt.Errorf("qngg: grow indirect function table by %d: %w", needGrow, err)
		}

		s.grownEnd = uint32(oldSize) + uint32(needGrow)
	}

	slots := make([]uint32, n)
	freeBase := len(s.freeSlots) - fromFree

	for i := range fromFree {
		slots[i] = s.freeSlots[freeBase+i]
	}

	bumpStart := s.nextSlot
	for i := range rem {
		slots[fromFree+i] = bumpStart + uint32(i)
	}

	for i, fn := range funcs {
		if err := tbl.Set(st, uint64(slots[i]), wasmtime.ValFuncref(fn)); err != nil {
			nullRef := wasmtime.ValFuncref(nil)
			for j := range i {
				_ = tbl.Set(st, uint64(slots[j]), nullRef)
			}

			return nil, 0, fmt.Errorf("qngg: set indirect table slot %d: %w", slots[i], err)
		}
	}

	s.freeSlots = s.freeSlots[:freeBase]
	s.nextSlot = bumpStart + uint32(rem)

	if needed := int(s.nextSlot - s.baseSlot); len(s.live) < needed {
		grown := make([]bool, needed)
		copy(grown, s.live)
		s.live = grown
	}

	for _, slot := range slots {
		s.live[slot-s.baseSlot] = true
	}

	s.allocated += n

	return slots, s.gen, nil
}

// FreeSlots nulls and recycles slots if gen matches the current generation.
func (t aotTable) FreeSlots(slots []uint32, gen uint64) {
	r := t.rt
	s := &r.aot

	if r.closed || r.interruptErr() != nil || gen != s.gen || s.table == nil || len(slots) == 0 {
		return
	}

	st := r.storelike()
	nullRef := wasmtime.ValFuncref(nil)

	for _, slot := range slots {
		if slot < s.baseSlot || slot >= s.nextSlot {
			continue
		}

		idx := int(slot - s.baseSlot)
		if idx >= len(s.live) || !s.live[idx] {
			continue
		}

		_ = s.table.Set(st, uint64(slot), nullRef)
		s.live[idx] = false
		s.freeSlots = append(s.freeSlots, slot)
		s.allocated--
	}
}

// SetFunc replaces the function in a live slot installed in generation gen.
func (t aotTable) SetFunc(slot uint32, fn *wasmtime.Func, gen uint64) error {
	r := t.rt
	s := &r.aot

	if fn == nil {
		return errors.New("qngg: nil wasm function")
	}

	if err := r.interruptErr(); err != nil {
		return err
	}

	if r.closed || gen != s.gen || s.table == nil {
		return aotbridge.ErrStaleGeneration
	}

	if slot < s.baseSlot || slot >= s.nextSlot || !s.live[slot-s.baseSlot] {
		return fmt.Errorf("qngg: AOT table slot %d is not live", slot)
	}

	if err := s.table.Set(r.storelike(), uint64(slot), wasmtime.ValFuncref(fn)); err != nil {
		return fmt.Errorf("qngg: set indirect table slot %d: %w", slot, err)
	}

	return nil
}

// aotBinder implements aotbridge.Binder for a *Runtime.
type aotBinder struct {
	rt *Runtime
}

// BindValue binds a *Value JS function to slot with icCount IC entries.
func (b aotBinder) BindValue(val any, slot, icCount uint32) (err error) {
	raw, err := b.unwrapValue(val)
	if err != nil {
		return err
	}

	r := b.rt
	if !r.hasExport(xBindAOTSlot) {
		return aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	rc := int32(r.call(xBindAOTSlot, r.jsCtx, raw, uint64(slot), uint64(icCount)))

	return mapBindResult(rc)
}

// UnbindValue unbinds a *Value JS function and frees its IC array.
func (b aotBinder) UnbindValue(val any) (err error) {
	raw, err := b.unwrapValue(val)
	if err != nil {
		return err
	}

	r := b.rt
	if !r.hasExport(xUnbindAOT) {
		return aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	rc := int32(r.call(xUnbindAOT, r.jsCtx, raw))

	return mapBindResult(rc)
}

// BindBytecodePtr binds a JSFunctionBytecode* directly to slot with icCount IC entries.
func (b aotBinder) BindBytecodePtr(bcPtr, slot, icCount uint32) (err error) {
	r := b.rt
	if err := r.interruptErr(); err != nil {
		return err
	}

	if !r.hasExport(xBindAOTByPtr) {
		return aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	rc := int32(r.call(xBindAOTByPtr, r.jsCtx, uint64(bcPtr), uint64(slot), uint64(icCount)))

	return mapBindResult(rc)
}

// UnbindAll zeroes aot_slot and frees aot_ic across all live bytecode functions.
func (b aotBinder) UnbindAll() (_ int, err error) {
	r := b.rt
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	if !r.hasExport(xUnbindAllAOT) {
		return 0, aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	n := int(int32(r.call(xUnbindAllAOT, r.jsCtx)))

	return n, nil
}

// UnbindSlots safely unbinds all live bytecode functions whose aot_slot is in
// slots without dereferencing previously freed JSFunctionBytecode pointers.
func (b aotBinder) UnbindSlots(slots []uint32) (_ int, err error) {
	if len(slots) == 0 {
		return 0, nil
	}

	r := b.rt
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	if !r.hasExport(xUnbindAOTSlots) {
		return 0, aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	sorted := slices.Clone(slots)
	slices.Sort(sorted)

	byteLen := uint32(len(sorted)) * 4

	buf := r.alloc(byteLen)
	defer r.drop(buf)

	view := r.view(buf.ptr, byteLen)
	for i, s := range sorted {
		binary.LittleEndian.PutUint32(view[4*i:], s)
	}

	n := int(int32(r.call(xUnbindAOTSlots, r.jsCtx, uint64(buf.ptr), uint64(len(sorted)))))

	return n, nil
}

// ActiveCount returns the number of live bytecode functions with aot_slot != 0.
func (b aotBinder) ActiveCount() (_ int, err error) {
	r := b.rt
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	if !r.hasExport(xCountActiveAOT) {
		return 0, aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	n := int(int32(r.call(xCountActiveAOT, r.jsCtx)))

	return n, nil
}

// FunctionBytecodePtr returns the JSFunctionBytecode* for val, or 0 if none.
func (b aotBinder) FunctionBytecodePtr(val any) (_ uint32, err error) {
	raw, err := b.unwrapValue(val)
	if err != nil {
		return 0, err
	}

	return b.RawBytecodePtr(raw)
}

// RawBytecodePtr returns the JSFunctionBytecode* for a raw JSValue, or 0.
func (b aotBinder) RawBytecodePtr(raw uint64) (_ uint32, err error) {
	r := b.rt
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	if !r.hasExport(xGetFunctionBytecode) {
		return 0, aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	return uint32(r.call(xGetFunctionBytecode, raw)), nil
}

// BytecodeCpoolCount returns b->cpool_count for bcPtr.
func (b aotBinder) BytecodeCpoolCount(bcPtr uint32) (_ int, err error) {
	r := b.rt
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	if !r.hasExport(xGetBytecodeCpoolCount) {
		return 0, aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	return int(int32(r.call(xGetBytecodeCpoolCount, uint64(bcPtr)))), nil
}

// BytecodeCpool returns the borrowed raw JSValue at b->cpool[idx].
func (b aotBinder) BytecodeCpool(bcPtr uint32, idx int) (_ uint64, err error) {
	r := b.rt
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	if !r.hasExport(xGetBytecodeCpool) {
		return 0, aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	return r.call(xGetBytecodeCpool, uint64(bcPtr), uint64(uint32(idx))), nil
}

// ValueBits returns the raw JSValue held by a *qngg.Value (borrowed).
func (b aotBinder) ValueBits(val any) (uint64, error) {
	return b.unwrapValue(val)
}

func (b aotBinder) unwrapValue(val any) (uint64, error) {
	v, ok := val.(*Value)
	if !ok || v == nil {
		return 0, errors.New("qngg: expected non-nil *qngg.Value")
	}

	if err := v.check(); err != nil {
		return 0, err
	}

	if v.rt != b.rt {
		return 0, errors.New("qngg: value belongs to a different runtime")
	}

	return v.ref, nil
}

// aotMemory implements aotbridge.Memory for a *Runtime.
type aotMemory struct {
	rt *Runtime
}

// Malloc allocates size bytes in qjs.wasm linear memory.
func (m aotMemory) Malloc(size uint32) (_ uint32, err error) {
	r := m.rt
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	defer recoverInterrupt(r, &err)

	ptr := uint32(r.malloc(uint64(max(size, 1))))
	if ptr == 0 {
		return 0, aotbridge.ErrOutOfMemory
	}

	return ptr, nil
}

// Free releases a pointer previously returned by Malloc.
func (m aotMemory) Free(ptr uint32) {
	m.rt.free(uint64(ptr))
}

// Read copies size bytes from qjs.wasm linear memory at ptr.
func (m aotMemory) Read(ptr, size uint32) ([]byte, error) {
	r := m.rt
	if err := r.interruptErr(); err != nil {
		return nil, err
	}

	if size == 0 {
		return nil, nil
	}

	view, ok := r.mem.viewStore(r.storelike(), ptr, size)
	if !ok {
		return nil, fmt.Errorf("%w: %d bytes at %#x", errIndexOutOfRange, size, ptr)
	}

	return bytes.Clone(view), nil
}

// Write writes data into qjs.wasm linear memory at ptr.
func (m aotMemory) Write(ptr uint32, data []byte) error {
	r := m.rt
	if err := r.interruptErr(); err != nil {
		return err
	}

	if len(data) == 0 {
		return nil
	}

	view, ok := r.mem.view(ptr, uint32(len(data)))
	if !ok {
		return fmt.Errorf("%w: %d bytes at %#x", errIndexOutOfRange, len(data), ptr)
	}

	copy(view, data)

	return nil
}

func mapBindResult(rc int32) error {
	switch rc {
	case 0:
		return nil
	case -1:
		return aotbridge.ErrInvalidTarget
	case -2:
		return aotbridge.ErrOutOfMemory
	default:
		return fmt.Errorf("qngg: unexpected AOT bind result %d", rc)
	}
}

// aotLoader implements aotbridge.Loader for a *Runtime.
type aotLoader struct {
	rt *Runtime
}

// CompileAndLoad compiles src without evaluating it.
func (l aotLoader) CompileAndLoad(
	ctx context.Context, name, src string, flags aotbridge.ScriptFlags,
) (aotbridge.LoadedScript, error) {
	return l.load(ctx, evalInput{name: name, source: &src}, scriptEvalFlags(flags))
}

// CompileAndLoadFile loads and compiles the file at path without evaluating it.
func (l aotLoader) CompileAndLoadFile(
	ctx context.Context, path string, flags aotbridge.ScriptFlags,
) (aotbridge.LoadedScript, error) {
	return l.load(ctx, evalInput{name: filepath.ToSlash(path)}, scriptEvalFlags(flags))
}

// LoadBytecode reads serialized QuickJS bytecode without evaluating it.
func (l aotLoader) LoadBytecode(ctx context.Context, bytecode []byte) (aotbridge.LoadedScript, error) {
	if len(bytecode) == 0 {
		return nil, errors.New("bytecode is empty")
	}

	return l.load(ctx, evalInput{name: bytecodeName, bytecode: bytecode}, jsEvalFlagCompileOnly)
}

// SetTierUp sets QuickJS's hot-function call_count threshold and host callback.
func (l aotLoader) SetTierUp(threshold uint16, handler aotbridge.TierUpHandler) error {
	return l.setHotHook(xSetTierUpThreshold, uint64(threshold), threshold != 0 && handler != nil, func(on bool) {
		if on {
			l.rt.aot.tierUpHandler = handler
		} else {
			l.rt.aot.tierUpHandler = nil
		}
	})
}

// TierUpThreshold returns QuickJS's current automatic tier-up threshold.
func (l aotLoader) TierUpThreshold() (_ uint16, err error) {
	r := l.rt
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	if !r.hasExport(xGetTierUpThreshold) {
		return 0, aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	return uint16(r.call(xGetTierUpThreshold, r.jsCtx)), nil
}

// SetSpeculate sets QuickJS's Tier 1 -> Tier 1.5 speculative recompilation
// budget and registers handler for env.jsHostSpeculate.
func (l aotLoader) SetSpeculate(threshold uint32, handler aotbridge.SpeculateHandler) error {
	return l.setHotHook(xSetSpeculateThreshold, uint64(threshold), threshold != 0 && handler != nil, func(on bool) {
		if on {
			l.rt.aot.specHandler = handler
		} else {
			l.rt.aot.specHandler = nil
		}
	})
}

// SetRegExpJIT sets QuickJS's hot RegExp execution threshold and registers
// handler for env.jsHostCompileRegExp.
func (l aotLoader) SetRegExpJIT(threshold uint16, handler aotbridge.RegExpCompileHandler) error {
	return l.setHotHook(xSetRegExpThreshold, uint64(threshold), threshold != 0 && handler != nil, func(on bool) {
		if on {
			l.rt.aot.regexpHandler = handler
		} else {
			l.rt.aot.regexpHandler = nil
		}
	})
}

// SetRegExpPoll registers handler for the qngg.regexp_poll AOT import.
func (l aotLoader) SetRegExpPoll(handler aotbridge.RegExpPollHandler) {
	l.rt.aot.regexpPoll = handler
}

// EnsureModule instantiates mod once per runtime and registers its exports
// under moduleName in the runtime's AOT linker.
func (l aotLoader) EnsureModule(moduleName string, mod *wasmtime.Module) error {
	if moduleName == "" || mod == nil {
		return errors.New("qngg: invalid companion module registration")
	}

	r := l.rt

	linker, err := r.ensureAOTLinker()
	if err != nil {
		return err
	}

	if r.aot.definedMods[moduleName] {
		return nil
	}

	st := r.storelike()

	inst, err := wasmtime.NewInstance(st, mod, nil)
	if err != nil {
		return fmt.Errorf("qngg: instantiate companion module %q: %w", moduleName, err)
	}

	if err := linker.DefineInstance(st, moduleName, inst); err != nil {
		return fmt.Errorf("qngg: define companion module %q: %w", moduleName, err)
	}

	r.profiles.add(mod, moduleName)

	if r.aot.definedMods == nil {
		r.aot.definedMods = map[string]bool{}
	}

	r.aot.definedMods[moduleName] = true

	return nil
}

// DisableInterruption reports whether InterruptDisabled is configured.
func (l aotLoader) DisableInterruption() bool { return l.rt.config.disableInterruption() }

// InterruptFlagAddr returns the linear-memory address of QJSRuntime.interrupt_flag.
func (l aotLoader) InterruptFlagAddr() uint32 { return l.rt.interruptFlagAddr }

// EngineProfile returns a deterministic string describing the runtime's
// Wasmtime engine settings for baseline native-code cache keying.
func (l aotLoader) EngineProfile() string {
	return "qngg-epoch=" + strconv.FormatBool(l.rt.config.epochInterruption()) +
		";mem_move=false;stack=" + strconv.Itoa(maxWasmStack) + ";bulk-memory;tail-call;" + wasmengine.Profile
}

func (l aotLoader) setHotHook(exp export, threshold uint64, enabled bool, apply func(bool)) (err error) {
	r := l.rt
	if err := r.interruptErr(); err != nil {
		return err
	}

	if !r.hasExport(exp) {
		return aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	if !enabled {
		apply(false)
		r.call(exp, r.jsCtx, 0)

		return nil
	}

	// Ensure ABI offsets, builtin handles, table, and linker are initialized
	// outside the host callback so jsHostTierUp / jsHostSpeculate never
	// re-enter qjs.wasm.
	if _, err := (aotHost(l)).ABIOffsets(); err != nil {
		return err
	}

	_, _ = (aotHost(l)).BuiltinFuncs()

	if _, err := r.ensureAOTTable(); err != nil {
		return err
	}

	if _, err := r.ensureAOTLinker(); err != nil {
		return err
	}

	apply(true)
	r.call(exp, r.jsCtx, threshold)

	return nil
}

func (l aotLoader) load(
	ctx context.Context, in evalInput, evalFlags uint64,
) (aotbridge.LoadedScript, error) {
	r := l.rt

	var raw uint64

	err := r.withEvalOptions(ctx, in, evalFlags, func(opts uint64) error {
		val := r.call(xEval, r.jsCtx, opts)
		if tagOf(val) == tagException {
			return r.takeException()
		}

		raw = val

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &aotLoadedScript{rt: r, raw: raw}, nil
}

func scriptEvalFlags(flags aotbridge.ScriptFlags) uint64 {
	evalFlags := uint64(jsEvalFlagCompileOnly)

	if flags&aotbridge.ScriptModule != 0 {
		return evalFlags | jsEvalTypeModule | jsEvalFlagStrict
	}

	evalFlags |= jsEvalTypeGlobal
	if flags&aotbridge.ScriptStrict != 0 {
		evalFlags |= jsEvalFlagStrict
	}

	if flags&aotbridge.ScriptTopLevelAwait != 0 {
		evalFlags |= jsEvalFlagAsync
	}

	return evalFlags
}

// aotLoadedScript implements aotbridge.LoadedScript for a compiled but
// un-evaluated JS_TAG_FUNCTION_BYTECODE or JS_TAG_MODULE value.
type aotLoadedScript struct {
	rt       *Runtime
	raw      uint64
	consumed bool
}

// Bytecode serializes the loaded script into QuickJS-NG bytecode bytes.
func (s *aotLoadedScript) Bytecode() (bytecode []byte, err error) {
	if s.consumed || s.raw == 0 {
		return nil, errors.New("qngg: loaded script already evaluated or freed")
	}

	r := s.rt
	if err := r.interruptErr(); err != nil {
		return nil, err
	}

	if !r.hasExport(xWriteBytecode) {
		return nil, aotbridge.ErrNotSupported
	}

	defer recoverInterrupt(r, &err)

	res := r.call(xWriteBytecode, r.jsCtx, s.raw)
	if res == outFailed {
		return nil, r.takeException()
	}

	ptr, size := uint32(res>>32), uint32(res)
	bytecode = bytes.Clone(r.view(ptr, size))
	r.call(xJSFree, r.jsCtx, uint64(ptr))

	return bytecode, nil
}

// RootBytecodePtr returns the root JSFunctionBytecode* pointer for this script.
func (s *aotLoadedScript) RootBytecodePtr() (uint32, error) {
	if s.consumed || s.raw == 0 {
		return 0, errors.New("qngg: loaded script already evaluated or freed")
	}

	return aotBinder{rt: s.rt}.RawBytecodePtr(s.raw)
}

// Eval evaluates the loaded script, consuming this handle, and returns the
// completion *Value.
func (s *aotLoadedScript) Eval(ctx context.Context) (val any, err error) {
	if s.consumed || s.raw == 0 {
		return nil, errors.New("qngg: loaded script already evaluated or freed")
	}

	r := s.rt
	if !r.hasExport(xEvalLoaded) {
		return nil, aotbridge.ErrNotSupported
	}

	if err := r.enter(ctx); err != nil {
		return nil, err
	}
	defer r.exit()
	defer recoverInterrupt(r, &err)

	raw := s.raw
	s.raw = 0
	s.consumed = true

	return r.result(r.call(xEvalLoaded, r.jsCtx, raw))
}

// Free releases the un-evaluated script handle if Eval has not been called.
func (s *aotLoadedScript) Free() {
	if s == nil || s.consumed || s.raw == 0 {
		return
	}

	raw := s.raw
	s.raw = 0
	s.consumed = true
	s.rt.freeValue(raw)
}
