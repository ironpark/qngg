package aot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"weak"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/unit"
)

// BindConfig configures Module.Bind and Load.
type BindConfig struct {
	// Instance configures the Instance the Binding creates and owns.
	Instance InstanceConfig

	// TrustedBindings is the caller's promise that, while the Binding is
	// open, JavaScript never replaces a bound global function, Math, Number,
	// a Math or Number method the compiled code uses, a TypedArray
	// constructor, or the length accessor of TypedArrays. The checks every
	// call otherwise makes for those are then skipped. The checks of the
	// arguments themselves are never skipped.
	TrustedBindings bool

	// SharedMemory links eligible Tier 2 compiled functions directly into
	// qjs.wasm's shared WebAssembly linear memory and __indirect_function_table
	// via in-place JSAOTFunc guard wrappers, bypassing Go host-function calls
	// and staging-buffer Float64Array copies.
	//
	// With TrustedBindings set, every eligible function (including Math,
	// inter-function calls, and zero-copy Float64Array kernels that do not
	// allocate local arena arrays or bail after storing into an array) uses
	// direct shared-memory dispatch. Without TrustedBindings, only eligible
	// functions with no mutable global, builtin, or TypedArray dependencies
	// use direct shared-memory dispatch; all remaining functions stay on the
	// standard isolated Instance + JavaScript wrapper path.
	SharedMemory bool
}

// BindStats counts the calls of the bound functions of a Binding.
type BindStats struct {
	// NativeCalls is the number of calls completed by compiled code.
	NativeCalls uint64
	// GuardDeclines is the number of calls handed to the original function
	// before any compiled code ran: an argument of another type, a missing
	// argument, a call as a constructor or a replaced dependency.
	GuardDeclines uint64
	// DeoptBailouts is the number of calls whose compiled code stopped with
	// a trap and that were then run again, from the start, by the original
	// function. Compiled code writes nothing to JavaScript memory before it
	// has succeeded, so the second run sees the state the first one saw.
	DeoptBailouts uint64
}

// Binding is a Module installed in a qngg.Runtime: every compiled global
// function of the script is replaced by a guard wrapper that runs the
// compiled code when the arguments have the compiled types and the original
// function otherwise. Callers cannot tell the difference except by speed.
//
// A Binding belongs to its runtime and follows the same discipline: it must
// only be used from the goroutine using the runtime. Close restores the
// original functions. A Binding whose runtime was closed, interrupted or
// reset with Runtime.Restore is released by Close without touching the
// runtime; one that is dropped without Close is released by the garbage
// collector once the runtime no longer references its wrappers.
type Binding struct {
	rt *qngg.Runtime
	// global is rt.Global() at the time of Bind. Runtime.Restore replaces
	// that value, which is how a Binding knows that the JavaScript heap its
	// values point into is gone.
	global *qngg.Value
	inst   *Instance
	shared *sharedBindState
	names  []string
	funcs  []boundFunc

	bail    *qngg.Value // the private symbol a native function returns to decline
	closeFn *qngg.Value // JavaScript: turn the wrappers off and restore the originals
	statsFn *qngg.Value // JavaScript: the number of calls the wrappers declined

	closed bool

	nativeCalls uint64
	goDeclines  uint64 // declined by a native function
	jsDeclines  uint64 // declined by a wrapper; refreshed from statsFn
	deopts      uint64

	stage    jsStage
	fillFn   func(int, []byte) error
	commitFn func(int, []byte) error
}

// boundFunc is one bound function.
type boundFunc struct {
	b     *Binding
	fn    *Func
	nargs int // number of arguments the wrapper passes: one per parameter that is not ignored
}

// jsStage is the staging state of the running call of a bound function. A
// native function cannot be re-entered while it runs (compiled code never
// calls JavaScript), so one per Binding is enough.
type jsStage struct {
	nums   []float64
	ranges []addrRange
	refs   []arrayRef
	sizes  []uint64
	vals   []*qngg.Value // the Float64Array of each array parameter
	mut    []bool        // whether that parameter is Mutated
	co     coalescer
}

func (st *jsStage) reset() {
	clear(st.vals)
	st.nums, st.ranges, st.refs, st.vals, st.mut = st.nums[:0], st.ranges[:0], st.refs[:0], st.vals[:0], st.mut[:0]
}

// bindings maps a runtime to its current Binding. Both sides are weak: the
// entry keeps neither alive. A Binding stays reachable through the native
// functions registered in its runtime for as long as JavaScript can reach
// its wrappers. An entry is removed when its runtime is collected.
var bindings sync.Map // weak.Pointer[qngg.Runtime] → weak.Pointer[Binding]

// activeBinding returns the open Binding of rt, if any. A Binding left
// behind by Runtime.Restore is released on the way.
func activeBinding(rt *qngg.Runtime) *Binding {
	v, ok := bindings.Load(weak.Make(rt))
	if !ok {
		return nil
	}

	wp, _ := v.(weak.Pointer[Binding])

	b := wp.Value()
	if b == nil || b.closed {
		return nil
	}

	if b.stale() {
		_ = b.Close()

		return nil
	}

	return b
}

func register(rt *qngg.Runtime, b *Binding) {
	key := weak.Make(rt)

	if _, loaded := bindings.Swap(key, weak.Make(b)); !loaded {
		runtime.AddCleanup(rt, func(k weak.Pointer[qngg.Runtime]) { bindings.Delete(k) }, key)
	}
}

// Bind installs the compiled global functions of the module in rt, which
// must have evaluated the script the module was compiled from. At most one
// BindConfig may be given.
//
// Bind is atomic: it either installs a wrapper for every compiled function
// declaration of the script or changes nothing and returns a *BindError
// naming the function, constant or builtin that is not what the compiled
// code assumes. A runtime holds one Binding at a time: Bind fails with
// ErrAlreadyBound until the previous one is closed. A Module compiled from
// an ES module fails with ErrESModuleBind, a closed Module with ErrClosed.
//
// Functions bound to a `const` are not installed (BoundFunctions lists
// the installed ones): a lexical binding cannot be replaced. They still run
// compiled when a bound function calls them.
//
// The builtins the compiled code relies on (Math and its methods, Number,
// the TypedArray constructors) are taken to be genuine at the time of Bind.
// Use Load to have them captured before the script itself runs.
func (m *Module) Bind(rt *qngg.Runtime, cfg ...BindConfig) (*Binding, error) {
	c, err := oneBindConfig(cfg)
	if err != nil {
		return nil, err
	}

	return m.bindHooked(rt, c, nil)
}

// bindHooked is Bind with a hook that runs before the wrapper of the k-th
// function is installed. Tests use it to make an installation fail half-way.
func (m *Module) bindHooked(rt *qngg.Runtime, cfg BindConfig, hook func(k int)) (*Binding, error) {
	if err := m.bindable(rt); err != nil {
		return nil, err
	}

	ctx := context.Background()

	kit, err := newKit(ctx, rt)
	if err != nil {
		return nil, err
	}
	defer kit.Free()

	return m.bind(ctx, rt, cfg, kit, hook)
}

// Load compiles src, evaluates it in rt and binds the compiled functions,
// in the order that makes the result trustworthy: the builtins the compiled
// code relies on are captured before the script runs, so a script that
// replaces Math.sqrt at top level cannot make compiled code disagree with
// it.
//
// The script is evaluated exactly once. If Load fails after that point the
// script has still run, but no Binding is installed and the Module is
// closed: a script whose compiled functions use a builtin it replaced
// itself fails with a *BindError and keeps running on QuickJS.
// cfg.AsModule fails with ErrESModuleBind before anything runs.
func Load(
	ctx context.Context,
	rt *qngg.Runtime,
	name, src string,
	cfg Config,
	bindCfg ...BindConfig,
) (*Module, *Binding, error) {
	c, err := oneBindConfig(bindCfg)
	if err != nil {
		return nil, nil, err
	}

	if rt == nil {
		return nil, nil, errors.New("aot: nil runtime")
	}

	if cfg.AsModule {
		return nil, nil, ErrESModuleBind
	}

	if activeBinding(rt) != nil {
		return nil, nil, ErrAlreadyBound
	}

	kit, err := newKit(ctx, rt)
	if err != nil {
		return nil, nil, err
	}
	defer kit.Free()

	mod, err := Compile(rt, name, src, cfg)
	if err != nil {
		return nil, nil, err
	}

	v, err := rt.Eval(ctx, src, qngg.WithFilename(name))
	if err != nil {
		_ = mod.Close()

		return nil, nil, fmt.Errorf("aot: evaluate %s: %w", name, err)
	}

	v.Free()

	b, err := mod.bind(ctx, rt, c, kit, nil)
	if err != nil {
		_ = mod.Close()

		return nil, nil, err
	}

	return mod, b, nil
}

func oneBindConfig(cfg []BindConfig) (BindConfig, error) {
	switch len(cfg) {
	case 0:
		return BindConfig{}, nil
	case 1:
		return cfg[0], nil
	default:
		return BindConfig{}, errors.New("aot: more than one BindConfig")
	}
}

// bindable checks what can be checked without touching the runtime.
func (m *Module) bindable(rt *qngg.Runtime) error {
	if rt == nil {
		return errors.New("aot: nil runtime")
	}

	if m.esModule {
		return ErrESModuleBind
	}

	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()

	if closed {
		return ErrClosed
	}

	if activeBinding(rt) != nil {
		return ErrAlreadyBound
	}

	return nil
}

// bind installs the module against the builtins captured in kit.
func (m *Module) bind(
	ctx context.Context, rt *qngg.Runtime, cfg BindConfig, kit *qngg.Value, hook func(k int),
) (*Binding, error) {
	if err := m.bindable(rt); err != nil {
		return nil, err
	}

	plan, err := m.bindPlan()
	if err != nil {
		return nil, err
	}

	if cfg.SharedMemory && len(plan.funcs) > 0 {
		return m.bindShared(ctx, rt, plan, cfg, kit, hook)
	}

	return m.bindIsolated(ctx, rt, plan, cfg, kit, hook)
}

func (m *Module) bindIsolated(
	ctx context.Context, rt *qngg.Runtime, plan *bindPlan, cfg BindConfig, kit *qngg.Value, hook func(k int),
) (*Binding, error) {
	inst, err := m.Instantiate(cfg.Instance)
	if err != nil {
		return nil, err
	}

	b := &Binding{rt: rt, global: rt.Global(), inst: inst, names: plan.names()}
	b.fillFn, b.commitFn = b.fill, b.commit

	if err := b.install(ctx, plan, cfg, kit, hook); err != nil {
		_ = inst.Close()

		return nil, err
	}

	// A Binding nobody closes gives its Instance back when it is collected.
	runtime.AddCleanup(b, func(in *Instance) { _ = in.Close() }, inst)
	register(rt, b)

	return b, nil
}

// BoundFunctions returns the names of the installed functions, in source
// order.
func (b *Binding) BoundFunctions() []string { return slices.Clone(b.names) }

// Stats returns the call counters. After Close, or once the runtime is
// gone, it returns their last known values: the declines the wrappers
// counted between the last call of Stats and a Runtime.Close or
// Runtime.Restore without Binding.Close are lost with the runtime.
//
// A call cut short because the context of the call into JavaScript ended
// is counted nowhere: the runtime is being interrupted.
func (b *Binding) Stats() BindStats {
	if !b.closed && !b.stale() {
		b.refreshDeclines()
		b.shared.refresh()
	}

	return BindStats{
		NativeCalls:   b.nativeCalls + b.shared.nativeCount(),
		GuardDeclines: b.goDeclines + b.jsDeclines + b.shared.declineCount(),
		DeoptBailouts: b.deopts + b.shared.deoptCount(),
	}
}

// Close turns the wrappers off, restores every original function whose
// global still holds its wrapper (a global the script has reassigned in the
// meantime keeps its value) and closes the Instance. Wrappers captured
// elsewhere keep working: they call the original function. Close is
// idempotent.
func (b *Binding) Close() error {
	if b.closed {
		return nil
	}

	b.closed = true

	// After Runtime.Restore the values point into a heap that no longer
	// exists: they must not be used, not even freed.
	if !b.stale() {
		b.shared.refresh()

		if b.closeFn != nil {
			// This fails only when the runtime is closed or interrupted,
			// and then there is nothing left to restore.
			if v, err := b.closeFn.Call(context.Background(), nil); err == nil {
				if n := v.Float64(); n >= 0 {
					b.jsDeclines = uint64(n)
				}

				v.Free()
			}
		}

		b.bail.Free()
		b.closeFn.Free()
		b.statsFn.Free()
	}

	b.shared.close()

	b.bail, b.closeFn, b.statsFn = nil, nil, nil
	b.stage.reset()

	if b.inst != nil {
		return b.inst.Close()
	}

	return nil
}

// stale reports that the runtime was reset with Runtime.Restore since Bind.
func (b *Binding) stale() bool { return b.rt.Global() != b.global }

func (b *Binding) refreshDeclines() {
	if b.statsFn == nil {
		return
	}

	v, err := b.statsFn.Call(context.Background(), nil)
	if err != nil {
		return
	}

	if n := v.Float64(); n >= 0 {
		b.jsDeclines = uint64(n)
	}

	v.Free()
}

// ─────────────────────────────────────────────────────────────────────────
// The native side of a call
// ─────────────────────────────────────────────────────────────────────────

// decline hands the call back to the original function.
func (b *Binding) decline() (*qngg.Value, error) {
	b.goDeclines++

	return b.bail.Clone(), nil
}

// call is the Go function behind a wrapper. The wrapper passes one argument
// per parameter that is not ignored and has already checked their types;
// everything is checked again here, from the values themselves.
func (bf *boundFunc) call(call *qngg.FunctionCall) (*qngg.Value, error) {
	b := bf.b
	if b.closed {
		return nil, ErrClosed
	}

	args := call.Args()
	if len(args) != bf.nargs {
		return b.decline()
	}

	st := &b.stage
	defer st.reset()

	next := 0

	for _, p := range bf.fn.meta.info.Params {
		if p.Kind == ParamIgnored {
			continue
		}

		arg := args[next]
		next++

		if p.Kind == ParamNumber {
			if !arg.IsNumber() {
				return b.decline()
			}

			st.nums = append(st.nums, arg.Float64())

			continue
		}

		// The kind comes from the object's class: no prototype, proxy or
		// constructor property can fake it. A detached or out-of-bounds
		// view is not reported as a TypedArray at all.
		info, ok := arg.TypedArrayInfo()
		if !ok || info.Kind != qngg.TypedArrayFloat64 || info.ByteLen%8 != 0 || (p.Mutated && info.Immutable) {
			return b.decline()
		}

		st.ranges = append(st.ranges, addrRange{addr: uint64(info.Addr), size: uint64(info.ByteLen)})
		st.refs = append(st.refs, arrayRef{n: info.ByteLen / 8})
		st.vals = append(st.vals, arg)
		st.mut = append(st.mut, p.Mutated)
	}

	var fill, commit func(int, []byte) error

	if len(st.refs) > 0 {
		// Views that share bytes in QuickJS share them in the instance.
		st.sizes = st.co.coalesce(st.ranges, st.refs, st.sizes)

		for _, ref := range st.refs {
			// Two views of different buffers never overlap, and views of
			// one buffer are 8 bytes apart; anything else cannot be
			// expressed as float64 arrays over one span.
			if ref.span >= 0 && ref.off%8 != 0 {
				return b.decline()
			}
		}

		fill = b.fillFn

		if bf.fn.meta.mutates {
			commit = b.commitFn
		}
	} else {
		st.sizes = st.sizes[:0]
	}

	res, err := bf.fn.exec(call.Context(), st.nums, st.refs, st.sizes, fill, commit)
	if err != nil {
		return b.failed(err)
	}

	b.nativeCalls++

	switch res.kind {
	case KindNumber:
		return b.rt.NewFloat64(res.num), nil
	case KindBool:
		return b.rt.NewBool(res.b), nil
	default:
		return nil, nil
	}
}

// failed decides what becomes of a call whose compiled code did not finish.
// The errors are told apart by what they are, never by the state of the
// context afterwards: only those known to have written nothing to
// JavaScript memory may hand the call back to the original function.
func (b *Binding) failed(err error) (*qngg.Value, error) {
	if _, trap := errors.AsType[*TrapError](err); trap {
		// The original function runs the call again and produces the
		// exception or the undefined the compiled code could not.
		b.deopts++

		return b.bail.Clone(), nil
	}

	if errors.Is(err, qngg.ErrInterrupted) || errors.Is(err, errContextDone) {
		// The context of the call into JavaScript is done. What that
		// means is the runtime's decision, and it has made it by the time
		// the original function would run: a runtime that interrupts stops
		// right here, before or as the wrapper continues, and one created
		// with DisableInterruption carries on, as it does for JavaScript.
		// Nothing is counted.
		return b.bail.Clone(), nil
	}

	// A failure of the write-back or an internal error. The arrays may be
	// half written: running the call again would compute on them.
	return nil, err
}

// contained reports whether the bytes of array k are also the bytes of
// another array of the running call that is copied instead: one that covers
// it and is larger or, among equal ones, comes first. With mutatedOnly, only
// Mutated arrays count as that other array.
func (st *jsStage) contained(k int, mutatedOnly bool) bool {
	rk := st.refs[k]
	endK := rk.off + uint64(rk.n)*8

	for j, rj := range st.refs {
		if j == k || rj.span != rk.span || (mutatedOnly && !st.mut[j]) {
			continue
		}

		if rj.off <= rk.off && rj.off+uint64(rj.n)*8 >= endK && (rj.n > rk.n || j < k) {
			return true
		}
	}

	return false
}

// fill copies the bytes of a span out of QuickJS. A span is the union of
// the views that overlap, so no single view need cover it: every view is
// read into its place in the span, except those lying inside another one.
func (b *Binding) fill(span int, dst []byte) error {
	st := &b.stage

	for k, ref := range st.refs {
		if ref.span != span || st.contained(k, false) {
			continue
		}

		part := dst[ref.off : ref.off+uint64(ref.n)*8]

		n, err := st.vals[k].ReadTypedArrayBytes(part)
		if err != nil {
			// Not wrapped: the identity of the error must not make failed
			// mistake this for an interruption.
			return errors.New("aot: read Float64Array argument: " + err.Error())
		}

		if n != len(part) {
			return fmt.Errorf("aot: read Float64Array argument: got %d of %d bytes", n, len(part))
		}
	}

	return nil
}

// commit copies a span back through the Mutated views in it. Compiled code
// only stores through those, so together they cover every byte that
// changed; a read-only view, which may be of an immutable buffer, is never
// written.
func (b *Binding) commit(span int, src []byte) error {
	st := &b.stage

	for k, ref := range st.refs {
		if ref.span != span || !st.mut[k] || st.contained(k, true) {
			continue
		}

		if err := st.vals[k].WriteTypedArrayBytes(src[ref.off : ref.off+uint64(ref.n)*8]); err != nil {
			return errors.New("aot: write Float64Array argument: " + err.Error())
		}
	}

	return nil
}

// ─────────────────────────────────────────────────────────────────────────
// What to install
// ─────────────────────────────────────────────────────────────────────────

// bindPlan is what a Module needs from a runtime: the functions to replace
// and every binding their compiled code was specialized against.
type bindPlan struct {
	funcs   []*funcMeta // the BindGlobalFunc functions, in source order
	consts  []unit.ConstDep
	globals []string // Math, Number and TypedArray constructors
	// arrays says that some function takes a Float64Array: that needs the
	// builtin length of Float64Arrays, but not the global Float64Array.
	arrays      bool
	mathProps   []string
	numberProps []string
}

func (p *bindPlan) names() []string {
	out := make([]string, len(p.funcs))
	for i, f := range p.funcs {
		out[i] = f.info.Name
	}

	return out
}

const (
	globalMath   = "Math"
	globalNumber = "Number"
	f64ArrayName = "Float64Array"
)

func (m *Module) bindPlan() (*bindPlan, error) {
	p := &bindPlan{}
	bound := map[string]bool{}

	for _, idx := range m.public {
		if f := &m.funcs[idx]; f.binding == unit.BindGlobalFunc {
			p.funcs = append(p.funcs, f)
			bound[f.info.Name] = true
		}
	}

	consts := map[string]float64{}
	globals, mathProps, numberProps := map[string]bool{}, map[string]bool{}, map[string]bool{}

	for _, f := range p.funcs {
		for _, dep := range f.deps.Funcs {
			if !bound[dep] {
				return nil, &BindError{
					Name:   f.info.Name,
					Detail: "calls " + strconv.Quote(dep) + ", which is not a compiled global function",
				}
			}
		}

		for _, c := range f.deps.Consts {
			if !isIdentifier(c.Name) {
				return nil, &BindError{Name: c.Name, Detail: "constant name is not an identifier"}
			}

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

	p.globals, p.mathProps, p.numberProps = sortedNames(globals), sortedNames(mathProps), sortedNames(numberProps)

	return p, nil
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}

// isIdentifier reports whether s consists of identifier characters only.
// The names of constants come from the bytecode, which may be hostile, and
// are evaluated as source text: a string that passes cannot be anything but
// a single identifier or keyword.
func isIdentifier(s string) bool {
	if s == "" {
		return false
	}

	for i, r := range s {
		switch {
		case r == '$' || r == '_' || unicode.IsLetter(r):
		case i > 0 && (unicode.IsDigit(r) || unicode.In(r, unicode.Mn, unicode.Mc, unicode.Pc)):
		default:
			return false
		}
	}

	return true
}

// isPlainIdentifier reports whether s can be written after a dot.
func isPlainIdentifier(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		c := s[i]

		switch {
		case c == '$' || c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}

	return true
}

// jsString returns s as a JavaScript string literal.
func jsString(s string) string {
	out, err := json.Marshal(s)
	if err != nil { // cannot happen for a string
		return `""`
	}

	return string(out)
}

// member returns the JavaScript expression obj.name.
func member(obj, name string) string {
	if isPlainIdentifier(name) {
		return obj + "." + name
	}

	return obj + "[" + jsString(name) + "]"
}

// constText encodes the expected value of a constant for the pre-flight.
func constText(v float64) string {
	switch {
	case math.IsNaN(v):
		return "nan"
	case math.IsInf(v, 1):
		return "inf"
	case math.IsInf(v, -1):
		return "-inf"
	case v == 0 && math.Signbit(v):
		return "-0"
	default:
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
}

// ─────────────────────────────────────────────────────────────────────────
// The JavaScript side
// ─────────────────────────────────────────────────────────────────────────

// kitSource evaluates to the kit: the builtins the wrappers and the
// installer use, captured in one place at one time, and the pre-flight
// check. It declares nothing and changes nothing.
//
// The kit reads properties through descriptors only, so that capturing it
// runs no getter.
const kitSource = `(function () {
"use strict";
const G = globalThis;
const apply = Reflect.apply, construct = Reflect.construct, ownKeys = Reflect.ownKeys;
const gopd = Object.getOwnPropertyDescriptor, getProto = Object.getPrototypeOf;
const defProp = Object.defineProperty, is = Object.is, create = Object.create, hasOwn = Object.hasOwn;
const fp = Function.prototype;
const uncurry = (f) => apply(fp.bind, fp.call, [f]);
const lookupGetter = uncurry(Object.prototype.__lookupGetter__);
const parse = JSON.parse;
const geval = eval;
const data = (o, k) => {
	const d = gopd(o, k);
	return d !== undefined && hasOwn(d, "value") ? d.value : undefined;
};
const snap = (o) => {
	const s = create(null);
	if (o === undefined || o === null) return s;
	const ks = ownKeys(o);
	for (let i = 0; i < ks.length; i++) {
		const k = ks[i];
		if (typeof k !== "string") continue;
		const d = gopd(o, k);
		if (d !== undefined && hasOwn(d, "value")) s[k] = d.value;
	}
	return s;
};
const M = data(G, "Math"), NUM = data(G, "Number");
const mathSnap = snap(M), numSnap = snap(NUM);
const ctors = create(null);
const taNames = ["Uint8ClampedArray", "Int8Array", "Uint8Array", "Int16Array", "Uint16Array", "Int32Array",
	"Uint32Array", "BigInt64Array", "BigUint64Array", "Float16Array", "Float32Array", "Float64Array"];
for (let i = 0; i < taNames.length; i++) {
	const c = data(G, taNames[i]);
	if (typeof c !== "function") continue;
	const p = data(c, "prototype");
	if (p === undefined || p === null) continue;
	const e = create(null);
	e.c = c;
	e.p = p;
	ctors[taNames[i]] = e;
}
// %TypedArray%.prototype, its length getter and its @@toStringTag getter,
// which names the kind of a TypedArray from the object's class and answers
// undefined for everything else, proxies included. They stay undefined in a
// runtime without the builtins, and no function using arrays binds there.
let TAP, lenGetter, taTag;
const getter = (o, k) => {
	const d = gopd(o, k);
	return d !== undefined && hasOwn(d, "get") && typeof d.get === "function" ? d.get : undefined;
};
if (ctors.Float64Array !== undefined) {
	const p = getProto(ctors.Float64Array.p);
	const symbol = data(G, "Symbol");
	const tag = typeof symbol === "function" ? data(symbol, "toStringTag") : undefined;
	if (p !== null && typeof tag === "symbol") {
		const lg = getter(p, "length"), tg = getter(p, tag);
		if (lg !== undefined && tg !== undefined) {
			TAP = p;
			lenGetter = lg;
			taTag = uncurry(tg);
		}
	}
}

// mode says how a property a compiled function depends on must be checked
// on every call: 0 it can never change, 1 it stays a data property and a
// plain read cannot run a getter, 2 it can become anything.
//
// A global the code names (ident) must also be what the name means: a
// later script may declare a configurable global again with let or const,
// and identifiers find that declaration first. A property that is not
// configurable cannot be declared again. The property is known to be a data
// property by then, so reading the name runs no getter.
const sameBinding = (name, want) => {
	try { return geval(name) === want; } catch (e) { return false; }
};
const mode = (o, k, want, ident) => {
	const d = gopd(o, k);
	if (d === undefined || !hasOwn(d, "value") || !is(d.value, want)) return -1;
	if (ident !== undefined && d.configurable && !sameBinding(ident, want)) return -1;
	return d.configurable ? 2 : d.writable ? 1 : 0;
};
// The chain of prototypes of the global object must hold no accessor
// called name: reading a constant must not run one.
const plainGlobal = (name) => {
	for (let o = G; o !== null; o = getProto(o)) {
		const d = gopd(o, name);
		if (d !== undefined) return hasOwn(d, "value");
	}
	return true;
};
// builtinLength reports that the length of the TypedArrays of a kind is
// the builtin getter.
const builtinLength = (name) => {
	if (TAP === undefined || ctors[name] === undefined) return false;
	const p = ctors[name].p;
	return getProto(p) === TAP && hasOwn(TAP, "length") && lookupGetter(p, "length") === lenGetter;
};
const decode = (t) => t === "nan" ? NaN : t === "inf" ? Infinity : t === "-inf" ? -Infinity : t === "-0" ? -0 : +t;

// preflight answers "ok:<digits>|<digits>|<digits>|<digits>" (per function:
// whether its global is configurable; per global, Math property and Number
// property: its mode) or "err:<list>:<index>:<detail>".
const preflight = (text) => {
	const spec = parse(text);
	let out = "ok:";
	for (let i = 0; i < spec.fns.length; i++) {
		const f = spec.fns[i];
		const d = gopd(G, f.name);
		if (d === undefined) return "err:f:" + i + ":is not a property of the global object";
		if (!hasOwn(d, "value")) return "err:f:" + i + ":is an accessor property";
		if (typeof d.value !== "function") return "err:f:" + i + ":is not a function";
		if (!d.writable) return "err:f:" + i + ":is not writable";
		if (data(d.value, "length") !== f.len) return "err:f:" + i + ":is not the function that was compiled";
		if (d.configurable) {
			if (!f.ident) return "err:f:" + i + ":is a configurable property whose name is not an identifier";
			if (!sameBinding(f.name, d.value)) return "err:f:" + i + ":is hidden by a lexical declaration";
		}
		out += d.configurable ? "1" : "0";
	}
	out += "|";
	for (let i = 0; i < spec.consts.length; i++) {
		const c = spec.consts[i];
		if (!plainGlobal(c.name)) return "err:c:" + i + ":is shadowed by an accessor property";
		let v;
		try { v = geval(c.name); } catch (e) { return "err:c:" + i + ":cannot be read"; }
		if (!is(v, decode(c.want))) return "err:c:" + i + ":does not have the value the code was compiled with";
	}
	if (spec.arrays && !builtinLength("Float64Array")) return "err:a:0:does not have the builtin length";
	for (let i = 0; i < spec.globals.length; i++) {
		const name = spec.globals[i];
		const want = name === "Math" ? M : name === "Number" ? NUM : ctors[name] === undefined ? undefined : ctors[name].c;
		const m = want === undefined ? -1 : mode(G, name, want, name);
		if (m < 0) return "err:g:" + i + ":is not the builtin";
		if (name !== "Math" && name !== "Number" && !builtinLength(name)) {
			return "err:g:" + i + ":does not have the builtin length";
		}
		out += m;
	}
	out += "|";
	for (let i = 0; i < spec.math.length; i++) {
		const k = spec.math[i];
		const m = M === undefined || !hasOwn(mathSnap, k) ? -1 : mode(M, k, mathSnap[k]);
		if (m < 0) return "err:m:" + i + ":is not the builtin";
		out += m;
	}
	out += "|";
	for (let i = 0; i < spec.number.length; i++) {
		const k = spec.number[i];
		const m = NUM === undefined || !hasOwn(numSnap, k) ? -1 : mode(NUM, k, numSnap[k]);
		if (m < 0) return "err:n:" + i + ":is not the builtin";
		out += m;
	}
	return out;
};

const kit = create(null);
kit.G = G; kit.apply = apply; kit.construct = construct; kit.hasOwn = hasOwn; kit.lookupGetter = lookupGetter;
kit.gopd = gopd; kit.defProp = defProp; kit.getProto = getProto; kit.taTag = taTag; kit.lenGetter = lenGetter;
kit.TAP = TAP; kit.M = M; kit.NUM = NUM; kit.mathSnap = mathSnap; kit.numSnap = numSnap; kit.ctors = ctors;
kit.preflight = preflight;
return kit;
})()`

// newKit captures the builtins of rt.
func newKit(ctx context.Context, rt *qngg.Runtime) (*qngg.Value, error) {
	kit, err := rt.Eval(ctx, kitSource, qngg.WithFilename("aot:kit"))
	if err != nil {
		return nil, &BindError{Detail: "capture builtins: " + err.Error()}
	}

	return kit, nil
}

// depModes is the answer of the pre-flight: how each dependency must be
// checked on every call.
type depModes struct {
	fnConfigurable map[string]bool
	globals        map[string]byte
	math           map[string]byte
	number         map[string]byte
}

// Modes of a dependency; see the kit.
const (
	modeFixed = '0' // can never change
	modeData  = '1' // stays a data property: a plain read runs no getter
)

// preflight checks, without changing anything, that the runtime is what the
// compiled code assumes.
func (p *bindPlan) preflight(ctx context.Context, kit *qngg.Value) (*depModes, error) {
	type fnSpec struct {
		Name  string `json:"name"`
		Len   int    `json:"len"`
		Ident bool   `json:"ident"` // Name may be evaluated as source text
	}

	type constSpec struct {
		Name string `json:"name"`
		Want string `json:"want"`
	}

	spec := struct {
		Fns     []fnSpec    `json:"fns"`
		Consts  []constSpec `json:"consts"`
		Globals []string    `json:"globals"`
		Arrays  bool        `json:"arrays"`
		Math    []string    `json:"math"`
		Number  []string    `json:"number"`
	}{
		Fns: []fnSpec{}, Consts: []constSpec{},
		Globals: append([]string{}, p.globals...),
		Arrays:  p.arrays,
		Math:    append([]string{}, p.mathProps...),
		Number:  append([]string{}, p.numberProps...),
	}

	for _, f := range p.funcs {
		spec.Fns = append(spec.Fns, fnSpec{
			Name: f.info.Name, Len: f.info.DefinedArgCount, Ident: isIdentifier(f.info.Name),
		})
	}

	for _, c := range p.consts {
		spec.Consts = append(spec.Consts, constSpec{Name: c.Name, Want: constText(c.Value)})
	}

	text, err := json.Marshal(spec)
	if err != nil {
		return nil, &InternalError{Stage: bindStage, Cause: err}
	}

	fn, err := kit.Get("preflight")
	if err != nil {
		return nil, &BindError{Detail: "pre-flight: " + err.Error()}
	}
	defer fn.Free()

	res, err := fn.Call(ctx, nil, string(text))
	if err != nil {
		return nil, &BindError{Detail: "pre-flight: " + err.Error()}
	}
	defer res.Free()

	answer := res.String()

	if rest, ok := strings.CutPrefix(answer, "err:"); ok {
		parts := strings.SplitN(rest, ":", 3)
		if len(parts) != 3 {
			return nil, &InternalError{Stage: bindStage, Cause: fmt.Errorf("pre-flight answered %q", answer)}
		}

		idx, _ := strconv.Atoi(parts[1])

		var name string

		switch lists := map[string][]string{
			"f": p.names(), "g": p.globals, "a": {f64ArrayName},
			"m": prefixed("Math.", p.mathProps), "n": prefixed("Number.", p.numberProps),
		}; {
		case parts[0] == "c" && idx < len(p.consts):
			name = p.consts[idx].Name
		case idx < len(lists[parts[0]]):
			name = lists[parts[0]][idx]
		}

		return nil, &BindError{Name: name, Detail: parts[2]}
	}

	fields := strings.Split(strings.TrimPrefix(answer, "ok:"), "|")
	if !strings.HasPrefix(answer, "ok:") || len(fields) != 4 || len(fields[0]) != len(p.funcs) ||
		len(fields[1]) != len(p.globals) || len(fields[2]) != len(p.mathProps) || len(fields[3]) != len(p.numberProps) {
		return nil, &InternalError{Stage: bindStage, Cause: fmt.Errorf("pre-flight answered %q", answer)}
	}

	modes := &depModes{
		fnConfigurable: map[string]bool{},
		globals:        map[string]byte{}, math: map[string]byte{}, number: map[string]byte{},
	}

	for i, f := range p.funcs {
		modes.fnConfigurable[f.info.Name] = fields[0][i] != '0'
	}

	for i, name := range p.globals {
		modes.globals[name] = fields[1][i]
	}

	for i, name := range p.mathProps {
		modes.math[name] = fields[2][i]
	}

	for i, name := range p.numberProps {
		modes.number[name] = fields[3][i]
	}

	return modes, nil
}

func prefixed(prefix string, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = prefix + n
	}

	return out
}

// bindStage is the InternalError stage of a failure of Bind itself.
const bindStage = "bind"

// install runs the pre-flight, creates the wrappers and installs them.
func (b *Binding) install(
	ctx context.Context, plan *bindPlan, cfg BindConfig, kit *qngg.Value, installHook func(k int),
) error {
	if len(plan.funcs) == 0 {
		return nil
	}

	modes, err := plan.preflight(ctx, kit)
	if err != nil {
		return err
	}

	rt := b.rt

	installer, err := rt.Eval(ctx, plan.installerSource(modes, cfg.TrustedBindings), qngg.WithFilename("aot:bind"))
	if err != nil {
		return &InternalError{Stage: bindStage, Cause: err}
	}
	defer installer.Free()

	natives, err := b.natives(plan)
	if err != nil {
		return err
	}
	defer natives.Free()

	hook := rt.NewUndefined()
	if installHook != nil {
		hook = rt.NewFunction(func(call *qngg.FunctionCall) (*qngg.Value, error) {
			installHook(int(call.Arg(0).Int32()))

			return nil, nil
		})
	}
	defer hook.Free()

	res, err := installer.Call(ctx, nil, kit, natives, hook)
	if err != nil {
		return &BindError{Detail: "install: " + err.Error()}
	}
	defer res.Free()

	// [true, close, stats, BAIL] or [false, index, reason].
	var parts [4]*qngg.Value

	for i := range parts {
		if parts[i], err = res.Index(uint32(i)); err != nil {
			break
		}
	}

	if err == nil && parts[0].IsBool() && parts[0].Bool() {
		parts[0].Free()
		b.closeFn, b.statsFn, b.bail = parts[1], parts[2], parts[3]

		return nil
	}

	if err != nil {
		// The answer cannot be read; if it was a success, undo it.
		if parts[1] != nil && parts[1].IsFunction() {
			if v, cerr := parts[1].Call(ctx, nil); cerr == nil {
				v.Free()
			}
		}

		err = &InternalError{Stage: bindStage, Cause: err}
	} else {
		be := &BindError{Detail: parts[2].String()}
		if i := int(parts[1].Int32()); i >= 0 && i < len(plan.funcs) {
			be.Name = plan.funcs[i].info.Name
		}

		err = be
	}

	for _, v := range parts {
		v.Free()
	}

	return err
}

// natives creates the Go function behind each wrapper and returns them as
// a JavaScript array, in the order of plan.funcs.
func (b *Binding) natives(plan *bindPlan) (*qngg.Value, error) {
	rt := b.rt
	arr := rt.NewArray()

	b.funcs = make([]boundFunc, len(plan.funcs))

	for i, f := range plan.funcs {
		bf := &b.funcs[i]
		*bf = boundFunc{b: b, fn: &b.inst.funcs[f.index]}

		for _, p := range f.info.Params {
			if p.Kind != ParamIgnored {
				bf.nargs++
			}
		}

		fn := rt.NewFunction(bf.call)
		err := arr.SetIndex(uint32(i), fn)

		fn.Free()

		if err != nil {
			arr.Free()

			return nil, &BindError{Name: f.info.Name, Detail: err.Error()}
		}
	}

	return arr, nil
}

// installerHead opens the installer: the builtins of the kit, the state
// the wrappers share and the original functions, read from the descriptors
// of their globals.
const installerHead = `(function (kit, N, hook) {
"use strict";
const {G, apply, construct, hasOwn, lookupGetter, gopd, defProp, getProto} = kit;
const {taTag, lenGetter, TAP, M, NUM, mathSnap, numSnap, ctors} = kit;
const BAIL = Symbol("aot.bail");
const S = {__proto__: null, live: true, d: 0};
const pick = (name) => {
	const d = gopd(G, name);
	return d !== undefined && hasOwn(d, "value") && typeof d.value === "function" && d.writable ? d.value : undefined;
};
`

// installerWrapper is one wrapper: index, formal parameters, the statement
// computing ok (the guard) and the arguments passed to the native function.
// S.d counts the declined calls.
const installerWrapper = `const o%[1]d = O[%[1]d];
let n%[1]d = N[%[1]d];
const w%[1]d = function (%[2]s) {
	if (new.target !== undefined) {
		if (S.live) S.d++;
		return construct(o%[1]d, arguments, new.target);
	}
	if (S.live) {
		%[3]s
		if (ok) {
			const r = n%[1]d(%[4]s);
			if (r !== BAIL) return r;
		} else {
			S.d++;
		}
	}
	return apply(o%[1]d, this, arguments);
};
`

// installerInstall installs the wrappers W over the originals O, one at a
// time, and puts back every one it installed if one cannot be.
const installerInstall = `for (let i = 0; i < W.length; i++) {
	// A wrapper answers to the name of its function and shares its
	// prototype object, so that instanceof and new agree with the original.
	const nd = gopd(O[i], "name");
	if (nd !== undefined && hasOwn(nd, "value")) defProp(W[i], "name", {__proto__: null, value: nd.value});
	const pd = gopd(O[i], "prototype");
	if (pd !== undefined && hasOwn(pd, "value")) defProp(W[i], "prototype", {__proto__: null, value: pd.value});
}
const current = (i) => {
	const d = gopd(G, NAMES[i]);
	return d !== undefined && hasOwn(d, "value") && d.writable ? d.value : BAIL;
};
const restore = (n) => {
	for (let i = 0; i < n; i++) {
		if (current(i) !== W[i]) continue;
		try { defProp(G, NAMES[i], {__proto__: null, value: O[i]}); } catch (e) {}
	}
};
for (let i = 0; i < W.length; i++) {
	let why = null;
	try {
		if (hook !== undefined) hook(i);
		if (current(i) !== O[i]) why = "changed while binding";
		else defProp(G, NAMES[i], {__proto__: null, value: W[i]});
	} catch (e) {
		why = "cannot be replaced";
	}
	if (why !== null) {
		S.live = false;
		restore(i);
		return [false, i, why];
	}
}
`

// installerSource generates the script that creates and installs the
// wrappers. It evaluates to a function (kit, natives, hook) that returns
// [true, close, stats, BAIL] or, having changed nothing that it did not
// undo, [false, index of the function, reason].
//
// Everything that comes from the bytecode is written as a string literal or
// checked to be an identifier. The wrappers only use the builtins captured
// in the kit, so replacing Reflect.apply or Object.prototype later does not
// reach them.
func (p *bindPlan) installerSource(modes *depModes, trusted bool) string {
	var s strings.Builder

	g := &guardGen{plan: p, modes: modes, trusted: trusted, index: map[string]int{}, snap: map[string]string{}}

	s.WriteString(installerHead)
	s.WriteString("const NAMES = [")

	for i, f := range p.funcs {
		g.index[f.info.Name] = i

		s.WriteString(jsString(f.info.Name) + ", ")
	}

	s.WriteString("];\nconst O = [")

	for i := range p.funcs {
		fmt.Fprintf(&s, "pick(NAMES[%d]), ", i)
	}

	s.WriteString(`];
for (let i = 0; i < NAMES.length; i++) {
	if (O[i] === undefined) return [false, i, "is no longer a writable function property"];
}
`)

	if p.arrays {
		s.WriteString("const F64P = ctors.Float64Array.p;\n")
	}

	// The snapshot values the guards compare against.
	for i, name := range p.mathProps {
		g.snap["m:"+name] = "m" + strconv.Itoa(i)
		fmt.Fprintf(&s, "const m%d = mathSnap[%s];\n", i, jsString(name))
	}

	for i, name := range p.numberProps {
		g.snap["n:"+name] = "k" + strconv.Itoa(i)
		fmt.Fprintf(&s, "const k%d = numSnap[%s];\n", i, jsString(name))
	}

	for i, name := range p.globals {
		if name != globalMath && name != globalNumber {
			g.snap["c:"+name] = strconv.Itoa(i)
			fmt.Fprintf(&s, "const c%d = ctors[%s].c, p%d = ctors[%s].p;\n", i, jsString(name), i, jsString(name))
		}
	}

	for i, f := range p.funcs {
		formals, passed, conds, lexical := g.wrapper(f)

		guard := "const ok = " + strings.Join(conds, "\n\t\t\t&& ") + ";"
		if lexical {
			// Reading a name whose declaration has not run yet throws;
			// the original function is the one to throw that.
			guard = "let ok = false;\n\t\ttry {\n\t\t\tok = " + strings.Join(conds, "\n\t\t\t\t&& ") +
				";\n\t\t} catch (e) {}"
		}

		fmt.Fprintf(&s, installerWrapper, i, strings.Join(formals, ", "), guard, strings.Join(passed, ", "))
	}

	s.WriteString("const W = [")

	for i := range p.funcs {
		fmt.Fprintf(&s, "w%d, ", i)
	}

	s.WriteString("];\n" + installerInstall + `const close = () => {
	S.live = false;
	restore(W.length);
	// A wrapper the script still holds no longer holds a Go function.
	`)

	for i := range p.funcs {
		fmt.Fprintf(&s, "n%d = ", i)
	}

	s.WriteString(`undefined;
	return S.d;
};
return [true, close, () => S.d, BAIL];
})`)

	return s.String()
}

// guardGen generates the guards of the wrappers.
type guardGen struct {
	plan    *bindPlan
	modes   *depModes
	trusted bool
	index   map[string]int    // bound function name → its index
	snap    map[string]string // "m:sqrt", "n:isNaN", "c:Float64Array" → the variable holding the snapshot
}

// check is the per-call test that obj[name] is still the data property
// holding want, written so that no getter can run.
func check(obj, name, want string, mode byte) string {
	switch mode {
	case modeFixed:
		return ""
	case modeData:
		return member(obj, name) + " === " + want
	default:
		return "hasOwn(" + obj + ", " + jsString(name) + ") && lookupGetter(" + obj + ", " + jsString(name) +
			") === undefined && " + member(obj, name) + " === " + want
	}
}

// wrapper returns the formal parameters of the wrapper of f, the arguments
// it passes to the native function and the conditions under which it does.
// lexical reports that a condition reads a global by name, which throws
// while a let or const declaration of that name has not run.
func (g *guardGen) wrapper(f *funcMeta) (formals, passed, conds []string, lexical bool) {
	arrays := false

	for j, prm := range f.info.Params {
		a := "a" + strconv.Itoa(j)
		formals = append(formals, a)

		switch prm.Kind {
		case ParamNumber:
			passed = append(passed, a)
			conds = append(conds, "typeof "+a+" === \"number\"")
		case ParamFloat64Array:
			arrays = true

			passed = append(passed, a)
			// The brand comes first: it is read from the object's class,
			// and what follows is then known not to reach a proxy. The
			// other two make a.length the builtin getter.
			conds = append(conds, "taTag("+a+") === \"Float64Array\" && getProto("+a+") === F64P && lookupGetter("+
				a+", \"length\") === lenGetter")
		case ParamIgnored:
		}
	}

	// A function declared with more parameters than it has compiled ones
	// still reports its own length.
	for j := len(formals); j < f.info.DefinedArgCount; j++ {
		formals = append(formals, "a"+strconv.Itoa(j))
	}

	if !g.trusted {
		if arrays {
			conds = append(conds, "getProto(F64P) === TAP && hasOwn(TAP, \"length\")")
		}

		var deps []string

		deps, lexical = g.deps(f)
		conds = append(conds, deps...)
	}

	conds = slices.DeleteFunc(conds, func(c string) bool { return c == "" })
	if len(conds) == 0 {
		conds = []string{"true"}
	}

	return formals, passed, conds, lexical
}

// deps returns the conditions under which every binding the compiled code
// of f was specialized against is still the one it was.
//
// A global is checked twice: as a property of the global object, without
// running a getter, and then, if the property is configurable, by its name,
// which a later script may have declared again with let or const. A
// property that is not configurable cannot be declared again.
func (g *guardGen) deps(f *funcMeta) (conds []string, lexical bool) {
	// global is the check of the global name holding want.
	global := func(name, want string, mode byte) {
		conds = append(conds, check("G", name, want, mode))

		if mode != modeFixed && mode != modeData {
			conds = append(conds, name+" === "+want)
			lexical = true
		}
	}

	for _, dep := range f.deps.Funcs {
		// The global may hold the wrapper or, put back by the script,
		// the original function: both are the compiled function.
		j := g.index[dep]
		cur := member("G", dep)
		same := fmt.Sprintf("(%s === w%d || %s === o%d)", cur, j, cur, j)

		if g.modes.fnConfigurable[dep] {
			// The pre-flight has checked that such a name is an identifier.
			same = "hasOwn(G, " + jsString(dep) + ") && lookupGetter(G, " + jsString(dep) + ") === undefined && " +
				same + fmt.Sprintf(" && (%s === w%d || %s === o%d)", dep, j, dep, j)
			lexical = true
		}

		conds = append(conds, same)
	}

	globals := slices.Clone(f.deps.Globals)

	if len(f.deps.MathProps) > 0 && !slices.Contains(globals, globalMath) {
		globals = append(globals, globalMath)
	}

	if len(f.deps.NumberProps) > 0 && !slices.Contains(globals, globalNumber) {
		globals = append(globals, globalNumber)
	}

	for _, name := range globals {
		switch name {
		case globalMath:
			global(name, "M", g.modes.globals[name])
		case globalNumber:
			global(name, "NUM", g.modes.globals[name])
		default:
			n := g.snap["c:"+name]

			global(name, "c"+n, g.modes.globals[name])

			conds = append(conds,
				"getProto(p"+n+") === TAP && hasOwn(TAP, \"length\") && lookupGetter(p"+n+", \"length\") === lenGetter")
		}
	}

	for _, name := range f.deps.MathProps {
		conds = append(conds, check("M", name, g.snap["m:"+name], g.modes.math[name]))
	}

	for _, name := range f.deps.NumberProps {
		conds = append(conds, check("NUM", name, g.snap["n:"+name], g.modes.number[name]))
	}

	return conds, lexical
}
