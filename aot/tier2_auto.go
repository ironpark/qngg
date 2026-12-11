package aot

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"runtime"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/unit"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const (
	tier2SharedCacheKeyDomain = "qngg-aot-tier2-shared-cache-v1"
	tier2CompilerVersion      = "tier2-shared-v3"
	tier2SharedArtifactMagic  = "QT22"

	tier2FlagNeedPollInt byte = 1 << 0
	tier2FlagNeedTable   byte = 1 << 1
)

type tier2AutoOptions struct {
	detached          bool
	disableInterrupts bool
	disableStackCheck bool
	fastMath          bool
	// plainArrays adds plain number-only Array variants (ir.ElemValue) of
	// the functions with array parameters, and makes every guard fall back
	// to the function's Tier 1 code on a decline (Fallback): the Baseline
	// path then binds Tier 2 over Tier 1 instead of skipping Tier 1.
	plainArrays  bool
	skipPreorder map[int]bool
	limits       CompileLimits
}

type tier2CompiledFunc struct {
	PreorderIndex int
	ExportName    string
	Name          string
	// Fallback: the guard calls aot_fallback_slot on a decline, so the
	// function is bound over its Tier 1 code (see bindTier2OverBaseline).
	Fallback bool
}

type tier2CacheMeta struct {
	TotalFuncs  uint32
	NeedPollInt bool
	NeedTable   bool
	LibmImports []string
	Funcs       []tier2CompiledFunc
}

type tier2Compiled struct {
	mod  *wasmtime.Module
	meta tier2CacheMeta
}

type tier2Candidate struct {
	preIdx   int
	fn       *qjsbc.Func
	bindAtom qjsbc.AtomID
	bindName string
	debug    string
}

// tryCompileTier2Shared attempts to compile Tier-2-eligible numeric/TypedArray
// loop or FastMath functions from bcBytes into a single shared-memory Wasm
// module using unit.Compile + wasmgen.EmitShared (SIMD128, 4x scalar unroll,
// and opt-in FastMath). It returns (nil, false) when no function in bcBytes is
// eligible or on any non-fatal decline so Tier 1 Baseline handles compilation.
func tryCompileTier2Shared(
	host aotbridge.Host,
	cache Cache,
	abiOffsets aotbridge.ABIOffsets,
	engineProfile string,
	bcBytes []byte,
	opt tier2AutoOptions,
) (*tier2Compiled, bool) {
	if len(bcBytes) == 0 || activeDeoptStress() != nil {
		// The deopt stress mode covers Tier 1 only.
		return nil, false
	}

	var key CacheKey

	if cache != nil {
		key = tier2SharedCacheKey(abiOffsets, engineProfile, bcBytes, opt)
		if cached := tryLoadCachedTier2Shared(host.Engine(), cache, key); cached != nil {
			return cached, true
		}
	}

	file := decodeTier2Bytecode(bcBytes, opt.limits, opt.detached)
	if file == nil {
		return nil, false
	}

	statics, keys := tier2ClosureInfo(file)

	cands := collectTier2Candidates(file, opt)
	if len(cands) == 0 {
		return nil, false
	}

	cands = addStaticCallees(file, cands, statics, opt)

	synth, byBindName := buildTier2SynthFile(file, cands)
	if len(byBindName) == 0 {
		return nil, false
	}

	res, err := unit.Compile(synth, unit.Options{CaptureReads: true, StaticClosures: statics, CaptureKeys: keys})
	if err != nil || res == nil || res.Module == nil || len(res.Funcs) == 0 {
		return nil, false
	}

	module := res.Module

	var plainIdx []int
	if opt.plainArrays {
		module, plainIdx = addPlainArrayVariants(res.Module)
	}

	specs, candByIdx := selectTier2Specs(res, byBindName, tier2SelectOptions{
		fastMath:           opt.fastMath,
		typedArrayEvidence: fileReferencesAtom(file, "Float64Array"),
		plainIdx:           plainIdx,
	})
	if len(specs) == 0 {
		return nil, false
	}

	out, err := wasmgen.EmitShared(module, sharedABIFromOffsets(abiOffsets), wasmgen.SharedConfig{
		DisableInterrupts: opt.disableInterrupts,
		DisableStackCheck: opt.disableStackCheck,
		FastMath:          opt.fastMath,
		Funcs:             specs,
	})
	if err != nil || out == nil || len(out.Wasm) == 0 || len(out.Funcs) == 0 {
		return nil, false
	}

	meta := buildTier2CacheMeta(uint32(len(file.Funcs())), out, candByIdx, opt.plainArrays)
	if len(meta.Funcs) == 0 {
		return nil, false
	}

	mod, err := host.CompileModule(out.Wasm)
	if err != nil {
		return nil, false
	}

	dumpModule(out.Wasm, mod)

	if err := checkTier2SharedModuleABI(mod, &meta); err != nil {
		mod.Close()

		return nil, false
	}

	if cache != nil {
		if native, serr := mod.Serialize(); serr != nil {
			reportCacheError(cache, fmt.Errorf("aot: tier2 cache: serialize: %w", serr))
		} else {
			cache.Put(key, encodeTier2Artifact(&meta, native))
		}
	}

	return &tier2Compiled{mod: mod, meta: meta}, false
}

func decodeTier2Bytecode(bcBytes []byte, limits CompileLimits, detached bool) *qjsbc.File {
	var (
		file *qjsbc.File
		err  error
	)

	if detached {
		file, err = qjsbc.DecodeFunction(bcBytes, qjsbc.Limits(limits))
	} else {
		file, err = qjsbc.Decode(bcBytes, qjsbc.Limits(limits))
	}

	if err != nil {
		return nil
	}

	return file
}

func collectTier2Candidates(file *qjsbc.File, opt tier2AutoOptions) []tier2Candidate {
	funcs := file.Funcs()

	startIdx := 1
	if opt.detached {
		startIdx = 0
	}

	if startIdx >= len(funcs) {
		return nil
	}

	var cands []tier2Candidate

	for preIdx := startIdx; preIdx < len(funcs); preIdx++ {
		if opt.skipPreorder[preIdx] {
			continue
		}

		fn := funcs[preIdx]
		if !isTier2FuncPreCandidate(file, fn, opt.fastMath) {
			continue
		}

		name := ""
		if fn.Name != qjsbc.AtomNull {
			name = file.AtomString(fn.Name)
		}

		cands = append(cands, tier2Candidate{
			preIdx: preIdx,
			fn:     fn,
			debug:  name,
		})
	}

	return cands
}

// isTier2FuncPreCandidate performs a fast bytecode pre-filter so functions
// without loops (or FastMath transcendentals when enabled), or that write a
// captured closure variable, are rejected in nanoseconds without invoking
// unit.Compile. Functions that only read captured variables stay eligible:
// unit.Options.CaptureReads lowers each read to a trailing number parameter
// that the shared guard reloads from the closure's var_refs on every entry.
// addStaticCallees adds to cands the functions they call through static
// closures (tier2ClosureInfo) that have no loop: Tier 2 compiles them for
// their callers (selectTier2Specs does not bind them).
func addStaticCallees(
	file *qjsbc.File, cands []tier2Candidate, statics map[*qjsbc.Func]map[int]*qjsbc.Func, opt tier2AutoOptions,
) []tier2Candidate {
	if len(statics) == 0 {
		return cands
	}

	funcs := file.Funcs()
	preIdx := make(map[*qjsbc.Func]int, len(funcs))

	for i, fn := range funcs {
		preIdx[fn] = i
	}

	have := make(map[*qjsbc.Func]bool, len(cands))
	for _, c := range cands {
		have[c.fn] = true
	}

	for k := 0; k < len(cands); k++ {
		for _, g := range statics[cands[k].fn] {
			i, ok := preIdx[g]
			if !ok || have[g] || opt.skipPreorder[i] || !isTier2FuncShapeCandidate(g) {
				continue
			}

			have[g] = true
			name := ""

			if g.Name != qjsbc.AtomNull {
				name = file.AtomString(g.Name)
			}

			cands = append(cands, tier2Candidate{preIdx: i, fn: g, debug: name})
		}
	}

	return cands
}

// isTier2FuncShapeCandidate reports whether unit.Compile may compile fn:
// a normal function with simple parameters that assigns no closure
// variable.
func isTier2FuncShapeCandidate(fn *qjsbc.Func) bool {
	if fn == nil ||
		fn.Kind != qjsbc.FuncNormal ||
		fn.IsDerivedCtor ||
		fn.NeedHomeObject ||
		!fn.HasSimpleParams ||
		len(fn.VarDefs) != fn.ArgCount+fn.VarCount ||
		len(fn.Insts) == 0 {
		return false
	}

	for i := range fn.Insts {
		switch fn.Insts[i].Op {
		case qjsbc.OpPutVarRef, qjsbc.OpSetVarRef, qjsbc.OpPutVarRefCheck,
			qjsbc.OpPutVarRefCheckInit, qjsbc.OpMakeVarRefRef:
			return false
		}
	}

	return true
}

func isTier2FuncPreCandidate(file *qjsbc.File, fn *qjsbc.Func, fastMath bool) bool {
	if !isTier2FuncShapeCandidate(fn) {
		return false
	}

	for i := range fn.Insts {
		in := &fn.Insts[i]
		if (in.Target >= 0 && in.Target <= i) || (fastMath && isFastMathBytecodeOp(file, in)) {
			return true
		}
	}

	return false
}

func isFastMathBytecodeOp(file *qjsbc.File, in *qjsbc.Inst) bool {
	if in.Op == qjsbc.OpPow {
		return true
	}

	if in.Op != qjsbc.OpGetField && in.Op != qjsbc.OpGetField2 {
		return false
	}

	name, ok := file.AtomName(in.Atom)
	if !ok {
		return false
	}

	switch name {
	case "sin", "cos", "tan", "exp", "log", "pow":
		return true
	default:
		return false
	}
}

// buildTier2SynthFile wraps candidate functions in a synthetic script root
// bound to fresh, unreferenced predefined atoms so unit.Compile can lower
// individual standalone or nested functions (including detached tier-up
// functions) without exposing any global-call dependencies.
func buildTier2SynthFile(file *qjsbc.File, cands []tier2Candidate) (*qjsbc.File, map[string]tier2Candidate) {
	used := collectUsedAtoms(file)
	freeAtoms := findUnusedPredefinedAtoms(file, used, len(cands))

	limit := min(len(cands), len(freeAtoms))
	if limit == 0 {
		return nil, nil
	}

	cpool := make([]qjsbc.Const, limit)
	insts := make([]qjsbc.Inst, 0, limit*2+1)
	byName := make(map[string]tier2Candidate, limit)

	for i := range limit {
		cand := cands[i]
		cand.bindAtom = freeAtoms[i]
		cand.bindName, _ = file.AtomName(freeAtoms[i])

		cpool[i] = qjsbc.Const{Kind: qjsbc.ConstFunc, Func: cand.fn}
		insts = append(insts,
			qjsbc.Inst{Op: qjsbc.OpFclosure, A: int32(i), Target: -1},
			qjsbc.Inst{Op: qjsbc.OpDefineFunc, Atom: cand.bindAtom, Target: -1},
		)
		byName[cand.bindName] = cand
	}

	insts = append(insts, qjsbc.Inst{Op: qjsbc.OpReturnUndef, Target: -1})

	synth := *file
	synth.IsModule = false
	synth.Module = nil
	synth.Root = &qjsbc.Func{
		Kind:            qjsbc.FuncNormal,
		HasSimpleParams: true,
		StackSize:       2,
		CPool:           cpool,
		Insts:           insts,
	}

	return &synth, byName
}

func collectUsedAtoms(file *qjsbc.File) map[qjsbc.AtomID]bool {
	used := make(map[qjsbc.AtomID]bool)

	for _, fn := range file.Funcs() {
		if fn.Name != qjsbc.AtomNull {
			used[fn.Name] = true
		}

		for i := range fn.Insts {
			if a := fn.Insts[i].Atom; a != qjsbc.AtomNull {
				used[a] = true
			}
		}
	}

	return used
}

func findUnusedPredefinedAtoms(file *qjsbc.File, used map[qjsbc.AtomID]bool, want int) []qjsbc.AtomID {
	atoms := make([]qjsbc.AtomID, 0, want)

	for id := qjsbc.AtomID(1); id < qjsbc.FirstLocalAtom && len(atoms) < want; id++ {
		if used[id] {
			continue
		}

		name, ok := file.AtomName(id)
		if !ok || isTier2ReservedBuiltin(name) {
			continue
		}

		atoms = append(atoms, id)
	}

	return atoms
}

func isTier2ReservedBuiltin(name string) bool {
	switch name {
	case "undefined", "NaN", "Infinity", "Math", "Number",
		"Int8Array", "Uint8Array", "Uint8ClampedArray",
		"Int16Array", "Uint16Array",
		"Int32Array", "Uint32Array",
		"Float32Array", "Float64Array":
		return true
	default:
		return false
	}
}

type tier2SelectOptions struct {
	fastMath bool
	// typedArrayEvidence reports that the bytecode references the
	// Float64Array global. Without plain Array variants, a closure that
	// reads captured variables and takes array parameters is only promoted
	// with that evidence: a Tier 2 guard miss (for example a plain Array
	// argument, as in Octane NavierStokes' FluidField helpers) then declines
	// straight to the QuickJS interpreter, because Tier 2 replaces the
	// function's Baseline code, so promoting such a closure on an
	// Array-based workload would be a large regression.
	typedArrayEvidence bool
	// plainIdx, when non-nil, maps a function index to its plain Array
	// variant (-1: none) from addPlainArrayVariants. Every spec then falls
	// back to Tier 1 on a decline.
	plainIdx []int
}

// selectTier2Specs picks the compiled functions worth binding to Tier 2.
func selectTier2Specs(
	res *unit.Result,
	byBindName map[string]tier2Candidate,
	so tier2SelectOptions,
) ([]wasmgen.SharedFuncSpec, map[int]tier2Candidate) {
	fastMath := so.fastMath
	plain := so.plainIdx != nil

	specs := make([]wasmgen.SharedFuncSpec, 0, len(res.Funcs))
	candByIdx := make(map[int]tier2Candidate, len(res.Funcs))

	for i := range res.Funcs {
		fm := &res.Funcs[i]

		cand, ok := byBindName[fm.Name]
		if !ok {
			continue
		}

		irf := res.Module.Funcs[fm.Index]
		if !isTier2Worthy(fm, irf, fastMath) {
			continue
		}

		if len(fm.Captures) > 0 && !so.typedArrayEvidence && hasArrayParam(fm) && !plain {
			continue
		}

		// irf.Params = the JS parameters (fm.Params) followed by one number
		// per captured closure variable (fm.Captures), never mutated.
		if len(irf.Params) != len(fm.Params)+len(fm.Captures) {
			continue
		}

		mut := make([]bool, len(irf.Params))
		for j, p := range fm.Params {
			mut[j] = p.Mutated
		}

		spec := wasmgen.SharedFuncSpec{
			FuncIndex: fm.Index,
			Mutated:   mut,
			Captures:  fm.Captures,
			Fallback:  plain,
		}

		if slices.ContainsFunc(fm.CapturePaths, func(p []int) bool { return len(p) > 1 }) {
			spec.CapturePaths = fm.CapturePaths
		}

		if plain && hasArrayParam(fm) && so.plainIdx[fm.Index] >= 0 {
			spec.HasPlain = true
			spec.PlainIndex = so.plainIdx[fm.Index]
			candByIdx[spec.PlainIndex] = cand
		}

		specs = append(specs, spec)
		candByIdx[fm.Index] = cand
	}

	return specs, candByIdx
}

// addPlainArrayVariants returns mod extended with a plain number-only Array
// variant of every function that allocates no array and calls only such
// functions: a copy with its Float64Array types replaced by ir.ElemValue
// and its calls redirected to the copies. plainIdx maps a function index
// to its variant's index, or -1.
func addPlainArrayVariants(mod *ir.Module) (*ir.Module, []int) {
	n := len(mod.Funcs)
	ok := make([]bool, n)

	for i, f := range mod.Funcs {
		ok[i] = !slices.ContainsFunc(f.Blocks, func(b *ir.Block) bool {
			return slices.ContainsFunc(b.Insts, func(v *ir.Value) bool { return v.Op == ir.OpNewArray })
		})
	}

	for changed := true; changed; {
		changed = false

		for i, f := range mod.Funcs {
			if ok[i] && slices.ContainsFunc(irCallees(f), func(c int) bool { return !ok[c] }) {
				ok[i] = false
				changed = true
			}
		}
	}

	plainIdx := make([]int, n)
	out := &ir.Module{Funcs: slices.Clone(mod.Funcs)}

	for i := range mod.Funcs {
		plainIdx[i] = -1

		if ok[i] {
			plainIdx[i] = len(out.Funcs)
			out.Funcs = append(out.Funcs, nil)
		}
	}

	retype := func(t ir.Type) ir.Type {
		if t.Kind == ir.KindArray && t.Elem == ir.ElemFloat64 {
			t.Elem = ir.ElemValue
		}

		return t
	}

	for i, f := range mod.Funcs {
		if !ok[i] {
			continue
		}

		g := ir.CloneFunc(f, retype)
		g.Index = plainIdx[i]

		for _, b := range g.Blocks {
			for _, v := range b.Insts {
				if v.Op == ir.OpCall {
					v.Aux = int64(plainIdx[v.Aux])
				}
			}

			if b.Term.Kind == ir.TermTailCall {
				b.Term.Callee = plainIdx[b.Term.Callee]
			}
		}

		out.Funcs[g.Index] = g
	}

	return out, plainIdx
}

// irCallees lists the functions f calls.
func irCallees(f *ir.Func) []int {
	var out []int

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.Op == ir.OpCall {
				out = append(out, int(v.Aux))
			}
		}

		if b.Term.Kind == ir.TermTailCall {
			out = append(out, b.Term.Callee)
		}
	}

	return out
}

func isTier2Worthy(fm *unit.FuncMeta, irf *ir.Func, fastMath bool) bool {
	if irf == nil ||
		len(fm.Deps.Funcs) > 0 ||
		len(fm.Deps.Consts) > 0 ||
		len(fm.Deps.NumberProps) > 0 {
		return false
	}

	for _, g := range fm.Deps.Globals {
		if g != globalMath {
			return false
		}
	}

	return hasIRLoop(irf) || (fastMath && hasFastMathIR(irf))
}

func hasArrayParam(fm *unit.FuncMeta) bool {
	for _, p := range fm.Params {
		if p.Kind == unit.ParamFloat64Array {
			return true
		}
	}

	return false
}

// fileReferencesAtom reports whether any function of file names the atom
// called name (for example a get_var of a global constructor).
func fileReferencesAtom(file *qjsbc.File, name string) bool {
	id, ok := file.LookupAtom(name)
	if !ok {
		return false
	}

	for _, fn := range file.Funcs() {
		for i := range fn.Insts {
			if fn.Insts[i].Atom == id {
				return true
			}
		}
	}

	return false
}

func hasIRLoop(f *ir.Func) bool {
	for _, b := range f.Blocks {
		for _, s := range b.Succs {
			if s.ID <= b.ID {
				return true
			}
		}
	}

	return false
}

func hasFastMathIR(f *ir.Func) bool {
	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			switch v.Op {
			case ir.OpMath:
				switch ir.MathFn(v.Aux) {
				case ir.MathSin, ir.MathCos, ir.MathTan, ir.MathExp, ir.MathLog:
					return true
				}
			case ir.OpPow:
				return true
			}
		}
	}

	return false
}

func buildTier2CacheMeta(
	totalFuncs uint32,
	out *wasmgen.SharedOutput,
	candByIdx map[int]tier2Candidate,
	fallback bool,
) tier2CacheMeta {
	funcs := make([]tier2CompiledFunc, 0, len(out.Funcs))

	for _, sf := range out.Funcs {
		cand, ok := candByIdx[sf.FuncIndex]
		if !ok {
			continue
		}

		funcs = append(funcs, tier2CompiledFunc{
			PreorderIndex: cand.preIdx,
			ExportName:    sf.ExportName,
			Name:          cand.debug,
			Fallback:      fallback,
		})
	}

	slices.SortFunc(funcs, func(a, b tier2CompiledFunc) int {
		return a.PreorderIndex - b.PreorderIndex
	})

	return tier2CacheMeta{
		TotalFuncs:  totalFuncs,
		NeedPollInt: out.NeedPollInt,
		NeedTable:   out.NeedTable,
		LibmImports: slices.Clone(out.LibmImports),
		Funcs:       funcs,
	}
}

func instantiateAndInstallTier2(
	host aotbridge.Host,
	t2 *tier2Compiled,
	toBind []tier2CompiledFunc,
) ([]uint32, uint64, *wasmtime.Instance, error) {
	if len(t2.meta.LibmImports) > 0 {
		lm, err := libmForEngine(host.Engine())
		if err != nil {
			return nil, 0, nil, err
		}

		describeLibm(host, lm)

		if err := host.Loader().EnsureModule(wasmgen.SharedLibmModule, lm); err != nil {
			return nil, 0, nil, &InternalError{Stage: instantiateStage, Cause: err}
		}
	}

	describeModule(host, t2.mod, aotbridge.ModuleInfo{
		Kind: profileKindTier2,
		Labels: exportLabels(len(t2.meta.Funcs), func(i int) (string, string) {
			return t2.meta.Funcs[i].ExportName, t2.meta.Funcs[i].Name
		}),
	})

	inst, err := host.Instantiate(t2.mod)
	if err != nil {
		return nil, 0, nil, &InternalError{Stage: instantiateStage, Cause: err}
	}

	st := host.Store()

	if t2.meta.NeedPollInt {
		if setIntFn := inst.GetFunc(st, wasmgen.SharedExportSetIntFlag); setIntFn != nil {
			if _, err := setIntFn.Call(st, int32(host.Loader().InterruptFlagAddr())); err != nil {
				return nil, 0, nil, &InternalError{Stage: instantiateStage, Cause: err}
			}
		}
	}

	wasmFuncs := make([]*wasmtime.Func, len(toBind))
	for i, tf := range toBind {
		fn := inst.GetFunc(st, tf.ExportName)
		if fn == nil {
			return nil, 0, nil, &InternalError{
				Func:  tf.Name,
				Stage: instantiateStage,
				Cause: fmt.Errorf("missing exported tier2 guard %q", tf.ExportName),
			}
		}

		wasmFuncs[i] = fn
	}

	slots, gen, err := host.Table().InstallFuncs(wasmFuncs)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("aot: tier2 install table slots: %w", err)
	}

	return slots, gen, inst, nil
}

// ─────────────────────────────────────────────────────────────────────────
// Shared-memory Tier 2 native-code caching
// ─────────────────────────────────────────────────────────────────────────

func tier2SharedCacheKey(
	abiOffsets aotbridge.ABIOffsets,
	engineProfile string,
	bcBytes []byte,
	opt tier2AutoOptions,
) CacheKey {
	bcHash := sha256.Sum256(bcBytes)

	h := sha256.New()
	h.Write([]byte(tier2SharedCacheKeyDomain))
	hashField(h, []byte(wasmtime.Version))
	hashField(h, []byte(runtime.GOOS))
	hashField(h, []byte(runtime.GOARCH))
	hashField(h, []byte(engineProfile))
	hashUint(h, uint64(abiOffsets.Version))
	hashUint(h, uint64(abiOffsets.FieldCount))
	hashUint(h, abiOffsets.Hash)
	hashField(h, []byte(tier2CompilerVersion))

	var flags byte
	if opt.detached {
		flags |= 1 << 0
	}

	if opt.disableInterrupts {
		flags |= 1 << 1
	}

	if opt.disableStackCheck {
		flags |= 1 << 2
	}

	if opt.fastMath {
		flags |= 1 << 3
	}

	if opt.plainArrays {
		flags |= 1 << 4
	}

	h.Write([]byte{flags})

	if len(opt.skipPreorder) > 0 {
		skipIdx := make([]int, 0, len(opt.skipPreorder))
		for idx, skip := range opt.skipPreorder {
			if skip {
				skipIdx = append(skipIdx, idx)
			}
		}

		slices.Sort(skipIdx)
		hashUint(h, uint64(len(skipIdx)))

		for _, idx := range skipIdx {
			hashUint(h, uint64(idx))
		}
	} else {
		hashUint(h, 0)
	}

	hashUint(h, uint64(opt.limits.MaxBytecodeBytes))
	hashUint(h, uint64(opt.limits.MaxAtoms))
	hashUint(h, uint64(opt.limits.MaxObjects))
	hashUint(h, uint64(opt.limits.MaxFunctions))
	hashUint(h, uint64(opt.limits.MaxInstructions))
	hashUint(h, uint64(opt.limits.MaxNesting))
	hashField(h, bcHash[:])

	var key CacheKey
	h.Sum(key[:0])

	return key
}

func encodeTier2Artifact(meta *tier2CacheMeta, native []byte) []byte {
	var buf []byte

	buf = append(buf, tier2SharedArtifactMagic...)

	var flags byte
	if meta.NeedPollInt {
		flags |= tier2FlagNeedPollInt
	}

	if meta.NeedTable {
		flags |= tier2FlagNeedTable
	}

	buf = append(buf, flags)
	buf = binary.LittleEndian.AppendUint32(buf, meta.TotalFuncs)

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(meta.LibmImports)))
	for _, imp := range meta.LibmImports {
		buf = appendLenStr(buf, imp)
	}

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(meta.Funcs)))
	for _, f := range meta.Funcs {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(f.PreorderIndex))
		buf = appendLenStr(buf, f.ExportName)
		buf = appendLenStr(buf, f.Name)

		var fb byte
		if f.Fallback {
			fb = 1
		}

		buf = append(buf, fb)
	}

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(native)))
	buf = append(buf, native...)

	return buf
}

func decodeTier2Artifact(data []byte) (tier2CacheMeta, []byte, error) {
	if len(data) < len(tier2SharedArtifactMagic)+1 ||
		string(data[:len(tier2SharedArtifactMagic)]) != tier2SharedArtifactMagic {
		return tier2CacheMeta{}, nil, fmt.Errorf("%w: bad tier2 artifact magic", errCacheArtifact)
	}

	r := baselineArtifactReader{data: data, pos: len(tier2SharedArtifactMagic)}

	flags, err := r.readByte()
	if err != nil {
		return tier2CacheMeta{}, nil, err
	}

	if flags&^(tier2FlagNeedPollInt|tier2FlagNeedTable) != 0 {
		return tier2CacheMeta{}, nil, fmt.Errorf("%w: unknown tier2 artifact flags %#02x", errCacheArtifact, flags)
	}

	totalFuncs, err := r.readU32()
	if err != nil {
		return tier2CacheMeta{}, nil, err
	}

	libmImports, err := decodeBaselineImports(&r)
	if err != nil {
		return tier2CacheMeta{}, nil, err
	}

	funcs, err := decodeTier2Funcs(&r, totalFuncs)
	if err != nil {
		return tier2CacheMeta{}, nil, err
	}

	nativeLen, err := r.readU32()
	if err != nil {
		return tier2CacheMeta{}, nil, err
	}

	if nativeLen == 0 || int(nativeLen) != r.rem() {
		return tier2CacheMeta{}, nil, fmt.Errorf("%w: tier2 native length mismatch", errCacheArtifact)
	}

	meta := tier2CacheMeta{
		TotalFuncs:  totalFuncs,
		NeedPollInt: flags&tier2FlagNeedPollInt != 0,
		NeedTable:   flags&tier2FlagNeedTable != 0,
		LibmImports: libmImports,
		Funcs:       funcs,
	}

	return meta, data[r.pos:], nil
}

func decodeTier2Funcs(r *baselineArtifactReader, totalFuncs uint32) ([]tier2CompiledFunc, error) {
	n, err := r.readU32()
	if err != nil {
		return nil, err
	}

	if int(n) > r.rem()/13 {
		return nil, fmt.Errorf("%w: tier2 compiled func count %d exceeds payload", errCacheArtifact, n)
	}

	funcs := make([]tier2CompiledFunc, n)
	for i := range n {
		preIdx, err := r.readU32()
		if err != nil {
			return nil, err
		}

		if preIdx >= totalFuncs {
			return nil, fmt.Errorf("%w: tier2 preorder index %d >= %d", errCacheArtifact, preIdx, totalFuncs)
		}

		exportName, err := r.readString()
		if err != nil {
			return nil, err
		}

		name, err := r.readString()
		if err != nil {
			return nil, err
		}

		fb, err := r.readByte()
		if err != nil {
			return nil, err
		}

		if fb > 1 {
			return nil, fmt.Errorf("%w: tier2 fallback flag %d", errCacheArtifact, fb)
		}

		funcs[i] = tier2CompiledFunc{
			PreorderIndex: int(preIdx),
			ExportName:    exportName,
			Name:          name,
			Fallback:      fb == 1,
		}
	}

	return funcs, nil
}

func tryLoadCachedTier2Shared(eng *wasmtime.Engine, cache Cache, key CacheKey) *tier2Compiled {
	payload, ok := cache.Get(key)
	if !ok {
		return nil
	}

	meta, native, err := decodeTier2Artifact(payload)
	if err != nil {
		reportCacheError(cache, err)

		return nil
	}

	mod, err := wasmtime.NewModuleDeserialize(eng, native)
	if err != nil {
		reportCacheError(cache, fmt.Errorf("%w: deserialize tier2: %w", errCacheArtifact, err))

		return nil
	}

	if err := checkTier2SharedModuleABI(mod, &meta); err != nil {
		mod.Close()
		reportCacheError(cache, fmt.Errorf("%w: %w", errCacheArtifact, err))

		return nil
	}

	return &tier2Compiled{mod: mod, meta: meta}
}

func checkTier2SharedModuleABI(mod *wasmtime.Module, meta *tier2CacheMeta) error {
	if err := checkTier2SharedImports(mod.Imports(), meta); err != nil {
		return err
	}

	return checkTier2SharedExports(mod.Exports(), meta.Funcs)
}

func checkTier2SharedImports(imports []*wasmtime.ImportType, meta *tier2CacheMeta) error {
	wantTotal := 1 + len(meta.LibmImports)
	if meta.NeedPollInt {
		wantTotal++
	}

	if meta.NeedTable {
		wantTotal++
	}

	if len(imports) != wantTotal {
		return fmt.Errorf("%w: tier2 module has %d imports, want %d", errABIMismatch, len(imports), wantTotal)
	}

	wantLibm := make(map[string]bool, len(meta.LibmImports))
	for _, name := range meta.LibmImports {
		wantLibm[name] = false
	}

	var seen tier2QJSImports

	for _, imp := range imports {
		namePtr := imp.Name()
		if namePtr == nil {
			return fmt.Errorf("%w: unnamed tier2 import", errABIMismatch)
		}

		name := *namePtr

		switch imp.Module() {
		case wasmgen.SharedQJSModule:
			if err := seen.check(imp, name, meta); err != nil {
				return err
			}
		case wasmgen.SharedLibmModule:
			done, ok := wantLibm[name]
			if !ok || done || imp.Type().FuncType() == nil {
				return fmt.Errorf("%w: invalid tier2 libm import %q", errABIMismatch, name)
			}

			wantLibm[name] = true
		default:
			return fmt.Errorf("%w: unexpected tier2 import module %q", errABIMismatch, imp.Module())
		}
	}

	if !seen.mem || (meta.NeedPollInt && !seen.pollInt) || (meta.NeedTable && !seen.table) {
		return fmt.Errorf("%w: missing required tier2 qjs import", errABIMismatch)
	}

	return nil
}

// tier2QJSImports records the "qjs" imports of a Tier 2 module seen so far.
type tier2QJSImports struct{ mem, pollInt, table bool }

func (s *tier2QJSImports) check(imp *wasmtime.ImportType, name string, meta *tier2CacheMeta) error {
	switch name {
	case wasmgen.SharedMemoryName:
		mt := imp.Type().MemoryType()
		if s.mem || mt == nil || mt.Is64() || mt.IsShared() {
			return fmt.Errorf("%w: invalid tier2 memory import", errABIMismatch)
		}

		s.mem = true
	case "qjs_rt_poll_interrupt":
		ft := imp.Type().FuncType()
		if !meta.NeedPollInt || s.pollInt || ft == nil ||
			len(ft.Params()) != 1 || ft.Params()[0].Kind() != wasmtime.KindI32 ||
			len(ft.Results()) != 1 || ft.Results()[0].Kind() != wasmtime.KindI32 {
			return fmt.Errorf("%w: invalid tier2 poll_interrupt import", errABIMismatch)
		}

		s.pollInt = true
	case wasmgen.SharedTableName:
		tt := imp.Type().TableType()
		if !meta.NeedTable || s.table || tt == nil || tt.Element().Kind() != wasmtime.KindFuncref {
			return fmt.Errorf("%w: invalid tier2 table import", errABIMismatch)
		}

		s.table = true
	default:
		return fmt.Errorf("%w: unexpected tier2 qjs import %q", errABIMismatch, name)
	}

	return nil
}

func checkTier2SharedExports(exports []*wasmtime.ExportType, funcs []tier2CompiledFunc) error {
	wantTotal := 4 + len(funcs)
	if len(exports) != wantTotal {
		return fmt.Errorf("%w: tier2 module has %d exports, want %d", errABIMismatch, len(exports), wantTotal)
	}

	wantGuards := make(map[string]bool, len(funcs))
	for _, f := range funcs {
		if _, dup := wantGuards[f.ExportName]; dup {
			return fmt.Errorf("%w: duplicate tier2 export %q", errABIMismatch, f.ExportName)
		}

		wantGuards[f.ExportName] = false
	}

	seenGlobals := 0
	seenSetInt := false

	for _, exp := range exports {
		name := exp.Name()

		switch name {
		case wasmgen.SharedExportNativeCalls, wasmgen.SharedExportGuardDeclines, wasmgen.SharedExportDeoptBailouts:
			gt := exp.Type().GlobalType()
			if gt == nil || gt.Content().Kind() != wasmtime.KindI64 || !gt.Mutable() {
				return fmt.Errorf("%w: invalid tier2 counter global %q", errABIMismatch, name)
			}

			seenGlobals++
		case wasmgen.SharedExportSetIntFlag:
			ft := exp.Type().FuncType()
			if seenSetInt || ft == nil || len(ft.Params()) != 1 ||
				ft.Params()[0].Kind() != wasmtime.KindI32 || len(ft.Results()) != 0 {
				return fmt.Errorf("%w: invalid tier2 %s export", errABIMismatch, name)
			}

			seenSetInt = true
		default:
			seen, ok := wantGuards[name]
			if !ok || seen {
				return fmt.Errorf("%w: unexpected tier2 export %q", errABIMismatch, name)
			}

			ft := exp.Type().FuncType()
			if ft == nil || !isJSAOTFuncType(ft) {
				return fmt.Errorf("%w: tier2 export %q has unexpected signature", errABIMismatch, name)
			}

			wantGuards[name] = true
		}
	}

	if seenGlobals != 3 || !seenSetInt {
		return fmt.Errorf("%w: missing required tier2 helper export", errABIMismatch)
	}

	return nil
}
