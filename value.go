package qngg

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"runtime"
	"slices"
	"strings"
	"time"
)

// Value is a JavaScript value.
//
// Ownership follows one rule: every Value returned to you is yours and must
// be released with Free, and passing a Value to any method never takes it
// over. The exceptions are values you do not own, whose Free is a no-op:
// Runtime.Global, and the arguments and this value of a Function, which are
// only valid until it returns (Clone them to keep them). Values returned
// from a Function are handed to JavaScript.
//
// Using a Value after Free, or after its runtime is closed, fails with
// ErrFreed or ErrRuntimeClosed, or panics with it in methods without an
// error result.
type Value struct {
	rt       *Runtime
	scope    *Scope
	ref      uint64 // JSValue
	borrowed bool
	freed    bool
	// kind+1 once known: the class of an object never changes
	kindPlus1 uint8
	// 1 + the index in Runtime.bulkStrs of the contents of a string
	// fetched in bulk, or 0
	bulkStr uint32
}

// JSValue tags from quickjs.h. On wasm32, QuickJS uses NaN boxing: the tag
// is the upper 32 bits of the value.
const (
	tagFirst         = -9
	tagBigInt        = -9
	tagSymbol        = -8
	tagString        = -7
	tagStringRope    = -6
	tagObject        = -1
	tagInt           = 0
	tagBool          = 1
	tagNull          = 2
	tagUndefined     = 3
	tagUninitialized = 4
	tagException     = 6
	tagShortBigInt   = 7
	tagFloat64       = 8
	// float64TagAddend is JS_FLOAT64_TAG_ADDEND, the offset NaN boxing
	// subtracts from the upper bits of a float64.
	float64TagAddend = 0x7ff80000 - tagFirst + 1
	// tagNaN is the tag of the canonical NaN.
	tagNaN = int32(0x7ff80000 - float64TagAddend)

	jsUndefined = uint64(tagUndefined) << 32
	jsNaN       = uint64(1<<32+int64(tagNaN)) << 32
)

// objectKind classifies objects by their class, as QJS_GetKind does.
type objectKind int32

const (
	kindNone objectKind = iota // not an object
	kindObject
	kindArray
	kindFunction
	kindConstructor
	kindError
	kindDate
	kindRegExp
	kindMap
	kindSet
	kindPromise
	kindArrayBuffer
	kindTypedArray
	kindDataView
	kindProxyValue
)

func (k objectKind) isFunction() bool { return k == kindFunction || k == kindConstructor }

func (k objectKind) isTypedArray() bool { return k == kindTypedArray || k == kindDataView }

// JS_GPN_* flags of JS_GetOwnPropertyNames, and QJS_GPN_SKIP_LENGTH.
const (
	gpnString   = 1 << 0
	gpnSymbol   = 1 << 1
	gpnPrivate  = 1 << 2
	gpnEnumOnly = 1 << 4
	gpnNoLength = 1 << 8
)

func tagOf(raw uint64) int32 { return int32(raw >> 32) }

func isFloat64Tag(tag int32) bool { return uint32(tag-tagFirst) >= tagFloat64-tagFirst }

func isNumberTag(tag int32) bool { return tag == tagInt || isFloat64Tag(tag) }

func isBigIntTag(tag int32) bool { return tag == tagBigInt || tag == tagShortBigInt }

func isStringTag(tag int32) bool { return tag == tagString || tag == tagStringRope }

// hasRefCount reports whether a value is reference counted, and must be
// duplicated and freed.
func hasRefCount(raw uint64) bool {
	tag := tagOf(raw)

	return tag >= tagFirst && tag < 0
}

func float64Of(raw uint64) float64 {
	return math.Float64frombits(raw + uint64(float64TagAddend)<<32)
}

// float64Raw boxes a float64 like JS_NewFloat64, normalizing NaNs.
func float64Raw(f float64) uint64 {
	bits := math.Float64bits(f)
	if bits&^(1<<63) > 0x7ff0000000000000 {
		return jsNaN
	}

	return bits - uint64(float64TagAddend)<<32
}

// int64Raw boxes an integer like JS_NewInt64: as an int if it fits in 32
// bits, and otherwise as a float64.
func int64Raw(i int64) uint64 {
	if i >= math.MinInt32 && i <= math.MaxInt32 {
		return uint64(tagInt)<<32 | uint64(uint32(i))
	}

	return float64Raw(float64(i))
}

// Runtime returns the runtime the value belongs to.
func (v *Value) Runtime() *Runtime {
	return v.rt
}

// Free releases the value. It is a no-op for values you do not own, for
// values already freed, and once the runtime is closed.
func (v *Value) Free() {
	if v == nil || v.borrowed || v.freed {
		return
	}

	v.freed = true
	if v.scope != nil {
		v.scope.detachValue(v)
	}

	v.untrack()
	v.rt.freeValue(v.ref)
}

// Clone returns a new, owned reference to the same JavaScript value.
func (v *Value) Clone() *Value {
	clone := v.rt.newValue(v.rt.dupValue(v.raw()))
	clone.kindPlus1 = v.kindPlus1

	return clone
}

// Type predicates.

// IsUndefined reports whether the value is undefined.
func (v *Value) IsUndefined() bool { return tagOf(v.raw()) == tagUndefined }

// IsNull reports whether the value is null.
func (v *Value) IsNull() bool { return tagOf(v.raw()) == tagNull }

// IsNullOrUndefined reports whether the value is null or undefined.
func (v *Value) IsNullOrUndefined() bool {
	tag := tagOf(v.raw())

	return tag == tagNull || tag == tagUndefined
}

// IsBool reports whether the value is a boolean.
func (v *Value) IsBool() bool { return tagOf(v.raw()) == tagBool }

// IsNumber reports whether the value is a number, including NaN and
// Infinity.
func (v *Value) IsNumber() bool { return isNumberTag(tagOf(v.raw())) }

// IsNaN reports whether the value is the number NaN.
func (v *Value) IsNaN() bool { return tagOf(v.raw()) == tagNaN }

// IsInfinity reports whether the value is the number Infinity or -Infinity.
func (v *Value) IsInfinity() bool {
	raw := v.raw()

	return isFloat64Tag(tagOf(raw)) && math.IsInf(float64Of(raw), 0)
}

// IsBigInt reports whether the value is a BigInt.
func (v *Value) IsBigInt() bool { return isBigIntTag(tagOf(v.raw())) }

// IsString reports whether the value is a string.
func (v *Value) IsString() bool { return isStringTag(tagOf(v.raw())) }

// IsSymbol reports whether the value is a symbol.
func (v *Value) IsSymbol() bool { return tagOf(v.raw()) == tagSymbol }

// IsObject reports whether the value is an object, including functions and
// arrays.
func (v *Value) IsObject() bool { return tagOf(v.raw()) == tagObject }

// IsArray reports whether the value is an array.
func (v *Value) IsArray() bool { return v.kind() == kindArray }

// IsFunction reports whether the value is a function.
func (v *Value) IsFunction() bool { return v.kind().isFunction() }

// IsConstructor reports whether the value is a constructor.
func (v *Value) IsConstructor() bool { return v.kind() == kindConstructor }

// IsPromise reports whether the value is a promise.
func (v *Value) IsPromise() bool { return v.kind() == kindPromise }

// IsError reports whether the value is an Error object.
func (v *Value) IsError() bool { return v.kind() == kindError }

// IsDate reports whether the value is a Date object.
func (v *Value) IsDate() bool { return v.kind() == kindDate }

// IsMap reports whether the value is a Map.
func (v *Value) IsMap() bool { return v.kind() == kindMap }

// IsSet reports whether the value is a Set.
func (v *Value) IsSet() bool { return v.kind() == kindSet }

// IsArrayBuffer reports whether the value is an ArrayBuffer.
func (v *Value) IsArrayBuffer() bool { return v.kind() == kindArrayBuffer }

// IsRegExp reports whether the value is a RegExp.
func (v *Value) IsRegExp() bool { return v.kind() == kindRegExp }

// IsProxyValue reports whether the value wraps a Go value created by
// Runtime.NewProxyValue.
func (v *Value) IsProxyValue() bool { return v.kind() == kindProxyValue }

// Type returns the name of the value's type, such as "String", "Array" or
// "Constructor Foo".
func (v *Value) Type() string {
	raw := v.raw()

	switch tag := tagOf(raw); {
	case tag == tagSymbol:
		return "Symbol"
	case tag == tagNaN:
		return "NaN"
	case isFloat64Tag(tag) && math.IsInf(float64Of(raw), 0):
		return "Infinity"
	case isBigIntTag(tag):
		return "BigInt"
	case isNumberTag(tag):
		return "Number"
	case tag == tagBool:
		return "Boolean"
	case tag == tagNull:
		return "Null"
	case tag == tagUndefined:
		return "Undefined"
	case tag == tagUninitialized:
		return "Uninitialized"
	case isStringTag(tag):
		return "String"
	case tag == tagObject:
		return v.objectType()
	}

	return "unknown"
}

// Conversions.

// String converts the value to a string like JavaScript's String(). It
// returns "" if the conversion throws.
func (v *Value) String() string {
	if v.check() != nil {
		return "<invalid qngg.Value>"
	}

	if v.bulkStr != 0 {
		return v.rt.bulkStrs[v.bulkStr-1]
	}

	s, ok := v.rt.callString(xToStringBuf, v.ref)
	if !ok {
		v.rt.clearException()
	}

	return s
}

// Bool converts the value to a boolean using JavaScript truthiness.
func (v *Value) Bool() bool {
	raw := v.raw()
	if tagOf(raw) == tagBool {
		return int32(raw) != 0
	}

	return v.rt.call(xToBool, v.rt.jsCtx, raw) == 1
}

// Float64 converts the value to a number like JavaScript's Number(). It
// returns 0 if the conversion throws.
func (v *Value) Float64() float64 {
	raw := v.raw()

	switch tag := tagOf(raw); {
	case tag == tagInt:
		return float64(int32(raw))
	case isFloat64Tag(tag):
		return float64Of(raw)
	}

	return math.Float64frombits(v.convert(xToFloat64))
}

// Int32 converts the value to a 32-bit integer like JavaScript's `x | 0`.
// It returns 0 if the conversion throws.
func (v *Value) Int32() int32 {
	if raw := v.raw(); tagOf(raw) == tagInt {
		return int32(raw)
	}

	return int32(v.convert(xToInt32))
}

// Uint32 converts the value to an unsigned 32-bit integer like
// JavaScript's `x >>> 0`. It returns 0 if the conversion throws.
func (v *Value) Uint32() uint32 {
	if raw := v.raw(); tagOf(raw) == tagInt {
		return uint32(int32(raw))
	}

	return uint32(v.convert(xToUint32))
}

// Int64 converts the value to a 64-bit integer, truncating fractions and
// clamping out-of-range numbers. It returns 0 if the conversion throws.
func (v *Value) Int64() int64 {
	if raw := v.raw(); tagOf(raw) == tagInt {
		return int64(int32(raw))
	}

	return int64(v.convert(xToInt64))
}

// BigInt returns the value of a BigInt, or nil if the value is not one.
func (v *Value) BigInt() *big.Int {
	if !v.IsBigInt() {
		return nil
	}

	n, _ := new(big.Int).SetString(v.String(), 10)

	return n
}

// Time returns the time of a Date object.
func (v *Value) Time() (time.Time, error) {
	if err := v.check(); err != nil {
		return time.Time{}, err
	}

	if !v.IsDate() {
		return time.Time{}, newInvalidJsInputErr("Date", v)
	}

	ms := math.Float64frombits(v.rt.call(xToEpochTime, v.rt.jsCtx, v.ref))
	if math.IsNaN(ms) {
		return time.Time{}, errors.New("invalid Date")
	}

	return time.UnixMilli(int64(ms)), nil
}

// Bytes returns a copy of the contents of an ArrayBuffer, typed array or
// DataView.
func (v *Value) Bytes() ([]byte, error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	if !v.IsArrayBuffer() {
		return jsTypedArrayToGo(v)
	}

	res := v.rt.call(xGetArrayBuffer, v.rt.jsCtx, v.ref)
	if res == outFailed {
		return nil, v.rt.takeException()
	}

	var data []byte
	if size := uint32(res); size > 0 {
		data = bytes.Clone(v.rt.view(uint32(res>>32), size))
	}

	return data, nil
}

// MarshalJSON returns the JSON.stringify representation of the value.
// Values that JSON cannot represent, such as undefined and functions, are
// encoded as null.
func (v *Value) MarshalJSON() ([]byte, error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	s, err := v.jsonStringify()
	if err != nil {
		return nil, err
	}

	if s == "undefined" {
		s = "null"
	}

	return []byte(s), nil
}

// Properties.

// Get returns the property `name`. Getters may run, and their exceptions
// are returned.
func (v *Value) Get(name string) (_ *Value, err error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	defer recoverInterrupt(v.rt, &err)

	cname := v.rt.push(name)
	defer v.rt.drop(cname)

	return v.rt.result(v.rt.call(xGetPropertyLen, v.rt.jsCtx, v.ref, uint64(cname.ptr), uint64(len(name))))
}

// GetAs returns the property `name`, converts it to T, and frees the
// intermediate JavaScript value.
func (v *Value) GetAs[T any](name string) (T, error) {
	prop, err := v.Get(name)
	if err != nil {
		var zero T

		return zero, err
	}
	defer prop.Free()

	return prop.As[T]()
}

// GetKey returns the property whose key is the given value, such as a
// symbol.
func (v *Value) GetKey(key *Value) (_ *Value, err error) {
	if err := checkAll(v, key); err != nil {
		return nil, err
	}

	defer recoverInterrupt(v.rt, &err)

	return v.rt.result(v.rt.call(xGetPropertyValue, v.rt.jsCtx, v.ref, key.ref))
}

// Index returns the element at index i.
func (v *Value) Index(i uint32) (_ *Value, err error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	defer recoverInterrupt(v.rt, &err)

	return v.rt.result(v.rt.call(xGetPropertyUint32, v.rt.jsCtx, v.ref, uint64(i)))
}

// IndexAs returns the element at index i, converts it to T, and frees the
// intermediate JavaScript value.
func (v *Value) IndexAs[T any](i uint32) (T, error) {
	elem, err := v.Index(i)
	if err != nil {
		var zero T

		return zero, err
	}
	defer elem.Free()

	return elem.As[T]()
}

// Set sets the property `name` to val, converted with ToValue unless it is
// a *Value. Setters may run, and their exceptions are returned.
func (v *Value) Set(name string, val any) error {
	if err := v.check(); err != nil {
		return err
	}

	raw, owned, err := v.rt.argRaw(val)
	if err != nil {
		return err
	}

	if owned {
		return v.setProp(name, raw, false)
	}

	return v.setProp(name, raw, hasRefCount(raw))
}

// SetKey sets the property whose key is the given value to val, converted
// like in Set.
func (v *Value) SetKey(key *Value, val any) (err error) {
	if err := checkAll(v, key); err != nil {
		return err
	}

	raw, owned, err := v.rt.argRaw(val)
	if err != nil {
		return err
	}

	if owned {
		defer v.rt.freeValue(raw)
	}

	defer recoverInterrupt(v.rt, &err)

	_, err = v.rt.status(v.rt.call(xSetPropertyValue, v.rt.jsCtx, v.ref, key.ref, raw))

	return err
}

// SetIndex sets the element at index i to val, converted like in Set.
func (v *Value) SetIndex(i uint32, val any) error {
	if err := v.check(); err != nil {
		return err
	}

	raw, owned, err := v.rt.argRaw(val)
	if err != nil {
		return err
	}

	if owned {
		return v.setIndex(i, raw, false)
	}

	return v.setIndex(i, raw, hasRefCount(raw))
}

// Has reports whether the value has the property `name`, own or inherited.
func (v *Value) Has(name string) (_ bool, err error) {
	if err := v.check(); err != nil {
		return false, err
	}

	defer recoverInterrupt(v.rt, &err)

	cname := v.rt.push(name)
	defer v.rt.drop(cname)

	return v.rt.status(v.rt.call(xHasPropertyLen, v.rt.jsCtx, v.ref, uint64(cname.ptr), uint64(len(name))))
}

// Delete deletes the own property `name`. It reports false if the property
// exists but cannot be deleted.
func (v *Value) Delete(name string) (_ bool, err error) {
	if err := v.check(); err != nil {
		return false, err
	}

	defer recoverInterrupt(v.rt, &err)

	cname := v.rt.push(name)
	defer v.rt.drop(cname)

	return v.rt.status(v.rt.call(xDeletePropertyLen, v.rt.jsCtx, v.ref, uint64(cname.ptr), uint64(len(name))))
}

// Keys returns the value's own enumerable string keys, like Object.keys.
func (v *Value) Keys() (keys []string, err error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	defer recoverInterrupt(v.rt, &err)

	ok := v.rt.callOut(xGetOwnKeysBuf, v.rt.freePtr, func(data []byte) {
		count := int(binary.LittleEndian.Uint32(data[0:4]))
		keys = make([]string, count)

		pos := 4
		for i := range count {
			n := int(binary.LittleEndian.Uint32(data[pos:]))
			pos += 4
			keys[i] = string(data[pos : pos+n])
			pos += n
		}
	}, v.ref, gpnString|gpnEnumOnly)
	if !ok {
		return nil, v.rt.takeException()
	}

	return keys, nil
}

// Len returns the value of the `length` property as an integer, or 0 if
// it has none.
func (v *Value) Len() int64 {
	return propInt(v, "length")
}

// propInt returns the integer value of a property, or 0.
func propInt(v *Value, name string) int64 {
	prop, err := v.Get(name)
	if err != nil {
		return 0
	}
	defer prop.Free()

	return prop.Int64()
}

// Calls.

// Call calls the function value with the given this value, which may be
// nil for undefined, and arguments. Arguments that are not *Value are
// converted with Runtime.ToValue.
func (v *Value) Call(ctx context.Context, this *Value, args ...any) (_ *Value, err error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	thisRaw := jsUndefined
	if this != nil {
		if thisRaw, err = this.ref, this.check(); err != nil {
			return nil, err
		}
	}

	if err := v.rt.enter(ctx); err != nil {
		return nil, err
	}
	defer v.rt.exit()
	defer recoverInterrupt(v.rt, &err)

	return v.rt.callWith(args, func(argc, argv uint64) uint64 {
		return v.rt.call(xCall, v.rt.jsCtx, v.ref, thisRaw, argc, argv)
	})
}

// CallAs calls the function like Call, converts the result to T, and frees
// the intermediate JavaScript value.
func (v *Value) CallAs[T any](ctx context.Context, this *Value, args ...any) (T, error) {
	res, err := v.Call(ctx, this, args...)
	if err != nil {
		var zero T

		return zero, err
	}
	defer res.Free()

	return res.As[T]()
}

// Invoke calls the method `name` of the value, like value[name](...args).
func (v *Value) Invoke(ctx context.Context, name string, args ...any) (_ *Value, err error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	if !v.IsObject() {
		return nil, errCallFuncOnNonObject
	}

	if err := v.rt.enter(ctx); err != nil {
		return nil, err
	}
	defer v.rt.exit()
	defer recoverInterrupt(v.rt, &err)

	cname := v.rt.push(name)
	defer v.rt.drop(cname)

	return v.rt.callWith(args, func(argc, argv uint64) uint64 {
		return v.rt.call(xInvokeLen, v.rt.jsCtx, v.ref, uint64(cname.ptr), uint64(len(name)), argc, argv)
	})
}

// InvokeAs invokes the method like Invoke, converts the result to T, and
// frees the intermediate JavaScript value.
func (v *Value) InvokeAs[T any](ctx context.Context, name string, args ...any) (T, error) {
	res, err := v.Invoke(ctx, name, args...)
	if err != nil {
		var zero T

		return zero, err
	}
	defer res.Free()

	return res.As[T]()
}

// New calls the value as a constructor, like `new value(...args)`.
func (v *Value) New(ctx context.Context, args ...any) (_ *Value, err error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	if !v.IsConstructor() {
		return nil, errObjectNotAConstructor
	}

	if err := v.rt.enter(ctx); err != nil {
		return nil, err
	}
	defer v.rt.exit()
	defer recoverInterrupt(v.rt, &err)

	return v.rt.callWith(args, func(argc, argv uint64) uint64 {
		return v.rt.call(xCallConstructor, v.rt.jsCtx, v.ref, argc, argv)
	})
}

// Await waits for a promise to settle, running pending jobs, timers and
// async Go calls, and returns its result. A rejection is returned as an
// error, and so is a promise that nothing left could settle.
func (v *Value) Await(ctx context.Context) (_ *Value, err error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	if !v.IsPromise() {
		return nil, newInvalidJsInputErr("Promise", v)
	}

	if err := v.rt.enter(ctx); err != nil {
		return nil, err
	}
	defer v.rt.exit()
	defer recoverInterrupt(v.rt, &err)

	// js_std_await takes ownership of the promise.
	return v.rt.result(v.rt.call(xStdAwait, v.rt.jsCtx, v.rt.dupValue(v.ref)))
}

// As converts the value to a Go value of type T. Objects convert to maps,
// structs (matching fields by their json tag or name) and slices; functions
// convert to Go functions that call them; BigInts convert to *big.Int or to
// integer types they fit in; ProxyValues convert back to the Go value they
// wrap. Properties and elements converted to *Value are clones that the
// caller frees.
func (v *Value) As[T any]() (T, error) {
	if err := v.check(); err != nil {
		var zero T

		return zero, err
	}

	return toGo[T](v)
}

// Export converts the value to its natural Go representation (like As[any]).
func (v *Value) Export() (any, error) {
	return v.As[any]()
}

// objectType is Type for objects.
func (v *Value) objectType() string {
	switch v.kind() {
	case kindProxyValue:
		return "QJSProxyValue"
	case kindDate:
		return "Date"
	case kindError:
		return errorName
	case kindArray:
		return "Array"
	case kindMap:
		return "Map"
	case kindSet:
		return "Set"
	case kindPromise:
		return "Promise"
	case kindConstructor:
		if name, err := v.Get("name"); err == nil {
			defer name.Free()

			if s := name.String(); name.IsString() && s != "" {
				return "Constructor " + s
			}
		}

		return "Constructor"
	case kindFunction:
		return "Function"
	case kindArrayBuffer:
		return "ArrayBuffer"
	case kindRegExp:
		return "RegExp"
	case kindTypedArray:
		return "TypedArray"
	case kindDataView:
		return "DataView"
	}

	return "Object"
}

// argRaw converts arg into a raw JSValue without allocating a *Value for
// primitive Go values. When owned is true, the caller owns the reference
// and must free or hand it over to QuickJS.
func (r *Runtime) argRaw(arg any) (raw uint64, owned bool, err error) {
	switch val := arg.(type) {
	case nil:
		return uint64(tagNull) << 32, false, nil
	case *Value:
		if val == nil {
			return uint64(tagNull) << 32, false, nil
		}

		return val.ref, false, val.check()
	case bool:
		raw = uint64(tagBool) << 32
		if val {
			raw |= 1
		}

		return raw, false, nil
	case int:
		return int64Raw(int64(val)), false, nil
	case int8:
		return int64Raw(int64(val)), false, nil
	case int16:
		return int64Raw(int64(val)), false, nil
	case int32:
		return int64Raw(int64(val)), false, nil
	case int64:
		return int64Raw(val), false, nil
	case uint8:
		return int64Raw(int64(val)), false, nil
	case uint16:
		return int64Raw(int64(val)), false, nil
	case uint32:
		return int64Raw(int64(val)), false, nil
	case uint:
		if uint64(val) <= math.MaxInt64 {
			return int64Raw(int64(val)), false, nil
		}
	case uint64:
		if val&(uint64(1)<<uint64SignBitPosition) == 0 {
			return int64Raw(int64(val)), false, nil
		}

		return float64Raw(float64(val)), false, nil
	case float32:
		return float64Raw(float64(val)), false, nil
	case float64:
		return float64Raw(val), false, nil
	}

	v, err := r.ToValue(arg)
	if err != nil {
		return 0, false, err
	}

	return v.take(), true, nil
}

// callWith converts args, copies them into a temporary array and returns
// the result of the C call made by fn with it.
func (r *Runtime) callWith(args []any, fn func(argc, argv uint64) uint64) (*Value, error) {
	var rawBuf [8]uint64

	var ownedBuf [8]uint64

	raws, owned := rawBuf[:0], ownedBuf[:0]

	defer func() {
		if len(owned) == 1 {
			r.freeValue(owned[0])
		} else if len(owned) > 1 {
			r.freeRefs(len(owned), func(i int) uint64 { return owned[i] })
		}
	}()

	for i, arg := range args {
		raw, isOwned, err := r.argRaw(arg)
		if err != nil {
			return nil, fmt.Errorf("argument %d: %w", i, err)
		}

		if isOwned && hasRefCount(raw) {
			owned = append(owned, raw)
		}

		raws = append(raws, raw)
	}

	argv := r.pushValues(raws...)
	defer r.drop(argv)

	return r.result(fn(uint64(len(raws)), uint64(argv.ptr)))
}

// toError converts a thrown value into an *Error in a single wasm call.
func (v *Value) toError() error {
	e := &Error{}

	ok := v.rt.callOut(xGetErrorInfoBuf, v.rt.freePtr, func(data []byte) {
		if len(data) == 0 {
			return
		}

		if data[0] == 0 {
			n := int(binary.LittleEndian.Uint32(data[1:5]))
			e.Message = string(data[5 : 5+n])

			return
		}

		pos := 1
		for _, dst := range [...]*string{&e.Name, &e.Message, &e.Stack} {
			n := binary.LittleEndian.Uint32(data[pos:])
			pos += 4

			if n != notString {
				*dst = string(data[pos : pos+int(n)])
				pos += int(n)
			}
		}
	}, v.ref)
	if !ok {
		v.rt.clearException()
	}

	e.Stack = strings.TrimRight(e.Stack, "\n")

	if v.IsObject() && v.rt.errSym != 0 {
		e.Cause = v.extractErrorCause()
	}

	e.Value = v.extractErrorValue()

	return e
}

func (v *Value) extractErrorCause() error {
	raw := v.rt.call(xGetPropertyValue, v.rt.jsCtx, v.ref, v.rt.errSym)
	if tagOf(raw) == tagException {
		v.rt.clearException()

		return nil
	}

	defer v.rt.freeValue(raw)

	if tagOf(raw) != tagObject {
		return nil
	}

	if objectKind(v.rt.call(xGetKind, v.rt.jsCtx, raw)) != kindProxyValue {
		return nil
	}

	id := uint32(v.rt.call(xGetProxyID, raw))

	goVal, ok := v.rt.registry.Get(id)
	if !ok {
		return nil
	}

	cause, _ := goVal.(error)

	return cause
}

func (v *Value) extractErrorValue() any {
	if !v.IsError() {
		goVal, err := toGo[any](v)
		if err != nil {
			return nil
		}

		return goVal
	}

	keys, err := v.Keys()
	if err != nil || len(keys) == 0 {
		return nil
	}

	props := make(map[string]any, len(keys))
	for _, k := range keys {
		prop, err := v.Get(k)
		if err != nil {
			continue
		}

		if goVal, err := toGo[any](prop); err == nil {
			props[k] = goVal
		}

		prop.Free()
	}

	if len(props) == 0 {
		return nil
	}

	return props
}

// jsonStringify returns JSON.stringify(v), or "undefined" for values JSON
// cannot represent.
func (v *Value) jsonStringify() (_ string, err error) {
	defer recoverInterrupt(v.rt, &err)

	s, ok := v.rt.callString(xJSONStringifyBuf, v.raw())
	if !ok {
		return "", fmt.Errorf("failed to stringify JS value: %w", v.rt.takeException())
	}

	return s, nil
}

// kind classifies the value.
func (v *Value) kind() objectKind {
	raw := v.raw()
	if tagOf(raw) != tagObject {
		return kindNone
	}

	if v.kindPlus1 == 0 {
		v.kindPlus1 = uint8(v.rt.call(xGetKind, v.rt.jsCtx, raw)) + 1
	}

	return objectKind(v.kindPlus1) - 1
}

// isProxyValue reports whether the value wraps a Go value.
func (v *Value) isProxyValue() bool { return v.kind() == kindProxyValue }

// proxyID returns the registry ID of the Go value wrapped by a proxy value,
// or 0 if the value is not one.
func (v *Value) proxyID() uint32 {
	return uint32(v.rt.call(xGetProxyID, v.raw()))
}

// forEach calls fn with every own property key and value, including
// non-enumerable and symbol keys, except `length`, until fn returns an
// error. Properties whose getter throws are skipped. Both values are only
// valid during the call.
func (v *Value) forEach(fn func(key, value *Value) error) error {
	if !v.IsObject() {
		return nil
	}

	entries, err := v.rt.bulkValues(2, xGetOwnEntries, v.ref, gpnString|gpnSymbol|gpnPrivate|gpnNoLength)
	if err != nil {
		// Objects whose keys cannot be listed, such as revoked proxies,
		// have no entries.
		return nil
	}
	defer v.rt.freeBulk(entries)

	vals := entries.vals
	for i := 0; i < len(vals); i += 2 {
		if err := fn(&vals[i], &vals[i+1]); err != nil {
			return err
		}
	}

	return nil
}

// items calls fn with each element of the array-like v, from 0 to its
// length, until fn returns an error. The elements are only valid during the
// call. Getters that throw fail the whole call.
func (v *Value) items(fn func(i int, item *Value) error) error {
	items, err := v.arrayItems()
	if err != nil {
		return err
	}
	defer v.rt.freeBulk(items)

	for i := range items.vals {
		if err := fn(i, &items.vals[i]); err != nil {
			return err
		}
	}

	return nil
}

// arrayItems returns the elements of the array-like v, from 0 to its
// length, which the caller frees with freeBulk.
func (v *Value) arrayItems() (_ bulk, err error) {
	if err := v.check(); err != nil {
		return bulk{}, err
	}

	defer recoverInterrupt(v.rt, &err)

	return v.rt.bulkValues(1, xGetArrayItems, v.ref)
}

// ref returns the JSValue, panicking if it cannot be used.
func (v *Value) raw() uint64 {
	if err := v.check(); err != nil {
		panic(err)
	}

	return v.ref
}

// checkAll reports the first value of vs that cannot be used.
func checkAll(vs ...*Value) error {
	for _, v := range vs {
		if err := v.check(); err != nil {
			return err
		}
	}

	return nil
}

// check reports whether v can be used.
func (v *Value) check() error {
	switch {
	case v == nil:
		return errors.New("nil *qngg.Value")
	case v.freed:
		return ErrFreed
	case v.rt.closed:
		return ErrRuntimeClosed
	}

	return nil
}

// freeWhenCollected frees v, which must be owned and must not be freed
// otherwise, once v is garbage collected. It is for values the library
// keeps internally, with no owner to call Free.
func (v *Value) freeWhenCollected() {
	if v.scope != nil {
		v.scope.detachValue(v)
	}

	v.untrack()
	runtime.AddCleanup(v, v.rt.released.add, v.raw())
}

// take hands the value's reference over to the caller, who passes it to a
// QuickJS function that takes ownership. Values the caller does not own are
// duplicated instead.
func (v *Value) take() uint64 {
	raw := v.raw()
	if v.borrowed {
		return v.rt.dupValue(raw)
	}

	v.freed = true
	if v.scope != nil {
		v.scope.detachValue(v)
	}

	v.untrack()

	return raw
}

// untrack stops leak checking from reporting v, which is freed or handed
// over.
func (v *Value) untrack() {
	if v.rt.leaks != nil {
		v.rt.leaks.untrack(v)
	}
}

// convert runs a QJS_ToX conversion helper. The helpers return 0 when the
// conversion throws, leaving the exception pending, so it is cleared then.
func (v *Value) convert(helper export) uint64 {
	result := v.rt.call(helper, v.rt.jsCtx, v.ref)
	if result == 0 {
		v.rt.clearException()
	}

	return result
}

// setProp sets the property `name` of v to raw, taking raw over unless dup
// is set.
func (v *Value) setProp(name string, raw uint64, dup bool) (err error) {
	defer recoverInterrupt(v.rt, &err)

	cname := v.rt.push(name)
	defer v.rt.drop(cname)

	_, err = v.rt.status(v.rt.call(xSetPropertyLen,
		v.rt.jsCtx, v.ref, uint64(cname.ptr), uint64(len(name)), raw, boolArg(dup)))

	return err
}

// setIndex is setProp for array elements.
func (v *Value) setIndex(i uint32, raw uint64, dup bool) (err error) {
	defer recoverInterrupt(v.rt, &err)

	_, err = v.rt.status(v.rt.call(xSetPropertyUint32, v.rt.jsCtx, v.ref, uint64(i), raw, boolArg(dup)))

	return err
}

func boolArg(b bool) uint64 {
	if b {
		return 1
	}

	return 0
}

// Scope automatically tracks and frees owned *Value instances created while it
// is active on a Runtime. Create one with Runtime.Scope (and defer s.Close())
// or run a callback inside Runtime.WithScope / Runtime.WithScopeAs.
//
// Scopes may be nested. Any owned *Value created while a Scope is on top of the
// runtime's scope stack belongs to that innermost Scope and is freed in reverse
// creation order when Close is called, unless it was already freed, handed over
// to JavaScript, or kept via Scope.Keep.
type Scope struct {
	rt     *Runtime
	vals   []*Value
	closed bool
}

// Scope pushes a new value scope onto the runtime. Every owned *Value created
// until s.Close() is called will be automatically freed when s.Close() runs,
// unless promoted out with s.Keep.
//
//	s := rt.Scope()
//	defer s.Close()
//
//	v, err := rt.Eval(ctx, "({ a: 1, b: 2 })")
//	// v and any values read from it are freed automatically on return.
func (r *Runtime) Scope() *Scope {
	s := &Scope{rt: r}
	r.scopes = append(r.scopes, s)

	return s
}

// WithScope runs fn inside a new Scope and closes the scope when fn returns.
func (r *Runtime) WithScope(fn func(s *Scope) error) error {
	s := r.Scope()
	defer s.Close()

	return fn(s)
}

// WithScopeAs runs fn inside a new Scope, closes the scope when fn returns, and
// returns fn's result. If T is *Value, call s.Keep(v) before returning it so it
// is not freed when the scope closes.
func (r *Runtime) WithScopeAs[T any](fn func(s *Scope) (T, error)) (T, error) {
	s := r.Scope()
	defer s.Close()

	return fn(s)
}

// Keep promotes v out of s so s.Close() will not free it. If s is nested inside
// an outer Scope, v is transferred to that outer Scope; otherwise ownership
// returns to the caller (who must eventually call v.Free()). Keep returns v for
// convenience (e.g. `return s.Keep(v), nil`).
func (s *Scope) Keep(v *Value) *Value {
	if s == nil || s.closed || v == nil || v.scope != s {
		return v
	}

	s.detachValue(v)

	parent := s.parent()
	if parent != nil {
		v.scope = parent
		parent.vals = append(parent.vals, v)
	}

	return v
}

// Close pops s (and any unclosed inner scopes above it) from the runtime and
// frees all remaining tracked values in reverse creation order. Close is
// idempotent.
func (s *Scope) Close() {
	if s == nil || s.closed {
		return
	}

	r := s.rt
	if r == nil {
		s.closed = true
		s.vals = nil

		return
	}

	// Find s in the runtime's scope stack and close any unclosed inner scopes
	// above it first so nested LIFO ordering is always preserved.
	idx := -1

	for i, cur := range slices.Backward(r.scopes) {
		if cur == s {
			idx = i

			break
		}
	}

	if idx >= 0 {
		for i := len(r.scopes) - 1; i > idx; i-- {
			r.scopes[i].closeSelf()
		}

		r.scopes = r.scopes[:idx]
	}

	s.closeSelf()
}

func (s *Scope) closeSelf() {
	if s.closed {
		return
	}

	s.closed = true

	vals := s.vals
	s.vals = nil

	for _, v := range slices.Backward(vals) {
		if v == nil || v.scope != s {
			continue
		}

		v.scope = nil
		if !v.freed && !v.borrowed {
			v.Free()
		}
	}
}

func (s *Scope) parent() *Scope {
	r := s.rt
	if r == nil {
		return nil
	}

	for i := len(r.scopes) - 1; i >= 1; i-- {
		if r.scopes[i] == s {
			return r.scopes[i-1]
		}
	}

	return nil
}

// detachValue clears v.scope and pops v from s.vals when it is the last entry
// (the common LIFO case for temporary internal values), avoiding unbounded
// slice growth inside loops within a long-lived Scope.
func (s *Scope) detachValue(v *Value) {
	v.scope = nil

	if n := len(s.vals); n > 0 && s.vals[n-1] == v {
		s.vals[n-1] = nil
		s.vals = s.vals[:n-1]
	}
}

func (r *Runtime) trackInScope(v *Value) {
	if n := len(r.scopes); n > 0 {
		top := r.scopes[n-1]
		v.scope = top
		top.vals = append(top.vals, v)
	}
}
