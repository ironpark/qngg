package baseline

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Fixed parameter indices matching JSAOTFunc:
// (ctx i32, funcObj i64, thisVal i64, argc i32, argv i32, icData i32) -> i64.
const (
	paramCtx     uint32 = 0
	paramFuncObj uint32 = 1
	paramThisVal uint32 = 2
	paramArgc    uint32 = 3
	paramArgv    uint32 = 4
	paramICData  uint32 = 5
	numParams    uint32 = 6
)

// Options configures baseline compilation.
type Options struct {
	// DisableInterrupts omits loop-backedge interrupt_counter checks.
	DisableInterrupts bool
	// DisableStackCheck omits the prologue qjs_rt_check_stack call.
	DisableStackCheck bool
	// EnableArrayFastPath enables Phase 2 inline fast-array and TypedArray codegen.
	EnableArrayFastPath bool
	// EnableICFastPath enables Phase 3 inline property IC guards.
	EnableICFastPath bool
	// EnableSpeculate emits the Tier 1 prologue budget countdown that triggers
	// automatic Tier 1.5 speculative recompilation once IC feedback warms up.
	EnableSpeculate bool
	// SkipPreorder, if non-nil, omits the listed preorder function indices from
	// compilation (used by automatic tier-up to skip already-bound children).
	SkipPreorder map[int]bool
	// DeoptStress compiles a deopt stress site at each instruction boundary
	// (deopt_stress.go). Test only; it turns EnableSpeculate off.
	DeoptStress bool
	// DisableFastABI keeps speculative batches from giving direct call
	// targets a fast-ABI entry (measurements: their callers make
	// standard-ABI direct calls).
	DisableFastABI bool
	// ParallelAlt allows concurrent Alt calls with worker-local modules
	// and an empty export name. Only fixed helpers and imports may be
	// requested. Compile assigns final names in preorder after fallback.
	ParallelAlt bool
	// Alt, if non-nil, is offered each function baseline supports (fn of
	// file, with debug name name) before baseline compiles it. When it
	// reports ok, it has compiled the function into m with export name
	// exportName, needing icCount IC slots, and baseline uses that. (MIR
	// O0, see aot/mir.go.)
	Alt func(
		m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, exportName, name string,
	) (wf wasmmod.Func, icCount uint32, ok bool)
}

// CompiledFunc describes one function compiled into the output Wasm module.
type CompiledFunc struct {
	PreorderIndex int    // index into qjsbc.File.Funcs()
	ExportName    string // Wasm export name ("f0", "f1", ...)
	Name          string // debug name from atom table
	ICCount       uint32 // number of QJSAOTPropIC slots needed in b->aot_ic
	Reducible     bool   // true if emitted via structured CFG, false if br_table fallback
}

// SkippedFunc records one function left on the QuickJS interpreter.
type SkippedFunc struct {
	PreorderIndex int
	Name          string
	PC            int
	Reason        string
}

// Output is the compiled single-module result for a whole script or ES module.
type Output struct {
	Wasm    []byte
	Funcs   []CompiledFunc
	Skipped []SkippedFunc
	Imports []string // ordered qjs_rt_* export names imported from "qjs"
	// FuncNames names the functions the module defines, by defined function
	// index (imports excluded), for profilers: exported functions by export
	// name, the fast-ABI body of export fN as "fN.fast" ("itemN.fast" for
	// item N of a speculative batch), and internal helpers as "$name".
	FuncNames        []string
	NeedMemory       bool
	NeedStackPointer bool
	NeedTable        bool
	// DeoptStress describes the deopt stress sites (nil without
	// Options.DeoptStress).
	DeoptStress *DeoptStressReport
}

// Compile translates all supported functions of file into a single Core
// WebAssembly module linked against "qjs". Unsupported functions (generators,
// async, direct eval, with, using, etc.) are reported in Output.Skipped and
// stay on QuickJS's bytecode interpreter.
func Compile(file *qjsbc.File, abi rtabi.ABI, opts ...Options) (*Output, error) {
	if file == nil {
		return nil, errors.New("baseline: nil bytecode file")
	}

	if err := abi.Validate(); err != nil {
		return nil, err //nolint:wrapcheck // rtabi errors already carry the "baseline:" prefix
	}

	var opt Options

	if len(opts) > 1 {
		return nil, errors.New("baseline: at most one Options value allowed")
	}

	if len(opts) == 1 {
		opt = opts[0]
	}

	mod := &wasmModule{}
	out := &Output{}

	if opt.DeoptStress {
		opt.EnableSpeculate = false
		out.DeoptStress = &DeoptStressReport{}
		mod.stressReport = out.DeoptStress
	}

	lazyCache := &lazyFrameHelperCache{}

	funcs := file.Funcs()

	prepared := opt.prepareAlt(&mod.Module, file, funcs)
	for preIdx, fn := range funcs {
		if opt.SkipPreorder[preIdx] {
			continue
		}

		var r altResult
		if prepared != nil {
			r = prepared[preIdx]
		}

		if !r.done {
			r = opt.tryAlt(&mod.Module, file, fn, preIdx)
		}

		name := r.name
		if r.reason != "" {
			out.Skipped = append(out.Skipped, SkippedFunc{PreorderIndex: preIdx, Name: name, PC: r.pc, Reason: r.reason})

			continue
		}

		if r.ok {
			r.wf.Name = fmt.Sprintf("f%d", len(mod.Funcs))
			mod.Funcs = append(mod.Funcs, r.wf)
			out.Funcs = append(out.Funcs, CompiledFunc{
				PreorderIndex: preIdx, ExportName: r.wf.Name, Name: name, ICCount: r.ic, Reducible: true,
			})

			continue
		}

		cfg, err := buildCFGOpts(fn, opt.DeoptStress)
		if err != nil {
			out.Skipped = append(out.Skipped, SkippedFunc{
				PreorderIndex: preIdx,
				Name:          name,
				PC:            -1,
				Reason:        err.Error(),
			})

			continue
		}

		if err := VerifyRefcount(cfg); err != nil {
			return nil, fmt.Errorf("baseline: func %d (%s): %w", preIdx, name, err)
		}

		exportName := fmt.Sprintf("f%d", len(mod.Funcs))

		wf, err := compileFuncTier1(mod, cfg, &abi, opt, exportName, lazyCache)
		if errors.Is(err, errFuncTooLarge) {
			out.Skipped = append(out.Skipped, SkippedFunc{
				PreorderIndex: preIdx,
				Name:          name,
				PC:            -1,
				Reason:        err.Error(),
			})

			continue
		}

		if err != nil {
			return nil, fmt.Errorf("baseline: func %d (%s): %w", preIdx, name, err)
		}

		mod.Funcs = append(mod.Funcs, wf)
		out.Funcs = append(out.Funcs, CompiledFunc{
			PreorderIndex: preIdx,
			ExportName:    exportName,
			Name:          name,
			ICCount:       uint32(cfg.icCount),
			Reducible:     cfg.reducible,
		})
	}

	if len(mod.Funcs) > 0 {
		out.Wasm, out.Imports, out.FuncNames = mod.Encode()
		out.NeedMemory = mod.NeedMemory
		out.NeedStackPointer = mod.NeedSP
		out.NeedTable = mod.NeedTable
	}

	return out, nil
}

type altResult struct {
	name     string
	wf       wasmmod.Func
	ic       uint32
	ok, done bool
	reason   string
	pc       int
}

func (opt Options) tryAlt(m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, i int) altResult {
	r := altResult{name: funcDebugName(file, fn, i), done: true}

	r.reason, r.pc = unsupportedReason(fn)
	if r.reason == "" && opt.Alt != nil {
		exportName := ""
		if !opt.ParallelAlt {
			exportName = fmt.Sprintf("f%d", len(m.Funcs))
		}

		r.wf, r.ic, r.ok = opt.Alt(m, file, fn, exportName, r.name)
	}

	return r
}

// prepareAlt keeps small modules serial and caps concurrent compiler
// scratch space. Leave large functions on the serial path too, since
// their liveness and frame storage can grow quadratically.
func (opt Options) prepareAlt(m *wasmmod.Module, file *qjsbc.File, funcs []*qjsbc.Func) []altResult {
	if !opt.ParallelAlt || opt.Alt == nil || len(funcs) < 64 {
		return nil
	}

	n := min(runtime.GOMAXPROCS(0), 8)
	if n < 2 {
		return nil
	}

	results := make([]altResult, len(funcs))
	modules := make([]wasmmod.Module, n)

	var (
		next atomic.Uint64
		wg   sync.WaitGroup
	)
	for w := range modules {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(funcs) {
					return
				}

				fn := funcs[i]
				if opt.SkipPreorder[i] || len(fn.Insts) > 2048 || fn.ArgCount+fn.VarCount+fn.StackSize > 512 {
					continue
				}

				results[i] = opt.tryAlt(&modules[w], file, fn, i)
			}
		})
	}

	wg.Wait()

	for i := range modules {
		m.MergeRequirements(&modules[i])
	}

	return results
}

func funcDebugName(file *qjsbc.File, fn *qjsbc.Func, idx int) string {
	if fn.Name != qjsbc.AtomNull {
		if s := file.AtomString(fn.Name); s != "" {
			return s
		}
	}

	if idx == 0 {
		return "<root>"
	}

	return fmt.Sprintf("<anon#%d>", idx)
}

// ctrlFrame represents one enclosing Wasm structured control construct.
type ctrlFrame struct {
	kind  ctrlKind
	block int
}

type ctrlKind uint8

const (
	ctrlReturn ctrlKind = iota + 1
	ctrlDeopt
	ctrlUnwind
	ctrlDispatchLoop
	ctrlBlock
	ctrlLoop
	ctrlLoopBail
	ctrlIf
	ctrlDeoptStress
)

// storageState maps QuickJS formal args, locals, operand stack slots, and
// captured var_refs onto Wasm locals plus per-instruction type snapshots.
type storageState struct {
	types          *funcTypeInfo
	argLocal       []uint32
	argReadOnly    []bool // true for non-captured formal args never written in the function
	thisBorrowed   bool   // varLocal[thisLoc] aliases the caller-owned receiver (this_borrow.go)
	thisLoc        int    // `this` local index (valid when thisBorrowed)
	thisInitIdx    int    // instruction index of its entry push_this (valid when thisBorrowed)
	thisOwned      uint32 // i32 local: 1 iff sloppy push_this boxed the receiver (valid when thisBorrowed && !Strict)
	varLocal       []uint32
	varI32         []uint32 // unboxed i32 locals (valid when types.varRep[i] == repI32)
	varF64         []uint32 // unboxed f64 locals (valid when types.varRep[i] == repF64)
	stackSlot      []uint32
	stackI32       []uint32    // unboxed i32 stack slots (valid when types.needI32Slot[s])
	stackF64       []uint32    // unboxed f64 stack slots (valid when types.needF64Slot[s])
	capVR          []uint32    // per-var-ref Wasm locals (valid when !vrSpill)
	vrSpill        bool        // var ref pointers live in a shadow-stack array at vrBase
	vrBase         uint32      // i32 local: base of the var ref pointer array (valid when vrSpill)
	argVarRef      map[int]int // argIdx -> var_ref_idx (iff captured)
	locVarRef      map[int]int // varIdx -> var_ref_idx (iff captured)
	curInstIdx     int
	curInTypes     []valType
	curOutTypes    []valType
	curUnwindTypes []valType
}

// prologueState tracks QuickJS frame/bytecode pointers materialized once in the
// function prologue.
type prologueState struct {
	needBytecode      bool
	needCPool         bool
	needBCBuf         bool
	needBCBufForAtoms bool
	needOuterVRs      bool
	needRT            bool
	needStackFrame    bool
	hasDirectCallOps  bool
	deferColdPCState  bool
	fnBytecode        uint32
	fnCPool           uint32
	fnBCBuf           uint32
	outerVarRefs      uint32
	fnRT              uint32
	fnStackFrame      uint32
}

// directABIState holds lightweight AOT-to-AOT direct-ABI and lazy JSStackFrame
// materialization state.
type directABIState struct {
	curBC           uint32
	fastABI         *fastABISpec
	tier1SelfFast   *fastABISpec
	lazyFrame       bool
	eagerFastFrame  bool
	lazyReserveSP   bool
	lazyBaseSP      uint32
	lazyFrameHelper *lazyFrameHelperCache
}

// borrowState tracks active borrowed-object sources for the instruction
// currently being emitted (eliminating redundant dup/free RMW bounces on
// non-captured locals/args/this).
type borrowState struct {
	hasBorrowedObj    bool
	borrowedIsThis    bool
	borrowedObj       uint32
	activeCallBorrow  borrowedCallInfo
	activeUnaryBorrow borrowedUnaryInfo
	activeBinBorrow   borrowedBinaryInfo
}

// specState holds Tier 1.5 feedback-guided unboxing, guarded inlining,
// intrinsic specialization, and intra-batch direct call state (zero in Tier 1).
type specState struct {
	spec             *SpecFeedback
	specFieldType    []valType
	hasSpecDeopt     bool
	specInlines      map[int]*preparedInline
	specIntrinsics   map[int]*preparedIntrinsic
	skipInlineLookup map[int]bool
	deadCtors        map[int]SpecCtorTarget // OpCallConstructor instIdx -> elided dead allocation
	inlinePool       inlineLocalPool
	batchCtx         *batchCompileCtx
	batchDirectCalls map[int][]resolvedBatchDirectCall
	constFieldInsts  map[int]bool // property sites lowered by the constant-shape path (ic_const.go)
}

// loopVerState holds loop versioning and loop-wide speculative unboxing state.
type loopVerState struct {
	versionedLoops   map[int]*versionedLoop
	activeLoop       *versionedLoop
	activeLoopKind   loopVerKind
	emittingLoopBody []bool
	versionedExit    []bool
}

// controlState tracks Wasm structured control frames, epilogue locals, and
// coarsened interrupt countdown state.
type controlState struct {
	retVal           uint32
	errDepth         uint32
	dispPC           uint32
	needIntCountdown bool
	intCountdown     uint32
	frames           []ctrlFrame
}

// scratchLocals holds reusable temporary Wasm locals shared across emitters.
type scratchLocals struct {
	tmpA    uint32
	tmpB    uint32
	tmpOld  uint32
	tmpRes  uint32
	tmpI0   uint32
	tmpI1   uint32
	tmpPtr  uint32
	savedSP uint32
	rcPtr   uint32
	rcCnt   uint32
	tmpF0   uint32
	tmpF1   uint32
}

// funcCompiler lowers one verified funcCFG to a Func.
type funcCompiler struct {
	storageState
	prologueState
	directABIState
	borrowState
	specState
	shapeFactState
	loopVerState
	controlState
	scratchLocals

	stress deoptStressState

	mod *wasmModule
	cfg *funcCFG
	fn  *qjsbc.Func
	abi *rtabi.ABI
	opt Options
	c   *wasmmod.Code

	locals     []byte
	paramCount uint32

	// Current bytecode PC for lazy sf->cur_pc updates on slow paths / calls.
	curPC int
}

func compileFunc(mod *wasmModule, cfg *funcCFG, abi *rtabi.ABI, opt Options, exportName string) (wasmmod.Func, error) {
	wf, _, err := compileFuncSpec(mod, cfg, abi, opt, exportName, nil)

	return wf, err
}

func compileFuncTier1(
	mod *wasmModule,
	cfg *funcCFG,
	abi *rtabi.ABI,
	opt Options,
	exportName string,
	lazyCache *lazyFrameHelperCache,
) (wasmmod.Func, error) {
	var tier1Self *fastABISpec

	stressSnap := mod.stressReport.snapshot()

	if (!opt.EnableSpeculate || cfg.icCount == 0) && cfgHasDirectCallOp(cfg) {
		spec := analyzeFastABI(cfg, abi, 0)
		if spec.eligible {
			spec.extraIdx = mod.AddExtraHelper(wasmmod.Func{})

			wfFast, err := compileFuncFastABI(mod, cfg, abi, opt, nil, nil, spec, lazyCache, false)
			if err == nil {
				wfFast.Debug = exportName + ".fast"
				mod.ExtraHelpers[spec.extraIdx] = wfFast
				tier1Self = &spec
			} else {
				// Roll back placeholder if fast variant exceeded local cap.
				mod.ExtraHelpers = mod.ExtraHelpers[:spec.extraIdx]
			}
		}
	}

	wf, _, err := compileFuncSpecWithBatch(mod, cfg, abi, opt, exportName, nil, nil, 0, tier1Self)
	if err != nil {
		// Neither body is used.
		mod.stressReport.restore(stressSnap)
	}

	if err != nil && tier1Self != nil {
		// Nothing calls the fast variant now. Stub it out rather than
		// remove it: later helpers may already have been added after it.
		mod.ExtraHelpers[tier1Self.extraIdx] = wasmmod.Func{
			Debug: exportName + ".fast",
			Sig:   tier1Self.wasmSig(),
			Body:  unreachableCode(),
		}
	}

	return wf, err
}

// unreachableCode returns a function body that traps.
func unreachableCode() *wasmmod.Code {
	c := &wasmmod.Code{}
	c.Op(opUnreachable)

	return c
}

func cfgHasDirectCallOp(cfg *funcCFG) bool {
	for i := range cfg.insts {
		ci := &cfg.insts[i]
		if ci.depth >= 0 && isDirectCallOp(ci.inst.Op) {
			return true
		}
	}

	return false
}

func compileFuncSpec(
	mod *wasmModule,
	cfg *funcCFG,
	abi *rtabi.ABI,
	opt Options,
	exportName string,
	spec *SpecFeedback,
) (wasmmod.Func, specCompileMetrics, error) {
	return compileFuncSpecWithBatch(mod, cfg, abi, opt, exportName, spec, nil, 0, nil)
}

func compileFuncSpecWithBatch(
	mod *wasmModule,
	cfg *funcCFG,
	abi *rtabi.ABI,
	opt Options,
	exportName string,
	spec *SpecFeedback,
	batchCtx *batchCompileCtx,
	curBC uint32,
	tier1SelfFast *fastABISpec,
) (wasmmod.Func, specCompileMetrics, error) {
	var lazyCache *lazyFrameHelperCache
	if batchCtx != nil {
		lazyCache = &batchCtx.lazyFrameHelper
	}

	fc := &funcCompiler{
		mod:        mod,
		cfg:        cfg,
		fn:         cfg.fn,
		abi:        abi,
		opt:        opt,
		c:          &wasmmod.Code{},
		paramCount: numParams,
	}
	fc.argVarRef = make(map[int]int)
	fc.locVarRef = make(map[int]int)
	fc.curBC = curBC
	fc.tier1SelfFast = tier1SelfFast
	fc.lazyFrameHelper = lazyCache
	fc.spec = spec
	fc.batchCtx = batchCtx

	var metrics specCompileMetrics

	stressSnap := mod.stressReport.snapshot()

	if spec != nil {
		pureBefore := analyzePurePrefix(cfg, spec)
		fc.specFieldType, metrics.specUnboxedFields = computeSpecFieldTypes(cfg, pureBefore, spec)
		fc.hasSpecDeopt = metrics.specUnboxedFields > 0
		fc.specInlines, fc.skipInlineLookup = prepareSpecInlinesWithABI(cfg, spec, abi)
		fc.specIntrinsics = prepareSpecIntrinsics(cfg, spec, abi, fc.specInlines, &fc.skipInlineLookup)
		metrics.inlinedSites = len(fc.specInlines)
		metrics.intrinsicSites = len(fc.specIntrinsics)
		metrics.inlinedBCs = collectInlinedBCs(fc.specInlines)
		fc.deadCtors, metrics.inlinedBCs = prepareDeadCtorElision(cfg, spec, metrics.inlinedBCs)
		metrics.specMonoSites = len(spec.Fields)
		metrics.globalConstSites = countGlobalConstSites(cfg, spec)
		metrics.inlinedBCs, metrics.directBatchCalls = fc.prepareBatchDirectCalls(metrics.inlinedBCs)
	}

	fc.analyzePrologueNeeds()
	fc.assignLocals()

	if len(fc.locals)+int(fc.paramCount) > maxBaselineLocals {
		mod.stressReport.restore(stressSnap)

		return wasmmod.Func{}, specCompileMetrics{}, fmt.Errorf(
			"%w: allocated %d locals exceeding %d", errFuncTooLarge, len(fc.locals)+int(fc.paramCount), maxBaselineLocals,
		)
	}

	fc.emitPrologue()
	fc.emitBodyAndEpilogue()

	if err := fc.checkSSACost(); err != nil {
		mod.stressReport.restore(stressSnap)

		return wasmmod.Func{}, specCompileMetrics{}, err
	}

	metrics.constShapeSites = len(fc.constFieldInsts)
	metrics.shapeChecksReused = len(fc.shapeReuseInst)

	return wasmmod.Func{
		Name:   exportName,
		Locals: fc.locals,
		Body:   fc.c,
	}, metrics, nil
}

// ssaCost estimates the SSA construction work Cranelift does for the
// emitted function (see maxBaselineSSACost): its Wasm locals, parameters
// included, times its structured control constructs.
func (fc *funcCompiler) ssaCost() int {
	return (len(fc.locals) + int(fc.paramCount)) * fc.c.CtrlCount()
}

// checkSSACost reports an errFuncTooLarge error if the emitted function
// exceeds maxBaselineSSACost.
func (fc *funcCompiler) checkSSACost() error {
	if cost := fc.ssaCost(); cost > maxBaselineSSACost {
		return fmt.Errorf("%w: %d Wasm locals x %d control constructs exceed %d",
			errFuncTooLarge, len(fc.locals)+int(fc.paramCount), fc.c.CtrlCount(), maxBaselineSSACost)
	}

	return nil
}

func (fc *funcCompiler) allocLocal(typ byte) uint32 {
	idx := fc.paramCount + uint32(len(fc.locals))
	fc.locals = append(fc.locals, typ)

	return idx
}

func (fc *funcCompiler) analyzePrologueNeeds() {
	fn := fc.fn

	if len(fn.VarDefs) == fn.ArgCount+fn.VarCount && fn.VarRefCount > 0 {
		for i := range fn.ArgCount {
			if vd := fn.VarDefs[i]; vd.IsCaptured {
				fc.argVarRef[i] = vd.VarRefIdx
			}
		}

		for i := range fn.VarCount {
			if vd := fn.VarDefs[fn.ArgCount+i]; vd.IsCaptured {
				fc.locVarRef[i] = vd.VarRefIdx
			}
		}
	}

	fc.types = analyzeFuncTypes(fc.cfg, fc.locVarRef, fc.specFieldType)
	fc.analyzeSpecPrologueNeeds()

	if len(fn.ClosureVars) > 0 {
		fc.needOuterVRs = true
	}

	if fc.cfg.needSP {
		fc.mod.NeedSP = true
		fc.mod.NeedMemory = true
	}

	if !fc.opt.DisableStackCheck && fc.abi.HasInlineStackCheck() && (fc.fastABI == nil || !fc.fastABI.isLeaf) {
		fc.needRT = true
		fc.mod.NeedSP = true
		fc.mod.NeedMemory = true
	}

	fc.argReadOnly = make([]bool, fn.ArgCount)
	for i := range fn.ArgCount {
		if _, isCap := fc.argVarRef[i]; !isCap {
			fc.argReadOnly[i] = true
		}
	}

	for i := range fc.cfg.insts {
		ci := &fc.cfg.insts[i]
		if ci.depth < 0 {
			continue
		}

		fc.scanInstPrologueNeeds(ci)
	}

	if !fc.opt.DisableInterrupts && cfgHasBackedge(fc.cfg) {
		fc.needIntCountdown = true
	}

	if !fc.deoptStressOn() {
		// Both keep values in places the interpreter does not have across
		// instruction boundaries.
		fc.analyzeVersionedLoops()
		fc.detectBorrowedThisLoc()
	}

	fc.analyzeDeoptStressNeeds()
	fc.analyzeDirectABIPrologueNeeds()
}

func (fc *funcCompiler) wantsSpecBudget() bool {
	return fc.opt.EnableSpeculate && fc.spec == nil && fc.cfg.icCount > 0 && fc.abi.HasSpeculate()
}

func (fc *funcCompiler) analyzeDirectABIPrologueNeeds() {
	if fc.fastABI == nil {
		if fc.needStackFrame && !fc.hasDirectCallOps && !fc.needBCBufForAtoms &&
			!fc.needCPool && !fc.wantsSpecBudget() {
			// Standard leaf function that only needs fnBytecode/fnBCBuf/fnStackFrame
			// for cold throwing emitUpdateCurPC(): defer all three loads out of the
			// hot prologue into emitUpdateCurPC().
			fc.deferColdPCState = true
			fc.needRT = true
		}

		return
	}

	if !fc.fastABI.isLeaf && !fc.opt.DisableStackCheck && fc.abi.HasInlineStackCheck() {
		fc.lazyReserveSP = true
		fc.needRT = true
		fc.mod.NeedSP = true
		fc.mod.NeedMemory = true
	}

	if fc.needStackFrame {
		fc.needRT = true
		fc.needBCBuf = true

		if fc.lazyReserveSP && fc.nonInlinedCallPostDominatesEntry() {
			fc.eagerFastFrame = true
		} else {
			fc.lazyFrame = true
		}
	}

	if fc.fastABI.bcPtr == 0 && fc.fastABI.usesIC && !fc.fastABI.icInParam5 {
		fc.needBytecode = true
	}
}

func (fc *funcCompiler) analyzeSpecPrologueNeeds() {
	if fc.opt.EnableSpeculate && fc.spec == nil && fc.cfg.icCount > 0 && fc.abi.HasSpeculate() {
		fc.needBytecode = true
	}

	if len(fc.specInlines) > 0 || len(fc.specIntrinsics) > 0 || len(fc.batchDirectCalls) > 0 {
		fc.needRT = true
	}
}

func (fc *funcCompiler) scanInstPrologueNeeds(ci *cfgInst) {
	in := ci.inst
	if in.Op == qjsbc.OpPushConst {
		k := fc.fn.CPool[in.A].Kind
		if k == qjsbc.ConstString || k == qjsbc.ConstFunc || k == qjsbc.ConstOther {
			fc.needCPool = true
			fc.needBytecode = true
		}
	}

	if in.Atom >= qjsbc.FirstLocalAtom && in.Atom&qjsbc.AtomTagInt == 0 {
		fc.needBCBuf = true
		fc.needBCBufForAtoms = true
		fc.needBytecode = true
	}

	if fc.abi.OffRTCurStackFrame != 0 && opRCContract(ci).canThrow {
		fc.needStackFrame = true
		fc.needRT = true
		fc.needBCBuf = true
		fc.needBytecode = true
	}

	if fc.icFastEnabled(ci) {
		fc.needRT = true
	}

	if isDirectCallOp(in.Op) && fc.directCallEnabled() {
		fc.hasDirectCallOps = true
		fc.needRT = true
		fc.needStackFrame = true
		fc.needBCBuf = true
		fc.needBytecode = true
	}

	switch in.Op {
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if idx := int(in.A); idx >= 0 && idx < len(fc.argReadOnly) {
			fc.argReadOnly[idx] = false
		}
	case qjsbc.OpMakeArgRef:
		if idx := int(in.B); idx >= 0 && idx < len(fc.argReadOnly) {
			fc.argReadOnly[idx] = false
		}
	}
}

func (fc *funcCompiler) assignArgLocals() {
	fn := fc.fn

	if fc.fastABI != nil && fc.fastABI.usesIC && !fc.fastABI.icInParam5 {
		// Pad declared locals up to index 5 so local 5 (paramICData) is i32.
		for fc.paramCount+uint32(len(fc.locals)) <= paramICData {
			fc.locals = append(fc.locals, tI32)
		}
	}

	fc.argLocal = make([]uint32, fn.ArgCount)
	if fc.fastABI != nil {
		for i := range fn.ArgCount {
			fc.argLocal[i] = fc.fastABI.argParamIdx[i]
		}

		return
	}

	for i := range fn.ArgCount {
		if _, isCap := fc.argVarRef[i]; !isCap {
			fc.argLocal[i] = fc.allocLocal(tI64)
		}
	}
}

func (fc *funcCompiler) assignLocals() {
	fn := fc.fn

	fc.assignArgLocals()

	fc.varLocal = make([]uint32, fn.VarCount)
	fc.varI32 = make([]uint32, fn.VarCount)
	fc.varF64 = make([]uint32, fn.VarCount)

	for i := range fn.VarCount {
		if _, isCap := fc.locVarRef[i]; isCap {
			continue
		}

		switch fc.varRepOf(i) {
		case repI32:
			fc.varI32[i] = fc.allocLocal(tI32)
		case repF64:
			fc.varF64[i] = fc.allocLocal(tF64)
		default:
			fc.varLocal[i] = fc.allocLocal(tI64)
		}
	}

	fc.assignDeoptStressLocals()

	fc.stackSlot = make([]uint32, fc.cfg.maxStack)
	fc.stackI32 = make([]uint32, fc.cfg.maxStack)
	fc.stackF64 = make([]uint32, fc.cfg.maxStack)

	for i := range fc.cfg.maxStack {
		fc.stackSlot[i] = fc.allocLocal(tI64)

		if fc.types.needI32Slot[i] {
			fc.stackI32[i] = fc.allocLocal(tI32)
		}

		if fc.types.needF64Slot[i] {
			fc.stackF64[i] = fc.allocLocal(tF64)
		}
	}

	if fn.VarRefCount > 0 {
		if spillVarRefs(fn) {
			fc.vrSpill = true
			fc.vrBase = fc.allocLocal(tI32)
			fc.mod.NeedSP = true
			fc.mod.NeedMemory = true
		} else {
			fc.capVR = make([]uint32, fn.VarRefCount)
			for i := range fn.VarRefCount {
				fc.capVR[i] = fc.allocLocal(tI32)
			}
		}
	}

	if fc.needBytecode {
		fc.fnBytecode = fc.allocLocal(tI32)
	}

	if fc.needCPool {
		fc.fnCPool = fc.allocLocal(tI32)
	}

	if fc.needBCBuf {
		fc.fnBCBuf = fc.allocLocal(tI32)
	}

	if fc.needOuterVRs {
		fc.outerVarRefs = fc.allocLocal(tI32)
	}

	if fc.needRT {
		fc.fnRT = fc.allocLocal(tI32)
	}

	if fc.needStackFrame {
		fc.fnStackFrame = fc.allocLocal(tI32)
	}

	if fc.lazyReserveSP {
		fc.lazyBaseSP = fc.allocLocal(tI32)
	}

	if fc.needIntCountdown {
		fc.intCountdown = fc.allocLocal(tI32)
	}

	if fc.thisBorrowed && !fc.fn.Strict {
		fc.thisOwned = fc.allocLocal(tI32)
	}

	fc.retVal = fc.allocLocal(tI64)
	fc.errDepth = fc.allocLocal(tI32)

	if !fc.cfg.reducible {
		fc.dispPC = fc.allocLocal(tI32)
	}

	fc.tmpA = fc.allocLocal(tI64)
	fc.tmpB = fc.allocLocal(tI64)
	fc.tmpOld = fc.allocLocal(tI64)
	fc.tmpRes = fc.allocLocal(tI64)
	fc.tmpI0 = fc.allocLocal(tI32)
	fc.tmpI1 = fc.allocLocal(tI32)
	fc.tmpPtr = fc.allocLocal(tI32)
	fc.savedSP = fc.allocLocal(tI32)
	fc.rcPtr = fc.allocLocal(tI32)
	fc.rcCnt = fc.allocLocal(tI32)
	fc.tmpF0 = fc.allocLocal(tF64)
	fc.tmpF1 = fc.allocLocal(tF64)

	if len(fc.specInlines) > 0 {
		fc.ensureInlinePool()
	}

	fc.assignLoopVerLocals()
}

func (fc *funcCompiler) emitPrologueCachedPtrs() {
	if fc.needBytecode && !fc.deferColdPCState {
		fc.mod.NeedMemory = true

		if fc.curBC != 0 {
			fc.c.I32Const(int32(fc.curBC))
		} else {
			fc.c.LocalGet(paramFuncObj)
			fc.c.Op(opI32WrapI64)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjFuncBytecode)
		}

		fc.c.LocalSet(fc.fnBytecode)
	}

	if fc.needCPool {
		fc.mod.NeedMemory = true

		if fc.curBC != 0 {
			fc.c.I32Const(int32(fc.curBC))
		} else {
			fc.c.LocalGet(fc.fnBytecode)
		}

		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCCPool)
		fc.c.LocalSet(fc.fnCPool)
	}

	if fc.needBCBuf && !fc.deferColdPCState {
		fc.mod.NeedMemory = true

		if fc.curBC != 0 {
			fc.c.I32Const(int32(fc.curBC))
		} else {
			fc.c.LocalGet(fc.fnBytecode)
		}

		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
		fc.c.LocalSet(fc.fnBCBuf)
	}

	if fc.needOuterVRs {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(paramFuncObj)
		fc.c.Op(opI32WrapI64)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjFuncVarRefs)
		fc.c.LocalSet(fc.outerVarRefs)
	}

	if fc.needStackFrame && !fc.deferColdPCState {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTCurStackFrame)
		fc.c.LocalSet(fc.fnStackFrame)
	}
}

func (fc *funcCompiler) emitPrologue() {
	if fc.needRT {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(paramCtx)
		fc.c.Mem(opI32Load, 2, fc.abi.OffCtxRuntime)
		fc.c.LocalSet(fc.fnRT)
	}

	// Reserve the var ref pointer array before the stack check, which then
	// covers it too.
	fc.emitReserveVarRefSpill()

	if !fc.opt.DisableStackCheck {
		fc.mod.UseRT(rtabi.CheckStack)

		if fc.abi.HasInlineStackCheck() {
			fc.mod.NeedSP = true
			fc.mod.NeedMemory = true
			fc.c.GlobalGet(0)
			fc.c.LocalGet(fc.fnRT)
			fc.c.Mem(opI32Load, 2, fc.abi.OffRTStackLimit)
			fc.c.Op(opI32LtU)
			fc.c.If(tVoid)
			fc.c.LocalGet(paramCtx)
			fc.c.CallRT(rtabi.CheckStack)
			fc.c.If(tVoid)
			fc.emitReleaseVarRefSpill()
			fc.c.U64Const(rtabi.JSException)
			fc.c.Op(opReturn)
			fc.c.End()
			fc.c.End()
		} else {
			fc.c.LocalGet(paramCtx)
			fc.c.CallRT(rtabi.CheckStack)
			fc.c.If(tVoid)
			fc.emitReleaseVarRefSpill()
			fc.c.U64Const(rtabi.JSException)
			fc.c.Op(opReturn)
			fc.c.End()
		}
	}

	fc.emitPrologueCachedPtrs()
	fc.emitSpecBudgetCheck()

	if fc.needIntCountdown {
		fc.c.I32Const(interruptCoarsenStride)
		fc.c.LocalSet(fc.intCountdown)
	}

	// Initialize owned non-captured vars and args to JS_UNDEFINED first so that any
	// early OOM while allocating captured JSVarRefs can safely free them.
	for i := range fc.fn.ArgCount {
		if _, isCap := fc.argVarRef[i]; !isCap && !fc.argReadOnly[i] {
			fc.c.U64Const(rtabi.JSUndefined)
			fc.c.LocalSet(fc.argLocal[i])
		}
	}

	for i := range fc.fn.VarCount {
		if _, isCap := fc.locVarRef[i]; !isCap {
			if rep := fc.varRepOf(i); rep == repAny || rep == repNonRC {
				fc.c.U64Const(rtabi.JSUndefined)
				fc.c.LocalSet(fc.varLocal[i])
			}
		}
	}

	// Populate arguments from argv[0..argc-1]. Read-only non-captured formal
	// args borrow caller-owned argv[i] directly (zero dup on entry, zero free
	// on exit/unwind); mutable/captured args dup RC values.
	for i := range fc.fn.ArgCount {
		fc.mod.NeedMemory = true
		fc.c.I32Const(int32(i))
		fc.c.LocalGet(paramArgc)
		fc.c.Op(opI32LtS)
		fc.c.If(tI64)
		fc.c.LocalGet(paramArgv)
		fc.c.Mem(opI64Load, 3, uint32(i)*8)

		if !fc.argReadOnly[i] {
			fc.c.LocalTee(fc.tmpA)
			fc.emitDupIfRC(fc.tmpA)
		}

		fc.c.Else()
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.End()

		if vrIdx, isCap := fc.argVarRef[i]; isCap {
			fc.emitInitCapturedVR(vrIdx, i)
		} else {
			fc.c.LocalSet(fc.argLocal[i])
		}
	}

	// Allocate detached JSVarRefs for captured locals (initialized to JS_UNDEFINED).
	for i := range fc.fn.VarCount {
		if vrIdx, isCap := fc.locVarRef[i]; isCap {
			fc.c.U64Const(rtabi.JSUndefined)
			fc.emitInitCapturedVR(vrIdx, fc.fn.ArgCount)
		}
	}
}

// emitInitCapturedVR consumes the i64 initial value on the Wasm stack,
// allocates a detached JSVarRef in sf->var_refs[vrIdx], and frees already
// initialized non-captured args on OOM before returning JS_EXCEPTION.
func (fc *funcCompiler) emitInitCapturedVR(vrIdx, initArgs int) {
	fc.c.LocalSet(fc.tmpA)
	fc.mod.UseRT(rtabi.NewVarRef)
	fc.c.LocalGet(paramCtx)
	fc.c.I32Const(int32(vrIdx))
	fc.c.LocalGet(fc.tmpA)
	fc.c.CallRT(rtabi.NewVarRef)
	fc.emitTeeVarRefPtr(vrIdx)
	fc.c.Op(opI32Eqz)
	fc.c.If(tVoid)

	for j := range initArgs {
		if _, isCap := fc.argVarRef[j]; !isCap && !fc.argReadOnly[j] {
			fc.emitFreeIfRC(fc.argLocal[j])
		}
	}

	fc.emitReleaseVarRefSpill()
	fc.c.U64Const(rtabi.JSException)
	fc.c.Op(opReturn)
	fc.c.End()
	fc.emitStoreVarRefPtr(vrIdx)
}

func (fc *funcCompiler) emitBodyAndEpilogue() {
	fc.c.Block(tVoid)
	fc.pushFrame(ctrlReturn, -1)

	if fc.hasSpecDeopt {
		fc.c.Block(tVoid)
		fc.pushFrame(ctrlDeopt, -1)
	}

	stress := fc.deoptStressSupported()
	if stress {
		fc.c.Block(tVoid)
		fc.pushFrame(ctrlDeoptStress, -1)
	}

	fc.c.Block(tVoid)
	fc.pushFrame(ctrlUnwind, -1)

	if fc.cfg.reducible {
		fc.emitStructuredTree(0)
	} else {
		fc.emitDispatcher()
	}

	// Fallback if control reaches end of body without explicit terminator.
	fc.c.U64Const(rtabi.JSUndefined)
	fc.c.LocalSet(fc.retVal)
	fc.c.I32Const(0)
	fc.c.LocalSet(fc.errDepth)
	fc.c.Br(fc.frameDepth(ctrlReturn, -1))

	fc.popFrame()
	fc.c.End() // $unwind_fn

	fc.emitStackWaterfall()
	fc.emitReleaseLiveVirtualProtos()
	fc.emitFreeVarsAndArgs()
	fc.emitLazyFrameEpilogue(true)
	fc.emitReleaseVarRefSpill()
	fc.c.U64Const(rtabi.JSException)
	fc.c.Op(opReturn)

	if stress {
		fc.popFrame()
		fc.c.End() // $deopt_stress

		fc.emitDeoptStressExit()
	}

	if fc.hasSpecDeopt {
		fc.popFrame()
		fc.c.End() // $deopt_fn

		fc.mod.UseRT(rtabi.Deopt)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(paramFuncObj)
		fc.c.CallRT(rtabi.Deopt)
		fc.emitStackWaterfall()
		fc.emitReleaseLiveVirtualProtos()
		fc.emitFreeVarsAndArgs()
		fc.emitLazyFrameEpilogue(false)
		fc.emitReleaseVarRefSpill()
		fc.c.U64Const(rtabi.JSUninitialized)
		fc.c.Op(opReturn)
	}

	fc.popFrame()
	fc.c.End() // $return_epilogue

	fc.emitStackWaterfall()
	fc.emitReleaseLiveVirtualProtos()
	fc.emitFreeVarsAndArgs()
	fc.emitLazyFrameEpilogue(false)
	fc.emitReleaseVarRefSpill()
	fc.c.LocalGet(fc.retVal)
}

// emitStackWaterfall frees stackSlot[errDepth-1 .. 0] once per epilogue with
// zero hot-path overhead.
func (fc *funcCompiler) emitStackWaterfall() {
	maxS := fc.cfg.maxStack
	if maxS == 0 {
		return
	}

	// Nest maxS+1 blocks: block d0 { block d1 { ... block dN { br_table } ... } free(s0) }
	// Branching to label (maxS - k) jumps to the end of block dk, falling through
	// to free stackSlot[k-1], stackSlot[k-2], ..., stackSlot[0].
	for range maxS + 1 {
		fc.c.Block(tVoid)
	}

	targets := make([]uint32, maxS+1)
	for k := 0; k <= maxS; k++ {
		targets[k] = uint32(maxS - k)
	}

	fc.c.LocalGet(fc.errDepth)
	fc.c.BrTable(targets, targets[0])

	for k := maxS; k >= 1; k-- {
		fc.c.End()
		fc.emitFreeIfRC(fc.stackSlot[k-1])
	}

	fc.c.End()
}

func (fc *funcCompiler) emitFreeVarsAndArgs() {
	for i := range fc.fn.VarCount {
		if fc.thisBorrowed && i == fc.thisLoc {
			fc.emitFreeBorrowedThisLoc()

			continue
		}

		if _, isCap := fc.locVarRef[i]; !isCap && fc.varRepOf(i) == repAny {
			fc.emitFreeIfRC(fc.varLocal[i])
		}
	}

	for i := range fc.fn.ArgCount {
		if _, isCap := fc.argVarRef[i]; !isCap && !fc.argReadOnly[i] {
			fc.emitFreeIfRC(fc.argLocal[i])
		}
	}
}

func (fc *funcCompiler) pushFrame(kind ctrlKind, block int) {
	fc.frames = append(fc.frames, ctrlFrame{kind: kind, block: block})
}

func (fc *funcCompiler) popFrame() {
	fc.frames = fc.frames[:len(fc.frames)-1]
}

func (fc *funcCompiler) frameDepth(kind ctrlKind, block int) uint32 {
	for i, fr := range slices.Backward(fc.frames) {
		if fr.kind == kind && fr.block == block {
			return uint32(len(fc.frames) - 1 - i)
		}
	}

	panic(fmt.Sprintf("baseline: internal error: missing enclosing frame kind=%d block=%d", kind, block))
}

// emitStructuredTree lowers a reducible CFG using Ramsey's Beyond Relooper.
func (fc *funcCompiler) emitStructuredTree(x int) {
	b := fc.cfg.blocks[x]
	if !b.header {
		fc.emitStructuredNodeWithin(x, b.mergeKids)

		return
	}

	if fc.emittingLoopBody == nil {
		if lp := fc.versionedLoops[x]; lp != nil {
			fc.emitVersionedLoop(lp)

			return
		}
	}

	fc.c.Loop(tVoid)
	fc.pushFrame(ctrlLoop, x)

	fc.emitStructuredNodeWithin(x, b.mergeKids)

	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitStructuredNodeWithin(x int, ys []int) {
	if len(ys) > 0 {
		y := ys[0]
		if fc.emittingLoopBody != nil && !fc.emittingLoopBody[y] {
			fc.emitStructuredNodeWithin(x, ys[1:])

			return
		}

		fc.c.Block(tVoid)
		fc.pushFrame(ctrlBlock, y)

		fc.emitStructuredNodeWithin(x, ys[1:])

		fc.popFrame()
		fc.c.End()

		fc.emitStructuredTree(y)

		return
	}

	fc.emitBlockBody(fc.cfg.blocks[x], true)
}

// emitDispatcher lowers an irreducible CFG (or backward catch edge) using a
// single dispatch loop with a br_table over basic block IDs.
func (fc *funcCompiler) emitDispatcher() {
	n := len(fc.cfg.blocks)
	fc.c.I32Const(0)
	fc.c.LocalSet(fc.dispPC)

	fc.c.Loop(tVoid)
	fc.pushFrame(ctrlDispatchLoop, -1)

	for range n {
		fc.c.Block(tVoid)
	}

	targets := make([]uint32, n)
	for i := range n {
		targets[i] = uint32(i)
	}

	fc.c.LocalGet(fc.dispPC)
	fc.c.BrTable(targets, 0)

	for i := range n {
		fc.c.End()
		fc.emitBlockBody(fc.cfg.blocks[i], false)
	}

	fc.popFrame()
	fc.c.End()
}

// borrowedSource describes a non-captured local, arg, or `this` borrowed
// directly by a downstream array or property IC operation.
type borrowedSource struct {
	localReg uint32
	isThis   bool
}

// emitBlockBody emits all instructions and the outgoing transfer of block b.
func (fc *funcCompiler) emitBlockBody(b *cfgBlock, structured bool) {
	if fc.activeLoop != nil && fc.activeLoop.specUnbox && b.id == fc.activeLoop.header {
		fc.emitLoopHeaderSaves()
	}

	types := fc.curTypes()
	if b.id != 0 && types.blockEntry[b.id] == nil {
		// The type dataflow never reached b: it is a catch handler whose try
		// body cannot throw (such as the inner handler of
		// `try {} finally { try {} finally {} }`), so it has no stack types
		// and can never run.
		fc.c.Op(opUnreachable)
		fc.excludeDeoptStress(b.end-b.start, DeoptStressExclDeadHandler)

		return
	}

	var plan blockBorrowPlan
	if !fc.deoptStressOn() {
		plan = fc.analyzeBorrowedObjs(b)
	}

	for i := b.start; i < b.end; i++ {
		ci := &fc.cfg.insts[i]
		fc.curPC = ci.inst.PC
		fc.curInstIdx = i
		fc.curInTypes = types.instIn[i]
		fc.curOutTypes = types.instOut[i]
		fc.curUnwindTypes = fc.curInTypes

		fc.emitDeoptStressSite(b, i)
		fc.shapeFactsBeforeInst(b, i)

		// Fuse binary comparison + conditional branch at block exit to avoid
		// NaN-boxing a bool and immediately unboxing it via emitToBoolConsuming.
		if i == b.end-2 && isFusableCmpOp(ci.inst.Op) && !fc.loopL1OpMayCallJS(ci) {
			nextCI := &fc.cfg.insts[i+1]
			if nextCI.inst.Op == qjsbc.OpIfFalse || nextCI.inst.Op == qjsbc.OpIfTrue {
				fc.excludeDeoptStress(1, DeoptStressExclFusedBranch)
				fc.activeBinBorrow = plan.borrowedBin[i]
				fc.emitFusedCmpBranch(b, i, ci, nextCI, structured)
				fc.activeBinBorrow = borrowedBinaryInfo{}

				return
			}
		}

		if i == b.end-1 {
			switch ci.inst.Op {
			case qjsbc.OpGoto:
				fc.curUnwindTypes = fc.curOutTypes
				fc.emitTransfer(b, b.succs[0], ci.afterDepth, ci.catches, structured)

				return
			case qjsbc.OpIfFalse, qjsbc.OpIfTrue:
				fc.activeUnaryBorrow = plan.borrowedUnary[i]
				fc.emitCondBranch(b, ci, structured)
				fc.activeUnaryBorrow = borrowedUnaryInfo{}

				return
			}
		}

		if plan.skipPush[i] || fc.skipInlineLookup[i] {
			// Leave non-RC JSUndefined in stackSlot[depth] so any intermediate
			// exception unwind is a safe no-op while the target op borrows
			// the non-captured local/arg/this or defers lookup to bailout.
			fc.c.U64Const(rtabi.JSUndefined)
			fc.c.LocalSet(fc.stackSlot[ci.depth])

			continue
		}

		fc.applyBlockBorrows(plan, i)

		if fc.activeLoop == nil || !fc.emitLoopVerInst(ci) {
			needL1Refresh := fc.emitLoopL1PreCheck(ci)
			fc.emitInst(ci)

			if needL1Refresh {
				fc.emitLoopL1PostRefresh()
			}
		}

		fc.clearBlockBorrows()
		fc.shapeFactsAfterInst(ci)
	}

	// Implicit fallthrough to b.succs[0] if not terminated.
	if len(b.succs) == 1 {
		last := &fc.cfg.insts[b.end-1]
		if !isTerminatorOp(last.inst.Op) {
			fc.curOutTypes = types.instOut[b.end-1]
			fc.curUnwindTypes = fc.curOutTypes
			fc.emitTransfer(b, b.succs[0], last.afterDepth, b.succs[0].entryCatches, structured)
		}
	}
}

func (fc *funcCompiler) applyBlockBorrows(plan blockBorrowPlan, i int) {
	if src, ok := plan.borrowedObjs[i]; ok {
		fc.hasBorrowedObj = true
		fc.borrowedIsThis = src.isThis
		fc.borrowedObj = src.localReg
	}

	if cinfo, ok := plan.borrowedCalls[i]; ok {
		fc.activeCallBorrow = cinfo
	}

	if uinfo, ok := plan.borrowedUnary[i]; ok {
		fc.activeUnaryBorrow = uinfo
	}

	if binfo, ok := plan.borrowedBin[i]; ok {
		fc.activeBinBorrow = binfo
	}
}

func (fc *funcCompiler) clearBlockBorrows() {
	fc.hasBorrowedObj = false
	fc.borrowedIsThis = false
	fc.activeCallBorrow = borrowedCallInfo{}
	fc.activeUnaryBorrow = borrowedUnaryInfo{}
	fc.activeBinBorrow = borrowedBinaryInfo{}
}

// analyzeBorrowedObjs identifies non-captured OpGetLoc/OpGetArg/OpPushThis
// loads inside block b whose value can be borrowed directly by a downstream
// consumer (array/property IC, direct call receiver/callee/args, arithmetic,
// bitwise, comparison, or conditional branch) without redundant dup/free RMWs.
func (fc *funcCompiler) analyzeBorrowedObjs(b *cfgBlock) blockBorrowPlan {
	var plan blockBorrowPlan

	for i := b.start; i < b.end-1; i++ {
		ci := &fc.cfg.insts[i]

		isArg, isThis, idx, localReg, ok := fc.borrowableLoad(i, ci)
		if !ok {
			continue
		}

		src := borrowedSource{localReg: localReg, isThis: isThis}

		if consumer, matched := fc.findBorrowedConsumer(b, i, ci.depth, isArg, isThis, idx); matched {
			plan.ensure()

			plan.skipPush[i] = true
			plan.borrowedObjs[consumer] = src

			continue
		}

		if gf2Idx, callIdx, matched := fc.findBorrowedMethodCall(b, i, ci.depth, isArg, isThis, idx); matched {
			plan.ensure()

			plan.skipPush[i] = true
			plan.borrowedObjs[gf2Idx] = src

			info := plan.borrowedCalls[callIdx]
			info.hasThis = true
			info.thisSrc = src
			plan.borrowedCalls[callIdx] = info

			continue
		}

		if isThis {
			continue
		}

		if callIdx, matched := fc.findBorrowedCallFunc(b, i, ci.depth, isArg, idx); matched {
			plan.ensure()

			plan.skipPush[i] = true

			info := plan.borrowedCalls[callIdx]
			info.hasFunc = true
			info.funcReg = localReg
			plan.borrowedCalls[callIdx] = info

			continue
		}

		if callIdx, argIdx, matched := fc.findBorrowedCallArg(b, i, ci.depth, isArg, idx); matched {
			plan.ensure()

			plan.skipPush[i] = true

			info := plan.borrowedCalls[callIdx]
			info.argValid[argIdx] = true
			info.argSrc[argIdx] = src
			plan.borrowedCalls[callIdx] = info

			continue
		}

		if consumer, kind, matched := fc.findBorrowedUnaryOrBin(b, i, ci.depth, isArg, idx); matched {
			plan.ensure()

			plan.skipPush[i] = true

			switch kind {
			case 1:
				plan.borrowedUnary[consumer] = borrowedUnaryInfo{valid: true, reg: localReg}
			case 2:
				info := plan.borrowedBin[consumer]
				info.hasA = true
				info.regA = localReg
				plan.borrowedBin[consumer] = info
			case 3:
				info := plan.borrowedBin[consumer]
				info.hasB = true
				info.regB = localReg
				plan.borrowedBin[consumer] = info
			}
		}
	}

	return plan
}

// findBorrowedMethodCall matches a borrowable receiver pushed at start (slotD)
// consumed by OpGetField2 at gf2Idx and then OpCallMethod/OpTailCallMethod at
// callIdx within the same basic block.
func (fc *funcCompiler) findBorrowedMethodCall(
	b *cfgBlock,
	start, slotD int,
	isArg, isThis bool,
	idx int,
) (int, int, bool) {
	if !fc.directCallEnabled() {
		return -1, -1, false
	}

	gf2Idx := -1

	for k := start + 1; k < b.end; k++ {
		ck := &fc.cfg.insts[k]

		if gf2Idx < 0 {
			if ck.inst.Op == qjsbc.OpGetField2 && ck.depth-slotD == 1 && fc.icFastEnabled(ck) {
				gf2Idx = k

				continue
			}
		} else if ck.inst.Op == qjsbc.OpCallMethod || ck.inst.Op == qjsbc.OpTailCallMethod {
			if ck.depth-int(ck.inst.A)-2 == slotD {
				return gf2Idx, k, true
			}
		}

		if (!isThis && isWriteToLocal(ck.inst, isArg, idx)) || isUnsafeBorrowBarrier(ck.inst.Op) {
			return -1, -1, false
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return -1, -1, false
		}
	}

	return -1, -1, false
}

// findBorrowedCallArg matches a non-captured OpGetLoc/OpGetArg pushed at start
// (slotD) passed directly as argument argIdx (0..2) to a direct call at callIdx.
func (fc *funcCompiler) findBorrowedCallArg(
	b *cfgBlock,
	start, slotD int,
	isArg bool,
	idx int,
) (int, int, bool) {
	if !fc.directCallEnabled() {
		return -1, -1, false
	}

	for k := start + 1; k < b.end; k++ {
		ck := &fc.cfg.insts[k]

		if isDirectCallOp(ck.inst.Op) {
			argc := int(ck.inst.A)
			if argc > 0 && argc <= maxBorrowedCallArgs {
				argIdx := slotD - (ck.depth - argc)
				if argIdx >= 0 && argIdx < argc {
					return k, argIdx, true
				}
			}
		}

		if isWriteToLocal(ck.inst, isArg, idx) || isUnsafeBorrowBarrier(ck.inst.Op) {
			return -1, -1, false
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return -1, -1, false
		}
	}

	return -1, -1, false
}

func (fc *funcCompiler) borrowableLoad(
	instIdx int,
	ci *cfgInst,
) (isArg, isThis bool, idx int, localReg uint32, ok bool) {
	in := ci.inst
	types := fc.curTypes()

	switch in.Op {
	case qjsbc.OpGetLoc:
		idx = int(in.A)
		if fc.isLoopPromotedVar(false, idx) {
			return false, false, 0, 0, false
		}

		if _, isCap := fc.locVarRef[idx]; !isCap && fc.varRepOf(idx) == repAny {
			if out := types.instOut[instIdx]; ci.depth < len(out) && out[ci.depth] == vtAny {
				return false, false, idx, fc.varLocal[idx], true
			}
		}
	case qjsbc.OpGetArg:
		idx = int(in.A)
		if fc.isLoopPromotedVar(true, idx) {
			return false, false, 0, 0, false
		}

		if _, isCap := fc.argVarRef[idx]; !isCap {
			return true, false, idx, fc.argLocal[idx], true
		}
	case qjsbc.OpPushThis:
		return false, true, -1, paramThisVal, true
	}

	return false, false, 0, 0, false
}

func (fc *funcCompiler) findBorrowedConsumer(
	b *cfgBlock,
	start, slotD int,
	isArg, isThis bool,
	idx int,
) (int, bool) {
	for k := start + 1; k < b.end; k++ {
		if consumer, matched := fc.matchBorrowedConsumer(b, k, slotD); matched {
			return consumer, true
		}

		ck := &fc.cfg.insts[k]
		if (!isThis && isWriteToLocal(ck.inst, isArg, idx)) || isUnsafeBorrowBarrier(ck.inst.Op) {
			return -1, false
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return -1, false
		}
	}

	return -1, false
}

func (fc *funcCompiler) matchBorrowedConsumer(b *cfgBlock, k, slotD int) (int, bool) {
	ck := &fc.cfg.insts[k]
	delta := ck.depth - slotD

	switch ck.inst.Op {
	case qjsbc.OpGetLength:
		if delta == 1 && (fc.opt.EnableArrayFastPath || fc.icFastEnabled(ck)) {
			return k, true
		}
	case qjsbc.OpGetArrayEl:
		if delta == 2 && fc.opt.EnableArrayFastPath {
			return k, true
		}
	case qjsbc.OpPutArrayEl:
		if delta == 3 && fc.opt.EnableArrayFastPath {
			return k, true
		}
	case qjsbc.OpGetField:
		if delta == 1 && fc.icFastEnabled(ck) {
			return k, true
		}
	case qjsbc.OpPutField:
		if delta == 2 && fc.icFastEnabled(ck) {
			return k, true
		}
	case qjsbc.OpInsert3:
		return fc.matchChainedPut(b, k, delta, 3, qjsbc.OpPutArrayEl)
	case qjsbc.OpInsert2:
		return fc.matchChainedPut(b, k, delta, 2, qjsbc.OpPutField)
	}

	return -1, false
}

func (fc *funcCompiler) matchChainedPut(b *cfgBlock, k, delta, wantDelta int, putOp qjsbc.Op) (int, bool) {
	if delta != wantDelta || k+1 >= b.end {
		return -1, false
	}

	next := &fc.cfg.insts[k+1]
	if next.inst.Op != putOp || next.depth != fc.cfg.insts[k].depth+1 {
		return -1, false
	}

	if putOp == qjsbc.OpPutArrayEl && !fc.opt.EnableArrayFastPath {
		return -1, false
	}

	if putOp == qjsbc.OpPutField && !fc.icFastEnabled(next) {
		return -1, false
	}

	return k + 1, true
}

// emitMaterializeBorrowedObj copies a borrowed local/arg/`this` into
// stackObjSlot as an owned JSValue before entering a C slow path.
// For non-strict `this`, coerces non-object receivers via qjs_rt_push_this.
func (fc *funcCompiler) emitMaterializeBorrowedObj(
	stackObjSlot uint32,
	isThis bool,
	unwindDepth int,
	catches []catchFrame,
) {
	if !isThis || fc.fn.Strict {
		fc.c.LocalGet(fc.borrowedObj)
		fc.c.LocalSet(stackObjSlot)
		fc.emitDupIfRC(stackObjSlot)

		return
	}

	// Non-strict `this`: if already JS_TAG_OBJECT, dup directly; otherwise box via qjs_rt_push_this.
	fc.mod.UseRT(rtabi.PushThis)
	fc.c.LocalGet(paramThisVal)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(paramThisVal)
	fc.c.LocalSet(stackObjSlot)
	fc.emitDupIfRC(stackObjSlot)
	fc.c.Else()
	fc.emitUpdateCurPC()
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(paramThisVal)
	fc.c.CallRT(rtabi.PushThis)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(stackObjSlot)
	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
	fc.popFrame()
	fc.c.End()
}

func isWriteToLocal(in qjsbc.Inst, isArg bool, idx int) bool {
	if int(in.A) != idx {
		return false
	}

	if isArg {
		return in.Op == qjsbc.OpPutArg || in.Op == qjsbc.OpSetArg
	}

	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc, qjsbc.OpSetLocUninitialized:
		return true
	default:
		return false
	}
}

func isUnsafeBorrowBarrier(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpCatch, qjsbc.OpNipCatch, qjsbc.OpForOfStart, qjsbc.OpForOfNext,
		qjsbc.OpIteratorClose, qjsbc.OpIteratorNext, qjsbc.OpIteratorCall,
		qjsbc.OpCopyDataProperties, qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue:
		return true
	default:
		return isTerminatorOp(op)
	}
}

func isFusableCmpOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		return true
	default:
		return false
	}
}

// emitFusedCmpBranch lowers a trailing comparison + conditional branch without
// boxing and unboxing the intermediate boolean JSValue.
func (fc *funcCompiler) emitFusedCmpBranch(b *cfgBlock, cmpIdx int, cmpCI, brCI *cfgInst, structured bool) {
	types := fc.curTypes()
	fc.curPC = cmpCI.inst.PC
	fc.curInstIdx = cmpIdx
	fc.curInTypes = types.instIn[cmpIdx]
	fc.curOutTypes = types.instOut[cmpIdx]
	fc.curUnwindTypes = fc.curInTypes
	fc.emitCmpBoolI32(cmpCI)
	fc.activeBinBorrow = borrowedBinaryInfo{}

	fc.curPC = brCI.inst.PC
	fc.curInstIdx = cmpIdx + 1
	fc.curInTypes = types.instIn[cmpIdx+1]
	fc.curOutTypes = types.instOut[cmpIdx+1]
	fc.curUnwindTypes = fc.curOutTypes

	if brCI.inst.Op == qjsbc.OpIfFalse {
		fc.c.Op(opI32Eqz)
	}

	fc.emitBranchOnI32(b, brCI, structured)
}

// emitTransfer emits an unconditional edge from b to target, inserting a
// loop-backedge interrupt poll whenever target.id <= b.id and widening any
// unboxed stack slots whose representation differs at target's entry.
func (fc *funcCompiler) emitTransfer(b, target *cfgBlock, depth int, catches []catchFrame, structured bool) {
	outTypes := fc.curTypes().instOut[b.end-1]
	if target.id <= b.id {
		fc.curUnwindTypes = outTypes
		fc.emitInterruptCheck(depth, catches)
	}

	fc.emitCoerceStack(outTypes[:depth], fc.edgeTargetEntryTypes(target))

	if fc.activeLoopNeedsExitSync(target) {
		fc.emitLoopExitSync()
	}

	if !structured {
		fc.c.I32Const(int32(target.id))
		fc.c.LocalSet(fc.dispPC)
		fc.c.Br(fc.frameDepth(ctrlDispatchLoop, -1))

		return
	}

	switch {
	case target.id <= b.id:
		fc.c.Br(fc.frameDepth(ctrlLoop, target.id))
	case fc.isBlockTarget(target):
		fc.c.Br(fc.frameDepth(ctrlBlock, target.id))
	default:
		fc.emitStructuredTree(target.id)
	}
}

// emitCondBranch lowers OpIfTrue / OpIfFalse with inline truthiness fast path
// and backedge interrupt check on any backward edge.
func (fc *funcCompiler) emitCondBranch(b *cfgBlock, ci *cfgInst, structured bool) {
	// Pop condition and compute boolean (0 or 1) onto Wasm stack.
	condIdx := ci.depth - 1
	fc.emitSlotToBoolI32(condIdx, fc.inType(condIdx))
	fc.activeUnaryBorrow = borrowedUnaryInfo{}
	fc.curUnwindTypes = fc.curOutTypes

	if ci.inst.Op == qjsbc.OpIfFalse {
		fc.c.Op(opI32Eqz)
	}

	fc.emitBranchOnI32(b, ci, structured)
}

func (fc *funcCompiler) emitBranchOnI32(b *cfgBlock, ci *cfgInst, structured bool) {
	taken := b.succs[0]
	fall := b.succs[1]
	outTypes := fc.curTypes().instOut[b.end-1]

	// Check if taken is a bare br with no backedge interrupt check or stack coercion.
	if structured && taken.id > b.id && fc.isBlockTarget(taken) &&
		!fc.activeLoopNeedsExitSync(taken) &&
		!needsStackCoercion(outTypes[:ci.afterDepth], fc.edgeTargetEntryTypes(taken)) {
		fc.c.BrIf(fc.frameDepth(ctrlBlock, taken.id))
		fc.emitTransfer(b, fall, ci.afterDepth, ci.catches, structured)

		return
	}

	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitTransfer(b, taken, ci.afterDepth, ci.catches, structured)
	fc.popFrame()
	fc.c.End()

	fc.emitTransfer(b, fall, ci.afterDepth, ci.catches, structured)
}

// interruptCoarsenStride is the number of loop backedges executed per
// linear-memory ctx->interrupt_counter decrement. Keeping the countdown in a
// Wasm i32 local eliminates the per-iteration load/store-forwarding dependency
// on ctx->interrupt_counter while keeping cancellation latency well under 1 µs.
const interruptCoarsenStride int32 = 64

// emitInterruptCheck emits a coarsened register-local countdown on loop
// backedges, charging ctx->interrupt_counter every interruptCoarsenStride
// iterations and calling qjs_rt_poll_interrupt when it reaches <= 0.
func (fc *funcCompiler) emitInterruptCheck(depth int, catches []catchFrame) {
	if fc.opt.DisableInterrupts {
		return
	}

	fc.mod.NeedMemory = true
	fc.mod.UseRT(rtabi.PollInterrupt)

	// Fast path: decrement function-local i32 countdown (zero memory traffic).
	fc.c.LocalGet(fc.intCountdown)
	fc.c.I32Const(1)
	fc.c.Op(opI32Sub)
	fc.c.LocalTee(fc.intCountdown)
	fc.c.I32Const(0)
	fc.c.Op(opI32LeS)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.I32Const(interruptCoarsenStride)
	fc.c.LocalSet(fc.intCountdown)

	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
	fc.c.I32Const(interruptCoarsenStride)
	fc.c.Op(opI32Sub)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Mem(opI32Store, 2, fc.abi.OffCtxInterruptCounter)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(0)
	fc.c.Op(opI32LeS)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	if fc.opt.EnableSpeculate && fc.spec == nil && fc.cfg.icCount > 0 && fc.abi.HasSpeculate() {
		// Hot loop inside a Tier 1 function: accelerate speculation budget to 1
		// on the cold interrupt poll path so the very next call upgrades to Tier 1.5
		// with warmed-up IC feedback (zero cycles added to the loop fast path).
		fc.c.LocalGet(fc.fnBytecode)
		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCAOTSpecBudget)
		fc.c.I32Const(1)
		fc.c.Op(opI32GtU)
		fc.c.If(tVoid)
		fc.c.LocalGet(fc.fnBytecode)
		fc.c.I32Const(1)
		fc.c.Mem(opI32Store, 2, fc.abi.OffFuncBCAOTSpecBudget)
		fc.c.End()
	}

	fc.emitUpdateCurPC()
	fc.c.LocalGet(paramCtx)
	fc.c.CallRT(rtabi.PollInterrupt)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitOnException(depth, catches)
	fc.popFrame()
	fc.c.End()
	fc.popFrame()
	fc.c.End()
	fc.popFrame()
	fc.c.End()
}

// emitUpdateCurPC writes b->byte_code_buf + fc.curPC + 1 to sf->cur_pc so that
// Error.stack backtraces report exact line:col matching QuickJS's interpreter.
// Only emitted right before JS calls and slow-path helpers (zero fast-path cost).
func (fc *funcCompiler) emitUpdateCurPC() {
	if !fc.needStackFrame || fc.curPC < 0 {
		return
	}

	if fc.lazyFrame {
		fc.emitLazyUpdateCurPC()

		return
	}

	fc.mod.NeedMemory = true

	if fc.deferColdPCState {
		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTCurStackFrame)

		if fc.curBC != 0 {
			fc.c.I32Const(int32(fc.curBC))
		} else {
			fc.c.LocalGet(paramFuncObj)
			fc.c.Op(opI32WrapI64)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjFuncBytecode)
		}

		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
		fc.c.I32Const(int32(fc.curPC + 1))
		fc.c.Op(opI32Add)
		fc.c.Mem(opI32Store, 2, fc.abi.OffStackFrameCurPC)

		return
	}

	fc.c.LocalGet(fc.fnStackFrame)
	fc.c.LocalGet(fc.fnBCBuf)
	fc.c.I32Const(int32(fc.curPC + 1))
	fc.c.Op(opI32Add)
	fc.c.Mem(opI32Store, 2, fc.abi.OffStackFrameCurPC)
}

// emitOnException unwinds live stack slots [0..unwindDepth) through any active
// iterator-close markers and delivers a catchable exception to the innermost
// catch handler, or exits via $unwind_fn for uncaught/uncatchable errors.
func (fc *funcCompiler) emitOnException(unwindDepth int, catches []catchFrame) {
	slotTypes := fc.curUnwindTypes

	if len(catches) == 0 {
		fc.emitClearUnboxedStackSlots(unwindDepth, slotTypes)
		fc.c.I32Const(int32(unwindDepth))
		fc.c.LocalSet(fc.errDepth)
		fc.c.Br(fc.frameDepth(ctrlUnwind, -1))

		return
	}

	curDepth := unwindDepth

	for _, fr := range slices.Backward(catches) {
		// Free operand stack temporaries strictly above fr.slot.
		for s := curDepth - 1; s > fr.slot; s-- {
			if s >= len(slotTypes) || slotTypes[s] == vtAny {
				fc.emitFreeIfRC(fc.stackSlot[s])
			}
		}

		if fr.isIter {
			// Close for..of iterator with throw flag (1): free next, close+free iter.
			fc.emitFreeIfRC(fc.stackSlot[fr.slot-1])
			fc.mod.UseRT(rtabi.IteratorClose)
			fc.c.LocalGet(paramCtx)
			fc.c.LocalGet(fc.stackSlot[fr.slot-2])
			fc.c.I32Const(1)
			fc.c.CallRT(rtabi.IteratorClose)
			fc.c.Op(opDrop)

			curDepth = fr.slot - 2

			continue
		}

		// Real catch handler: attempt to catch exception (returns JS_EXCEPTION if uncatchable).
		fc.mod.UseRT(rtabi.CatchException)
		fc.c.LocalGet(paramCtx)
		fc.c.CallRT(rtabi.CatchException)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.U64Const(rtabi.JSException)
		fc.c.Op(opI64Eq)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)
		// Uncatchable exception (interrupt/OOM/stack overflow): unwind remaining slots below fr.slot.
		fc.emitClearUnboxedStackSlots(fr.slot, slotTypes)
		fc.c.I32Const(int32(fr.slot))
		fc.c.LocalSet(fc.errDepth)
		fc.c.Br(fc.frameDepth(ctrlUnwind, -1))
		fc.popFrame()
		fc.c.End()

		// Coerce surviving slots [0..fr.slot) to catch block's entry representation.
		if fr.slot > 0 && len(slotTypes) >= fr.slot {
			fc.emitCoerceStack(slotTypes[:fr.slot], fc.types.blockEntry[fr.targetBlk][:fr.slot])
		}

		// Catchable exception: place caught value in stackSlot[fr.slot] and jump to handler.
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(fc.stackSlot[fr.slot])

		if fc.cfg.reducible {
			fc.c.Br(fc.frameDepth(ctrlBlock, fr.targetBlk))
		} else {
			fc.c.I32Const(int32(fr.targetBlk))
			fc.c.LocalSet(fc.dispPC)
			fc.c.Br(fc.frameDepth(ctrlDispatchLoop, -1))
		}

		return
	}

	// Only iterator frames existed; unwind remaining stack below the outermost iterator.
	fc.emitClearUnboxedStackSlots(curDepth, slotTypes)
	fc.c.I32Const(int32(curDepth))
	fc.c.LocalSet(fc.errDepth)
	fc.c.Br(fc.frameDepth(ctrlUnwind, -1))
}

// emitCheckException checks if resLocal == JS_EXCEPTION and triggers
// emitOnException(unwindDepth, catches).
func (fc *funcCompiler) emitCheckException(resLocal uint32, unwindDepth int, catches []catchFrame) {
	fc.c.LocalGet(resLocal)
	fc.c.U64Const(rtabi.JSException)
	fc.c.Op(opI64Eq)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitOnException(unwindDepth, catches)
	fc.popFrame()
	fc.c.End()
}

// emitCheckStatus checks if the i32 status on top of the Wasm stack is < 0
// and triggers emitOnException(unwindDepth, catches).
func (fc *funcCompiler) emitCheckStatus(unwindDepth int, catches []catchFrame) {
	fc.c.I32Const(0)
	fc.c.Op(opI32LtS)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitOnException(unwindDepth, catches)
	fc.popFrame()
	fc.c.End()
}

// emitLoadAtom pushes the live runtime JSAtom (i32) for ci onto the Wasm stack.
// Predefined and integer atoms are emitted as constants; file-local atoms are
// loaded directly from b->byte_code_buf + ci.inst.PC + 1 so generated Wasm
// stays runtime-independent and cacheable.
func (fc *funcCompiler) emitLoadAtom(ci *cfgInst) {
	a := ci.inst.Atom
	if a < qjsbc.FirstLocalAtom || a&qjsbc.AtomTagInt != 0 {
		fc.c.I32Const(int32(uint32(a)))

		return
	}

	fc.mod.NeedMemory = true
	fc.c.LocalGet(fc.fnBCBuf)
	fc.c.Mem(opI32Load, 0, uint32(ci.inst.PC+1))
}

// emitAllocTempSP allocates nSlots * 8 bytes (16-byte aligned) on QuickJS's
// linear-memory C stack (__stack_pointer), saving the previous SP in fc.savedSP
// and storing the buffer base address in fc.tmpPtr.
func (fc *funcCompiler) emitAllocTempSP(nSlots int) {
	fc.mod.NeedSP = true
	fc.mod.NeedMemory = true

	bytes := ((nSlots*8 + 15) &^ 15)
	if bytes == 0 {
		bytes = 16
	}

	fc.c.GlobalGet(0) // imported __stack_pointer is global 0
	fc.c.LocalTee(fc.savedSP)
	fc.c.I32Const(int32(bytes))
	fc.c.Op(opI32Sub)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.GlobalSet(0)
}

// emitRestoreTempSP restores __stack_pointer from fc.savedSP immediately after
// a runtime call returns (before any exception branch).
func (fc *funcCompiler) emitRestoreTempSP() {
	fc.c.LocalGet(fc.savedSP)
	fc.c.GlobalSet(0)
}
