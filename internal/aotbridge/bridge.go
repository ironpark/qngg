// Package aotbridge connects qngg.Runtime's internal Wasmtime store, instance,
// indirect function table, and QuickJS AOT C exports to package aot and its
// internal compilers without exposing unstable Wasmtime internals on qngg's
// public API.
package aotbridge

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"sync/atomic"

	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// Bridge constants shared between qngg, aot, and internal compilers.
const (
	// DefaultMaxTableSlots is the default per-runtime limit on dynamically
	// allocated __indirect_function_table slots for shared-memory AOT code.
	DefaultMaxTableSlots = 16384

	// QJSImportModule is the Wasmtime linker module name under which qjs.wasm
	// exports (memory and qjs_rt_* slow paths) are exposed to AOT modules.
	QJSImportModule = "qjs"

	// IndirectTableExport is the name of qjs.wasm's exported growable funcref
	// table used for C -> Wasm call_indirect dispatch.
	IndirectTableExport = "__indirect_function_table"

	// ABIVersion is the QJS_GetABIOffsets schema version expected by Go.
	ABIVersion = 1

	// minABIHeaderFields is the fixed header size of QJS_GetABIOffsets:
	// [0]=abi_version, [1]=field_count, [2]=hash_lo, [3]=hash_hi.
	minABIHeaderFields = 4
)

// Standard realm builtin function indices returned by Host.BuiltinFuncs and
// QJS_GetBuiltinFuncs in internal/qjswasm/aot_rt.c.
const (
	BuiltinMathSqrt = iota
	BuiltinMathAbs
	BuiltinMathFloor
	BuiltinMathCeil
	BuiltinMathTrunc
	BuiltinMathMin
	BuiltinMathMax
	BuiltinMathImul
	BuiltinArrayPush
	BuiltinArrayPop
	BuiltinFuncCall
	BuiltinStringCharCodeAt
	BuiltinFuncCount
)

// Sentinel errors returned by the runtime bridge.
var (
	// ErrNotSupported is returned when the loaded qjs.wasm does not export
	// shared-memory AOT hooks (for example, a custom test wasm binary).
	ErrNotSupported = errors.New("aotbridge: qjs.wasm does not support shared-memory AOT")
	// ErrTableCapReached is returned when installing functions would exceed
	// the runtime's configured dynamic table slot cap.
	ErrTableCapReached = errors.New("aotbridge: indirect function table slot cap reached")
	// ErrInvalidTarget is returned when QJS_BindAOTSlot rejects a value that
	// is not a normal bytecode JS function.
	ErrInvalidTarget = errors.New("aotbridge: target is not a bindable JS bytecode function")
	// ErrOutOfMemory is returned when QuickJS fails to allocate IC metadata.
	ErrOutOfMemory = errors.New("aotbridge: out of memory allocating AOT metadata")
	// ErrStaleGeneration is returned when an operation references table slots
	// from before a Snapshot or Restore reset.
	ErrStaleGeneration = errors.New("aotbridge: stale AOT table generation")
	// ErrNoHostResolver is returned when HostFor is called before package qngg
	// has registered its runtime resolver.
	ErrNoHostResolver = errors.New("aotbridge: no runtime host resolver registered")
	// ErrABIMismatch is returned when QJS_GetABIOffsets reports an incompatible
	// version, truncated layout, or invalid hash.
	ErrABIMismatch = errors.New("aotbridge: QJS_GetABIOffsets ABI mismatch")
)

// ABIOffsets holds the dynamic QuickJS-NG C struct offsets, NaN-boxing
// constants, class IDs, and deterministic layout hash reported by
// QJS_GetABIOffsets at runtime startup.
type ABIOffsets struct {
	Version    uint32
	FieldCount uint32
	Hash       uint64
	Raw        []uint32

	// NaN-boxing constants.
	JSValueSize      uint32
	TagFirst         int32
	TagSymbol        int32
	TagString        int32
	TagStringRope    int32
	TagObject        int32
	TagInt           int32
	TagBool          int32
	TagNull          int32
	TagUndefined     int32
	TagUninitialized int32
	TagCatchOffset   int32
	TagException     int32
	TagShortBigInt   int32
	TagFloat64       int32
	Float64TagAddend uint32

	// JSObject layout and bitfields.
	ObjClassID         uint32
	ObjShape           uint32
	ObjProp            uint32
	ObjFastArrayOff    uint32
	ObjFastArrayMask   uint32
	ObjExtensibleOff   uint32
	ObjExtensibleMask  uint32
	ObjIsExoticOff     uint32
	ObjIsExoticMask    uint32
	ObjIsPrototypeOff  uint32
	ObjIsPrototypeMask uint32
	ObjArraySize       uint32
	ObjArrayValues     uint32
	ObjArrayPtr        uint32
	ObjArrayCount      uint32
	ObjTypedArray      uint32
	ObjArrayBuffer     uint32
	ObjFuncBytecode    uint32
	ObjFuncVarRefs     uint32
	ObjFuncHomeObject  uint32

	// Property, shape, closure, bytecode, context, runtime, buffer, and IC layout.
	PropertySize            uint32
	PropertyValue           uint32
	ShapeProto              uint32
	ShapeID                 uint32
	VarRefPValue            uint32
	VarRefValue             uint32
	BytecodeCPool           uint32
	BytecodeBuf             uint32
	BytecodeLen             uint32
	BytecodeRealm           uint32
	BytecodeVarRefCount     uint32
	BytecodeIsStrictOff     uint32
	BytecodeIsStrictMask    uint32
	BytecodeAOTSlot         uint32
	BytecodeAOTIC           uint32
	BytecodeAOTSpecBudget   uint32
	CtxRuntime              uint32
	CtxInterruptCounter     uint32
	CtxGlobalObj            uint32
	CtxGlobalVarObj         uint32
	CtxStdArrayProtoOff     uint32
	CtxStdArrayProtoMask    uint32
	CtxClassProto           uint32
	RuntimeProtoEpoch       uint32
	RuntimeCurrentException uint32
	RuntimeCurStackFrame    uint32
	RuntimeStackLimit       uint32
	RuntimeAOTNewTarget     uint32
	StackFrameSize          uint32
	StackFramePrevFrame     uint32
	StackFrameCurFunc       uint32
	StackFrameArgBuf        uint32
	StackFrameArgCount      uint32
	StackFrameCurPC         uint32
	StackFrameIsStrictOff   uint32
	StackFrameIsStrictMask  uint32
	StackFrameIsCtorOff     uint32
	StackFrameIsCtorMask    uint32
	TypedArrayBuffer        uint32
	ArrayBufferDetached     uint32
	ArrayBufferImmutable    uint32
	ArrayBufferMaxByteLen   uint32
	PropICSize              uint32
	RefcountNegOffset       uint32

	// QuickJS built-in class IDs.
	ClassObject           uint32
	ClassArray            uint32
	ClassBytecodeFunction uint32
	ClassUint8CArray      uint32
	ClassInt8Array        uint32
	ClassUint8Array       uint32
	ClassInt16Array       uint32
	ClassUint16Array      uint32
	ClassInt32Array       uint32
	ClassUint32Array      uint32
	ClassBigInt64Array    uint32
	ClassBigUint64Array   uint32
	ClassFloat16Array     uint32
	ClassFloat32Array     uint32
	ClassFloat64Array     uint32
}

// ComputeABIHash computes the deterministic 64-bit FNV-1a layout hash over the
// version, field count, and payload entries [4..N-1] of a raw QJS_GetABIOffsets
// array, matching the C implementation in internal/qjswasm/aot_rt.c.
func ComputeABIHash(raw []uint32) uint64 {
	h := fnv.New64a()

	var buf [4]byte

	writeU32 := func(v uint32) {
		binary.LittleEndian.PutUint32(buf[:], v)
		_, _ = h.Write(buf[:])
	}

	if len(raw) >= 2 {
		writeU32(raw[0])
		writeU32(raw[1])
	}

	for i := minABIHeaderFields; i < len(raw); i++ {
		writeU32(raw[i])
	}

	return h.Sum64()
}

// ParseABIOffsets validates and decodes the raw uint32 array written by
// QJS_GetABIOffsets.
func ParseABIOffsets(raw []uint32) (ABIOffsets, error) {
	if len(raw) < abiFieldCount {
		return ABIOffsets{}, fmt.Errorf("%w: got %d fields, need at least %d", ErrABIMismatch, len(raw), abiFieldCount)
	}

	version := raw[0]
	if version != ABIVersion {
		return ABIOffsets{}, fmt.Errorf("%w: version %d, want %d", ErrABIMismatch, version, ABIVersion)
	}

	fieldCount := raw[1]
	if int(fieldCount) != len(raw) {
		return ABIOffsets{}, fmt.Errorf("%w: header field_count %d != slice len %d", ErrABIMismatch, fieldCount, len(raw))
	}

	hash := uint64(raw[2]) | uint64(raw[3])<<32
	if want := ComputeABIHash(raw); hash != want {
		return ABIOffsets{}, fmt.Errorf("%w: hash %#016x != computed %#016x", ErrABIMismatch, hash, want)
	}

	out := ABIOffsets{
		Version:    version,
		FieldCount: fieldCount,
		Hash:       hash,
		Raw:        slices.Clone(raw),

		JSValueSize:      raw[abiJSValueSize],
		TagFirst:         int32(raw[abiTagFirst]),
		TagSymbol:        int32(raw[abiTagSymbol]),
		TagString:        int32(raw[abiTagString]),
		TagStringRope:    int32(raw[abiTagStringRope]),
		TagObject:        int32(raw[abiTagObject]),
		TagInt:           int32(raw[abiTagInt]),
		TagBool:          int32(raw[abiTagBool]),
		TagNull:          int32(raw[abiTagNull]),
		TagUndefined:     int32(raw[abiTagUndefined]),
		TagUninitialized: int32(raw[abiTagUninitialized]),
		TagCatchOffset:   int32(raw[abiTagCatchOffset]),
		TagException:     int32(raw[abiTagException]),
		TagShortBigInt:   int32(raw[abiTagShortBigInt]),
		TagFloat64:       int32(raw[abiTagFloat64]),
		Float64TagAddend: raw[abiFloat64TagAddend],

		ObjClassID:        raw[abiObjClassID],
		ObjShape:          raw[abiObjShape],
		ObjProp:           raw[abiObjProp],
		ObjFastArrayOff:   raw[abiObjFastArrayOff],
		ObjFastArrayMask:  raw[abiObjFastArrayMask],
		ObjExtensibleOff:  raw[abiObjExtensibleOff],
		ObjExtensibleMask: raw[abiObjExtensibleMask],
		ObjIsExoticOff:    raw[abiObjIsExoticOff],
		ObjIsExoticMask:   raw[abiObjIsExoticMask],
		ObjArraySize:      raw[abiObjArraySize],
		ObjArrayValues:    raw[abiObjArrayValues],
		ObjArrayPtr:       raw[abiObjArrayPtr],
		ObjArrayCount:     raw[abiObjArrayCount],
		ObjTypedArray:     raw[abiObjTypedArray],
		ObjArrayBuffer:    raw[abiObjArrayBuffer],
		ObjFuncBytecode:   raw[abiObjFuncBytecode],
		ObjFuncVarRefs:    raw[abiObjFuncVarRefs],
		ObjFuncHomeObject: raw[abiObjFuncHomeObject],

		PropertySize:            raw[abiPropertySize],
		PropertyValue:           raw[abiPropertyValue],
		ShapeProto:              raw[abiShapeProto],
		ShapeID:                 raw[abiShapeID],
		VarRefPValue:            raw[abiVarRefPValue],
		VarRefValue:             raw[abiVarRefValue],
		BytecodeCPool:           raw[abiBytecodeCPool],
		BytecodeBuf:             raw[abiBytecodeBuf],
		BytecodeLen:             raw[abiBytecodeLen],
		BytecodeAOTSlot:         raw[abiBytecodeAOTSlot],
		BytecodeAOTIC:           raw[abiBytecodeAOTIC],
		CtxRuntime:              raw[abiCtxRuntime],
		CtxInterruptCounter:     raw[abiCtxInterruptCounter],
		CtxGlobalObj:            raw[abiCtxGlobalObj],
		CtxStdArrayProtoOff:     raw[abiCtxStdArrayProtoOff],
		CtxStdArrayProtoMask:    raw[abiCtxStdArrayProtoMask],
		CtxClassProto:           raw[abiCtxClassProto],
		RuntimeProtoEpoch:       raw[abiRuntimeProtoEpoch],
		RuntimeCurrentException: raw[abiRuntimeCurrentException],
		TypedArrayBuffer:        raw[abiTypedArrayBuffer],
		ArrayBufferDetached:     raw[abiArrayBufferDetached],
		ArrayBufferImmutable:    raw[abiArrayBufferImmutable],
		PropICSize:              raw[abiPropICSize],
		RefcountNegOffset:       raw[abiRefcountNegOffset],

		ClassObject:           raw[abiClassObject],
		ClassArray:            raw[abiClassArray],
		ClassBytecodeFunction: raw[abiClassBytecodeFunction],
		ClassUint8CArray:      raw[abiClassUint8CArray],
		ClassInt8Array:        raw[abiClassInt8Array],
		ClassUint8Array:       raw[abiClassUint8Array],
		ClassInt16Array:       raw[abiClassInt16Array],
		ClassUint16Array:      raw[abiClassUint16Array],
		ClassInt32Array:       raw[abiClassInt32Array],
		ClassUint32Array:      raw[abiClassUint32Array],
		ClassBigInt64Array:    raw[abiClassBigInt64Array],
		ClassBigUint64Array:   raw[abiClassBigUint64Array],
		ClassFloat16Array:     raw[abiClassFloat16Array],
		ClassFloat32Array:     raw[abiClassFloat32Array],
		ClassFloat64Array:     raw[abiClassFloat64Array],
	}

	if len(raw) > abiStackFrameCurPC {
		out.RuntimeCurStackFrame = raw[abiRuntimeCurStackFrame]
		out.StackFrameCurPC = raw[abiStackFrameCurPC]
	}

	if len(raw) > abiArrayBufferMaxByteLen {
		out.StackFrameIsCtorOff = raw[abiStackFrameIsCtorOff]
		out.StackFrameIsCtorMask = raw[abiStackFrameIsCtorMask]
		out.ArrayBufferMaxByteLen = raw[abiArrayBufferMaxByteLen]
	}

	if len(raw) > abiStackFrameIsStrictMask {
		out.ObjIsPrototypeOff = raw[abiObjIsPrototypeOff]
		out.ObjIsPrototypeMask = raw[abiObjIsPrototypeMask]
		out.CtxGlobalVarObj = raw[abiCtxGlobalVarObj]
		out.RuntimeStackLimit = raw[abiRuntimeStackLimit]
		out.RuntimeAOTNewTarget = raw[abiRuntimeAOTNewTarget]
		out.BytecodeRealm = raw[abiBytecodeRealm]
		out.BytecodeVarRefCount = raw[abiBytecodeVarRefCount]
		out.BytecodeIsStrictOff = raw[abiBytecodeIsStrictOff]
		out.BytecodeIsStrictMask = raw[abiBytecodeIsStrictMask]
		out.StackFrameSize = raw[abiStackFrameSize]
		out.StackFramePrevFrame = raw[abiStackFramePrevFrame]
		out.StackFrameCurFunc = raw[abiStackFrameCurFunc]
		out.StackFrameArgBuf = raw[abiStackFrameArgBuf]
		out.StackFrameArgCount = raw[abiStackFrameArgCount]
		out.StackFrameIsStrictOff = raw[abiStackFrameIsStrictOff]
		out.StackFrameIsStrictMask = raw[abiStackFrameIsStrictMask]
	}

	if len(raw) > abiBytecodeAOTSpecBudget {
		out.BytecodeAOTSpecBudget = raw[abiBytecodeAOTSpecBudget]
	}

	return out, nil
}

// QJS_GetABIOffsets field indices (aligned with internal/qjswasm/aot_rt.c).
const (
	abiJSValueSize = iota + minABIHeaderFields
	abiTagFirst
	abiTagSymbol
	abiTagString
	abiTagStringRope
	abiTagObject
	abiTagInt
	abiTagBool
	abiTagNull
	abiTagUndefined
	abiTagUninitialized
	abiTagCatchOffset
	abiTagException
	abiTagShortBigInt
	abiTagFloat64
	abiFloat64TagAddend

	abiObjClassID
	abiObjShape
	abiObjProp
	abiObjFastArrayOff
	abiObjFastArrayMask
	abiObjExtensibleOff
	abiObjExtensibleMask
	abiObjIsExoticOff
	abiObjIsExoticMask
	abiObjArraySize
	abiObjArrayValues
	abiObjArrayPtr
	abiObjArrayCount
	abiObjTypedArray
	abiObjArrayBuffer
	abiObjFuncBytecode
	abiObjFuncVarRefs
	abiObjFuncHomeObject

	abiPropertySize
	abiPropertyValue
	abiShapeProto
	abiShapeID
	abiVarRefPValue
	abiVarRefValue
	abiBytecodeBuf
	abiBytecodeLen
	abiBytecodeCPool
	abiBytecodeAOTSlot
	abiBytecodeAOTIC
	abiCtxRuntime
	abiCtxInterruptCounter
	abiCtxGlobalObj
	abiCtxStdArrayProtoOff
	abiCtxStdArrayProtoMask
	abiCtxClassProto
	abiRuntimeProtoEpoch
	abiRuntimeCurrentException
	abiTypedArrayBuffer
	abiArrayBufferDetached
	abiArrayBufferImmutable
	abiPropICSize
	abiRefcountNegOffset

	abiClassObject
	abiClassArray
	abiClassBytecodeFunction
	abiClassUint8CArray
	abiClassInt8Array
	abiClassUint8Array
	abiClassInt16Array
	abiClassUint16Array
	abiClassInt32Array
	abiClassUint32Array
	abiClassBigInt64Array
	abiClassBigUint64Array
	abiClassFloat16Array
	abiClassFloat32Array
	abiClassFloat64Array

	abiFieldCount

	// Optional Phase 1+ / Phase 4+ / v2.2 trailing fields.
	abiRuntimeCurStackFrame   = 77
	abiStackFrameCurPC        = 78
	abiStackFrameIsCtorOff    = 79
	abiStackFrameIsCtorMask   = 80
	abiArrayBufferMaxByteLen  = 81
	abiObjIsPrototypeOff      = 82
	abiObjIsPrototypeMask     = 83
	abiCtxGlobalVarObj        = 84
	abiRuntimeStackLimit      = 85
	abiRuntimeAOTNewTarget    = 86
	abiBytecodeRealm          = 87
	abiBytecodeVarRefCount    = 88
	abiBytecodeIsStrictOff    = 89
	abiBytecodeIsStrictMask   = 90
	abiStackFrameSize         = 91
	abiStackFramePrevFrame    = 92
	abiStackFrameCurFunc      = 93
	abiStackFrameArgBuf       = 94
	abiStackFrameArgCount     = 95
	abiStackFrameIsStrictOff  = 96
	abiStackFrameIsStrictMask = 97
	abiBytecodeAOTSpecBudget  = 98
)

// Host exposes a qngg.Runtime's shared-memory Wasmtime store, indirect
// function table, QuickJS AOT C bindings, and linear memory to package aot.
//
// A Host follows the single-goroutine discipline of its owning Runtime.
type Host interface {
	// Engine returns the Wasmtime Engine backing the runtime's Store.
	// Modules compiled on this engine can be instantiated in Store and cached
	// across runtimes sharing the same interruption configuration.
	Engine() *wasmtime.Engine
	// Store returns the Wasmtime Storelike hosting qjs.wasm and same-store AOT
	// modules (the active *wasmtime.Caller during synchronous host callbacks,
	// or the runtime's *wasmtime.Store otherwise).
	Store() wasmtime.Storelike
	// Interruptible reports whether the runtime's Engine has epoch
	// interruption enabled (Config.StrictInterruption).
	Interruptible() bool

	// ABIOffsets queries (and caches) QJS_GetABIOffsets from qjs.wasm.
	ABIOffsets() (ABIOffsets, error)

	// CompileModule compiles raw Wasm bytes on the runtime's Engine.
	CompileModule(wasm []byte) (*wasmtime.Module, error)
	// Instantiate links mod against module "qjs" (qjs.wasm's instance) in the
	// runtime's Store and returns the resulting Instance.
	Instantiate(mod *wasmtime.Module) (*wasmtime.Instance, error)

	// Table returns the runtime's capped __indirect_function_table allocator.
	Table() Table
	// Binder returns the runtime's QuickJS bytecode AOT slot binder.
	Binder() Binder
	// Memory returns direct access to qjs.wasm's shared linear memory.
	Memory() Memory
	// Loader compiles/reads QuickJS scripts without evaluating them yet so
	// compiled AOT slots can be bound across the entire function tree before
	// evaluation.
	Loader() Loader
}

// CacheProvider is optionally implemented by a Host to expose the owning
// Runtime's configured qngg.Cache so aot compilation can inherit it
// automatically when no explicit aot Cache or CacheDir is set.
type CacheProvider interface {
	Cache() any
}

// BuiltinFuncsProvider is optionally implemented by a Host to expose the
// realm's standard NaN-boxed JSValue handles for well-known builtins (indexed
// by Builtin* constants) for Tier 1.5 builtin intrinsic guards.
type BuiltinFuncsProvider interface {
	BuiltinFuncs() ([]uint64, bool)
}

// ScriptFlags selects compilation and evaluation semantics for Loader methods.
type ScriptFlags uint32

// Script compilation flags.
const (
	// ScriptStrict compiles a global script in strict mode.
	ScriptStrict ScriptFlags = 1 << iota
	// ScriptModule compiles and evaluates the input as an ES module.
	ScriptModule
	// ScriptTopLevelAwait allows top-level await in a global script.
	ScriptTopLevelAwait
)

// TierUpHandler compiles a hot serialized JSFunctionBytecode subtree
// synchronously when JS_CallInternal hits the runtime's call_count threshold.
//
// The handler runs inside a Wasmtime host import callback and MUST NOT call
// back into qjs.wasm exports (only Host.CompileModule, Host.Instantiate,
// Host.Store, and Host.Table() are safe). existingSlots[i] is non-zero if
// preorder function i already has an aot_slot. The returned newSlots and
// icCounts (indexed by preorder function index) tell qjs.wasm which newly
// compiled slots to bind.
type TierUpHandler func(bc []byte, existingSlots []uint32) (newSlots, icCounts []uint32)

// SpeculateHandler compiles a specialized Tier 1.5 Wasm function for the hot
// bytecode at bcPtr using live IC feedback read from linear memory.
//
// Like TierUpHandler, it runs synchronously inside env.jsHostSpeculate and
// MUST NOT call back into qjs.wasm exports (Host.Memory().Read,
// Host.CompileModule, Host.Instantiate, Host.Store, and Host.Table() are safe).
// Returning newSlot == 0 declines speculation; otherwise newSlot is installed
// in b->aot_slot (saving Tier 1 in b->aot_fallback_slot) and every pointer in
// inlinedBCs is marked aot_inlined = 1 for GC/ABA epoch invalidation.
type SpeculateHandler func(ctxPtr, bcPtr uint32) (newSlot uint32, inlinedBCs []uint32)

// RegExpCompileHandler compiles a hot QuickJS libregexp bytecode buffer into
// a Core Wasm function linked against qjs.wasm's memory and exports.
//
// It runs synchronously inside env.jsHostCompileRegExp and MUST NOT call back
// into qjs.wasm exports (Host.CompileModule, Host.Instantiate, Host.Store, and
// Host.Table() are safe). Returning slot == 0 declines compilation and leaves
// the pattern on QuickJS's lre_exec interpreter. If an older RegExp table slot
// was evicted to stay within cache or table caps, evictedSlot is non-zero so C
// clears any cached reference to that slot before installing slot.
type RegExpCompileHandler func(bc []byte) (slot, evictedSlot uint32)

// RegExpLoader is an optional extension implemented by Loader when the runtime
// supports dedicated WebAssembly RegExp JIT compilation.
type RegExpLoader interface {
	// SetRegExpJIT sets QuickJS's hot RegExp execution threshold (0 disables
	// RegExp JIT and frees C-side cache/stack memory) and registers handler for
	// env.jsHostCompileRegExp.
	SetRegExpJIT(threshold uint16, handler RegExpCompileHandler) error
}

// Loader compiles or reads QuickJS scripts and modules into un-evaluated
// LoadedScript handles so AOT slots can be bound before execution, configures
// automatic hot-function tier-up, and links companion modules (such as libm)
// into the runtime's AOT linker.
type Loader interface {
	// CompileAndLoad compiles src under name without running it.
	CompileAndLoad(ctx context.Context, name, src string, flags ScriptFlags) (LoadedScript, error)
	// CompileAndLoadFile loads and compiles the file at path without running it.
	CompileAndLoadFile(ctx context.Context, path string, flags ScriptFlags) (LoadedScript, error)
	// LoadBytecode reads serialized QuickJS bytecode without running it.
	LoadBytecode(ctx context.Context, bytecode []byte) (LoadedScript, error)

	// SetTierUp sets QuickJS's hot-function call_count threshold (0 disables
	// automatic tier-up) and registers handler for env.jsHostTierUp.
	SetTierUp(threshold uint16, handler TierUpHandler) error
	// TierUpThreshold returns the runtime's current automatic tier-up threshold.
	TierUpThreshold() (uint16, error)
	// SetSpeculate sets QuickJS's Tier 1 -> Tier 1.5 speculative recompilation
	// budget (0 disables speculative recompilation) and registers handler for
	// env.jsHostSpeculate.
	SetSpeculate(threshold uint32, handler SpeculateHandler) error
	// EnsureModule instantiates mod once per runtime in Store and defines its
	// exports under moduleName (for example "libm") in the AOT linker.
	EnsureModule(moduleName string, mod *wasmtime.Module) error
	// DisableInterruption reports whether Config.DisableInterruption is set on
	// the owning runtime.
	DisableInterruption() bool
	// InterruptFlagAddr returns the wasm linear-memory address of
	// QJSRuntime.interrupt_flag for fast shared-memory loop interruption checks.
	InterruptFlagAddr() uint32
	// EngineProfile returns a deterministic identifier of the owning runtime's
	// Wasmtime engine settings (epoch interruption, stack limit, Wasm features)
	// for cache key derivation.
	EngineProfile() string
}

// LoadedScript holds an un-evaluated QuickJS bytecode object
// (JS_TAG_FUNCTION_BYTECODE or JS_TAG_MODULE). Call either Eval (which
// consumes the handle) or Free.
type LoadedScript interface {
	// Bytecode serializes the loaded script into QuickJS-NG bytecode bytes.
	Bytecode() ([]byte, error)
	// RootBytecodePtr returns the root JSFunctionBytecode* pointer for walking
	// nested constant-pool functions and binding AOT slots before Eval.
	RootBytecodePtr() (uint32, error)
	// Eval evaluates the script in its owning runtime (consuming this handle)
	// and returns the completion *qngg.Value.
	Eval(ctx context.Context) (any, error)
	// Free releases the un-evaluated script handle if Eval has not been called.
	Free()
}

// Table manages dynamic slot allocation in qjs.wasm's exported
// __indirect_function_table with a per-runtime slot cap and Snapshot/Restore
// generation tracking.
type Table interface {
	// Cap returns the maximum number of dynamic AOT slots permitted.
	Cap() int
	// SetCap updates the dynamic AOT table slot cap for this runtime.
	// limit must be positive and at least Allocated().
	SetCap(limit int) error
	// Base returns the initial __indirect_function_table size owned by
	// qjs.wasm; all dynamically installed AOT slots have indices >= Base.
	Base() (uint32, error)
	// Allocated returns the number of currently live dynamic AOT slots.
	Allocated() int
	// Available returns the remaining dynamic AOT slots before Cap.
	Available() int
	// Generation returns the monotonic AOT table generation counter,
	// incremented on every Snapshot/Restore reset.
	Generation() uint64

	// InstallFuncs atomically allocates table slots for funcs, installs each
	// function into __indirect_function_table, and returns the assigned slot
	// indices and current table generation. Fails with ErrTableCapReached if
	// len(funcs) exceeds Available().
	InstallFuncs(funcs []*wasmtime.Func) (slots []uint32, gen uint64, err error)
	// FreeSlots clears previously installed slots back to null funcrefs and
	// returns them to the free list if gen still matches Generation().
	// FreeSlots is idempotent and a no-op after Close, Snapshot, or Restore.
	FreeSlots(slots []uint32, gen uint64)
}

// Binder attaches compiled AOT table slots to QuickJS JSFunctionBytecode
// objects and inspects bytecode constant pools for multi-function script trees.
type Binder interface {
	// BindValue binds a *qngg.Value referencing a bytecode JS function (or
	// JS_TAG_FUNCTION_BYTECODE) to slot with icCount IC entries.
	// Passing slot == 0 unbinds and frees any existing IC array.
	BindValue(val any, slot, icCount uint32) error
	// UnbindValue zeroes aot_slot and frees aot_ic on a *qngg.Value function.
	UnbindValue(val any) error
	// BindBytecodePtr binds a JSFunctionBytecode* pointer in qjs.wasm linear
	// memory directly to slot with icCount IC entries.
	BindBytecodePtr(bcPtr, slot, icCount uint32) error
	// UnbindAll zeroes aot_slot and frees aot_ic on every live
	// JSFunctionBytecode in the runtime, returning the number unbound.
	UnbindAll() (int, error)
	// UnbindSlots safely walks live JSFunctionBytecode objects and zeroes
	// aot_slot / frees aot_ic for every bytecode bound to one of slots,
	// avoiding use-after-free on bytecodes already collected by QuickJS.
	UnbindSlots(slots []uint32) (int, error)
	// ActiveCount returns the number of live JSFunctionBytecode objects that
	// currently have a non-zero aot_slot.
	ActiveCount() (int, error)

	// FunctionBytecodePtr returns the JSFunctionBytecode* address in qjs.wasm
	// linear memory for a *qngg.Value (or 0 if it is not a bytecode function).
	FunctionBytecodePtr(val any) (uint32, error)
	// RawBytecodePtr extracts the JSFunctionBytecode* from a raw JSValue
	// (such as one returned by BytecodeCpool), returning 0 if not bytecode.
	RawBytecodePtr(raw uint64) (uint32, error)
	// BytecodeCpoolCount returns b->cpool_count for a JSFunctionBytecode*.
	BytecodeCpoolCount(bcPtr uint32) (int, error)
	// BytecodeCpool returns the borrowed raw JSValue at b->cpool[idx].
	BytecodeCpool(bcPtr uint32, idx int) (uint64, error)
}

// Memory provides host access to qjs.wasm's shared linear memory.
type Memory interface {
	// Malloc allocates size bytes in qjs.wasm linear memory.
	Malloc(size uint32) (uint32, error)
	// Free releases a pointer returned by Malloc.
	Free(ptr uint32)
	// Read copies size bytes from qjs.wasm linear memory at ptr.
	Read(ptr, size uint32) ([]byte, error)
	// Write copies data into qjs.wasm linear memory at ptr.
	Write(ptr uint32, data []byte) error
}

// HostResolver converts an opaque *qngg.Runtime into its Host bridge.
type HostResolver func(rt any) (Host, error)

var registeredResolver atomic.Pointer[HostResolver]

// RegisterHostResolver installs package qngg's runtime resolver. It returns an
// empty struct so callers can register via a package-level variable without
// using an init function.
func RegisterHostResolver(fn HostResolver) struct{} {
	registeredResolver.Store(&fn)

	return struct{}{}
}

// HostFor returns the shared-memory AOT Host bridge for rt (a *qngg.Runtime).
func HostFor(rt any) (Host, error) {
	fnPtr := registeredResolver.Load()
	if fnPtr == nil || *fnPtr == nil {
		return nil, ErrNoHostResolver
	}

	return (*fnPtr)(rt)
}
