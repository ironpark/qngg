package aot

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/unit"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// sharedBindState owns the shared-memory Tier 2 Wasm module, instance, table
// slots, and cached stats counters attached to a Binding when
// BindConfig.SharedMemory is enabled. All methods are nil-safe.
type sharedBindState struct {
	host     aotbridge.Host
	mod      *wasmtime.Module
	inst     *wasmtime.Instance
	slots    []uint32
	gen      uint64
	native   uint64
	declines uint64
	deopts   uint64
}

func (s *sharedBindState) nativeCount() uint64 {
	if s == nil {
		return 0
	}

	return s.native
}

func (s *sharedBindState) declineCount() uint64 {
	if s == nil {
		return 0
	}

	return s.declines
}

func (s *sharedBindState) deoptCount() uint64 {
	if s == nil {
		return 0
	}

	return s.deopts
}

func (s *sharedBindState) refresh() {
	if s == nil || s.inst == nil || s.host == nil {
		return
	}

	st := s.host.Store()
	if st == nil {
		return
	}

	s.native = readSharedCounter(st, s.inst, wasmgen.SharedExportNativeCalls)
	s.declines = readSharedCounter(st, s.inst, wasmgen.SharedExportGuardDeclines)
	s.deopts = readSharedCounter(st, s.inst, wasmgen.SharedExportDeoptBailouts)
}

func (s *sharedBindState) close() {
	if s == nil {
		return
	}

	if s.host != nil && len(s.slots) > 0 && s.host.Table().Generation() == s.gen {
		_, _ = s.host.Binder().UnbindSlots(s.slots)
		s.host.Table().FreeSlots(s.slots, s.gen)
	}

	if s.mod != nil {
		s.mod.Close()
		s.mod = nil
	}

	s.inst = nil
	s.slots = nil
}

func readSharedCounter(st wasmtime.Storelike, inst *wasmtime.Instance, name string) uint64 {
	ext := inst.GetExport(st, name)
	if ext == nil {
		return 0
	}

	g := ext.Global()
	if g == nil {
		return 0
	}

	return uint64(g.Get(st).I64())
}

func validateInstanceConfig(c InstanceConfig) error {
	maxMem := c.MaxMemoryBytes
	if maxMem == 0 {
		maxMem = DefaultMaxMemoryBytes
	}

	if maxMem < wasmgen.PageBytes || maxMem > MaxAllowedMemoryBytes {
		return fmt.Errorf("aot: MaxMemoryBytes %d is outside [%d, %d]",
			maxMem, wasmgen.PageBytes, MaxAllowedMemoryBytes)
	}

	if c.TrimAboveBytes < 0 {
		return fmt.Errorf("aot: negative TrimAboveBytes %d", c.TrimAboveBytes)
	}

	return nil
}

func (m *Module) bindShared(
	ctx context.Context, rt *qngg.Runtime, plan *bindPlan, cfg BindConfig, kit *qngg.Value, hook func(k int),
) (*Binding, error) {
	if err := validateInstanceConfig(cfg.Instance); err != nil {
		return nil, err
	}

	if _, err := plan.preflight(ctx, kit); err != nil {
		return nil, err
	}

	host, abiOffsets, ok, err := resolveSharedHost(rt)
	if err != nil {
		return nil, err
	}

	if !ok {
		return m.bindIsolated(ctx, rt, plan, cfg, kit, hook)
	}

	avail := host.Table().Available()
	if avail == 0 {
		return m.bindIsolated(ctx, rt, plan, cfg, kit, hook)
	}

	candidates := selectSharedCandidates(plan.funcs, cfg.TrustedBindings, avail)
	if len(candidates) == 0 {
		return m.bindIsolated(ctx, rt, plan, cfg, kit, hook)
	}

	irMod, err := m.compileSharedIR()
	if err != nil {
		return nil, err
	}

	if irMod == nil {
		return m.bindIsolated(ctx, rt, plan, cfg, kit, hook)
	}

	out, err := wasmgen.EmitShared(irMod, sharedABIFromOffsets(abiOffsets), wasmgen.SharedConfig{
		DisableInterrupts: !m.interruptible || host.Loader().DisableInterruption(),
		FastMath:          m.fastMath,
		Funcs:             candidates,
	})
	if err != nil {
		return nil, &InternalError{Stage: "wasmgen", Cause: err}
	}

	sharedMetas, sharedExports, isoMetas := m.partitionSharedFuncs(plan.funcs, out.Funcs, cfg.TrustedBindings)
	if len(sharedMetas) == 0 {
		return m.bindIsolated(ctx, rt, plan, cfg, kit, hook)
	}

	sh, err := installSharedModule(rt, host, out, sharedMetas, sharedExports)
	if err != nil {
		return nil, err
	}

	b := &Binding{
		rt:     rt,
		global: rt.Global(),
		shared: sh,
		names:  plan.names(),
	}

	if len(isoMetas) > 0 {
		inst, err := m.Instantiate(cfg.Instance)
		if err != nil {
			sh.close()

			return nil, err
		}

		b.inst = inst
		b.fillFn, b.commitFn = b.fill, b.commit

		if err := b.install(ctx, subBindPlan(isoMetas), cfg, kit, hook); err != nil {
			sh.close()

			_ = inst.Close()

			return nil, err
		}

		runtime.AddCleanup(b, func(in *Instance) { _ = in.Close() }, inst)
	}

	register(rt, b)

	return b, nil
}

func resolveSharedHost(rt *qngg.Runtime) (aotbridge.Host, aotbridge.ABIOffsets, bool, error) {
	host, err := aotbridge.HostFor(rt)
	if err != nil {
		if errors.Is(err, aotbridge.ErrNotSupported) {
			return nil, aotbridge.ABIOffsets{}, false, nil
		}

		return nil, aotbridge.ABIOffsets{}, false, fmt.Errorf("aot: shared bind host: %w", err)
	}

	abiOffsets, err := host.ABIOffsets()
	if err != nil {
		if errors.Is(err, aotbridge.ErrNotSupported) {
			return nil, aotbridge.ABIOffsets{}, false, nil
		}

		return nil, aotbridge.ABIOffsets{}, false, fmt.Errorf("aot: shared bind ABI offsets: %w", err)
	}

	return host, abiOffsets, true, nil
}

func (m *Module) compileSharedIR() (*ir.Module, error) {
	m.mu.Lock()
	closed := m.closed
	bc := m.bytecode
	m.mu.Unlock()

	if closed {
		return nil, ErrClosed
	}

	if len(bc) == 0 {
		return nil, nil
	}

	file, err := qjsbc.Decode(bc, qjsbc.Limits(m.limits))
	if err != nil {
		return nil, decodeError(err)
	}

	res, err := unit.Compile(file, unit.Options{StrictTranscendentals: m.strictTrans})
	if err != nil {
		return nil, &InternalError{Stage: "unit", Cause: err}
	}

	return res.Module, nil
}

func selectSharedCandidates(funcs []*funcMeta, trusted bool, avail int) []wasmgen.SharedFuncSpec {
	var candidates []wasmgen.SharedFuncSpec

	for _, f := range funcs {
		if !trusted && !hasNoMutableDeps(f) {
			continue
		}

		mut := make([]bool, len(f.info.Params))
		for i, p := range f.info.Params {
			mut[i] = p.Mutated
		}

		candidates = append(candidates, wasmgen.SharedFuncSpec{
			FuncIndex: f.index,
			Mutated:   mut,
		})

		if len(candidates) == avail {
			break
		}
	}

	return candidates
}

func hasNoMutableDeps(f *funcMeta) bool {
	return len(f.deps.Funcs) == 0 &&
		len(f.deps.Globals) == 0 &&
		len(f.deps.MathProps) == 0 &&
		len(f.deps.NumberProps) == 0 &&
		f.arrays == 0
}

func sharedABIFromOffsets(a aotbridge.ABIOffsets) wasmgen.SharedABI {
	return wasmgen.SharedABI{
		OffCtxRuntime:            a.CtxRuntime,
		OffRTCurStackFrame:       a.RuntimeCurStackFrame,
		OffStackFrameIsCtorByte:  a.StackFrameIsCtorOff,
		MaskStackFrameIsCtor:     a.StackFrameIsCtorMask,
		OffObjClassID:            a.ObjClassID,
		OffObjFastArrayByte:      a.ObjFastArrayOff,
		MaskObjFastArray:         a.ObjFastArrayMask,
		OffObjArrayPtr:           a.ObjArrayPtr,
		OffObjArrayCount:         a.ObjArrayCount,
		OffObjArrayTypedArray:    a.ObjTypedArray,
		OffObjArrayBuffer:        a.ObjArrayBuffer,
		OffTypedArrayBuffer:      a.TypedArrayBuffer,
		OffArrayBufferDetached:   a.ArrayBufferDetached,
		OffArrayBufferImmutable:  a.ArrayBufferImmutable,
		OffArrayBufferMaxByteLen: a.ArrayBufferMaxByteLen,
		ClassFloat64Array:        a.ClassFloat64Array,
		OffObjFuncVarRefs:        a.ObjFuncVarRefs,
		OffVarRefPValue:          a.VarRefPValue,
		ClassArray:               a.ClassArray,
		OffObjProp:               a.ObjProp,
		OffObjNumElemsByte:       a.ObjNumElemsOff,
		MaskObjNumElems:          a.ObjNumElemsMask,
		OffObjFuncBytecode:       a.ObjFuncBytecode,
		OffFuncBCAOTFallbackSlot: a.BytecodeAOTFallbackSlot,
		ClassBytecodeFunction:    a.ClassBytecodeFunction,
	}
}

func (m *Module) partitionSharedFuncs(
	funcs []*funcMeta, emitted []wasmgen.SharedFunc, trusted bool,
) (sharedMetas []*funcMeta, sharedExports []string, isoMetas []*funcMeta) {
	sharedMap := make(map[int]string, len(emitted))
	for _, sf := range emitted {
		sharedMap[sf.FuncIndex] = sf.ExportName
	}

	if !trusted && len(sharedMap) > 0 {
		// Any function referenced in deps.Funcs by an isolated wrapper must
		// stay in isoPlan so the wrapper guard can check it.
		for changed := true; changed; {
			changed = false

			for _, f := range funcs {
				if _, ok := sharedMap[f.index]; ok {
					continue
				}

				for _, depName := range f.deps.Funcs {
					depIdx, ok := m.byName[depName]
					if !ok {
						continue
					}

					if _, isShared := sharedMap[depIdx]; isShared {
						delete(sharedMap, depIdx)

						changed = true
					}
				}
			}
		}
	}

	for _, f := range funcs {
		if expName, ok := sharedMap[f.index]; ok {
			sharedMetas = append(sharedMetas, f)
			sharedExports = append(sharedExports, expName)
		} else {
			isoMetas = append(isoMetas, f)
		}
	}

	return sharedMetas, sharedExports, isoMetas
}

func installSharedModule(
	rt *qngg.Runtime,
	host aotbridge.Host,
	out *wasmgen.SharedOutput,
	sharedMetas []*funcMeta,
	sharedExports []string,
) (*sharedBindState, error) {
	if len(out.LibmImports) > 0 {
		lm, err := libmForEngine(host.Engine())
		if err != nil {
			return nil, err
		}

		describeLibm(host, lm)

		if err := host.Loader().EnsureModule(wasmgen.SharedLibmModule, lm); err != nil {
			return nil, &InternalError{Stage: instantiateStage, Cause: err}
		}
	}

	sharedMod, err := host.CompileModule(out.Wasm)
	if err != nil {
		return nil, &InternalError{Stage: wasmtimeStage, Cause: err}
	}

	dumpModule(out.Wasm, sharedMod)

	describeModule(host, sharedMod, aotbridge.ModuleInfo{
		Kind: profileKindShared,
		Labels: exportLabels(len(sharedExports), func(i int) (string, string) {
			return sharedExports[i], sharedMetas[i].debugName
		}),
	})

	sharedInst, err := host.Instantiate(sharedMod)
	if err != nil {
		sharedMod.Close()

		return nil, &InternalError{Stage: instantiateStage, Cause: err}
	}

	st := host.Store()

	if out.NeedPollInt {
		if setIntFn := sharedInst.GetFunc(st, wasmgen.SharedExportSetIntFlag); setIntFn != nil {
			if _, err := setIntFn.Call(st, int32(host.Loader().InterruptFlagAddr())); err != nil {
				sharedMod.Close()

				return nil, &InternalError{Stage: instantiateStage, Cause: err}
			}
		}
	}

	wasmFuncs := make([]*wasmtime.Func, len(sharedExports))
	for i, expName := range sharedExports {
		fn := sharedInst.GetFunc(st, expName)
		if fn == nil {
			sharedMod.Close()

			return nil, &InternalError{
				Func:  sharedMetas[i].info.Name,
				Stage: instantiateStage,
				Cause: fmt.Errorf("missing exported shared guard %q", expName),
			}
		}

		wasmFuncs[i] = fn
	}

	slots, gen, err := host.Table().InstallFuncs(wasmFuncs)
	if err != nil {
		sharedMod.Close()

		return nil, fmt.Errorf("aot: shared bind install table slots: %w", err)
	}

	for i, f := range sharedMetas {
		fnVal, gerr := rt.Get(f.info.Name)
		if gerr != nil {
			rollbackSharedBind(host, sharedMod, slots, i, gen)

			return nil, &BindError{Name: f.info.Name, Detail: gerr.Error()}
		}

		berr := host.Binder().BindValue(fnVal, slots[i], 0)
		fnVal.Free()

		if berr != nil {
			rollbackSharedBind(host, sharedMod, slots, i, gen)

			if errors.Is(berr, aotbridge.ErrInvalidTarget) {
				return nil, &BindError{Name: f.info.Name, Detail: "is not a bindable JavaScript function"}
			}

			return nil, fmt.Errorf("aot: shared bind %q: %w", f.info.Name, berr)
		}
	}

	return &sharedBindState{
		host:  host,
		mod:   sharedMod,
		inst:  sharedInst,
		slots: slots,
		gen:   gen,
	}, nil
}

func rollbackSharedBind(
	host aotbridge.Host, mod *wasmtime.Module, slots []uint32, boundCount int, gen uint64,
) {
	if boundCount > 0 {
		_, _ = host.Binder().UnbindSlots(slots[:boundCount])
	}

	host.Table().FreeSlots(slots, gen)
	mod.Close()
}

// subBindPlan builds a bindPlan for the isolated subset of functions in hybrid
// SharedMemory mode (the full plan was already validated by Module.bindPlan).
func subBindPlan(funcs []*funcMeta) *bindPlan {
	p := &bindPlan{funcs: funcs}
	consts := map[string]float64{}
	globals, mathProps, numberProps := map[string]bool{}, map[string]bool{}, map[string]bool{}

	for _, f := range funcs {
		for _, c := range f.deps.Consts {
			consts[c.Name] = c.Value
		}

		for _, g := range f.deps.Globals {
			globals[g] = true
		}

		for _, name := range f.deps.MathProps {
			mathProps[name] = true
			globals[globalMath] = true
		}

		for _, name := range f.deps.NumberProps {
			numberProps[name] = true
			globals[globalNumber] = true
		}

		p.arrays = p.arrays || f.arrays > 0
	}

	for _, name := range sortedNames(consts) {
		p.consts = append(p.consts, unit.ConstDep{Name: name, Value: consts[name]})
	}

	p.globals = sortedNames(globals)
	p.mathProps = sortedNames(mathProps)
	p.numberProps = sortedNames(numberProps)

	return p
}
