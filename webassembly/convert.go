package webassembly

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/ironpark/qngg"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const (
	kindFunction = "function"
	kindTable    = "table"
	kindMemory   = "memory"
	kindGlobal   = "global"
)

type valKind uint8

const (
	vkUnsupported valKind = iota // v128 or unknown Wasm type
	vkI32
	vkI64
	vkF32
	vkF64
	vkFuncRef
	vkExternRef
)

// classifyValType classifies a Wasmtime ValType without ever calling
// ValType.String() / ValKind.String() (which panic on v128 in wasmtime-pure-go).
func classifyValType(vt *wasmtime.ValType) valKind {
	if vt == nil {
		return vkUnsupported
	}

	switch vt.Kind() {
	case wasmtime.KindI32:
		return vkI32
	case wasmtime.KindI64:
		return vkI64
	case wasmtime.KindF32:
		return vkF32
	case wasmtime.KindF64:
		return vkF64
	case wasmtime.KindFuncref:
		return vkFuncRef
	case wasmtime.KindExternref:
		return vkExternRef
	default:
		return vkUnsupported
	}
}

func valKindToWasmtime(k valKind) (*wasmtime.ValType, error) {
	switch k {
	case vkI32:
		return wasmtime.NewValType(wasmtime.KindI32), nil
	case vkI64:
		return wasmtime.NewValType(wasmtime.KindI64), nil
	case vkF32:
		return wasmtime.NewValType(wasmtime.KindF32), nil
	case vkF64:
		return wasmtime.NewValType(wasmtime.KindF64), nil
	case vkFuncRef:
		return wasmtime.NewValType(wasmtime.KindFuncref), nil
	case vkExternRef:
		return wasmtime.NewValType(wasmtime.KindExternref), nil
	default:
		return nil, errors.New("unsupported WebAssembly value type")
	}
}

func parseValKindName(name string) (valKind, bool) {
	switch name {
	case "i32":
		return vkI32, true
	case "i64":
		return vkI64, true
	case "f32":
		return vkF32, true
	case "f64":
		return vkF64, true
	case "funcref", "anyfunc":
		return vkFuncRef, true
	case "externref":
		return vkExternRef, true
	default:
		return vkUnsupported, false
	}
}

func (k valKind) isNumeric() bool {
	return k == vkI32 || k == vkI64 || k == vkF32 || k == vkF64
}

func (k valKind) jsName() string {
	switch k {
	case vkI32:
		return "i32"
	case vkI64:
		return "i64"
	case vkF32:
		return "f32"
	case vkF64:
		return "f64"
	case vkFuncRef:
		return "funcref"
	case vkExternRef:
		return "externref"
	default:
		return "v128"
	}
}

func classifyFuncType(ft *wasmtime.FuncType) (params, results []valKind, hasV128, pureNumeric bool) {
	ps := ft.Params()
	rs := ft.Results()

	params = make([]valKind, len(ps))
	results = make([]valKind, len(rs))
	pureNumeric = true

	for i, p := range ps {
		k := classifyValType(p)
		params[i] = k

		if k == vkUnsupported {
			hasV128 = true
			pureNumeric = false
		} else if !k.isNumeric() {
			pureNumeric = false
		}
	}

	for i, r := range rs {
		k := classifyValType(r)
		results[i] = k

		if k == vkUnsupported {
			hasV128 = true
			pureNumeric = false
		} else if !k.isNumeric() {
			pureNumeric = false
		}
	}

	return params, results, hasV128, pureNumeric
}

// jsToValRaw converts a pre-coerced JS value (already coerced by bootstrap.js
// via ToInt32 / BigInt.asIntN(64, v) / ToNumber) into a wasmtime.ValRaw.
func jsToValRaw(k valKind, v *qngg.Value) wasmtime.ValRaw {
	switch k {
	case vkI32:
		return wasmtime.ValRawI32(v.Int32())
	case vkI64:
		return wasmtime.ValRawI64(jsBigIntToInt64(v))
	case vkF32:
		return wasmtime.ValRawI32(int32(math.Float32bits(float32(v.Float64()))))
	case vkF64:
		return wasmtime.ValRawI64(int64(math.Float64bits(v.Float64())))
	default:
		return wasmtime.ValRaw{}
	}
}

func valRawToJS(rt *qngg.Runtime, k valKind, raw wasmtime.ValRaw) *qngg.Value {
	switch k {
	case vkI32:
		return rt.NewInt32(raw.I32())
	case vkI64:
		return rt.NewBigInt64(raw.I64())
	case vkF32:
		return rt.NewFloat64(float64(math.Float32frombits(uint32(raw.I32()))))
	case vkF64:
		return rt.NewFloat64(math.Float64frombits(uint64(raw.I64())))
	default:
		return rt.NewUndefined()
	}
}

func jsBigIntToInt64(v *qngg.Value) int64 {
	if !v.IsBigInt() {
		return 0
	}

	// bootstrap.js passes BigInt.asIntN(64, v), so the decimal form always
	// fits an int64; this avoids the big.Int that Value.BigInt allocates.
	if n, err := strconv.ParseInt(v.String(), 10, 64); err == nil {
		return n
	}

	bi := v.BigInt()
	if bi == nil {
		return 0
	}

	return bi.Int64()
}

// jsToWasmVal converts a pre-coerced JS value into a wasmtime.Val.
// For vkExternRef, bootstrap.js passes 0 for null or a positive uint32 slotID.
// For vkFuncRef, bootstrap.js passes null or a *funcHandle ProxyValue.
func (e *Env) jsToWasmVal(k valKind, v *qngg.Value) (wasmtime.Val, error) {
	switch k {
	case vkI32:
		return wasmtime.ValI32(v.Int32()), nil
	case vkI64:
		return wasmtime.ValI64(jsBigIntToInt64(v)), nil
	case vkF32:
		return wasmtime.ValF32(float32(v.Float64())), nil
	case vkF64:
		return wasmtime.ValF64(v.Float64()), nil
	case vkFuncRef:
		if v == nil || v.IsNull() {
			return wasmtime.ValFuncref(nil), nil
		}

		fh, ok := unwrapHandle[*funcHandle](v)
		if !ok || fh.env != e {
			return wasmtime.Val{}, errors.New("funcref must be null or an exported WebAssembly function from this runtime")
		}

		return wasmtime.ValFuncref(fh.fn), nil
	case vkExternRef:
		if v == nil || v.IsNull() {
			return wasmtime.ValExternref(nil), nil
		}

		slotID := uint32(v.Int64())
		if slotID == 0 {
			return wasmtime.ValExternref(nil), nil
		}

		return wasmtime.ValExternref(e.newExternToken(slotID)), nil
	default:
		return wasmtime.Val{}, fmt.Errorf("cannot convert %s across JS/Wasm boundary", k.jsName())
	}
}

// wasmValToEncodedJS converts a wasmtime.Val (or unboxed single-result interface
// returned by wasmtime.Func.Call) into a JS value understood by bootstrap.js:
//   - Numeric types: JS Number / BigInt
//   - vkExternRef: null (for ref.null extern) or positive uint32 slotID (Number)
//   - vkFuncRef: null (for ref.null func) or descriptor object { id, handle, params, results, hasV128, name }
func (e *Env) wasmValToEncodedJS(k valKind, raw any) *qngg.Value {
	rt := e.rt

	if v, ok := raw.(wasmtime.Val); ok {
		return e.wasmValStructToEncodedJS(k, v)
	}

	switch k {
	case vkI32:
		if n, ok := raw.(int32); ok {
			return rt.NewInt32(n)
		}

		return rt.NewInt32(0)
	case vkI64:
		if n, ok := raw.(int64); ok {
			return rt.NewBigInt64(n)
		}

		return rt.NewBigInt64(0)
	case vkF32:
		if f, ok := raw.(float32); ok {
			return rt.NewFloat64(float64(f))
		}

		return rt.NewFloat64(0)
	case vkF64:
		if f, ok := raw.(float64); ok {
			return rt.NewFloat64(f)
		}

		return rt.NewFloat64(0)
	case vkFuncRef:
		fn, _ := raw.(*wasmtime.Func)

		return e.encodeFuncRef(fn, "")
	case vkExternRef:
		return e.encodeExternRef(raw)
	default:
		return rt.NewUndefined()
	}
}

func (e *Env) wasmValStructToEncodedJS(k valKind, v wasmtime.Val) *qngg.Value {
	rt := e.rt

	switch k {
	case vkI32:
		return rt.NewInt32(v.I32())
	case vkI64:
		return rt.NewBigInt64(v.I64())
	case vkF32:
		return rt.NewFloat64(float64(v.F32()))
	case vkF64:
		return rt.NewFloat64(v.F64())
	case vkFuncRef:
		return e.encodeFuncRef(v.Funcref(), "")
	case vkExternRef:
		return e.encodeExternRef(v.Externref())
	default:
		return rt.NewUndefined()
	}
}

func (e *Env) encodeExternRef(raw any) *qngg.Value {
	if raw == nil {
		return e.rt.NewNull()
	}

	if tok, ok := raw.(*externToken); ok && tok != nil {
		return e.rt.NewUint32(tok.slotID)
	}

	return e.rt.NewNull()
}

func (e *Env) encodeFuncRef(fn *wasmtime.Func, name string) *qngg.Value {
	if fn == nil {
		return e.rt.NewNull()
	}

	ft := fn.Type(e.activeStore())
	params, results, hasV128, pureNumeric := classifyFuncType(ft)

	fh := &funcHandle{
		env:         e,
		id:          e.funcEntityID(fn),
		fn:          fn,
		paramKinds:  params,
		resultKinds: results,
		hasV128:     hasV128,
		pureNumeric: pureNumeric,
		funcName:    name,
	}

	return e.buildFuncDescriptor(fh)
}

// newV128TrapFunc builds a Wasmtime host function with a v128 signature via
// Linker.FuncNewUnchecked so instantiation succeeds per spec without triggering
// goTrampolineNew's mkVal panic, and traps with a sentinel if ever invoked.
const v128CallTrapMsg = "__qngg_v128_type_error"

func (e *Env) newV128TrapFunc(ft *wasmtime.FuncType) (*wasmtime.Func, error) {
	linker := wasmtime.NewLinker(e.engine)
	defer linker.Close()

	if err := linker.FuncNewUnchecked("_", "_", ft, func(_ *wasmtime.Caller, _ []wasmtime.ValRaw) *wasmtime.Trap {
		return wasmtime.NewTrap(v128CallTrapMsg)
	}); err != nil {
		return nil, fmt.Errorf("define v128 import stub: %w", err)
	}

	ext := linker.Get(e.activeStore(), "_", "_")
	if ext == nil || ext.Func() == nil {
		return nil, errors.New("failed to resolve v128 import stub")
	}

	return ext.Func(), nil
}
