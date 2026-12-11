package unit

import (
	"maps"
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// define_var / check_define_var flag bits (quickjs.c).
const (
	propWritable       = 1 << 1 // JS_PROP_WRITABLE
	defineGlobalLexVar = 1 << 7 // DEFINE_GLOBAL_LEX_VAR
)

// bindState is the monotone lattice of one top-level binding:
// Unseen → Unique → Dynamic. A binding never moves backwards.
type bindState uint8

const (
	bindUnseen  bindState = iota // no definition seen in this file
	bindUnique                   // exactly one definition, of a static value
	bindDynamic                  // anything else: redefined, reassigned or unknown
)

// staticVal is the value of one definition event: a closure of a root
// constant-pool function, a numeric constant, or unknown.
type staticVal struct {
	fn    *qjsbc.Func // non-nil for a closure
	cpIdx int         // root constant-pool index of fn
	num   float64
	isNum bool
}

func (v staticVal) known() bool { return v.fn != nil || v.isNum }

// binding is the lattice element of one global name or module variable.
type binding struct {
	state bindState
	val   staticVal

	// Script globals only.
	viaInit    bool  // the unique definition is a put_var_init (not a define_func)
	defineVars int   // number of define_var instructions for the name
	varFlags   int32 // flags of the last define_var
}

// define records one definition event. The first event with a static value
// makes the binding Unique; every other event makes it Dynamic for good.
func (b *binding) define(v staticVal, viaInit bool) {
	if b.state == bindUnseen && v.known() {
		b.state, b.val, b.viaInit = bindUnique, v, viaInit

		return
	}

	b.demote()
}

func (b *binding) demote() { b.state, b.val = bindDynamic, staticVal{} }

// refKind classifies what a global or module-variable read resolves to.
type refKind uint8

const (
	refDynamic   refKind = iota // not statically known
	refFunc                     // a candidate function (cand)
	refConst                    // a numeric constant (num)
	refUndefined                // the global undefined
	refMath                     // the Math object
	refNumber                   // the Number constructor
	refTACtor                   // a TypedArray constructor (elem)
	refCapture                  // a variable of the root function body (not a binding)
)

type ref struct {
	kind refKind
	cand *candidate
	num  float64
	elem ir.Elem
	name string // global name, for Deps

	// closure reports a reference through Options.StaticClosures: closure
	// variable closureVar holds cand.
	closure    bool
	closureVar int
}

// capture is one trailing number parameter read from a closure variable.
type capture struct {
	path []int  // var_refs chain (FuncMeta.CapturePaths)
	key  uint64 // variable identity (Options.CaptureKeys), 0 if unknown
}

// maxCapturePath bounds the var_refs chains of captures.
const maxCapturePath = 4

// candidate is one top-level function bound to a name.
type candidate struct {
	id    int // position in resolver.cands (source order)
	fn    *qjsbc.Func
	cpIdx int

	atom    qjsbc.AtomID // script: the global name
	modVar  int          // module: root closure-variable index, else -1
	name    string       // public name, "" when internal
	debug   string
	binding BindingKind
	skip    *Skip

	// captures are the closure variables read as extra trailing number
	// parameters (Options.CaptureReads): first the ones the function reads,
	// by ascending index, then the ones only its static closure callees
	// read.
	captures []capture

	// Inference state (infer.go).
	group []int   // union-find parent per parameter
	pk    []pkind // kind per representative parameter
	ret   retKind

	// Final build output.
	irf   *ir.Func
	facts *facts
	index int // ir.Module index, -1 while not assigned
	sum   *summary
}

// resolver computes the binding lattice of a file.
type resolver struct {
	f          *qjsbc.File
	root       *qjsbc.Func
	dynamicAll bool // the file uses eval or with: nothing is static

	// captureReads turns non-static closure-variable reads into trailing
	// number parameters instead of skipping the function.
	captureReads bool

	staticClosures map[*qjsbc.Func]map[int]*qjsbc.Func
	captureKeys    map[*qjsbc.Func][]uint64

	globals map[qjsbc.AtomID]*binding // global names touched by this file
	modVars []binding                 // one per root closure variable
	parent  map[*qjsbc.Func]*qjsbc.Func

	cands  []*candidate
	byFunc map[*qjsbc.Func]*candidate

	builtins map[qjsbc.AtomID]ref
}

func newResolver(f *qjsbc.File) *resolver {
	r := &resolver{
		f:        f,
		root:     f.Root,
		globals:  make(map[qjsbc.AtomID]*binding),
		modVars:  make([]binding, len(f.Root.ClosureVars)),
		parent:   make(map[*qjsbc.Func]*qjsbc.Func),
		byFunc:   make(map[*qjsbc.Func]*candidate),
		builtins: make(map[qjsbc.AtomID]ref),
	}

	r.addBuiltin("undefined", ref{kind: refUndefined})
	r.addBuiltin("NaN", ref{kind: refConst, num: math.NaN()})
	r.addBuiltin("Infinity", ref{kind: refConst, num: math.Inf(1)})
	r.addBuiltin("Math", ref{kind: refMath})
	r.addBuiltin("Number", ref{kind: refNumber})

	for e := ir.ElemInt8; e <= ir.ElemFloat64; e++ {
		r.addBuiltin(e.CtorName(), ref{kind: refTACtor, elem: e})
	}

	return r
}

func (r *resolver) addBuiltin(name string, rf ref) {
	if id, ok := r.f.LookupAtom(name); ok {
		rf.name = name
		r.builtins[id] = rf
	}
}

func (r *resolver) global(atom qjsbc.AtomID) *binding {
	b := r.globals[atom]
	if b == nil {
		b = &binding{}
		r.globals[atom] = b
	}

	return b
}

// resolve runs the whole analysis: the file-wide write scan, the abstract
// interpretation of the root body, and candidate classification.
func (r *resolver) resolve() {
	r.linkParents(r.root)

	events := r.scanRoot()

	for _, fn := range r.f.Funcs() {
		r.scanWrites(fn)
	}

	r.validateScriptBindings()
	r.collectCandidates(events)
	r.closeCaptures()
}

// staticClosure returns the function closure variable idx of fn always
// holds (Options.StaticClosures), or nil.
func (r *resolver) staticClosure(fn *qjsbc.Func, idx int) *qjsbc.Func {
	if !r.captureReads {
		return nil
	}

	return r.staticClosures[fn][idx]
}

func (r *resolver) captureKey(fn *qjsbc.Func, idx int) uint64 {
	if keys := r.captureKeys[fn]; idx >= 0 && idx < len(keys) {
		return keys[idx]
	}

	return 0
}

// captureIndex returns the position of the capture of c whose path is
// path, or else (key != 0) whose variable is key, or -1.
func (c *candidate) captureIndex(path []int, key uint64) int {
	for k, cp := range c.captures {
		if slices.Equal(cp.path, path) || (key != 0 && cp.key == key) {
			return k
		}
	}

	return -1
}

// closeCaptures adds to every candidate the captures of the static closures
// it calls, which it passes as extra arguments: from its own closure
// variable of the same variable when it has one, else through the callee's
// function object. It iterates to a fixed point over call chains.
func (r *resolver) closeCaptures() {
	if !r.captureReads || len(r.staticClosures) == 0 {
		return
	}

	for changed := true; changed; {
		changed = false

		for _, c := range r.cands {
			if c.skip != nil {
				continue
			}

			for _, idx := range slices.Sorted(maps.Keys(r.staticClosures[c.fn])) {
				callee := r.byFunc[r.staticClosures[c.fn][idx]]
				if callee == nil || callee.skip != nil || callee == c {
					continue
				}

				for _, cp := range callee.captures {
					if r.addCalleeCapture(c, idx, cp) {
						changed = true
					}
				}
			}
		}
	}
}

// addCalleeCapture makes sure c can supply capture cp of the static closure
// held by its closure variable idx, and reports whether c changed.
func (r *resolver) addCalleeCapture(c *candidate, idx int, cp capture) bool {
	hop := append([]int{idx}, cp.path...)

	if c.captureIndex(hop, cp.key) >= 0 {
		return false
	}

	if cp.key != 0 {
		for j := range c.fn.ClosureVars {
			if r.captureKey(c.fn, j) == cp.key && r.staticClosure(c.fn, j) == nil {
				if c.captureIndex([]int{j}, cp.key) >= 0 {
					return false
				}

				c.captures = append(c.captures, capture{path: []int{j}, key: cp.key})

				return true
			}
		}
	}

	if len(hop) > maxCapturePath {
		c.skip = &Skip{
			Name: c.debug, Code: SkipClosureCapture, PC: -1,
			Detail: "captured variables are reached through too many closures",
		}

		return true
	}

	c.captures = append(c.captures, capture{path: hop, key: cp.key})

	return true
}

func (r *resolver) linkParents(fn *qjsbc.Func) {
	for i := range fn.CPool {
		if child := fn.CPool[i].Func; fn.CPool[i].Kind == qjsbc.ConstFunc && child != nil {
			if _, seen := r.parent[child]; !seen && child != r.root {
				r.parent[child] = fn
				r.linkParents(child)
			}
		}
	}
}

// bindEvent is one binding of a closure to a name in the root body.
type bindEvent struct {
	val    staticVal
	atom   qjsbc.AtomID // script global name
	modVar int          // module variable, -1 for a script global
}

// rootSim is the abstract operand stack of the root body. It models only
// the values pushed since the last instruction with an unmodelled effect;
// everything below is unknown, so popping an empty model yields unknown.
type rootSim struct {
	stack []staticVal
}

func (s *rootSim) push(v staticVal) { s.stack = append(s.stack, v) }

func (s *rootSim) pop() staticVal {
	if len(s.stack) == 0 {
		return staticVal{}
	}

	v := s.stack[len(s.stack)-1]
	s.stack = s.stack[:len(s.stack)-1]

	return v
}

func (s *rootSim) top() staticVal {
	if len(s.stack) == 0 {
		return staticVal{}
	}

	return s.stack[len(s.stack)-1]
}

func (s *rootSim) reset() { s.stack = s.stack[:0] }

// scanRoot abstractly interprets the root body block by block. Every block
// starts with an unknown stack, so a value that reaches a definition
// through a branch or a merge is never static.
func (r *resolver) scanRoot() []bindEvent {
	var (
		sim    rootSim
		events []bindEvent
	)

	leaders := blockLeaders(r.root.Insts)

	for i := range r.root.Insts {
		in := &r.root.Insts[i]
		if leaders[i] {
			sim.reset()
		}

		if ev, ok := r.rootStep(&sim, in); ok && ev.val.fn != nil {
			events = append(events, ev)
		}
	}

	return events
}

// rootStep applies one root instruction to the abstract stack and the
// lattice. It returns the binding event when the instruction defines a name.
func (r *resolver) rootStep(sim *rootSim, in *qjsbc.Inst) (bindEvent, bool) {
	switch in.Op {
	case qjsbc.OpPushI32:
		sim.push(staticVal{num: float64(in.A), isNum: true})
	case qjsbc.OpPushConst:
		sim.push(constVal(r.root, int(in.A)))
	case qjsbc.OpFclosure:
		sim.push(staticVal{fn: r.root.CPool[in.A].Func, cpIdx: int(in.A)})
	case qjsbc.OpGetVar:
		sim.push(r.rootGlobalConst(in.Atom))
	case qjsbc.OpNeg:
		v := sim.pop()
		if v.isNum {
			v.num = -v.num
		} else {
			v = staticVal{}
		}

		sim.push(v)
	case qjsbc.OpPlus:
		if v := sim.pop(); v.isNum {
			sim.push(v)
		} else {
			sim.push(staticVal{})
		}
	case qjsbc.OpSetName, qjsbc.OpCheckDefineVar, qjsbc.OpNop:
		// No effect on the operand stack.
	case qjsbc.OpDefineVar:
		b := r.global(in.Atom)
		b.defineVars++
		b.varFlags = in.B
	case qjsbc.OpDefineFunc:
		v := sim.pop()
		r.global(in.Atom).define(v, false)

		return bindEvent{val: v, atom: in.Atom, modVar: -1}, true
	case qjsbc.OpPutVarInit:
		v := sim.pop()
		r.global(in.Atom).define(v, true)

		return bindEvent{val: v, atom: in.Atom, modVar: -1}, true
	case qjsbc.OpPutVar:
		v := sim.pop()

		r.global(in.Atom).demote()

		return bindEvent{val: v, atom: in.Atom, modVar: -1}, true
	case qjsbc.OpPutVarRef, qjsbc.OpPutVarRefCheck, qjsbc.OpPutVarRefCheckInit:
		return r.rootModWrite(sim.pop(), int(in.A))
	case qjsbc.OpSetVarRef:
		return r.rootModWrite(sim.top(), int(in.A))
	default:
		sim.reset()
	}

	return bindEvent{}, false
}

// rootGlobalConst folds reads of the immutable globals NaN and Infinity.
func (r *resolver) rootGlobalConst(atom qjsbc.AtomID) staticVal {
	if b, ok := r.builtins[atom]; ok && b.kind == refConst {
		return staticVal{num: b.num, isNum: true}
	}

	return staticVal{}
}

func (r *resolver) rootModWrite(v staticVal, idx int) (bindEvent, bool) {
	if idx < 0 || idx >= len(r.modVars) {
		return bindEvent{}, false
	}

	r.modVars[idx].define(v, true)

	return bindEvent{val: v, modVar: idx}, true
}

func constVal(fn *qjsbc.Func, idx int) staticVal {
	if idx < 0 || idx >= len(fn.CPool) {
		return staticVal{}
	}

	switch c := fn.CPool[idx]; c.Kind {
	case qjsbc.ConstInt32:
		return staticVal{num: float64(c.Int), isNum: true}
	case qjsbc.ConstFloat64:
		return staticVal{num: c.Num, isNum: true}
	default:
		return staticVal{}
	}
}

// atomUse classifies how an atom-carrying opcode uses its atom.
type atomUse uint8

const (
	atomWrite    atomUse = iota // may define or assign the global of that name (the default)
	atomRead                    // reads the global
	atomProperty                // a property key or a name, not a global reference
	atomRootDef                 // a definition handled by scanRoot when in the root body
	atomWith                    // a with-scope access: the whole file is dynamic
)

// atomUses is deny-by-default: an opcode that is not listed counts as a
// write of the global named by its atom.
var atomUses = map[qjsbc.Op]atomUse{
	qjsbc.OpGetVar:              atomRead,
	qjsbc.OpGetVarUndef:         atomRead,
	qjsbc.OpPushAtomValue:       atomProperty,
	qjsbc.OpPrivateSymbol:       atomProperty,
	qjsbc.OpThrowError:          atomProperty,
	qjsbc.OpGetField:            atomProperty,
	qjsbc.OpGetField2:           atomProperty,
	qjsbc.OpPutField:            atomProperty,
	qjsbc.OpDefineField:         atomProperty,
	qjsbc.OpSetName:             atomProperty,
	qjsbc.OpDefineMethod:        atomProperty,
	qjsbc.OpDefineClass:         atomProperty,
	qjsbc.OpDefineClassComputed: atomProperty,
	qjsbc.OpMakeLocRef:          atomProperty,
	qjsbc.OpMakeArgRef:          atomProperty,
	qjsbc.OpMakeVarRefRef:       atomProperty,
	qjsbc.OpDefineVar:           atomRootDef,
	qjsbc.OpCheckDefineVar:      atomRootDef,
	qjsbc.OpDefineFunc:          atomRootDef,
	qjsbc.OpPutVarInit:          atomRootDef,
	qjsbc.OpWithGetVar:          atomWith,
	qjsbc.OpWithPutVar:          atomWith,
	qjsbc.OpWithDeleteVar:       atomWith,
	qjsbc.OpWithMakeRef:         atomWith,
	qjsbc.OpWithGetRef:          atomWith,
	qjsbc.OpWithGetRefUndef:     atomWith,
}

// scanWrites demotes every binding that fn may assign: globals by atom,
// module variables through the closure-variable chain. It also detects
// eval and with, which make every binding of the file dynamic.
func (r *resolver) scanWrites(fn *qjsbc.Func) {
	for i := range fn.Insts {
		in := &fn.Insts[i]

		switch in.Op {
		case qjsbc.OpEval, qjsbc.OpApplyEval:
			r.dynamicAll = true
		case qjsbc.OpPutVarRef, qjsbc.OpSetVarRef, qjsbc.OpPutVarRefCheck, qjsbc.OpPutVarRefCheckInit:
			r.demoteModVar(fn, int(in.A))
		case qjsbc.OpMakeVarRefRef:
			r.demoteModVar(fn, int(in.B))
		}

		if in.Atom == qjsbc.AtomNull {
			continue
		}

		switch atomUses[in.Op] {
		case atomRead, atomProperty:
		case atomWith:
			r.dynamicAll = true
		case atomRootDef:
			if fn != r.root {
				r.global(in.Atom).demote()
			}
		default:
			r.global(in.Atom).demote()
		}
	}
}

// demoteModVar marks the module variable that closure variable idx of fn
// refers to as dynamic. Writes in the root body are definition events and
// are handled by scanRoot instead.
func (r *resolver) demoteModVar(fn *qjsbc.Func, idx int) {
	if fn == r.root {
		return
	}

	if i := r.rootVar(fn, idx); i >= 0 {
		r.modVars[i].demote()
	}
}

// rootVar follows closure variable idx of fn up the chain of enclosing
// functions. It returns the root closure-variable index it ends at, or -1
// when the variable is a local or argument of some enclosing function.
func (r *resolver) rootVar(fn *qjsbc.Func, idx int) int {
	for depth := 0; fn != r.root; depth++ {
		if fn == nil || depth > len(r.parent) || idx < 0 || idx >= len(fn.ClosureVars) {
			return -1
		}

		cv := fn.ClosureVars[idx]
		if cv.Type != qjsbc.ClosureRef {
			return -1
		}

		fn, idx = r.parent[fn], cv.VarIdx
	}

	if idx < 0 || idx >= len(r.modVars) {
		return -1
	}

	return idx
}

// validateScriptBindings applies the declaration-kind rules to the unique
// script globals: a function declaration must not also be declared as a
// variable, and an initialized binding must be a true global const.
func (r *resolver) validateScriptBindings() {
	for _, b := range r.globals {
		if b.state != bindUnique {
			continue
		}

		if b.viaInit {
			lexConst := b.varFlags&defineGlobalLexVar != 0 && b.varFlags&propWritable == 0
			if b.defineVars != 1 || !lexConst {
				b.demote()
			}
		} else if b.defineVars != 0 {
			b.demote()
		}
	}

	// A module constant must be declared const; a module function binding
	// may be a (never reassigned) function declaration.
	for i := range r.modVars {
		b := &r.modVars[i]
		if b.state != bindUnique {
			continue
		}

		cv := r.root.ClosureVars[i]

		switch {
		case cv.Type != qjsbc.ClosureModuleDecl:
			b.demote()
		case b.val.isNum && (!cv.IsConst || !cv.IsLexical):
			b.demote()
		case b.val.fn != nil && cv.IsLexical && !cv.IsConst:
			b.demote()
		}
	}
}

// collectCandidates turns the closure-binding events into candidates, in
// source order (the order of the root constant pool), one per binding.
func (r *resolver) collectCandidates(events []bindEvent) {
	// A function bound more than once is not a static binding of any name.
	bound := make(map[*qjsbc.Func]int)
	for _, ev := range events {
		bound[ev.val.fn]++
	}

	seenAtom := make(map[qjsbc.AtomID]bool)
	seenVar := make(map[int]bool)

	for _, ev := range events {
		if ev.modVar >= 0 {
			if seenVar[ev.modVar] {
				continue
			}

			seenVar[ev.modVar] = true
		} else {
			if seenAtom[ev.atom] {
				continue
			}

			seenAtom[ev.atom] = true
		}

		c := &candidate{fn: ev.val.fn, cpIdx: ev.val.cpIdx, atom: ev.atom, modVar: ev.modVar, index: -1}
		r.classify(c, bound[c.fn] > 1)
		r.cands = append(r.cands, c)
	}

	sortCandidates(r.cands)

	for i, c := range r.cands {
		c.id = i
		r.byFunc[c.fn] = c
	}
}

func sortCandidates(cands []*candidate) {
	// Insertion sort by constant-pool index: the events are already nearly
	// sorted (hoisted declarations first, then statements, both in source
	// order), and a stable order keeps duplicate names deterministic.
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0 && cands[j].cpIdx < cands[j-1].cpIdx; j-- {
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}
}

// classify names the candidate and records why it cannot be compiled, if
// it cannot, with the most specific reason first.
func (r *resolver) classify(c *candidate, multiBound bool) {
	b, exposable := r.nameCandidate(c)
	fn := c.fn

	skip := func(code SkipCode, detail string) {
		c.skip = &Skip{Name: c.debug, Code: code, PC: -1, Detail: detail}
	}

	switch {
	case fn.Kind != qjsbc.FuncNormal:
		skip(SkipNotNormalFunc, "async or generator function")
	case fn.IsDerivedCtor:
		skip(SkipNotNormalFunc, "derived class constructor")
	case fn.NeedHomeObject:
		skip(SkipNotNormalFunc, "method with a home object")
	case !fn.HasSimpleParams:
		skip(SkipNonSimpleParams, "destructuring, rest or default parameters")
	case len(fn.VarDefs) != fn.ArgCount+fn.VarCount:
		skip(SkipUnsupportedOpcode, "no variable definitions")
	case !r.captureReads && r.capturesRootLocal(fn):
		skip(SkipClosureCapture, "captures a variable of the enclosing scope")
	case r.dynamicAll:
		skip(SkipDynamicBinding, "the file uses eval or with")
	case multiBound || b.state != bindUnique || b.val.fn != fn:
		skip(SkipDynamicBinding, "the binding is reassignable, redefined or conditionally initialized")
	case !exposable:
		skip(SkipDynamicBinding, "the binding name is not a well-formed string")
	}

	if c.skip == nil && r.captureReads {
		for _, idx := range r.captureIndexes(fn) {
			c.captures = append(c.captures, capture{path: []int{idx}, key: r.captureKey(fn, idx)})
		}
	}
}

// captureIndexes returns, in ascending order, the closure variables of fn
// read by get_var_ref / get_var_ref_check that do not resolve to a static
// module binding: under captureReads they become trailing parameters. A
// write to any of them makes the build skip the function (assign handler).
func (r *resolver) captureIndexes(fn *qjsbc.Func) []int {
	var out []int

	seen := make(map[int]bool)

	for i := range fn.Insts {
		in := &fn.Insts[i]
		if in.Op != qjsbc.OpGetVarRef && in.Op != qjsbc.OpGetVarRefCheck {
			continue
		}

		idx := int(in.A)
		if seen[idx] || !r.isCaptureRead(fn, idx) {
			continue
		}

		seen[idx] = true
		out = append(out, idx)
	}

	slices.Sort(out)

	return out
}

// isCaptureRead reports whether a read of closure variable idx of fn is
// lowered to a capture parameter: the variable exists and does not resolve
// to a statically known module binding.
func (r *resolver) isCaptureRead(fn *qjsbc.Func, idx int) bool {
	if !r.captureReads || idx < 0 || idx >= len(fn.ClosureVars) || r.staticClosure(fn, idx) != nil {
		return false
	}

	switch r.lookupVarRef(fn, idx).kind {
	case refCapture, refDynamic:
		return true
	default:
		return false
	}
}

// nameCandidate fills the candidate's names and binding kind and returns
// its lattice element. exposable is false when a script global's name
// cannot be represented as a Go string.
func (r *resolver) nameCandidate(c *candidate) (b *binding, exposable bool) {
	if c.modVar >= 0 {
		c.binding = BindInternal
		c.debug = r.f.AtomString(r.root.ClosureVars[c.modVar].Name)

		if name, ok := r.exportName(c.modVar); ok {
			c.binding, c.name, c.debug = BindModuleExport, name, name
		}

		return &r.modVars[c.modVar], true
	}

	b = r.global(c.atom)
	c.debug = r.f.AtomString(c.atom)
	c.binding = BindGlobalFunc

	if b.viaInit {
		c.binding = BindGlobalLexical
	}

	name, ok := r.f.AtomName(c.atom)
	c.name = name

	return b, ok
}

// exportName returns the first local export name of module variable idx.
func (r *resolver) exportName(idx int) (string, bool) {
	if r.f.Module == nil {
		return "", false
	}

	for _, e := range r.f.Module.Exports {
		if e.Type != qjsbc.ExportLocal || e.VarIdx != idx {
			continue
		}

		if name, ok := r.f.AtomName(e.Name); ok {
			return name, true
		}
	}

	return "", false
}

// capturesRootLocal reports whether fn, a closure created by the root body,
// captures a local variable of that body (for example a block-scoped
// binding) rather than only module-level bindings.
func (r *resolver) capturesRootLocal(fn *qjsbc.Func) bool {
	for _, cv := range fn.ClosureVars {
		if cv.Type != qjsbc.ClosureRef {
			return true
		}
	}

	return false
}

// lookupGlobal resolves a read of the global named atom.
func (r *resolver) lookupGlobal(atom qjsbc.AtomID) ref {
	if r.dynamicAll {
		return ref{}
	}

	b := r.globals[atom]
	if b == nil || (b.state == bindUnseen && b.defineVars == 0) {
		// Not defined or assigned anywhere in this file: a builtin.
		return r.builtins[atom]
	}

	if b.state != bindUnique {
		return ref{}
	}

	name, ok := r.f.AtomName(atom)
	if !ok {
		return ref{}
	}

	return r.staticRef(b, name)
}

// lookupVarRef resolves a read of closure variable idx of candidate fn.
func (r *resolver) lookupVarRef(fn *qjsbc.Func, idx int) ref {
	if idx < 0 || idx >= len(fn.ClosureVars) {
		return ref{}
	}

	if g := r.staticClosure(fn, idx); g != nil {
		if c := r.byFunc[g]; c != nil && !r.dynamicAll {
			return ref{kind: refFunc, cand: c, closure: true, closureVar: idx}
		}

		return ref{}
	}

	if fn.ClosureVars[idx].Type != qjsbc.ClosureRef {
		return ref{kind: refCapture}
	}

	i := r.rootVar(fn, idx)
	if r.dynamicAll || i < 0 || r.modVars[i].state != bindUnique {
		return ref{}
	}

	return r.staticRef(&r.modVars[i], "")
}

func (r *resolver) staticRef(b *binding, name string) ref {
	if b.val.isNum {
		return ref{kind: refConst, num: b.val.num, name: name}
	}

	if c := r.byFunc[b.val.fn]; c != nil {
		return ref{kind: refFunc, cand: c, name: name}
	}

	return ref{}
}

// blockLeaders marks the instructions that start a basic block: the first
// one, every branch target, and every instruction after a branch or return.
func blockLeaders(insts []qjsbc.Inst) []bool {
	leaders := make([]bool, len(insts)+1)
	if len(insts) > 0 {
		leaders[0] = true
	}

	for i := range insts {
		in := &insts[i]
		if in.Target >= 0 && in.Target < len(insts) {
			leaders[in.Target] = true
			leaders[i+1] = true
		}

		if endsBlock(in.Op) {
			leaders[i+1] = true
		}
	}

	return leaders
}

// endsBlock reports whether control never falls through op.
func endsBlock(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpGoto, qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpReturnAsync,
		qjsbc.OpTailCall, qjsbc.OpTailCallMethod, qjsbc.OpThrow, qjsbc.OpThrowError, qjsbc.OpRet:
		return true
	default:
		return false
	}
}
