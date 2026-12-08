package aot

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"runtime"
	"strings"

	"github.com/ironpark/qngg/aot/internal/wasmgen"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// errABIMismatch is wrapped by every checkModuleABI failure.
var errABIMismatch = errors.New("aot: module ABI does not match manifest")

// checkModuleABI verifies that mod declares exactly the imports and exports
// described by m and the fixed wasmgen layout: the imports of m, in order,
// all functions from wasmgen.ImportModule; and as exports one memory
// wasmgen.ExportMemory with limits {1, wasmgen.MaxPages} (32-bit, unshared),
// two mutable i32 globals wasmgen.ExportHeap and wasmgen.ExportBail, the
// function wasmgen.ExportEnter with wasmgen.EnterSig, and one function per
// m.Funcs with its signature — nothing else.
func checkModuleABI(mod *wasmtime.Module, m *wasmgen.Manifest) error {
	if err := checkABIImports(mod.Imports(), m.Imports); err != nil {
		return err
	}

	return checkABIExports(mod.Exports(), m.Funcs)
}

func checkABIImports(imports []*wasmtime.ImportType, want []wasmgen.Import) error {
	if len(imports) != len(want) {
		return fmt.Errorf("%w: %d imports, want %d", errABIMismatch, len(imports), len(want))
	}

	for i, imp := range imports {
		w := want[i]

		name := imp.Name()
		if imp.Module() != wasmgen.ImportModule || name == nil || *name != w.Name {
			got := "<nil>"
			if name != nil {
				got = *name
			}

			return fmt.Errorf("%w: import %d is %q.%q, want %q.%q",
				errABIMismatch, i, imp.Module(), got, wasmgen.ImportModule, w.Name)
		}

		ft := imp.Type().FuncType()
		if ft == nil {
			return fmt.Errorf("%w: import %q is not a function", errABIMismatch, w.Name)
		}

		if err := checkABIFunc(ft, w.Sig); err != nil {
			return fmt.Errorf("%w: import %q: %w", errABIMismatch, w.Name, err)
		}
	}

	return nil
}

type abiExportKind uint8

const (
	abiExportMemory abiExportKind = iota + 1
	abiExportGlobal
	abiExportTable
	abiExportFunc
)

func checkABIExports(exports []*wasmtime.ExportType, funcs []wasmgen.FuncExport) error {
	type expected struct {
		kind abiExportKind
		sig  wasmgen.FuncSig
		seen bool
	}

	want := make(map[string]*expected, 4+len(funcs))
	want[wasmgen.ExportMemory] = &expected{kind: abiExportMemory}
	want[wasmgen.ExportHeap] = &expected{kind: abiExportGlobal}
	want[wasmgen.ExportBail] = &expected{kind: abiExportGlobal}
	want[wasmgen.ExportEnter] = &expected{kind: abiExportFunc, sig: wasmgen.EnterSig()}

	for _, f := range funcs {
		if _, dup := want[f.Name]; dup {
			return fmt.Errorf("%w: manifest declares export %q twice", errABIMismatch, f.Name)
		}

		want[f.Name] = &expected{kind: abiExportFunc, sig: f.Sig}
	}

	if len(exports) != len(want) {
		return fmt.Errorf("%w: %d exports, want %d", errABIMismatch, len(exports), len(want))
	}

	for _, exp := range exports {
		name := exp.Name()

		w, ok := want[name]
		if !ok {
			return fmt.Errorf("%w: unexpected export %q", errABIMismatch, name)
		}

		if w.seen {
			return fmt.Errorf("%w: duplicate export %q", errABIMismatch, name)
		}

		w.seen = true

		var err error

		switch w.kind {
		case abiExportMemory:
			err = checkABIMemory(exp.Type().MemoryType())
		case abiExportGlobal:
			err = checkABIGlobal(exp.Type().GlobalType())
		case abiExportFunc:
			ft := exp.Type().FuncType()
			if ft == nil {
				err = errors.New("not a function")
			} else {
				err = checkABIFunc(ft, w.sig)
			}
		}

		if err != nil {
			return fmt.Errorf("%w: export %q: %w", errABIMismatch, name, err)
		}
	}

	// len(exports) == len(want) and no export was seen twice, so every
	// expected export is present.
	return nil
}

func checkABIMemory(mt *wasmtime.MemoryType) error {
	if mt == nil {
		return errors.New("not a memory")
	}

	hasMax, maxPages := mt.Maximum()
	if mt.Minimum() != 1 || !hasMax || maxPages != wasmgen.MaxPages || mt.Is64() || mt.IsShared() {
		return fmt.Errorf("memory limits {min %d, max %d (declared %t), 64-bit %t, shared %t}, want {1, %d}",
			mt.Minimum(), maxPages, hasMax, mt.Is64(), mt.IsShared(), wasmgen.MaxPages)
	}

	return nil
}

func checkABIGlobal(gt *wasmtime.GlobalType) error {
	if gt == nil {
		return errors.New("not a global")
	}

	if k := gt.Content().Kind(); k != wasmtime.KindI32 || !gt.Mutable() {
		return fmt.Errorf("global is %s (mutable %t), want mutable i32", abiValKindName(k), gt.Mutable())
	}

	return nil
}

func checkABIFunc(ft *wasmtime.FuncType, sig wasmgen.FuncSig) error {
	params, results := ft.Params(), ft.Results()
	if !abiValTypesMatch(params, sig.Params) || !abiValTypesMatch(results, sig.Results) {
		return fmt.Errorf("signature %s -> %s, want %s -> %s",
			abiValTypeNames(params), abiValTypeNames(results), abiSigNames(sig.Params), abiSigNames(sig.Results))
	}

	return nil
}

func abiValTypesMatch(got []*wasmtime.ValType, want []wasmgen.ValType) bool {
	if len(got) != len(want) {
		return false
	}

	for i, g := range got {
		k, ok := wasmValKind(want[i])
		if !ok || g.Kind() != k {
			return false
		}
	}

	return true
}

// wasmValKind maps a manifest value type to Wasmtime's; ok is false for a
// value type the contract does not define.
func wasmValKind(t wasmgen.ValType) (wasmtime.ValKind, bool) {
	switch t {
	case wasmgen.I32:
		return wasmtime.KindI32, true
	case wasmgen.I64:
		return wasmtime.KindI64, true
	case wasmgen.F32:
		return wasmtime.KindF32, true
	case wasmgen.F64:
		return wasmtime.KindF64, true
	default:
		return 0, false
	}
}

// abiValKindName formats k without wasmtime.ValKind.String, which panics on
// kinds it does not know.
func abiValKindName(k wasmtime.ValKind) string {
	switch k {
	case wasmtime.KindI32:
		return "i32"
	case wasmtime.KindI64:
		return "i64"
	case wasmtime.KindF32:
		return "f32"
	case wasmtime.KindF64:
		return "f64"
	case wasmtime.KindExternref:
		return "externref"
	case wasmtime.KindFuncref:
		return "funcref"
	default:
		return fmt.Sprintf("valkind(%d)", uint8(k))
	}
}

func abiValTypeNames(ts []*wasmtime.ValType) string {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = abiValKindName(t.Kind())
	}

	return "(" + strings.Join(names, " ") + ")"
}

func abiSigNames(ts []wasmgen.ValType) string {
	names := make([]string, len(ts))
	for i, t := range ts {
		if k, ok := wasmValKind(t); ok {
			names[i] = abiValKindName(k)
		} else {
			names[i] = fmt.Sprintf("valtype(%d)", uint8(t))
		}
	}

	return "(" + strings.Join(names, " ") + ")"
}

// cacheKeyDomain separates cache keys from every other use of SHA-256.
const cacheKeyDomain = "qngg-aot-cache-v1"

// cacheKeyFor derives the cache key of the native artifact compiled from
// wasm. profile describes every engine setting that affects code generation;
// together with the Wasmtime version and host OS/architecture it ensures
// that an artifact is only reused by an engine that produces the same code.
// Every field is length-prefixed, so distinct inputs cannot collide by
// shifting bytes between fields.
func cacheKeyFor(wasm []byte, profile string, m *wasmgen.Manifest) CacheKey {
	mh := manifestHash(m)

	h := sha256.New()
	h.Write([]byte(cacheKeyDomain))
	hashField(h, []byte(wasmtime.Version))
	hashField(h, []byte(runtime.GOOS))
	hashField(h, []byte(runtime.GOARCH))
	hashField(h, []byte(profile))
	hashField(h, mh[:])
	hashField(h, wasm)

	var key CacheKey
	h.Sum(key[:0])

	return key
}

// manifestHash is SHA-256 over a canonical, fully length-prefixed encoding
// of m and the fixed layout constants of the wasmgen contract.
func manifestHash(m *wasmgen.Manifest) [sha256.Size]byte {
	h := sha256.New()
	h.Write([]byte("qngg-aot-manifest-v2"))
	hashField(h, []byte(wasmgen.ImportModule))
	hashField(h, []byte(wasmgen.ExportMemory))
	hashField(h, []byte(wasmgen.ExportHeap))
	hashField(h, []byte(wasmgen.ExportBail))
	hashField(h, []byte(wasmgen.ExportEnter))
	hashSig(h, wasmgen.EnterSig())
	hashUint(h, wasmgen.MaxPages)
	hashUint(h, wasmgen.HeapBase)

	hashUint(h, uint64(len(m.Imports)))

	for _, imp := range m.Imports {
		hashField(h, []byte(imp.Name))
		hashSig(h, imp.Sig)
	}

	hashUint(h, uint64(len(m.Funcs)))

	for _, f := range m.Funcs {
		hashField(h, []byte(f.Name))
		hashUint(h, uint64(int64(f.Index)))
		hashSig(h, f.Sig)
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])

	return sum
}

func hashSig(h hash.Hash, sig wasmgen.FuncSig) {
	hashUint(h, uint64(len(sig.Params)))

	for _, t := range sig.Params {
		h.Write([]byte{byte(t)})
	}

	hashUint(h, uint64(len(sig.Results)))

	for _, t := range sig.Results {
		h.Write([]byte{byte(t)})
	}
}

func hashUint(h hash.Hash, v uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	h.Write(b[:])
}

func hashField(h hash.Hash, b []byte) {
	hashUint(h, uint64(len(b)))
	h.Write(b)
}

// abiStage is the InternalError stage of a freshly compiled module whose
// imports or exports do not match its manifest.
const abiStage = "abi"

// loadModule returns the compiled Wasmtime module for wasm, whose ABI is m.
//
// With a cache, an artifact stored under cacheKeyFor(wasm, profile, m) is
// deserialized from memory (never from a file path) and used only if its
// imports and exports match m exactly; otherwise it is closed and treated as
// a miss. On a miss wasm is compiled, checked against m as well — a mismatch
// there is a compiler bug, reported as an *InternalError with Stage "abi" —
// and its serialized form is stored best effort. Cache failures never make
// loadModule fail; a cache implementing cacheErrorReporter is told about
// them. profile must identify the configuration of eng.
func loadModule(
	eng *wasmtime.Engine,
	cache Cache,
	profile string,
	wasm []byte,
	m *wasmgen.Manifest,
) (mod *wasmtime.Module, hit bool, err error) {
	var key CacheKey

	if cache != nil {
		key = cacheKeyFor(wasm, profile, m)

		cached, cacheErr := loadCached(eng, cache, key, m)
		if cacheErr == nil {
			return cached, true, nil
		}

		if !errors.Is(cacheErr, errCacheMiss) {
			reportCacheError(cache, cacheErr)
		}
	}

	mod, err = wasmtime.NewModule(eng, wasm)
	if err != nil {
		return nil, false, &InternalError{Stage: wasmtimeStage, Cause: err}
	}

	if err := checkModuleABI(mod, m); err != nil {
		mod.Close()

		return nil, false, &InternalError{Stage: abiStage, Cause: err}
	}

	if cache != nil {
		if artifact, err := mod.Serialize(); err != nil {
			reportCacheError(cache, fmt.Errorf("aot: cache: serialize: %w", err))
		} else {
			cache.Put(key, artifact)
		}
	}

	return mod, false, nil
}

// errCacheMiss is returned by loadCached when the cache has no artifact.
var errCacheMiss = errors.New("aot: cache miss")

func loadCached(eng *wasmtime.Engine, cache Cache, key CacheKey, m *wasmgen.Manifest) (*wasmtime.Module, error) {
	payload, ok := cache.Get(key)
	if !ok {
		return nil, errCacheMiss
	}

	mod, err := wasmtime.NewModuleDeserialize(eng, payload)
	if err != nil {
		return nil, fmt.Errorf("%w: deserialize: %w", errCacheArtifact, err)
	}

	if err := checkModuleABI(mod, m); err != nil {
		mod.Close()

		return nil, fmt.Errorf("%w: %w", errCacheArtifact, err)
	}

	return mod, nil
}

func reportCacheError(cache Cache, err error) {
	if r, ok := cache.(cacheErrorReporter); ok {
		r.reportCacheError(err)
	}
}
