package aot

import (
	"errors"
	"fmt"
	"math"
	"slices"
)

// ParamKind describes the inferred parameter type of an AOT-compiled function.
type ParamKind uint8

const (
	// ParamNumber represents a JS numeric (f64) parameter.
	ParamNumber ParamKind = iota
	// ParamFloat64Slice represents an array or Float64Array parameter passed as (ptr, len).
	ParamFloat64Slice
)

type taKind uint8

const (
	_ taKind = iota
	taUint8
	taInt32
	taFloat64
)

func (k taKind) elemShift() int32 {
	switch k {
	case taUint8:
		return 0
	case taInt32:
		return 2
	case taFloat64:
		return 3
	default:
		return 0
	}
}

type valKind uint8

const (
	vkNum valKind = iota
	vkFuncRef
	vkMathObj
	vkMathMethod
	vkTACtor
	vkTA
)

type symVal struct {
	kind    valKind
	name    string // for vkFuncRef, vkMathMethod
	ta      taKind // for vkTACtor, vkTA
	taSlot  int    // local var index holding (ptr, len) for vkTA, or -1 for temp
	taIsArg bool   // true if taSlot refers to a function parameter index
}

type compiledFuncMeta struct {
	name      string
	params    []ParamKind
	wasmIdx   uint32
	writesMem bool
	fn        *FuncBytecode
}

type compileResult struct {
	wasmBytes   []byte
	compiled    []compiledFuncMeta
	skipped     map[string]string
	mathImports []string
	usesMemory  bool
}

type namedFunc struct {
	name string
	fn   *FuncBytecode
}

type basicBlock struct {
	id         int
	startPC    int
	insts      []Inst
	entryStack []symVal
	succs      []int
	jumpTarget int
	fallTarget int
	branchOp   opcode
}

type funcPlan struct {
	fn          *FuncBytecode
	blocks      []*basicBlock
	paramKinds  []ParamKind
	varTA       map[int]taKind
	constGlobs  map[string]float64
	mathImports map[string]bool
	usesMemory  bool
	allocsMem   bool
	writesArg   bool
	reducible   bool
	loops       map[int]int
}

var mathConstants = map[string]float64{
	"PI":      math.Pi,
	"E":       math.E,
	"LN2":     math.Ln2,
	"LN10":    math.Ln10,
	"SQRT2":   math.Sqrt2,
	"SQRT1_2": math.Sqrt2 / 2,
	"LOG2E":   math.Log2E,
	"LOG10E":  math.Log10E,
}

type mathFuncSpec struct {
	arity  int
	native bool
}

var mathFuncs = map[string]mathFuncSpec{
	"sqrt":  {arity: 1, native: true},
	"floor": {arity: 1, native: true},
	"ceil":  {arity: 1, native: true},
	"trunc": {arity: 1, native: true},
	"abs":   {arity: 1, native: true},
	"min":   {arity: 2, native: true},
	"max":   {arity: 2, native: true},
	"imul":  {arity: 2, native: true},
	"clz32": {arity: 1, native: true},
	"sin":   {arity: 1},
	"cos":   {arity: 1},
	"tan":   {arity: 1},
	"asin":  {arity: 1},
	"acos":  {arity: 1},
	"atan":  {arity: 1},
	"atan2": {arity: 2},
	"exp":   {arity: 1},
	"log":   {arity: 1},
	"log2":  {arity: 1},
	"log10": {arity: 1},
	"pow":   {arity: 2},
	"hypot": {arity: 2},
	"cbrt":  {arity: 1},
	"round": {arity: 1},
	"sign":  {arity: 1},
}

// compileBytecode analyzes and compiles all supported functions in bf into a Core Wasm module.
func compileBytecode(bf *BytecodeFile) (*compileResult, error) {
	candidates := extractTopLevelFunctions(bf.Root)
	constGlobs := extractConstGlobals(bf.Root)
	skipped := make(map[string]string)

	active := make(map[string]*FuncBytecode, len(candidates))
	order := make([]string, 0, len(candidates))

	for _, c := range candidates {
		if _, dup := active[c.name]; dup {
			skipped[c.name] = "duplicate function name"
			delete(active, c.name)

			continue
		}

		active[c.name] = c.fn
		order = append(order, c.name)
	}

	plans := pruneAndAnalyze(order, active, constGlobs, skipped)
	if len(plans) == 0 {
		return &compileResult{skipped: skipped}, nil
	}

	return buildWasmModule(order, plans, skipped)
}

func pruneAndAnalyze(
	order []string,
	active map[string]*FuncBytecode,
	constGlobs map[string]float64,
	skipped map[string]string,
) map[string]*funcPlan {
	// Pre-infer parameter kinds for each candidate so callers can validate argument kinds.
	paramMap := make(map[string][]ParamKind, len(active))
	for _, name := range order {
		if fn, ok := active[name]; ok {
			paramMap[name] = inferParamKinds(fn)
		}
	}

	for {
		plans := make(map[string]*funcPlan, len(active))
		changed := false

		for _, name := range order {
			fn, ok := active[name]
			if !ok {
				continue
			}

			plan, err := analyzeFunction(fn, active, paramMap, constGlobs)
			if err != nil {
				skipped[name] = err.Error()
				delete(active, name)
				delete(paramMap, name)
				changed = true

				continue
			}

			plans[name] = plan
		}

		if !changed {
			return plans
		}
	}
}

func buildWasmModule(
	order []string, plans map[string]*funcPlan, skipped map[string]string,
) (*compileResult, error) {
	mb := &wasmModuleBuilder{}

	// Collect all required host Math imports deterministically.
	mathImportSet := make(map[string]bool)
	usesMemory := false

	for _, name := range order {
		plan, ok := plans[name]
		if !ok {
			continue
		}

		if plan.usesMemory {
			usesMemory = true
		}

		for m := range plan.mathImports {
			mathImportSet[m] = true
		}
	}

	mathImports := make([]string, 0, len(mathImportSet))
	for m := range mathImportSet {
		mathImports = append(mathImports, m)
	}

	slices.Sort(mathImports)

	mathImportIdx := make(map[string]uint32, len(mathImports))
	for _, m := range mathImports {
		spec := mathFuncs[m]
		params := make([]byte, spec.arity)

		for i := range params {
			params[i] = wasmF64
		}

		ty := mb.addType(params, []byte{wasmF64})
		mathImportIdx[m] = mb.addFuncImport("env", "math_"+m, ty)
	}

	// Assign Wasm function indices after imports.
	var metas []compiledFuncMeta

	fnIndex := make(map[string]uint32, len(plans))

	for _, name := range order {
		plan, ok := plans[name]
		if !ok {
			continue
		}

		idx := uint32(len(mathImports) + len(metas))
		fnIndex[name] = idx
		metas = append(metas, compiledFuncMeta{
			name:      name,
			params:    plan.paramKinds,
			wasmIdx:   idx,
			writesMem: plan.writesArg,
			fn:        plan.fn,
		})
	}

	if usesMemory {
		mb.useMemory = true
		mb.initPages = 4
		mb.hasHeapPtr = true
	}

	for _, meta := range metas {
		plan := plans[meta.name]
		wasmParams := encodeWasmParams(meta.params)
		typeIdx := mb.addType(wasmParams, []byte{wasmF64})

		locals, code, err := emitFunction(plan, fnIndex, mathImportIdx)
		if err != nil {
			return nil, fmt.Errorf("emit %q: %w", meta.name, err)
		}

		wasmIdx := mb.addFunc(typeIdx, locals, code)
		mb.addExport(meta.name, wasmExportFunc, wasmIdx)
	}

	if usesMemory {
		mb.addExport("memory", wasmExportMemory, 0)
		mb.addExport("__heap", wasmExportGlobal, 0)
	}

	return &compileResult{
		wasmBytes:   mb.build(),
		compiled:    metas,
		skipped:     skipped,
		mathImports: mathImports,
		usesMemory:  usesMemory,
	}, nil
}

func encodeWasmParams(kinds []ParamKind) []byte {
	var out []byte

	for _, k := range kinds {
		if k == ParamFloat64Slice {
			out = append(out, wasmI32, wasmI32)
		} else {
			out = append(out, wasmF64)
		}
	}

	return out
}

func extractTopLevelFunctions(root *FuncBytecode) []namedFunc {
	var out []namedFunc

	seen := make(map[*FuncBytecode]bool)

	for _, c := range root.CPool {
		fn, ok := c.(*FuncBytecode)
		if !ok || fn.Name == "" || seen[fn] {
			continue
		}

		seen[fn] = true
		out = append(out, namedFunc{name: fn.Name, fn: fn})
	}

	return out
}

// extractConstGlobals extracts top-level numeric constants assigned via
// put_var_init (script const X = <number>) or module-level lexical const bindings
// (root.VarDefs or root.ClosureVars) that are never reassigned.
func extractConstGlobals(root *FuncBytecode) map[string]float64 {
	consts := make(map[string]float64)
	mutated := make(map[string]bool)

	for i, inst := range root.Insts {
		switch inst.Op {
		case op_put_var:
			mutated[inst.Atom] = true
			delete(consts, inst.Atom)
		case op_put_var_init:
			if mutated[inst.Atom] || i == 0 {
				continue
			}

			if v, ok := numericConstOf(root, root.Insts[i-1]); ok {
				consts[inst.Atom] = v
			}
		case op_put_loc, op_put_loc8, op_put_loc0, op_put_loc1, op_put_loc2, op_put_loc3,
			op_put_loc_check_init:
			extractModuleConstLoc(root, i, inst, consts, mutated)
		case op_put_var_ref, op_put_var_ref0, op_put_var_ref1, op_put_var_ref2, op_put_var_ref3,
			op_put_var_ref_check_init:
			extractModuleConstVarRef(root, i, inst, consts, mutated)
		}
	}

	return consts
}

func extractModuleConstLoc(
	root *FuncBytecode, i int, inst Inst, consts map[string]float64, mutated map[string]bool,
) {
	locIdx := locIndex(inst)
	vdIdx := root.ArgCount + locIdx

	if vdIdx < 0 || vdIdx >= len(root.VarDefs) {
		return
	}

	vd := root.VarDefs[vdIdx]
	recordConstInit(root, i, vd.Name, vd.IsConst, consts, mutated)
}

func extractModuleConstVarRef(
	root *FuncBytecode, i int, inst Inst, consts map[string]float64, mutated map[string]bool,
) {
	idx := varRefIndex(inst)
	if idx < 0 || idx >= len(root.ClosureVars) {
		return
	}

	cv := root.ClosureVars[idx]
	recordConstInit(root, i, cv.Name, cv.IsConst, consts, mutated)
}

func recordConstInit(
	root *FuncBytecode,
	i int,
	name string,
	isConst bool,
	consts map[string]float64,
	mutated map[string]bool,
) {
	if !isConst || name == "" {
		return
	}

	if _, seen := consts[name]; seen {
		mutated[name] = true
		delete(consts, name)

		return
	}

	if mutated[name] || i == 0 {
		return
	}

	if v, ok := numericConstOf(root, root.Insts[i-1]); ok {
		consts[name] = v
	}
}

func numericConstOf(fn *FuncBytecode, inst Inst) (float64, bool) {
	switch inst.Op {
	case op_push_minus1:
		return -1, true
	case op_push_0, op_push_1, op_push_2, op_push_3, op_push_4, op_push_5, op_push_6, op_push_7:
		return float64(inst.Op - op_push_0), true
	case op_push_i8, op_push_i16, op_push_i32:
		return float64(inst.Imm), true
	case op_push_const, op_push_const8:
		idx := int(inst.Imm)
		if idx < 0 || idx >= len(fn.CPool) {
			return 0, false
		}

		switch v := fn.CPool[idx].(type) {
		case int32:
			return float64(v), true
		case float64:
			return v, true
		default:
			return 0, false
		}
	default:
		return 0, false
	}
}

// inferParamKinds scans a function's bytecode for arguments used directly with
// get_length, get_array_el, or put_array_el and classifies them as ParamFloat64Slice.
func inferParamKinds(fn *FuncBytecode) []ParamKind {
	kinds := make([]ParamKind, fn.ArgCount)
	insts := fn.Insts

	for i, inst := range insts {
		if !isGetArgOp(inst.Op) {
			continue
		}

		idx := argIndex(inst)
		if idx < 0 || idx >= fn.ArgCount {
			continue
		}

		if i+1 < len(insts) && insts[i+1].Op == op_get_length {
			kinds[idx] = ParamFloat64Slice

			continue
		}

		if i+2 < len(insts) && insts[i+2].Op == op_get_array_el {
			kinds[idx] = ParamFloat64Slice

			continue
		}

		if i+3 < len(insts) && insts[i+3].Op == op_put_array_el {
			kinds[idx] = ParamFloat64Slice
		}
	}

	return kinds
}

func isGetArgOp(op opcode) bool {
	switch op {
	case op_get_arg, op_get_arg0, op_get_arg1, op_get_arg2, op_get_arg3:
		return true
	default:
		return false
	}
}

func analyzeFunction(
	fn *FuncBytecode,
	known map[string]*FuncBytecode,
	paramMap map[string][]ParamKind,
	constGlobs map[string]float64,
) (*funcPlan, error) {
	for _, cv := range fn.ClosureVars {
		_, isFn := known[cv.Name]
		_, isConst := constGlobs[cv.Name]

		if !isFn && !isConst {
			return nil, errors.New("closures/captured outer variables not supported")
		}
	}

	if fn.VarRefCount > 0 {
		return nil, errors.New("captured local variables not supported")
	}

	blocks, err := buildBasicBlocks(fn)
	if err != nil {
		return nil, err
	}

	paramKinds := paramMap[fn.Name]
	usesMem := slices.Contains(paramKinds, ParamFloat64Slice)

	plan := &funcPlan{
		fn:          fn,
		blocks:      blocks,
		paramKinds:  paramKinds,
		varTA:       make(map[int]taKind),
		constGlobs:  constGlobs,
		mathImports: make(map[string]bool),
		usesMemory:  usesMem,
	}

	if err := simulateCFG(plan, known, paramMap); err != nil {
		return nil, err
	}

	loops, reducible := detectNestedLoops(blocks)
	plan.loops = loops
	plan.reducible = reducible

	return plan, nil
}

func buildBasicBlocks(fn *FuncBytecode) ([]*basicBlock, error) {
	pcToInst := make(map[int]int, len(fn.Insts))
	for i, inst := range fn.Insts {
		pcToInst[inst.PC] = i
	}

	leaderSet := map[int]bool{0: true}

	for i, inst := range fn.Insts {
		switch inst.Op {
		case op_goto, op_goto8, op_goto16, op_if_false, op_if_false8, op_if_true, op_if_true8:
			leaderSet[int(inst.Imm)] = true

			if i+1 < len(fn.Insts) {
				leaderSet[fn.Insts[i+1].PC] = true
			}
		case op_return, op_return_undef, op_tail_call, op_tail_call_method:
			if i+1 < len(fn.Insts) {
				leaderSet[fn.Insts[i+1].PC] = true
			}
		}
	}

	leaders := make([]int, 0, len(leaderSet))
	for pc := range leaderSet {
		if _, ok := pcToInst[pc]; !ok {
			return nil, fmt.Errorf("invalid jump target pc=%d", pc)
		}

		leaders = append(leaders, pc)
	}

	slices.Sort(leaders)

	pcToBlock := make(map[int]int, len(leaders))
	blocks := make([]*basicBlock, len(leaders))

	for bi, pc := range leaders {
		pcToBlock[pc] = bi
		startIdx := pcToInst[pc]
		endIdx := len(fn.Insts)

		if bi+1 < len(leaders) {
			endIdx = pcToInst[leaders[bi+1]]
		}

		blocks[bi] = &basicBlock{
			id:         bi,
			startPC:    pc,
			insts:      fn.Insts[startIdx:endIdx],
			jumpTarget: -1,
			fallTarget: -1,
		}
	}

	wireBlockEdges(blocks, pcToBlock)

	return blocks, nil
}

func wireBlockEdges(blocks []*basicBlock, pcToBlock map[int]int) {
	for bi, bb := range blocks {
		if len(bb.insts) == 0 {
			continue
		}

		last := bb.insts[len(bb.insts)-1]
		switch last.Op {
		case op_goto, op_goto8, op_goto16:
			t := pcToBlock[int(last.Imm)]
			bb.jumpTarget = t
			bb.branchOp = last.Op
			bb.succs = []int{t}
		case op_if_false, op_if_false8, op_if_true, op_if_true8:
			t := pcToBlock[int(last.Imm)]
			bb.jumpTarget = t
			bb.branchOp = last.Op
			bb.succs = append(bb.succs, t)

			if bi+1 < len(blocks) {
				bb.fallTarget = bi + 1
				if bi+1 != t {
					bb.succs = append(bb.succs, bi+1)
				}
			}
		case op_return, op_return_undef, op_tail_call, op_tail_call_method:
		default:
			if bi+1 < len(blocks) {
				bb.fallTarget = bi + 1
				bb.succs = []int{bi + 1}
			}
		}
	}
}

func simulateCFG(
	plan *funcPlan,
	known map[string]*FuncBytecode,
	paramMap map[string][]ParamKind,
) error {
	blocks := plan.blocks
	visited := make([]bool, len(blocks))
	blocks[0].entryStack = nil
	visited[0] = true
	queue := []int{0}

	for len(queue) > 0 {
		bi := queue[0]
		queue = queue[1:]
		bb := blocks[bi]

		stk := append([]symVal(nil), bb.entryStack...)

		for _, inst := range bb.insts {
			var err error

			stk, err = simInst(plan, inst, stk, known, paramMap)
			if err != nil {
				return fmt.Errorf("pc=%d (%s): %w", inst.PC, opTable[inst.Op].name, err)
			}
		}

		for _, s := range bb.succs {
			if !visited[s] {
				visited[s] = true
				blocks[s].entryStack = append([]symVal(nil), stk...)
				queue = append(queue, s)
			} else if !symStacksCompat(blocks[s].entryStack, stk) {
				return fmt.Errorf("incompatible stack state at block %d (pc=%d)", s, blocks[s].startPC)
			}
		}
	}

	return nil
}

func symStacksCompat(a, b []symVal) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i].kind != b[i].kind || a[i].ta != b[i].ta || a[i].name != b[i].name {
			return false
		}
	}

	return true
}

func simInst(
	plan *funcPlan,
	inst Inst,
	stk []symVal,
	known map[string]*FuncBytecode,
	paramMap map[string][]ParamKind,
) ([]symVal, error) {
	num := symVal{kind: vkNum}

	switch inst.Op {
	case op_nop, op_set_loc_uninitialized, op_inc_loc, op_dec_loc, op_goto, op_goto8, op_goto16:
		return stk, nil

	case op_push_minus1, op_push_0, op_push_1, op_push_2, op_push_3,
		op_push_4, op_push_5, op_push_6, op_push_7,
		op_push_i8, op_push_i16, op_push_i32,
		op_push_false, op_push_true, op_undefined:
		return append(stk, num), nil

	case op_push_const, op_push_const8:
		return simPushConst(plan.fn, inst, stk)

	case op_drop, op_dup, op_dup1, op_dup2, op_swap, op_nip:
		return simStackOp(inst.Op, stk)

	case op_get_arg, op_get_arg0, op_get_arg1, op_get_arg2, op_get_arg3,
		op_put_arg, op_put_arg0, op_put_arg1, op_put_arg2, op_put_arg3,
		op_set_arg, op_set_arg0, op_set_arg1, op_set_arg2, op_set_arg3,
		op_get_loc, op_get_loc8, op_get_loc0, op_get_loc1, op_get_loc2, op_get_loc3, op_get_loc_check,
		op_get_loc0_loc1,
		op_put_loc, op_put_loc8, op_put_loc0, op_put_loc1, op_put_loc2, op_put_loc3,
		op_put_loc_check, op_put_loc_check_init,
		op_set_loc, op_set_loc8, op_set_loc0, op_set_loc1, op_set_loc2, op_set_loc3,
		op_add_loc:
		return simVarOp(plan, inst, stk)

	case op_neg, op_plus, op_dec, op_inc, op_not, op_lnot, op_post_inc, op_post_dec,
		op_mul, op_div, op_mod, op_add, op_sub, op_pow,
		op_shl, op_sar, op_shr, op_and, op_xor, op_or,
		op_lt, op_lte, op_gt, op_gte, op_eq, op_neq, op_strict_eq, op_strict_neq:
		return simArithOp(plan, inst.Op, stk)

	case op_get_var, op_get_var_undef, op_get_field, op_get_field2,
		op_get_var_ref, op_get_var_ref0, op_get_var_ref1, op_get_var_ref2, op_get_var_ref3, op_get_var_ref_check,
		op_get_length, op_get_array_el, op_put_array_el,
		op_call_constructor, op_call_method, op_tail_call_method,
		op_call, op_call0, op_call1, op_call2, op_call3, op_tail_call:
		return simObjectAndCallOp(plan, inst, stk, known, paramMap)

	case op_if_false, op_if_false8, op_if_true, op_if_true8:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("branch condition must be numeric")
		}

		return stk[:len(stk)-1], nil

	case op_return:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("return value must be numeric")
		}

		return nil, nil

	case op_return_undef:
		return nil, nil

	default:
		return nil, fmt.Errorf("unsupported opcode %s", opTable[inst.Op].name)
	}
}

func simPushConst(fn *FuncBytecode, inst Inst, stk []symVal) ([]symVal, error) {
	idx := int(inst.Imm)
	if idx < 0 || idx >= len(fn.CPool) {
		return nil, fmt.Errorf("cpool index %d out of range", idx)
	}

	switch fn.CPool[idx].(type) {
	case int32, float64, bool:
		return append(stk, symVal{kind: vkNum}), nil
	default:
		return nil, fmt.Errorf("unsupported constant type %T", fn.CPool[idx])
	}
}

func simStackOp(op opcode, stk []symVal) ([]symVal, error) {
	n := len(stk)

	switch op {
	case op_drop:
		if n < 1 {
			return nil, errors.New("stack underflow")
		}

		return stk[:n-1], nil
	case op_dup:
		if n < 1 {
			return nil, errors.New("stack underflow")
		}

		return append(stk, stk[n-1]), nil
	case op_dup1:
		if n < 2 {
			return nil, errors.New("stack underflow")
		}

		return append(stk[:n-2], stk[n-2], stk[n-2], stk[n-1]), nil
	case op_dup2:
		if n < 2 {
			return nil, errors.New("stack underflow")
		}

		return append(stk, stk[n-2], stk[n-1]), nil
	case op_swap:
		if n < 2 {
			return nil, errors.New("stack underflow")
		}

		stk[n-2], stk[n-1] = stk[n-1], stk[n-2]

		return stk, nil
	case op_nip:
		if n < 2 {
			return nil, errors.New("stack underflow")
		}

		stk[n-2] = stk[n-1]

		return stk[:n-1], nil
	default:
		return nil, fmt.Errorf("unexpected stack op %s", opTable[op].name)
	}
}

func simVarOp(plan *funcPlan, inst Inst, stk []symVal) ([]symVal, error) {
	num := symVal{kind: vkNum}

	switch inst.Op {
	case op_get_arg, op_get_arg0, op_get_arg1, op_get_arg2, op_get_arg3:
		idx := argIndex(inst)
		if idx < len(plan.paramKinds) && plan.paramKinds[idx] == ParamFloat64Slice {
			return append(stk, symVal{kind: vkTA, ta: taFloat64, taSlot: idx, taIsArg: true}), nil
		}

		return append(stk, num), nil

	case op_put_arg, op_put_arg0, op_put_arg1, op_put_arg2, op_put_arg3:
		idx := argIndex(inst)
		if idx < len(plan.paramKinds) && plan.paramKinds[idx] == ParamFloat64Slice {
			return nil, errors.New("cannot reassign slice parameter")
		}

		if len(stk) < 1 || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("put_arg expects numeric value")
		}

		return stk[:len(stk)-1], nil

	case op_set_arg, op_set_arg0, op_set_arg1, op_set_arg2, op_set_arg3:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("set_arg expects numeric value")
		}

		return stk, nil

	case op_get_loc, op_get_loc8, op_get_loc0, op_get_loc1, op_get_loc2, op_get_loc3, op_get_loc_check:
		idx := locIndex(inst)
		if ta, ok := plan.varTA[idx]; ok {
			return append(stk, symVal{kind: vkTA, ta: ta, taSlot: idx}), nil
		}

		return append(stk, num), nil

	case op_get_loc0_loc1:
		for _, idx := range []int{0, 1} {
			if ta, ok := plan.varTA[idx]; ok {
				stk = append(stk, symVal{kind: vkTA, ta: ta, taSlot: idx})
			} else {
				stk = append(stk, num)
			}
		}

		return stk, nil

	case op_put_loc, op_put_loc8, op_put_loc0, op_put_loc1, op_put_loc2, op_put_loc3,
		op_put_loc_check, op_put_loc_check_init:
		return simPutLoc(plan, inst, stk)

	case op_set_loc, op_set_loc8, op_set_loc0, op_set_loc1, op_set_loc2, op_set_loc3:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("set_loc expects numeric value")
		}

		return stk, nil

	case op_add_loc:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("add_loc expects numeric value")
		}

		return stk[:len(stk)-1], nil

	default:
		return nil, fmt.Errorf("unexpected var op %s", opTable[inst.Op].name)
	}
}

func simPutLoc(plan *funcPlan, inst Inst, stk []symVal) ([]symVal, error) {
	if len(stk) < 1 {
		return nil, errors.New("stack underflow")
	}

	top := stk[len(stk)-1]
	idx := locIndex(inst)

	switch top.kind {
	case vkNum:
		if _, isTA := plan.varTA[idx]; isTA {
			return nil, fmt.Errorf("local %d mixes number and TypedArray", idx)
		}
	case vkTA:
		if prev, exists := plan.varTA[idx]; exists && prev != top.ta {
			return nil, fmt.Errorf("local %d mixes TypedArray types", idx)
		}

		plan.varTA[idx] = top.ta
	default:
		return nil, fmt.Errorf("cannot store %v into local %d", top.kind, idx)
	}

	return stk[:len(stk)-1], nil
}

func simArithOp(plan *funcPlan, op opcode, stk []symVal) ([]symVal, error) {
	num := symVal{kind: vkNum}

	switch op {
	case op_neg, op_plus, op_dec, op_inc, op_not, op_lnot:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("unary op expects numeric value")
		}

		return stk, nil

	case op_post_inc, op_post_dec:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("post inc/dec expects numeric value")
		}

		return append(stk, num), nil

	case op_pow:
		if len(stk) < 2 || stk[len(stk)-1].kind != vkNum || stk[len(stk)-2].kind != vkNum {
			return nil, errors.New("pow expects two numeric values")
		}

		plan.mathImports["pow"] = true

		return append(stk[:len(stk)-2], num), nil

	default:
		if len(stk) < 2 || stk[len(stk)-1].kind != vkNum || stk[len(stk)-2].kind != vkNum {
			return nil, errors.New("binary op expects two numeric values")
		}

		return append(stk[:len(stk)-2], num), nil
	}
}

func simObjectAndCallOp(
	plan *funcPlan,
	inst Inst,
	stk []symVal,
	known map[string]*FuncBytecode,
	paramMap map[string][]ParamKind,
) ([]symVal, error) {
	switch inst.Op {
	case op_get_var, op_get_var_undef:
		return simGetVar(plan, inst.Atom, stk, known)

	case op_get_var_ref, op_get_var_ref0, op_get_var_ref1, op_get_var_ref2, op_get_var_ref3, op_get_var_ref_check:
		idx := varRefIndex(inst)
		if idx < 0 || idx >= len(plan.fn.ClosureVars) {
			return nil, fmt.Errorf("closure var index %d out of range", idx)
		}

		return simGetVar(plan, plan.fn.ClosureVars[idx].Name, stk, known)

	case op_get_field, op_get_field2, op_get_length, op_get_array_el, op_put_array_el, op_call_constructor:
		return simFieldAndArrayOp(plan, inst, stk)

	case op_call_method, op_tail_call_method:
		return simMathCall(plan, inst, stk)

	case op_call, op_call0, op_call1, op_call2, op_call3, op_tail_call:
		return simDirectCall(inst, stk, known, paramMap)

	default:
		return nil, fmt.Errorf("unexpected object/call op %s", opTable[inst.Op].name)
	}
}

func simFieldAndArrayOp(plan *funcPlan, inst Inst, stk []symVal) ([]symVal, error) {
	num := symVal{kind: vkNum}

	switch inst.Op {
	case op_get_field:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkMathObj {
			return nil, fmt.Errorf("unsupported get_field %q", inst.Atom)
		}

		if _, ok := mathConstants[inst.Atom]; !ok {
			return nil, fmt.Errorf("unsupported Math.%s constant", inst.Atom)
		}

		stk[len(stk)-1] = num

		return stk, nil

	case op_get_field2:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkMathObj {
			return nil, fmt.Errorf("unsupported get_field2 %q", inst.Atom)
		}

		if _, ok := mathFuncs[inst.Atom]; !ok {
			return nil, fmt.Errorf("unsupported Math.%s", inst.Atom)
		}

		return append(stk, symVal{kind: vkMathMethod, name: inst.Atom}), nil

	case op_get_length:
		if len(stk) < 1 || stk[len(stk)-1].kind != vkTA {
			return nil, errors.New("get_length only supported on TypedArray/slice")
		}

		stk[len(stk)-1] = num

		return stk, nil

	case op_get_array_el:
		if len(stk) < 2 || stk[len(stk)-2].kind != vkTA || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("get_array_el only supported on TypedArray/slice with numeric index")
		}

		return append(stk[:len(stk)-2], num), nil

	case op_put_array_el:
		if len(stk) < 3 || stk[len(stk)-3].kind != vkTA ||
			stk[len(stk)-2].kind != vkNum || stk[len(stk)-1].kind != vkNum {
			return nil, errors.New("put_array_el only supported on TypedArray/slice with numeric index and value")
		}

		if stk[len(stk)-3].taIsArg {
			plan.writesArg = true
		}

		return stk[:len(stk)-3], nil

	case op_call_constructor:
		argc := int(inst.Imm)
		if argc != 1 || len(stk) < 3 || stk[len(stk)-3].kind != vkTACtor || stk[len(stk)-1].kind != vkNum {
			return nil, fmt.Errorf("unsupported call_constructor argc=%d", argc)
		}

		ctor := stk[len(stk)-3]
		plan.usesMemory = true
		plan.allocsMem = true

		return append(stk[:len(stk)-3], symVal{kind: vkTA, ta: ctor.ta, taSlot: -1}), nil

	default:
		return nil, fmt.Errorf("unexpected field/array op %s", opTable[inst.Op].name)
	}
}

func simGetVar(
	plan *funcPlan, atom string, stk []symVal, known map[string]*FuncBytecode,
) ([]symVal, error) {
	switch atom {
	case "Math":
		return append(stk, symVal{kind: vkMathObj}), nil
	case "Uint8Array":
		return append(stk, symVal{kind: vkTACtor, ta: taUint8}), nil
	case "Int32Array":
		return append(stk, symVal{kind: vkTACtor, ta: taInt32}), nil
	case "Float64Array":
		return append(stk, symVal{kind: vkTACtor, ta: taFloat64}), nil
	case "Infinity", "NaN":
		return append(stk, symVal{kind: vkNum}), nil
	}

	if _, ok := plan.constGlobs[atom]; ok {
		return append(stk, symVal{kind: vkNum}), nil
	}

	if _, ok := known[atom]; ok {
		return append(stk, symVal{kind: vkFuncRef, name: atom}), nil
	}

	return nil, fmt.Errorf("unsupported global variable %q", atom)
}

func simMathCall(plan *funcPlan, inst Inst, stk []symVal) ([]symVal, error) {
	argc := int(inst.Imm)
	if len(stk) < argc+2 {
		return nil, errors.New("stack underflow in call_method")
	}

	obj := stk[len(stk)-argc-2]
	meth := stk[len(stk)-argc-1]

	if obj.kind != vkMathObj || meth.kind != vkMathMethod {
		return nil, errors.New("unsupported method call")
	}

	spec := mathFuncs[meth.name]
	if argc != spec.arity {
		return nil, fmt.Errorf("Math.%s expects %d args, got %d", meth.name, spec.arity, argc)
	}

	for i := range argc {
		if stk[len(stk)-1-i].kind != vkNum {
			return nil, fmt.Errorf("Math.%s expects numeric args", meth.name)
		}
	}

	if !spec.native {
		plan.mathImports[meth.name] = true
	}

	stk = stk[:len(stk)-argc-2]
	if inst.Op == op_tail_call_method {
		return nil, nil
	}

	return append(stk, symVal{kind: vkNum}), nil
}

func simDirectCall(
	inst Inst,
	stk []symVal,
	known map[string]*FuncBytecode,
	paramMap map[string][]ParamKind,
) ([]symVal, error) {
	argc := callArgCount(inst)
	if len(stk) < argc+1 {
		return nil, errors.New("stack underflow in call")
	}

	callee := stk[len(stk)-argc-1]
	if callee.kind != vkFuncRef {
		return nil, errors.New("dynamic/indirect call not supported")
	}

	target, ok := known[callee.name]
	if !ok {
		return nil, fmt.Errorf("unknown callee %q", callee.name)
	}

	if argc != target.ArgCount {
		return nil, fmt.Errorf("call to %q with %d args (declared %d)", callee.name, argc, target.ArgCount)
	}

	targetParams := paramMap[callee.name]
	argBase := len(stk) - argc

	for i := range argc {
		got := stk[argBase+i]
		want := targetParams[i]

		if want == ParamFloat64Slice {
			if got.kind != vkTA || got.ta != taFloat64 {
				return nil, fmt.Errorf("argument %d to %q must be Float64Array/slice", i, callee.name)
			}
		} else if got.kind != vkNum {
			return nil, fmt.Errorf("argument %d to %q must be numeric", i, callee.name)
		}
	}

	stk = stk[:len(stk)-argc-1]
	if inst.Op == op_tail_call {
		return nil, nil
	}

	return append(stk, symVal{kind: vkNum}), nil
}

func locIndex(inst Inst) int {
	switch inst.Op {
	case op_get_loc0, op_put_loc0, op_set_loc0:
		return 0
	case op_get_loc1, op_put_loc1, op_set_loc1:
		return 1
	case op_get_loc2, op_put_loc2, op_set_loc2:
		return 2
	case op_get_loc3, op_put_loc3, op_set_loc3:
		return 3
	default:
		return int(inst.Imm)
	}
}

func argIndex(inst Inst) int {
	switch inst.Op {
	case op_get_arg0, op_put_arg0, op_set_arg0:
		return 0
	case op_get_arg1, op_put_arg1, op_set_arg1:
		return 1
	case op_get_arg2, op_put_arg2, op_set_arg2:
		return 2
	case op_get_arg3, op_put_arg3, op_set_arg3:
		return 3
	default:
		return int(inst.Imm)
	}
}

func varRefIndex(inst Inst) int {
	switch inst.Op {
	case op_get_var_ref0, op_put_var_ref0, op_set_var_ref0:
		return 0
	case op_get_var_ref1, op_put_var_ref1, op_set_var_ref1:
		return 1
	case op_get_var_ref2, op_put_var_ref2, op_set_var_ref2:
		return 2
	case op_get_var_ref3, op_put_var_ref3, op_set_var_ref3:
		return 3
	default:
		return int(inst.Imm)
	}
}

func callArgCount(inst Inst) int {
	switch inst.Op {
	case op_call0:
		return 0
	case op_call1:
		return 1
	case op_call2:
		return 2
	case op_call3:
		return 3
	default:
		return int(inst.Imm)
	}
}

func detectNestedLoops(blocks []*basicBlock) (map[int]int, bool) {
	loops := make(map[int]int)

	for _, bb := range blocks {
		for _, s := range bb.succs {
			if s <= bb.id {
				if cur, ok := loops[s]; !ok || bb.id > cur {
					loops[s] = bb.id
				}
			}
		}
	}

	for h1, e1 := range loops {
		if !isValidLoopRegion(blocks, loops, h1, e1) {
			return nil, false
		}
	}

	return loops, true
}

func isValidLoopRegion(blocks []*basicBlock, loops map[int]int, h1, e1 int) bool {
	for h2, e2 := range loops {
		if h1 != h2 && h1 < h2 && h2 <= e1 && e1 < e2 {
			return false
		}
	}

	for _, bb := range blocks {
		if bb.id >= h1 && bb.id <= e1 {
			continue
		}

		for _, s := range bb.succs {
			if s > h1 && s <= e1 {
				return false
			}
		}
	}

	return true
}
