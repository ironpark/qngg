package webassembly

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"

	"github.com/ironpark/qngg"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

//go:embed bootstrap.js
var bootstrapJS string

func taggedErr(kind jsErrorKind, msg string) error {
	return fmt.Errorf("WASM_ERR:%d:%s", kind, msg)
}

func classifiedToErr(ce classifiedError) error {
	switch ce.kind {
	case errNone:
		return nil
	case errRethrowJS:
		return fmt.Errorf("WASM_ERR:%d:%d", errRethrowJS, ce.exID)
	case errInterrupted:
		return qngg.ErrInterrupted
	default:
		return taggedErr(ce.kind, ce.message)
	}
}

func (e *Env) installJS() error {
	prog, err := getBootstrapProgram()
	if err != nil {
		return fmt.Errorf("webassembly: compile bootstrap: %w", err)
	}

	initFn, err := e.rt.Run(context.Background(), prog)
	if err != nil {
		return fmt.Errorf("webassembly: run bootstrap: %w", err)
	}
	defer initFn.Free()

	bridgeObj, err := e.buildBridgeObject()
	if err != nil {
		return err
	}
	defer bridgeObj.Free()

	res, err := initFn.Call(context.Background(), nil, bridgeObj)
	if res != nil {
		res.Free()
	}

	if err != nil {
		return fmt.Errorf("webassembly: install globalThis.WebAssembly: %w", err)
	}

	return nil
}

func (e *Env) buildBridgeObject() (*qngg.Value, error) {
	rt := e.rt
	obj := rt.NewObject()

	methods := map[string]qngg.Function{
		"validate":           e.jsValidate,
		"compileModule":      e.jsCompileModule,
		"compileAsync":       e.jsCompileAsync,
		"takeCompiledModule": e.jsTakeCompiledModule,
		"customSections":     e.jsCustomSections,
		"newMemory":          e.jsNewMemory,
		"memReadAll":         e.jsMemReadAll,
		"memSyncToWasm":      e.jsMemSyncToWasm,
		"memSyncFromWasm":    e.jsMemSyncFromWasm,
		"memGrow":            e.jsMemGrow,
		"newTable":           e.jsNewTable,
		"tableLength":        e.jsTableLength,
		"tableGet":           e.jsTableGet,
		"tableSet":           e.jsTableSet,
		"tableGrow":          e.jsTableGrow,
		"newGlobal":          e.jsNewGlobal,
		"globalGet":          e.jsGlobalGet,
		"globalSet":          e.jsGlobalSet,
		"instantiate":        e.jsInstantiate,
		"callExport":         e.jsCallExport,
		"callExportDirect":   e.jsCallExportDirect,
		"drainFreedExterns":  e.jsDrainFreedExterns,
	}

	if err := obj.Set("wasiEnabled", e.wasiLinker != nil); err != nil {
		obj.Free()

		return nil, fmt.Errorf("webassembly: set bridge.wasiEnabled: %w", err)
	}

	for name, fn := range methods {
		jsFn := rt.NewFunction(fn)
		err := obj.Set(name, jsFn)
		jsFn.Free()

		if err != nil {
			obj.Free()

			return nil, fmt.Errorf("webassembly: bind bridge.%s: %w", name, err)
		}
	}

	return obj, nil
}

// extractBufferBytes reads raw bytes from an already brand-checked ArrayBuffer
// or Uint8Array (bootstrap.js normalizes DataView and other TypedArrays before calling).
func extractBufferBytes(v *qngg.Value) ([]byte, error) {
	if v == nil || v.IsNullOrUndefined() {
		return nil, taggedErr(errTypeError, "expected BufferSource")
	}

	if v.IsArrayBuffer() {
		b, err := v.Bytes()
		if err != nil {
			return nil, taggedErr(errTypeError, err.Error())
		}

		return b, nil
	}

	info, ok := v.TypedArrayInfo()
	if !ok {
		return nil, taggedErr(errTypeError, "expected live BufferSource")
	}

	if info.ByteLen == 0 {
		return nil, nil
	}

	buf := make([]byte, info.ByteLen)
	if _, err := v.ReadTypedArrayBytes(buf); err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}

	return buf, nil
}

func (e *Env) jsValidate(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	bytes, err := extractBufferBytes(call.Arg(0))
	if err != nil {
		return nil, err
	}

	if len(bytes) > e.cfg.maxModuleBytes {
		return e.rt.NewBool(false), nil
	}

	return e.rt.NewBool(wasmtime.ModuleValidate(e.engine, bytes) == nil), nil
}

func (e *Env) jsCompileModule(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	bytes, err := extractBufferBytes(call.Arg(0))
	if err != nil {
		return nil, err
	}

	if len(bytes) > e.cfg.maxModuleBytes {
		msg := fmt.Sprintf("module size %d exceeds limit %d", len(bytes), e.cfg.maxModuleBytes)

		return nil, taggedErr(errCompileError, msg)
	}

	mod, meta, err := e.compileModule(bytes)
	if err != nil {
		return nil, taggedErr(errCompileError, err.Error())
	}

	if err := e.trackModule(mod); err != nil {
		mod.Close()

		return nil, taggedErr(errCompileError, err.Error())
	}

	mh := &moduleHandle{
		env:  e,
		mod:  mod,
		meta: meta,
	}

	return e.buildModuleDescriptor(mh)
}

func (e *Env) jsCompileAsync(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	bytes, err := extractBufferBytes(call.Arg(0))
	if err != nil {
		return nil, err
	}

	if len(bytes) > e.cfg.maxModuleBytes {
		msg := fmt.Sprintf("module size %d exceeds limit %d", len(bytes), e.cfg.maxModuleBytes)

		return nil, taggedErr(errCompileError, msg)
	}

	promise, resolver := e.rt.NewPromise()
	engine := e.engine
	cache := e.cfg.cache

	go func() {
		mod, meta, cacheHit, compErr := compileModuleDetached(engine, cache, bytes)
		if compErr != nil {
			resolver.Reject(taggedErr(errCompileError, compErr.Error()))

			return
		}

		id, ok := e.storePendingModule(mod, meta, cacheHit)
		if !ok {
			mod.Close()
			resolver.Reject(ErrClosed)

			return
		}

		resolver.Resolve(id)
	}()

	return promise, nil
}

func (e *Env) jsTakeCompiledModule(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	id := uint32(call.Arg(0).Int64())

	pm, ok := e.popPendingModule(id)
	if !ok || pm == nil {
		return nil, ErrClosed
	}

	e.stats.CompiledModules++
	if pm.cacheHit {
		e.stats.CacheHits++
	}

	if err := e.trackModule(pm.mod); err != nil {
		pm.mod.Close()

		return nil, taggedErr(errCompileError, err.Error())
	}

	mh := &moduleHandle{
		env:  e,
		mod:  pm.mod,
		meta: pm.meta,
	}

	return e.buildModuleDescriptor(mh)
}

func (e *Env) buildModuleDescriptor(mh *moduleHandle) (*qngg.Value, error) {
	rt := e.rt
	res := rt.NewObject()

	handleVal := rt.NewProxyValue(mh)
	if err := res.Set("handle", handleVal); err != nil {
		handleVal.Free()
		res.Free()

		return nil, fmt.Errorf("webassembly: set module handle: %w", err)
	}

	handleVal.Free()

	impArr := rt.NewArray()

	for i, imp := range mh.meta.imports {
		entry := rt.NewObject()
		_ = entry.Set("module", imp.module)
		_ = entry.Set("name", imp.name)
		_ = entry.Set("kind", imp.kind)

		switch imp.kind {
		case kindFunction:
			_ = entry.Set("hasV128", imp.sig.hasV128)
			pArr := kindsToJSArray(rt, imp.sig.params)
			_ = entry.Set("params", pArr)
			pArr.Free()

			rArr := kindsToJSArray(rt, imp.sig.results)
			_ = entry.Set("results", rArr)
			rArr.Free()
		case kindGlobal:
			_ = entry.Set("valKind", imp.valKind.jsName())
			_ = entry.Set("mutable", imp.mutable)
		case kindTable:
			_ = entry.Set("elemKind", imp.elemKind.jsName())
		}

		_ = impArr.SetIndex(uint32(i), entry)
		entry.Free()
	}

	_ = res.Set("imports", impArr)
	impArr.Free()

	expArr := rt.NewArray()

	for i, exp := range mh.meta.exports {
		entry := rt.NewObject()
		_ = entry.Set("name", exp.name)
		_ = entry.Set("kind", exp.kind)
		_ = expArr.SetIndex(uint32(i), entry)
		entry.Free()
	}

	_ = res.Set("exports", expArr)
	expArr.Free()

	return res, nil
}

func kindsToJSArray(rt *qngg.Runtime, kinds []valKind) *qngg.Value {
	arr := rt.NewArray()
	for i, k := range kinds {
		_ = arr.SetIndex(uint32(i), k.jsName())
	}

	return arr
}

func (e *Env) jsCustomSections(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	mh, ok := unwrapHandle[*moduleHandle](call.Arg(0))
	if !ok || mh.env != e {
		return nil, taggedErr(errTypeError, "argument 0 must be a WebAssembly.Module")
	}

	wantName := call.Arg(1).String()
	arr := e.rt.NewArray()

	var idx uint32

	for _, sec := range mh.meta.customSections {
		if sec.name != wantName {
			continue
		}

		ab := e.rt.NewArrayBuffer(sec.data)
		_ = arr.SetIndex(idx, ab)
		ab.Free()

		idx++
	}

	return arr, nil
}

func (e *Env) jsNewMemory(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	initial := uint64(call.Arg(0).Int64())
	hasMax := call.Arg(1).Bool()
	maximum := uint64(call.Arg(2).Int64())

	if initial > maxWasm32Pages {
		return nil, taggedErr(errRangeError, "initial memory pages exceed 65536")
	}

	if hasMax {
		if maximum > maxWasm32Pages {
			return nil, taggedErr(errRangeError, "maximum memory pages exceed 65536")
		}

		if maximum < initial {
			return nil, taggedErr(errRangeError, "maximum memory pages must be >= initial")
		}
	}

	mt, err := wasmtime.NewMemoryType(uint32(initial), hasMax, uint32(maximum), false)
	if err != nil {
		return nil, taggedErr(errRangeError, err.Error())
	}
	defer mt.Close()

	mem, err := wasmtime.NewMemory(e.activeStore(), mt)
	if err != nil {
		return nil, taggedErr(errRangeError, err.Error())
	}

	mh := &memoryHandle{
		env: e,
		id:  e.memEntityID(mem),
		mem: mem,
	}
	e.registerMemHandle(mh)

	obj := e.rt.NewObject()
	_ = obj.Set("id", mh.id)
	hv := e.rt.NewProxyValue(mh)
	_ = obj.Set("handle", hv)
	hv.Free()

	return obj, nil
}

func (e *Env) jsMemReadAll(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	mh, ok := unwrapHandle[*memoryHandle](call.Arg(0))
	if !ok || mh.env != e {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Memory handle")
	}

	data := mh.mem.UnsafeData(e.activeStore())

	// bootstrap.js exposes the returned buffer: syncs are needed from now on.
	e.memExposed = true

	return e.rt.NewArrayBuffer(data), nil
}

func (e *Env) jsMemSyncToWasm(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	mh, ok := e.lookupMemHandle(call.Arg(0))
	if !ok {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Memory handle")
	}

	view := call.Arg(1)
	data := mh.mem.UnsafeData(e.activeStore())

	info, ok := view.TypedArrayInfo()
	if !ok || int(info.ByteLen) != len(data) {
		return e.rt.NewBool(false), nil
	}

	if len(data) > 0 {
		if _, err := view.ReadTypedArrayBytes(data); err != nil {
			return e.rt.NewBool(false), nil //nolint:nilerr // detached/mismatched view signals JS to re-sync
		}
	}

	e.stats.MemorySyncs++

	return e.rt.NewBool(true), nil
}

func (e *Env) jsMemSyncFromWasm(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	mh, ok := e.lookupMemHandle(call.Arg(0))
	if !ok {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Memory handle")
	}

	view := call.Arg(1)
	expectedLen := int(call.Arg(2).Int64())
	data := mh.mem.UnsafeData(e.activeStore())

	if len(data) != expectedLen {
		return e.rt.NewBool(false), nil
	}

	if len(data) > 0 {
		if err := view.WriteTypedArrayBytes(data); err != nil {
			return e.rt.NewBool(false), nil //nolint:nilerr // detached/mismatched view signals JS to re-sync
		}
	}

	e.stats.MemorySyncs++

	return e.rt.NewBool(true), nil
}

func (e *Env) jsMemGrow(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	mh, ok := unwrapHandle[*memoryHandle](call.Arg(0))
	if !ok || mh.env != e {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Memory handle")
	}

	delta := uint64(call.Arg(1).Int64())
	if delta > maxWasm32Pages {
		return nil, taggedErr(errRangeError, "memory grow delta exceeds limit")
	}

	oldPages, err := mh.mem.Grow(e.activeStore(), delta)
	if err != nil {
		return nil, taggedErr(errRangeError, err.Error())
	}

	return e.rt.NewUint32(uint32(oldPages)), nil
}

func (e *Env) jsNewTable(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	elemName := call.Arg(0).String()
	initial := uint64(call.Arg(1).Int64())
	hasMax := call.Arg(2).Bool()
	maximum := uint64(call.Arg(3).Int64())
	initEncoded := call.Arg(4)

	elemKind, ok := parseValKindName(elemName)
	if !ok || (elemKind != vkFuncRef && elemKind != vkExternRef) {
		return nil, taggedErr(errTypeError, "table element must be 'funcref', 'anyfunc', or 'externref'")
	}

	if hasMax && maximum < initial {
		return nil, taggedErr(errRangeError, "table maximum must be >= initial")
	}

	if initial > uint64(e.cfg.maxTableElements) {
		return nil, taggedErr(errRangeError, "table initial size exceeds limit")
	}

	vt, err := valKindToWasmtime(elemKind)
	if err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}
	defer vt.Close()

	initVal, err := e.jsToWasmVal(elemKind, initEncoded)
	if err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}

	tt := wasmtime.NewTableType(vt, uint32(initial), hasMax, uint32(maximum))
	defer tt.Close()

	tbl, err := wasmtime.NewTable(e.activeStore(), tt, initVal)
	if err != nil {
		return nil, taggedErr(errRangeError, err.Error())
	}

	th := &tableHandle{
		env:      e,
		id:       e.tableEntityID(tbl),
		table:    tbl,
		elemKind: elemKind,
	}

	obj := e.rt.NewObject()
	_ = obj.Set("id", th.id)
	hv := e.rt.NewProxyValue(th)
	_ = obj.Set("handle", hv)
	hv.Free()

	return obj, nil
}

func (e *Env) jsTableLength(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	th, ok := unwrapHandle[*tableHandle](call.Arg(0))
	if !ok || th.env != e {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Table handle")
	}

	return e.rt.NewUint32(uint32(th.table.Size(e.activeStore()))), nil
}

func (e *Env) jsTableGet(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	th, ok := unwrapHandle[*tableHandle](call.Arg(0))
	if !ok || th.env != e {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Table handle")
	}

	idx := uint64(call.Arg(1).Int64())

	val, err := th.table.Get(e.activeStore(), idx)
	if err != nil {
		return nil, taggedErr(errRangeError, err.Error())
	}

	return e.wasmValStructToEncodedJS(th.elemKind, val), nil
}

func (e *Env) jsTableSet(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	th, ok := unwrapHandle[*tableHandle](call.Arg(0))
	if !ok || th.env != e {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Table handle")
	}

	idx := uint64(call.Arg(1).Int64())

	val, err := e.jsToWasmVal(th.elemKind, call.Arg(2))
	if err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}

	if err := th.table.Set(e.activeStore(), idx, val); err != nil {
		return nil, taggedErr(errRangeError, err.Error())
	}

	e.maybeGCExterns()

	return e.rt.NewUndefined(), nil
}

func (e *Env) jsTableGrow(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	th, ok := unwrapHandle[*tableHandle](call.Arg(0))
	if !ok || th.env != e {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Table handle")
	}

	delta := uint64(call.Arg(1).Int64())

	val, err := e.jsToWasmVal(th.elemKind, call.Arg(2))
	if err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}

	oldSize, err := th.table.Grow(e.activeStore(), delta, val)
	if err != nil {
		return nil, taggedErr(errRangeError, err.Error())
	}

	e.maybeGCExterns()

	return e.rt.NewUint32(uint32(oldSize)), nil
}

func (e *Env) jsNewGlobal(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	valName := call.Arg(0).String()
	mutable := call.Arg(1).Bool()
	encodedInit := call.Arg(2)

	vk, ok := parseValKindName(valName)
	if !ok {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Global value type")
	}

	vt, err := valKindToWasmtime(vk)
	if err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}
	defer vt.Close()

	initVal, err := e.jsToWasmVal(vk, encodedInit)
	if err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}

	gt := wasmtime.NewGlobalType(vt, mutable)
	defer gt.Close()

	g, err := wasmtime.NewGlobal(e.activeStore(), gt, initVal)
	if err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}

	gh := &globalHandle{
		env:     e,
		id:      e.globalEntityID(g),
		global:  g,
		valKind: vk,
		mutable: mutable,
	}

	obj := e.rt.NewObject()
	_ = obj.Set("id", gh.id)
	hv := e.rt.NewProxyValue(gh)
	_ = obj.Set("handle", hv)
	hv.Free()

	return obj, nil
}

func (e *Env) jsGlobalGet(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	gh, ok := unwrapHandle[*globalHandle](call.Arg(0))
	if !ok || gh.env != e {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Global handle")
	}

	if gh.valKind == vkUnsupported {
		return nil, taggedErr(errTypeError, "cannot read v128 WebAssembly.Global from JS")
	}

	return e.wasmValStructToEncodedJS(gh.valKind, gh.global.Get(e.activeStore())), nil
}

func (e *Env) jsGlobalSet(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	gh, ok := unwrapHandle[*globalHandle](call.Arg(0))
	if !ok || gh.env != e {
		return nil, taggedErr(errTypeError, "invalid WebAssembly.Global handle")
	}

	if !gh.mutable {
		return nil, taggedErr(errTypeError, "cannot set value of immutable WebAssembly.Global")
	}

	if gh.valKind == vkUnsupported {
		return nil, taggedErr(errTypeError, "cannot set v128 WebAssembly.Global from JS")
	}

	val, err := e.jsToWasmVal(gh.valKind, call.Arg(1))
	if err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}

	if err := gh.global.Set(e.activeStore(), val); err != nil {
		return nil, taggedErr(errTypeError, err.Error())
	}

	e.maybeGCExterns()

	return e.rt.NewUndefined(), nil
}

func (e *Env) jsInstantiate(call *qngg.FunctionCall) (*qngg.Value, error) {
	if e.closed {
		return nil, ErrClosed
	}

	mh, ok := unwrapHandle[*moduleHandle](call.Arg(0))
	if !ok || mh.env != e {
		return nil, taggedErr(errTypeError, "argument 0 must be a WebAssembly.Module")
	}

	importDescs := call.Arg(1)
	hook := call.Arg(2)

	imps := mh.mod.Imports()

	externs, err := e.resolveImports(imps, mh.meta.imports, importDescs)
	if err != nil {
		return nil, err
	}

	ctx := call.Context()

	e.pushCallFrame(hook)
	defer e.popCallFrame()

	// Sync exposed memories JS -> Wasm before running start function.
	if err := e.invokeSyncHook(ctx, hook, syncToWasm); err != nil {
		return nil, err
	}

	guest, err := e.enterGuest(ctx)
	if err != nil {
		return nil, err
	}

	inst, instErr := wasmtime.NewInstance(e.activeStore(), mh.mod, externs)

	e.leaveGuest(guest)

	// Always sync Wasm -> JS (even on trap) so start function memory writes are visible.
	_ = e.invokeSyncHook(ctx, hook, syncFromWasm)
	e.maybeGCExterns()

	if instErr != nil {
		return nil, classifiedToErr(e.classifyGuestErr(ctx, instErr, true))
	}

	e.stats.Instances++

	return e.buildInstanceExports(mh, inst)
}

func (e *Env) resolveImports(
	imps []*wasmtime.ImportType,
	metas []importMeta,
	descs *qngg.Value,
) ([]wasmtime.AsExtern, error) {
	if len(imps) == 0 {
		return nil, nil
	}

	externs := make([]wasmtime.AsExtern, len(imps))

	for i, imp := range imps {
		entry, err := descs.Index(uint32(i))
		if err != nil {
			return nil, taggedErr(errLinkError, err.Error())
		}

		var meta importMeta
		if i < len(metas) {
			meta = metas[i]
		}

		ext, convErr := e.resolveOneImport(imp, meta, entry)
		entry.Free()

		if convErr != nil {
			return nil, convErr
		}

		externs[i] = ext
	}

	return externs, nil
}

func (e *Env) resolveOneImport(
	imp *wasmtime.ImportType,
	meta importMeta,
	entry *qngg.Value,
) (wasmtime.AsExtern, error) {
	kindVal, err := entry.Get("kind")
	if err != nil {
		return nil, taggedErr(errLinkError, err.Error())
	}

	kind := kindVal.String()
	kindVal.Free()

	switch kind {
	case "func_wasm", kindMemory, kindTable, kindGlobal:
		return e.resolveHandleImport(kind, entry)
	case "func_js":
		return e.resolveJSFuncImport(imp, meta, entry)
	case "global_const":
		return e.resolveConstGlobalImport(imp, meta, entry)
	case "wasi":
		return e.resolveWASIImport(meta.name)
	default:
		return nil, taggedErr(errLinkError, "unknown import descriptor kind: "+kind)
	}
}

func (e *Env) resolveHandleImport(kind string, entry *qngg.Value) (wasmtime.AsExtern, error) {
	hv, err := entry.Get("handle")
	if err != nil {
		return nil, taggedErr(errLinkError, err.Error())
	}
	defer hv.Free()

	switch kind {
	case "func_wasm":
		fh, ok := unwrapHandle[*funcHandle](hv)
		if !ok || fh.env != e {
			return nil, taggedErr(errLinkError, "imported function belongs to a different WebAssembly environment")
		}

		return fh.fn, nil
	case kindMemory:
		mh, ok := unwrapHandle[*memoryHandle](hv)
		if !ok || mh.env != e {
			return nil, taggedErr(errLinkError, "imported memory belongs to a different WebAssembly environment")
		}

		return mh.mem, nil
	case kindTable:
		th, ok := unwrapHandle[*tableHandle](hv)
		if !ok || th.env != e {
			return nil, taggedErr(errLinkError, "imported table belongs to a different WebAssembly environment")
		}

		return th.table, nil
	case kindGlobal:
		gh, ok := unwrapHandle[*globalHandle](hv)
		if !ok || gh.env != e {
			return nil, taggedErr(errLinkError, "imported global belongs to a different WebAssembly environment")
		}

		return gh.global, nil
	default:
		return nil, taggedErr(errLinkError, "unknown handle import kind: "+kind)
	}
}

func (e *Env) resolveJSFuncImport(
	imp *wasmtime.ImportType,
	meta importMeta,
	entry *qngg.Value,
) (wasmtime.AsExtern, error) {
	ft := imp.Type().FuncType()
	if ft == nil {
		return nil, taggedErr(errLinkError, "import is not a function")
	}

	idVal, err := entry.Get("importID")
	if err != nil {
		return nil, taggedErr(errLinkError, err.Error())
	}

	importID := uint32(idVal.Int64())
	idVal.Free()

	return e.makeJSImportFunc(ft, meta.sig, importID)
}

func (e *Env) resolveConstGlobalImport(
	imp *wasmtime.ImportType,
	meta importMeta,
	entry *qngg.Value,
) (wasmtime.AsExtern, error) {
	if meta.mutable {
		return nil, taggedErr(errLinkError, "mutable global import requires WebAssembly.Global")
	}

	if meta.valKind == vkUnsupported {
		return nil, taggedErr(errLinkError, "cannot import v128 global from JS value")
	}

	gt := imp.Type().GlobalType()
	if gt == nil || gt.Mutable() {
		return nil, taggedErr(errLinkError, "mutable global import requires WebAssembly.Global")
	}

	vv, err := entry.Get("value")
	if err != nil {
		return nil, taggedErr(errLinkError, err.Error())
	}
	defer vv.Free()

	initVal, err := e.jsToWasmVal(meta.valKind, vv)
	if err != nil {
		return nil, taggedErr(errLinkError, err.Error())
	}

	g, err := wasmtime.NewGlobal(e.activeStore(), gt, initVal)
	if err != nil {
		return nil, taggedErr(errLinkError, err.Error())
	}

	return g, nil
}

func (e *Env) makeJSImportFunc(ft *wasmtime.FuncType, sig funcSigMeta, importID uint32) (*wasmtime.Func, error) {
	if sig.hasV128 {
		return e.newV128TrapFunc(ft)
	}

	cb := func(caller *wasmtime.Caller, args []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
		return e.trampolineJSImport(caller, importID, sig.params, sig.results, args)
	}

	return wasmtime.NewFunc(e.activeStore(), ft, cb), nil
}

func (e *Env) trampolineJSImport(
	caller *wasmtime.Caller,
	importID uint32,
	paramKinds, resultKinds []valKind,
	args []wasmtime.Val,
) ([]wasmtime.Val, *wasmtime.Trap) {
	if e.closed {
		return nil, wasmtime.NewTrap(ErrClosed.Error())
	}

	e.pushCaller(caller)
	defer e.popCaller()

	ctx := e.activeCtx
	if ctx == nil {
		ctx = context.Background()
	}

	frame, ok := e.currentCallFrame()
	if !ok {
		return nil, wasmtime.NewTrap("webassembly: missing active call frame")
	}

	// 1. Sync Wasm -> JS so the JS import sees up-to-date memory.
	if err := e.invokeSyncHook(ctx, frame.hook, syncFromWasm); err != nil {
		return nil, wasmtime.NewTrap(err.Error())
	}

	// 2. Encode Wasm parameters into a JS array.
	jsArgs := e.rt.NewArray()
	for i, k := range paramKinds {
		ev := e.wasmValStructToEncodedJS(k, args[i])
		_ = jsArgs.SetIndex(uint32(i), ev)
		ev.Free()
	}

	// 3. Call JS import dispatcher: returns { ok: true, values: [...] } or { ok: false, exID }.
	resObj, callErr := frame.hook.Call(ctx, nil, hookImportDispatch, importID, jsArgs)
	jsArgs.Free()

	// 4. Always sync JS -> Wasm before returning to guest Wasm (even on throw).
	// The import may have exposed a memory for the first time, which sets
	// memExposed, so this is decided after the import returns.
	_ = e.invokeSyncHook(ctx, frame.hook, syncToWasm)

	if callErr != nil {
		if resObj != nil {
			resObj.Free()
		}

		if !e.disableInterruption && ctx.Err() != nil {
			e.interrupted = true
			e.signalHostInterrupt()
		}

		return nil, wasmtime.NewTrap(callErr.Error())
	}

	defer resObj.Free()

	okVal, err := resObj.Get("ok")
	if err != nil {
		return nil, wasmtime.NewTrap(err.Error())
	}

	isOK := okVal.Bool()
	okVal.Free()

	if !isOK {
		exIDVal, err := resObj.Get("exID")
		if err != nil {
			return nil, wasmtime.NewTrap(err.Error())
		}

		exID := exIDVal.Int32()
		exIDVal.Free()

		return nil, newJSExceptionTrap(exID)
	}

	if len(resultKinds) == 0 {
		return nil, nil
	}

	valsArr, err := resObj.Get("values")
	if err != nil {
		return nil, wasmtime.NewTrap(err.Error())
	}
	defer valsArr.Free()

	out := make([]wasmtime.Val, len(resultKinds))

	for i, k := range resultKinds {
		elem, err := valsArr.Index(uint32(i))
		if err != nil {
			return nil, wasmtime.NewTrap(err.Error())
		}

		wv, convErr := e.jsToWasmVal(k, elem)
		elem.Free()

		if convErr != nil {
			return nil, wasmtime.NewTrap(convErr.Error())
		}

		out[i] = wv
	}

	return out, nil
}

func (e *Env) buildInstanceExports(mh *moduleHandle, inst *wasmtime.Instance) (*qngg.Value, error) {
	rt := e.rt
	store := e.activeStore()

	res := rt.NewObject()
	ih := &instanceHandle{env: e, inst: inst}
	ihv := rt.NewProxyValue(ih)
	_ = res.Set("handle", ihv)
	ihv.Free()

	expArr := rt.NewArray()

	for i, em := range mh.meta.exports {
		name := em.name

		ext := inst.GetExport(store, name)
		if ext == nil {
			continue
		}

		entry := rt.NewObject()
		_ = entry.Set("name", name)

		switch {
		case ext.Func() != nil:
			fn := ext.Func()

			funcName := ""
			if em.hasFuncIx {
				funcName = strconv.FormatUint(uint64(em.index), 10)
			}

			fh := &funcHandle{
				env:         e,
				id:          e.funcEntityID(fn),
				fn:          fn,
				paramKinds:  em.sig.params,
				resultKinds: em.sig.results,
				hasV128:     em.sig.hasV128,
				pureNumeric: em.sig.pureNumeric,
				funcName:    funcName,
			}
			desc := e.buildFuncDescriptor(fh)
			_ = entry.Set("kind", kindFunction)
			_ = entry.Set("desc", desc)
			desc.Free()

		case ext.Memory() != nil:
			mem := ext.Memory()
			memH := &memoryHandle{env: e, id: e.memEntityID(mem), mem: mem, exported: true}
			e.registerMemHandle(memH)

			_ = entry.Set("kind", kindMemory)
			_ = entry.Set("id", memH.id)
			hv := rt.NewProxyValue(memH)
			_ = entry.Set("handle", hv)
			hv.Free()

		case ext.Table() != nil:
			tbl := ext.Table()
			th := &tableHandle{env: e, id: e.tableEntityID(tbl), table: tbl, elemKind: em.elemKind}
			_ = entry.Set("kind", kindTable)
			_ = entry.Set("id", th.id)
			_ = entry.Set("elemKind", em.elemKind.jsName())
			hv := rt.NewProxyValue(th)
			_ = entry.Set("handle", hv)
			hv.Free()

		case ext.Global() != nil:
			g := ext.Global()
			gh := &globalHandle{env: e, id: e.globalEntityID(g), global: g, valKind: em.valKind, mutable: em.mutable}
			_ = entry.Set("kind", kindGlobal)
			_ = entry.Set("id", gh.id)
			_ = entry.Set("valKind", em.valKind.jsName())
			_ = entry.Set("mutable", em.mutable)
			hv := rt.NewProxyValue(gh)
			_ = entry.Set("handle", hv)
			hv.Free()
		}

		_ = expArr.SetIndex(uint32(i), entry)
		entry.Free()
	}

	_ = res.Set("exports", expArr)
	expArr.Free()

	return res, nil
}

func (e *Env) buildFuncDescriptor(fh *funcHandle) *qngg.Value {
	e.registerFuncHandle(fh)

	rt := e.rt
	obj := rt.NewObject()
	_ = obj.Set("id", fh.id)
	_ = obj.Set("name", fh.funcName)
	_ = obj.Set("hasV128", fh.hasV128)
	_ = obj.Set("pureNumeric", fh.pureNumeric)
	hv := rt.NewProxyValue(fh)
	_ = obj.Set("handle", hv)
	hv.Free()

	pArr := kindsToJSArray(rt, fh.paramKinds)
	_ = obj.Set("params", pArr)
	pArr.Free()

	rArr := kindsToJSArray(rt, fh.resultKinds)
	_ = obj.Set("results", rArr)
	rArr.Free()

	return obj
}

// Host hook modes understood by bootstrap.js hostHook.
const (
	syncToWasm         int32 = 0 // copy exposed JS buffers into Wasm memory
	syncFromWasm       int32 = 1 // copy Wasm memory into exposed JS buffers
	hookImportDispatch int32 = 2 // call a JS import: hook(2, importID, args)
)

// registerMemHandle records mh under its entity ID so the per-call memory
// sync bridges can take the numeric ID instead of unwrapping a proxy handle.
func (e *Env) registerMemHandle(mh *memoryHandle) {
	id := int(mh.id)
	if id >= len(e.memHandles) {
		e.memHandles = append(e.memHandles, make([]*memoryHandle, id+1-len(e.memHandles))...)
	}

	if e.memHandles[id] == nil {
		e.memHandles[id] = mh
	}
}

func (e *Env) lookupMemHandle(v *qngg.Value) (*memoryHandle, bool) {
	id := v.Int32()
	if id <= 0 || int(id) >= len(e.memHandles) || e.memHandles[id] == nil {
		return nil, false
	}

	return e.memHandles[id], true
}

// registerFuncHandle records fh under its entity ID for callExport lookups.
// All handles for one entity share a signature, so the first one is kept.
func (e *Env) registerFuncHandle(fh *funcHandle) {
	id := int(fh.id)
	if id >= len(e.funcHandles) {
		e.funcHandles = append(e.funcHandles, make([]*funcHandle, id+1-len(e.funcHandles))...)
	}

	if e.funcHandles[id] == nil {
		e.funcHandles[id] = fh
	}
}

// lookupFuncHandle resolves the numeric function ID bootstrap.js passes to
// callExport and callExportDirect (a small integer: no Go->JS round trip).
func (e *Env) lookupFuncHandle(v *qngg.Value) (*funcHandle, error) {
	if e.closed {
		return nil, ErrClosed
	}

	id := v.Int32()
	if id <= 0 || int(id) >= len(e.funcHandles) || e.funcHandles[id] == nil {
		return nil, taggedErr(errTypeError, "invalid WebAssembly function handle")
	}

	fh := e.funcHandles[id]
	if fh.hasV128 {
		return nil, taggedErr(errTypeError, "cannot call WebAssembly function with v128 signature from JS")
	}

	return fh, nil
}

// jsCallExport implements bridge.callExport(funcID, hook, coercedArgs): the
// general path for any signature, with arguments already coerced by JS.
func (e *Env) jsCallExport(call *qngg.FunctionCall) (*qngg.Value, error) {
	fh, err := e.lookupFuncHandle(call.Arg(0))
	if err != nil {
		return nil, err
	}

	return e.callExport(call.Context(), fh, call.Arg(1), call.Arg(2), nil)
}

// jsCallExportDirect implements bridge.callExportDirect(funcID, hook, ...args):
// the fast path for pure-numeric exports, whose coerced scalar arguments are
// passed directly instead of in an array.
func (e *Env) jsCallExportDirect(call *qngg.FunctionCall) (*qngg.Value, error) {
	fh, err := e.lookupFuncHandle(call.Arg(0))
	if err != nil {
		return nil, err
	}

	if !fh.pureNumeric || len(call.Args()) != 2+len(fh.paramKinds) {
		return nil, taggedErr(errTypeError, "invalid direct WebAssembly call")
	}

	return e.callExport(call.Context(), fh, call.Arg(1), nil, call.Args()[2:])
}

// callExport invokes fh with its arguments taken from argsArr when non-nil,
// or else from direct (pure-numeric only).
func (e *Env) callExport(
	ctx context.Context,
	fh *funcHandle,
	hook, argsArr *qngg.Value,
	direct []*qngg.Value,
) (*qngg.Value, error) {
	e.pushCallFrame(hook)
	defer e.popCallFrame()

	// 1. Sync exposed memories JS -> Wasm (after JS has already coerced all args!).
	if err := e.invokeSyncHook(ctx, hook, syncToWasm); err != nil {
		return nil, err
	}

	// 2. Arm epoch interruption and invoke Wasmtime.
	guest, err := e.enterGuest(ctx)
	if err != nil {
		return nil, err
	}

	var (
		resVal  *qngg.Value
		callErr error
	)

	switch {
	case !fh.pureNumeric:
		resVal, callErr = e.callExportGeneral(fh, argsArr)
	case argsArr != nil:
		resVal, callErr = e.callExportNumeric(fh, argsArr, nil)
	default:
		resVal, callErr = e.callExportNumeric(fh, nil, direct)
	}

	e.leaveGuest(guest)

	// 3. Always sync Wasm -> JS (even on trap).
	_ = e.invokeSyncHook(ctx, hook, syncFromWasm)
	e.maybeGCExterns()

	if callErr != nil {
		if resVal != nil {
			resVal.Free()
		}

		return nil, classifiedToErr(e.classifyGuestErr(ctx, callErr, false))
	}

	return resVal, nil
}

// acquireRaw returns a ValRaw buffer of n slots, pooled per nesting level of
// export calls when n fits rawScratchSlots. release must be called once the
// results have been read, in LIFO order with nested calls.
func (e *Env) acquireRaw(n int) []wasmtime.ValRaw {
	if n > rawScratchSlots {
		return make([]wasmtime.ValRaw, n)
	}

	if e.rawDepth == len(e.rawScratch) {
		e.rawScratch = append(e.rawScratch, new([rawScratchSlots]wasmtime.ValRaw))
	}

	buf := e.rawScratch[e.rawDepth]
	e.rawDepth++

	return buf[:n]
}

func (e *Env) releaseRaw(n int) {
	if n <= rawScratchSlots {
		e.rawDepth--
	}
}

// callExportNumeric calls a pure-numeric export with its arguments read from
// argsArr when non-nil, or else from direct.
func (e *Env) callExportNumeric(fh *funcHandle, argsArr *qngg.Value, direct []*qngg.Value) (*qngg.Value, error) {
	slots := max(len(fh.paramKinds), len(fh.resultKinds))

	raw := e.acquireRaw(slots)
	defer e.releaseRaw(slots)

	for i, k := range fh.paramKinds {
		if argsArr == nil {
			raw[i] = jsToValRaw(k, direct[i])

			continue
		}

		elem, err := argsArr.Index(uint32(i))
		if err != nil {
			return nil, fmt.Errorf("webassembly: read arg %d: %w", i, err)
		}

		raw[i] = jsToValRaw(k, elem)
		elem.Free()
	}

	if err := fh.fn.CallUnchecked(e.activeStore(), raw); err != nil {
		return nil, fmt.Errorf("webassembly: call: %w", err)
	}

	switch len(fh.resultKinds) {
	case 0:
		return e.rt.NewUndefined(), nil
	case 1:
		return valRawToJS(e.rt, fh.resultKinds[0], raw[0]), nil
	default:
		out := e.rt.NewArray()
		for i, k := range fh.resultKinds {
			v := valRawToJS(e.rt, k, raw[i])
			_ = out.SetIndex(uint32(i), v)
			v.Free()
		}

		return out, nil
	}
}

func (e *Env) callExportGeneral(fh *funcHandle, argsArr *qngg.Value) (*qngg.Value, error) {
	goArgs := make([]any, len(fh.paramKinds))

	for i, k := range fh.paramKinds {
		elem, err := argsArr.Index(uint32(i))
		if err != nil {
			return nil, fmt.Errorf("webassembly: read arg %d: %w", i, err)
		}

		wv, convErr := e.jsToWasmVal(k, elem)
		elem.Free()

		if convErr != nil {
			return nil, taggedErr(errTypeError, convErr.Error())
		}

		goArgs[i] = wv
	}

	rawRes, err := fh.fn.Call(e.activeStore(), goArgs...)
	if err != nil {
		return nil, fmt.Errorf("webassembly: call: %w", err)
	}

	switch len(fh.resultKinds) {
	case 0:
		return e.rt.NewUndefined(), nil
	case 1:
		return e.wasmValToEncodedJS(fh.resultKinds[0], rawRes), nil
	default:
		vals, ok := rawRes.([]wasmtime.Val)
		if !ok {
			return nil, errors.New("unexpected multi-value return from wasmtime")
		}

		out := e.rt.NewArray()
		for i, k := range fh.resultKinds {
			v := e.wasmValStructToEncodedJS(k, vals[i])
			_ = out.SetIndex(uint32(i), v)
			v.Free()
		}

		return out, nil
	}
}

// invokeSyncHook runs the memory sync hook in mode syncToWasm or
// syncFromWasm. It skips the JS round trip entirely while no memory buffer is
// exposed to JS; the hook reports whether any exposed memory remains.
func (e *Env) invokeSyncHook(ctx context.Context, hook *qngg.Value, mode int32) error {
	if !e.memExposed || hook == nil || hook.IsUndefined() {
		return nil
	}

	v, err := hook.Call(ctx, nil, mode)
	if err != nil {
		if v != nil {
			v.Free()
		}

		return fmt.Errorf("webassembly: sync memory: %w", err)
	}

	if v != nil {
		if v.IsBool() {
			e.memExposed = v.Bool()
		}

		v.Free()
	}

	return nil
}

func (e *Env) jsDrainFreedExterns(_ *qngg.FunctionCall) (*qngg.Value, error) {
	slots := e.drainFreedExternSlots()
	if len(slots) == 0 {
		return e.rt.NewNull(), nil
	}

	arr := e.rt.NewArray()
	for i, id := range slots {
		_ = arr.SetIndex(uint32(i), id)
	}

	return arr, nil
}
