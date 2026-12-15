package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/sourcemap"
)

const stateSymbolName = "qngg.registry.state"

type moduleFormat uint8

const (
	formatESM moduleFormat = iota
	formatCJS
	formatJSON
)

// ModuleSystem is the per-runtime handle returned by Registry.Enable.
// It holds no long-lived *qngg.Value references; all module caches reside
// inside the runtime's JavaScript heap so Runtime.Close with LeakCheck enabled
// reports zero leaked values.
type ModuleSystem struct {
	reg           *Registry
	rt            *qngg.Runtime
	wrapperSeq    uint64
	inLoadESM     int
	syncRequiring int
	loadingStack  []string
	activeESM     map[string]bool
	asyncESM      map[string]bool
	esmDeps       map[string]map[string]bool
}

// WithRegistry returns a qngg.Option that attaches reg to a Runtime on creation
// and re-attaches it automatically after every Runtime.Restore (including in a
// Pool with WithSnapshotReset).
//
//	rt, err := qngg.New(registry.WithRegistry(reg))
//	defer rt.Close()
//
// Use reg.Enable(rt) directly when you also need the *ModuleSystem handle for
// ModuleSystem.Require, ModuleSystem.Import, or ModuleSystem.Detach.
func WithRegistry(reg *Registry) qngg.Option {
	return qngg.WithExtension(func(rt *qngg.Runtime) (func() error, error) {
		if reg == nil {
			return nil, errors.New("registry: registry is nil")
		}

		if _, err := reg.Enable(rt); err != nil {
			return nil, err
		}

		return nil, nil
	})
}

// Enable attaches the registry to rt, installing CommonJS require() (unless
// WithDisableCJS was set) and ES Module hooks (unless WithDisableESM was set).
//
// Enable is safe to call concurrently on distinct *qngg.Runtime instances
// sharing the same *Registry, including inside a *qngg.Pool setup function.
// Calling Enable again on a runtime restored from a Snapshot re-binds the
// host callbacks while preserving any pure-JS modules already cached in the
// snapshot.
func (r *Registry) Enable(rt *qngg.Runtime) (*ModuleSystem, error) {
	if rt == nil {
		return nil, errors.New("registry: runtime is nil")
	}

	ms := &ModuleSystem{
		reg:       r,
		rt:        rt,
		activeESM: make(map[string]bool),
		asyncESM:  make(map[string]bool),
		esmDeps:   make(map[string]map[string]bool),
	}

	if err := ms.installJSState(); err != nil {
		return nil, err
	}

	if !r.disableESM {
		rt.SetModuleNormalizer(ms.normalizeESM)
		rt.SetModuleLoader(ms.loadESM)
	}

	return ms, nil
}

// Detach disconnects host Go callbacks and module hooks from the runtime while
// preserving pure-JavaScript module caches (require.cache and loaded ES
// modules). Call Detach before Runtime.Snapshot when pre-loading pure-JS
// modules into a snapshot; then call Registry.Enable on restored runtimes to
// re-bind the host hooks.
func (m *ModuleSystem) Detach() error {
	if m == nil || m.rt == nil {
		return nil
	}

	if !m.reg.disableESM {
		m.rt.SetModuleNormalizer(nil)
		m.rt.SetModuleLoader(nil)
	}

	v, err := m.rt.Eval(context.Background(), fmt.Sprintf(`
		(() => {
			const sym = Symbol.for(%q);
			const state = globalThis[sym];
			if (state) {
				state.bridge = null;
			}
			delete globalThis.require;
		})();
	`, stateSymbolName), qngg.WithFilename("<registry:detach>"))
	if err != nil {
		return fmt.Errorf("registry detach: %w", err)
	}

	v.Free()

	return nil
}

// Resolve resolves specifier relative to the registry's base directory using
// Node-style resolution rules.
func (m *ModuleSystem) Resolve(id string) (string, error) {
	mode := modeCJS
	if m.reg.disableCJS && !m.reg.disableESM {
		mode = modeESM
	}

	res, err := m.reg.resolve(id, "", mode)
	if err != nil {
		return "", err
	}

	return res.id, nil
}

// Require loads a module using CommonJS require() semantics relative to the
// registry's base directory and returns its module.exports value. The caller
// owns the returned *qngg.Value and must call Free() when done.
func (m *ModuleSystem) Require(ctx context.Context, id string) (*qngg.Value, error) {
	if m.reg.disableCJS {
		return nil, ErrCJSDisabled
	}

	if ctx == nil {
		ctx = context.Background()
	}

	return m.requireFrom(ctx, id, "")
}

// Import resolves and evaluates a module using ES Module semantics relative to
// the registry's base directory, awaiting top-level await and pending jobs,
// and returns its module namespace object. The caller owns the returned
// *qngg.Value and must call Free() when done.
func (m *ModuleSystem) Import(ctx context.Context, id string) (*qngg.Value, error) {
	if m.reg.disableESM {
		return nil, ErrESMDisabled
	}

	if ctx == nil {
		ctx = context.Background()
	}

	res, err := m.reg.resolve(id, "", modeESM)
	if err != nil {
		return nil, err
	}

	return m.importCanonical(ctx, res.id, false)
}

// EvalModule evaluates code as an ES module (applying the registry's
// Transformer if configured), awaits top-level await and pending jobs, and
// returns its module namespace object. An optional filename sets the module's
// name for stack traces and relative imports (defaulting to "<module>"). The
// caller owns the returned *qngg.Value and must call Free() when done.
func (m *ModuleSystem) EvalModule(ctx context.Context, code string, filename ...string) (*qngg.Value, error) {
	if m.reg.disableESM {
		return nil, ErrESMDisabled
	}

	name := "<module>"

	if len(filename) > 0 {
		if filename[0] == "" {
			return nil, qngg.ErrInvalidFileName
		}

		name = filename[0]
	}

	if ctx == nil {
		ctx = context.Background()
	}

	canonical := m.canonicalEvalFilename(name)

	transformed, err := m.transformCode(canonical, code)
	if err != nil {
		return nil, err
	}

	transformed = stripBOMAndShebang(transformed)

	m.activeESM[canonical] = true
	defer delete(m.activeESM, canonical)

	ns, err := m.rt.EvalModuleNamespace(ctx, transformed, qngg.WithFilename(canonical))
	if err != nil {
		return nil, err //nolint:wrapcheck // preserve *qngg.Error directly
	}

	return ns, nil
}

func (m *ModuleSystem) canonicalEvalFilename(filename string) string {
	filename = strings.ReplaceAll(filename, "\\", "/")
	if strings.HasPrefix(filename, "<") || strings.HasPrefix(filename, "/") || m.reg.baseDir == "" {
		return path.Clean(filename)
	}

	if strings.HasPrefix(filename, m.reg.baseDir+"/") {
		return path.Clean(filename)
	}

	return joinVirtualPath(m.reg.baseDir, filename)
}

func (m *ModuleSystem) installJSState() error {
	ctx := context.Background()

	initFn, err := m.rt.Eval(ctx, fmt.Sprintf(`
		(function(bridge, enableCJS) {
			const sym = Symbol.for(%q);
			let state = globalThis[sym];
			if (!state) {
				state = {
					cache: Object.create(null),
					interop: Object.create(null),
					bridge: bridge,
					makeRequire: null,
				};
				Object.defineProperty(globalThis, sym, {
					value: state,
					writable: true,
					enumerable: false,
					configurable: true,
				});
			} else {
				state.bridge = bridge;
			}
			state.makeRequire = function(parentPath) {
				function require(id) {
					if (!state.bridge) {
						throw new Error("module registry is detached");
					}
					return state.bridge.require(id, parentPath);
				}
				require.resolve = function(id) {
					if (!state.bridge) {
						throw new Error("module registry is detached");
					}
					return state.bridge.resolve(id, parentPath);
				};
				require.cache = state.cache;
				return require;
			};
			if (enableCJS) {
				globalThis.require = state.makeRequire("");
			}
		})
	`, stateSymbolName), qngg.WithFilename("<registry:init>"))
	if err != nil {
		return fmt.Errorf("registry init: %w", err)
	}
	defer initFn.Free()

	var bridge *qngg.Value
	if !m.reg.disableCJS {
		bridge, err = m.newBridgeObject()
		if err != nil {
			return err
		}
		defer bridge.Free()
	}

	res, err := initFn.Call(ctx, nil, bridge, !m.reg.disableCJS)
	if err != nil {
		return fmt.Errorf("registry init call: %w", err)
	}

	res.Free()

	return nil
}

func (m *ModuleSystem) newBridgeObject() (*qngg.Value, error) {
	bridge := m.rt.NewObject()

	reqFn := m.rt.NewFunction(func(call *qngg.FunctionCall) (*qngg.Value, error) {
		idArg := call.Arg(0)
		if !idArg.IsString() {
			return nil, &qngg.Error{
				Name:    "TypeError",
				Message: "The \"id\" argument must be of type string",
			}
		}

		parentPath := ""
		if pArg := call.Arg(1); pArg.IsString() {
			parentPath = pArg.String()
		}

		return m.requireFrom(call.Context(), idArg.String(), parentPath)
	})
	if err := bridge.Set("require", reqFn); err != nil {
		reqFn.Free()
		bridge.Free()

		return nil, fmt.Errorf("registry bridge require: %w", err)
	}

	reqFn.Free()

	resolveFn := m.rt.NewFunction(func(call *qngg.FunctionCall) (*qngg.Value, error) {
		idArg := call.Arg(0)
		if !idArg.IsString() {
			return nil, &qngg.Error{
				Name:    "TypeError",
				Message: "The \"id\" argument must be of type string",
			}
		}

		parentPath := ""
		if pArg := call.Arg(1); pArg.IsString() {
			parentPath = pArg.String()
		}

		res, err := m.reg.resolve(idArg.String(), parentPath, modeCJS)
		if err != nil {
			return nil, err
		}

		return m.rt.NewString(res.id), nil
	})
	if err := bridge.Set("resolve", resolveFn); err != nil {
		resolveFn.Free()
		bridge.Free()

		return nil, fmt.Errorf("registry bridge resolve: %w", err)
	}

	resolveFn.Free()

	return bridge, nil
}

// getStateObject returns an owned reference to globalThis[Symbol.for("qngg.registry.state")].
func (m *ModuleSystem) getStateObject(ctx context.Context) (*qngg.Value, error) {
	state, err := m.rt.Eval(
		ctx,
		fmt.Sprintf(`globalThis[Symbol.for(%q)]`, stateSymbolName),
		qngg.WithFilename("<registry:state>"),
	)
	if err != nil {
		return nil, fmt.Errorf("registry state lookup: %w", err)
	}

	if state.IsUndefined() || state.IsNull() {
		state.Free()

		return nil, errors.New("registry is not enabled on this runtime")
	}

	return state, nil
}

func (m *ModuleSystem) getCachedExports(ctx context.Context, id string) (*qngg.Value, bool, error) {
	state, err := m.getStateObject(ctx)
	if err != nil {
		return nil, false, err
	}
	defer state.Free()

	cache, err := state.Get("cache")
	if err != nil {
		return nil, false, fmt.Errorf("registry get cache: %w", err)
	}
	defer cache.Free()

	has, err := cache.Has(id)
	if err != nil {
		return nil, false, fmt.Errorf("registry check cache: %w", err)
	}

	if !has {
		return nil, false, nil
	}

	modObj, err := cache.Get(id)
	if err != nil {
		return nil, false, fmt.Errorf("registry get cached module: %w", err)
	}
	defer modObj.Free()

	if modObj.IsUndefined() || modObj.IsNull() {
		return nil, false, nil
	}

	exports, err := modObj.Get("exports")
	if err != nil {
		return nil, false, fmt.Errorf("registry get cached exports: %w", err)
	}

	return exports, true, nil
}

func (m *ModuleSystem) deleteCacheEntry(ctx context.Context, id string) {
	state, err := m.getStateObject(ctx)
	if err != nil {
		return
	}
	defer state.Free()

	cache, err := state.Get("cache")
	if err != nil {
		return
	}
	defer cache.Free()

	_, _ = cache.Delete(id)
}

func (m *ModuleSystem) setInteropExports(ctx context.Context, id string, exports *qngg.Value) error {
	state, err := m.getStateObject(ctx)
	if err != nil {
		return err
	}
	defer state.Free()

	interop, err := state.Get("interop")
	if err != nil {
		return fmt.Errorf("registry get interop: %w", err)
	}
	defer interop.Free()

	if err := interop.Set(id, exports); err != nil {
		return fmt.Errorf("registry set interop %s: %w", id, err)
	}

	return nil
}

func (m *ModuleSystem) requireFrom(ctx context.Context, id, parentPath string) (*qngg.Value, error) {
	res, err := m.reg.resolve(id, parentPath, modeCJS)
	if err != nil {
		return nil, err
	}

	if res.isQJS {
		if m.reg.disableESM {
			return nil, ErrESMDisabled
		}

		return m.requireESM(ctx, res.id)
	}

	if exports, ok, err := m.getCachedExports(ctx, res.id); err != nil {
		return nil, err
	} else if ok {
		return exports, nil
	}

	if res.isNative {
		return m.loadNativeExports(ctx, res.id)
	}

	rawData, err := m.reg.readFile(res.id)
	if err != nil {
		return nil, err
	}

	format, transformed, err := m.detectFormatAndTransform(res.id, rawData, modeCJS)
	if err != nil {
		return nil, err
	}

	switch format {
	case formatJSON:
		return m.loadJSONExports(ctx, res.id, rawData)
	case formatESM:
		if m.reg.disableESM {
			return nil, ErrESMDisabled
		}

		return m.requireESM(ctx, res.id)
	default:
		return m.execCJSModule(ctx, res.id, transformed)
	}
}

func (m *ModuleSystem) loadNativeExports(ctx context.Context, name string) (*qngg.Value, error) {
	if exports, ok, err := m.getCachedExports(ctx, name); err != nil {
		return nil, err
	} else if ok {
		return exports, nil
	}

	loader, ok := m.reg.lookupNative(name)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrModuleNotFound, name)
	}

	modObj, exportsObj, err := m.createAndCacheModule(ctx, name, "")
	if err != nil {
		return nil, err
	}

	exportsObj.Free()

	defer modObj.Free()

	if err := loader(m.rt, modObj); err != nil {
		m.deleteCacheEntry(ctx, name)

		return nil, err
	}

	if err := modObj.Set("loaded", true); err != nil {
		return nil, fmt.Errorf("registry mark native loaded: %w", err)
	}

	exports, err := modObj.Get("exports")
	if err != nil {
		return nil, fmt.Errorf("registry read native exports: %w", err)
	}

	return exports, nil
}

func (m *ModuleSystem) loadJSONExports(ctx context.Context, id string, rawData []byte) (*qngg.Value, error) {
	if exports, ok, err := m.getCachedExports(ctx, id); err != nil {
		return nil, err
	} else if ok {
		return exports, nil
	}

	parsed, err := m.rt.ParseJSON(strings.TrimPrefix(string(rawData), "\uFEFF"))
	if err != nil {
		return nil, err //nolint:wrapcheck // preserve SyntaxError *qngg.Error
	}

	modObj, initialExports, err := m.createAndCacheModule(ctx, id, dirnameOf(id))
	if err != nil {
		parsed.Free()

		return nil, err
	}

	initialExports.Free()

	defer modObj.Free()

	if err := modObj.Set("exports", parsed); err != nil {
		parsed.Free()
		m.deleteCacheEntry(ctx, id)

		return nil, fmt.Errorf("registry set json exports: %w", err)
	}

	_ = modObj.Set("loaded", true)

	return parsed, nil
}

func (m *ModuleSystem) execCJSModule(ctx context.Context, id, code string) (*qngg.Value, error) {
	dirName := dirnameOf(id)

	modObj, exportsObj, err := m.createAndCacheModule(ctx, id, dirName)
	if err != nil {
		return nil, err
	}
	defer modObj.Free()
	defer exportsObj.Free()

	modRequire, err := modObj.Get("require")
	if err != nil {
		m.deleteCacheEntry(ctx, id)

		return nil, fmt.Errorf("registry get module require: %w", err)
	}
	defer modRequire.Free()

	// Keep the directive outside the function so Eval can consume it.
	body, _ := sourcemap.Split(code)

	wrapped := "(function(exports, require, module, __filename, __dirname) {" + stripBOMAndShebang(body) + "\n})"
	if len(body) != len(code) {
		wrapped += "\n" + code[len(body):]
	}

	wrapperFn, err := m.rt.Eval(ctx, wrapped, qngg.WithFilename(id))
	if err != nil {
		m.deleteCacheEntry(ctx, id)

		return nil, err //nolint:wrapcheck // preserve *qngg.Error with filename and stack
	}
	defer wrapperFn.Free()

	callRes, err := wrapperFn.Call(ctx, exportsObj, exportsObj, modRequire, modObj, id, dirName)
	if err != nil {
		m.deleteCacheEntry(ctx, id)

		return nil, err //nolint:wrapcheck // preserve *qngg.Error with filename and stack
	}

	callRes.Free()

	if err := modObj.Set("loaded", true); err != nil {
		return nil, fmt.Errorf("registry mark loaded: %w", err)
	}

	finalExports, err := modObj.Get("exports")
	if err != nil {
		return nil, fmt.Errorf("registry read module.exports: %w", err)
	}

	return finalExports, nil
}

func (m *ModuleSystem) createAndCacheModule(ctx context.Context, id, dirName string) (*qngg.Value, *qngg.Value, error) {
	state, err := m.getStateObject(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer state.Free()

	cache, err := state.Get("cache")
	if err != nil {
		return nil, nil, fmt.Errorf("registry get cache: %w", err)
	}
	defer cache.Free()

	makeReq, err := state.Get("makeRequire")
	if err != nil {
		return nil, nil, fmt.Errorf("registry get makeRequire: %w", err)
	}
	defer makeReq.Free()

	modRequire, err := makeReq.Call(ctx, nil, id)
	if err != nil {
		return nil, nil, fmt.Errorf("registry makeRequire(%s): %w", id, err)
	}
	defer modRequire.Free()

	modObj := m.rt.NewObject()
	exportsObj := m.rt.NewObject()

	cleanup := func() {
		exportsObj.Free()
		modObj.Free()
	}

	if err := modObj.Set("id", id); err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("registry set module.id: %w", err)
	}

	if err := modObj.Set("filename", id); err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("registry set module.filename: %w", err)
	}

	if err := modObj.Set("path", dirName); err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("registry set module.path: %w", err)
	}

	if err := modObj.Set("exports", exportsObj); err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("registry set module.exports: %w", err)
	}

	if err := modObj.Set("loaded", false); err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("registry set module.loaded: %w", err)
	}

	if err := modObj.Set("require", modRequire); err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("registry set module.require: %w", err)
	}

	if err := cache.Set(id, modObj); err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("registry cache module %s: %w", id, err)
	}

	return modObj, exportsObj, nil
}

func (m *ModuleSystem) requireESM(ctx context.Context, canonicalID string) (*qngg.Value, error) {
	if m.inLoadESM > 0 && m.isCircularESM(canonicalID) {
		return nil, fmt.Errorf("%w: %q", ErrCircularESM, canonicalID)
	}

	if m.hasAsyncESM(canonicalID, nil) {
		return nil, fmt.Errorf("%w: %s", ErrAsyncModule, canonicalID)
	}

	m.syncRequiring++
	ns, err := m.importCanonical(ctx, canonicalID, true)
	m.syncRequiring--

	if err != nil {
		if errors.Is(err, ErrAsyncModule) {
			m.asyncESM[canonicalID] = true
		}

		return nil, err
	}

	// Cache the live ESM namespace object in require.cache so subsequent
	// require() calls hit the cache directly.
	modObj, initialExports, cacheErr := m.createAndCacheModule(ctx, canonicalID, dirnameOf(canonicalID))
	if cacheErr == nil {
		initialExports.Free()

		_ = modObj.Set("exports", ns)
		_ = modObj.Set("loaded", true)

		modObj.Free()
	}

	return ns, nil
}

// isCircularESM reports whether canonicalID is currently an ancestor of the
// module being resolved inside loadESM (either directly active or reaching the
// currently-loading module through esmDeps).
func (m *ModuleSystem) isCircularESM(canonicalID string) bool {
	if m.activeESM[canonicalID] {
		return true
	}

	for _, current := range m.loadingStack {
		if current == canonicalID || m.esmReaches(canonicalID, current, nil) {
			return true
		}
	}

	return false
}

func (m *ModuleSystem) esmReaches(from, target string, visited map[string]bool) bool {
	deps := m.esmDeps[from]
	if len(deps) == 0 {
		return false
	}

	if deps[target] {
		return true
	}

	if visited == nil {
		visited = make(map[string]bool)
	}

	if visited[from] {
		return false
	}

	visited[from] = true

	for dep := range deps {
		if m.esmReaches(dep, target, visited) {
			return true
		}
	}

	return false
}

func (m *ModuleSystem) hasAsyncESM(id string, visited map[string]bool) bool {
	if m.asyncESM[id] {
		return true
	}

	deps := m.esmDeps[id]
	if len(deps) == 0 {
		return false
	}

	if visited == nil {
		visited = make(map[string]bool)
	}

	if visited[id] {
		return false
	}

	visited[id] = true

	for dep := range deps {
		if m.hasAsyncESM(dep, visited) {
			return true
		}
	}

	return false
}

func (m *ModuleSystem) recordESMDep(base, dep string) {
	if base == "" || strings.HasPrefix(base, "<") {
		return
	}

	deps := m.esmDeps[base]
	if deps == nil {
		deps = make(map[string]bool)
		m.esmDeps[base] = deps
	}

	deps[dep] = true
}

func (m *ModuleSystem) importCanonical(ctx context.Context, canonicalID string, syncOnly bool) (*qngg.Value, error) {
	quotedID, err := json.Marshal(canonicalID)
	if err != nil {
		return nil, fmt.Errorf("registry marshal module id: %w", err)
	}

	m.wrapperSeq++
	wrapperName := fmt.Sprintf("<require-esm:%d>", m.wrapperSeq)
	wrapperSrc := fmt.Sprintf("import * as __ns from %s;\nexport default __ns;\n", quotedID)

	m.activeESM[canonicalID] = true
	defer delete(m.activeESM, canonicalID)

	var wrapperNS *qngg.Value
	if syncOnly {
		wrapperNS, err = m.rt.EvalModuleNamespaceSync(ctx, wrapperSrc, qngg.WithFilename(wrapperName))
	} else {
		wrapperNS, err = m.rt.EvalModuleNamespace(ctx, wrapperSrc, qngg.WithFilename(wrapperName))
	}

	if err != nil {
		if syncOnly && strings.Contains(err.Error(), "ERR_REQUIRE_ASYNC_MODULE") {
			return nil, fmt.Errorf("%w: %s", ErrAsyncModule, canonicalID)
		}

		return nil, err //nolint:wrapcheck // preserve *qngg.Error
	}

	defer wrapperNS.Free()

	targetNS, err := wrapperNS.Get(defaultKey)
	if err != nil {
		return nil, fmt.Errorf("registry read imported namespace: %w", err)
	}

	return targetNS, nil
}

// normalizeESM is the host QuickJS module specifier normalizer.
func (m *ModuleSystem) normalizeESM(_ context.Context, base, specifier string) (string, error) {
	if strings.HasPrefix(specifier, "qjs:") {
		return specifier, nil
	}

	// Internal wrappers pass an already-canonical ID.
	if strings.HasPrefix(base, "<require-esm:") {
		return specifier, nil
	}

	res, err := m.reg.resolve(specifier, base, modeESM)
	if err != nil {
		if errors.Is(err, ErrModuleNotFound) && !isExportBlocked(err) {
			// Fall back to default normalization so pre-loaded modules
			// (Runtime.LoadModule) and optional Config.CWD / Config.FS continue
			// to work seamlessly.
			return "", fs.ErrNotExist
		}

		return "", err
	}

	m.recordESMDep(base, res.id)

	if m.syncRequiring > 0 && m.hasAsyncESM(res.id, nil) {
		if base != "" && !strings.HasPrefix(base, "<") {
			m.asyncESM[base] = true
		}

		return "", fmt.Errorf("%w: %s", ErrAsyncModule, res.id)
	}

	return res.id, nil
}

// loadESM is the host QuickJS ES module loader.
func (m *ModuleSystem) loadESM(ctx context.Context, moduleName, attrType string) (string, error) {
	m.inLoadESM++
	m.loadingStack = append(m.loadingStack, moduleName)

	defer func() {
		m.loadingStack = m.loadingStack[:len(m.loadingStack)-1]
		m.inLoadESM--
	}()

	// Explicit `{ type: "json" }` imports MUST strictly load raw JSON text and
	// never execute JavaScript (CJS/ESM/native) or apply code transformers.
	// QJS_ModuleLoader parses the returned text with JS_ParseJSON.
	if attrType == "json" {
		rawData, err := m.reg.readFile(moduleName)
		if err != nil {
			if isNotExist(err) {
				return "", fmt.Errorf("%w: %w: %q", fs.ErrNotExist, ErrModuleNotFound, moduleName)
			}

			return "", err
		}

		return strings.TrimPrefix(string(rawData), "\uFEFF"), nil
	}

	// 1. Native Go module.
	if _, ok := m.reg.lookupNative(moduleName); ok {
		exports, err := m.loadNativeExports(ctx, moduleName)
		if err != nil {
			return "", err
		}
		defer exports.Free()

		return m.buildInteropFacade(ctx, moduleName, exports, true)
	}

	// 2. File from SourceLoader / fs.FS.
	rawData, err := m.reg.readFile(moduleName)
	if err != nil {
		if isNotExist(err) {
			return "", fmt.Errorf("%w: %w: %q", fs.ErrNotExist, ErrModuleNotFound, moduleName)
		}

		return "", err
	}

	format, transformed, err := m.detectFormatAndTransform(moduleName, rawData, modeESM)
	if err != nil {
		return "", err
	}

	switch format {
	case formatJSON:
		return m.loadJSONForESM(ctx, moduleName, rawData)
	case formatCJS:
		return m.loadCJSForESM(ctx, moduleName, transformed)
	default:
		cleanCode := stripBOMAndShebang(transformed)
		if hasTopLevelAwait(cleanCode) {
			m.asyncESM[moduleName] = true
			if m.syncRequiring > 0 {
				return "", fmt.Errorf("%w: %s", ErrAsyncModule, moduleName)
			}
		}

		return cleanCode, nil
	}
}

func (m *ModuleSystem) loadJSONForESM(ctx context.Context, moduleName string, rawData []byte) (string, error) {
	exports, err := m.loadJSONExports(ctx, moduleName, rawData)
	if err != nil {
		return "", err
	}
	defer exports.Free()

	return m.buildInteropFacade(ctx, moduleName, exports, false)
}

func (m *ModuleSystem) loadCJSForESM(ctx context.Context, moduleName, transformed string) (string, error) {
	if m.reg.disableCJS {
		return "", ErrCJSDisabled
	}

	var (
		exports *qngg.Value
		err     error
	)

	cached, ok, cacheErr := m.getCachedExports(ctx, moduleName)
	if cacheErr != nil {
		return "", cacheErr
	}

	if ok {
		exports = cached
	} else {
		exports, err = m.execCJSModule(ctx, moduleName, transformed)
		if err != nil {
			return "", err
		}
	}

	defer exports.Free()

	return m.buildInteropFacade(ctx, moduleName, exports, true)
}

func (m *ModuleSystem) buildInteropFacade(
	ctx context.Context, id string, exports *qngg.Value, namedExports bool,
) (string, error) {
	if err := m.setInteropExports(ctx, id, exports); err != nil {
		return "", err
	}

	var keys []string

	if namedExports && exports.IsObject() && !exports.IsArray() {
		var err error

		keys, err = exports.Keys()
		if err != nil {
			return "", fmt.Errorf("registry inspect exports of %s: %w", id, err)
		}
	}

	return formatESMFacadeSource(id, keys)
}

func formatESMFacadeSource(id string, exportKeys []string) (string, error) {
	quotedID, err := json.Marshal(id)
	if err != nil {
		return "", fmt.Errorf("registry marshal id %q: %w", id, err)
	}

	var b strings.Builder

	fmt.Fprintf(&b, "const __m = globalThis[Symbol.for(%q)].interop[%s];\n", stateSymbolName, quotedID)
	b.WriteString("export default __m;\n")

	idx := 0

	for _, key := range exportKeys {
		if key == defaultKey {
			continue
		}

		quotedKey, err := json.Marshal(key)
		if err != nil {
			return "", fmt.Errorf("registry marshal export key %q: %w", key, err)
		}

		if isValidExportIdent(key) {
			fmt.Fprintf(&b, "let __e%d; try { __e%d = __m[%s]; } catch {} export { __e%d as %s };\n",
				idx, idx, quotedKey, idx, key)
		} else {
			fmt.Fprintf(&b, "let __e%d; try { __e%d = __m[%s]; } catch {} export { __e%d as %s };\n",
				idx, idx, quotedKey, idx, quotedKey)
		}

		idx++
	}

	return b.String(), nil
}

func (m *ModuleSystem) detectFormatAndTransform(
	id string, rawData []byte, mode resolveMode,
) (moduleFormat, string, error) {
	ext := strings.ToLower(path.Ext(id))
	if ext == ".json" {
		return formatJSON, "", nil
	}

	transformed, err := m.transformCode(id, string(rawData))
	if err != nil {
		return formatCJS, "", err
	}

	switch ext {
	case ".mjs", ".mts":
		return formatESM, transformed, nil
	case ".cjs", ".cts":
		return formatCJS, transformed, nil
	}

	pkgType, err := m.reg.nearestPackageType(id)
	if err != nil {
		return formatCJS, "", err
	}

	if pkgType == "module" {
		return formatESM, transformed, nil
	}

	if pkgType == "commonjs" {
		return formatCJS, transformed, nil
	}

	if hasESMSyntax(transformed) {
		return formatESM, transformed, nil
	}

	if mode == modeESM {
		if !m.reg.disableCJS && hasCJSMarkers(transformed) {
			return formatCJS, transformed, nil
		}

		return formatESM, transformed, nil
	}

	return formatCJS, transformed, nil
}

func (m *ModuleSystem) transformCode(id, src string) (string, error) {
	if m.reg.transformer == nil {
		return src, nil
	}

	out, err := m.reg.transformer(id, src)
	if err != nil {
		return "", err
	}

	return out, nil
}

func dirnameOf(id string) string {
	dir := path.Dir(id)
	if dir == "." {
		return ""
	}

	return dir
}
