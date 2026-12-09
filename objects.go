package qngg

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"strconv"
)

// Function is a Go function callable from JavaScript. A returned error is
// thrown as an Error; return an *Error to throw a TypeError, RangeError and
// so on. A nil value returns undefined. The returned value is handed over
// to JavaScript: do not use or free it afterwards.
type Function func(call *FunctionCall) (*Value, error)

// rawFunction is an internal Function returning a raw JSValue directly,
// avoiding a *Value heap allocation for primitive results of typed Go functions.
type rawFunction func(call *FunctionCall) (uint64, error)

// FunctionCall describes a call of a Function from JavaScript. Its values
// belong to the caller and are only valid until the Function returns; Clone
// them to keep them longer.
type FunctionCall struct {
	rt    *Runtime
	this  *Value
	args  []*Value
	frame *callFrame
}

// Runtime returns the runtime the function was called in.
func (c *FunctionCall) Runtime() *Runtime { return c.rt }

// Context returns the context of the call into JavaScript that led to this
// call, such as the one passed to Runtime.Eval, or context.Background()
// outside of one.
func (c *FunctionCall) Context() context.Context {
	if ctx := c.rt.interrupt.ctx; ctx != nil {
		return ctx
	}

	return context.Background()
}

// This returns the this value of the call.
func (c *FunctionCall) This() *Value { return c.this }

// Args returns the arguments of the call.
func (c *FunctionCall) Args() []*Value { return c.args }

// Arg returns the i-th argument, or undefined if there are fewer arguments.
func (c *FunctionCall) Arg(i int) *Value {
	if i < 0 || i >= len(c.args) {
		return c.rt.borrowValue(jsUndefined)
	}

	return c.args[i]
}

// callFrame holds a FunctionCall and its values, for calls with up to
// len(vals) arguments. The runtime keeps one per level of nested calls and
// reuses it, since a FunctionCall and its values are only valid until the
// Function returns.
type callFrame struct {
	call   FunctionCall
	this   Value
	vals   [4]Value
	ptrs   [4]*Value
	goArgs [8]reflect.Value
}

// callGoFunction implements the jsFunctionProxy import: it calls the Go
// function registered as id with this and the argc arguments at argv. For
// async functions, resolvers points to the resolve and reject functions of
// the promise returned to JavaScript.
//
// An error is only returned when the call cannot complete because the
// runtime was interrupted, and becomes a trap that unwinds wasm.
func (r *Runtime) callGoFunction(thisRef uint64, argc, argv, id, resolvers uint32) (uint64, error) {
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	entry, _ := r.registry.Get(id)

	// Like a sloppy-mode function, a Go function called without a this
	// value gets the global object.
	if tag := tagOf(thisRef); tag == tagUndefined || tag == tagNull {
		thisRef = r.global.ref
	}

	frame := r.callFrame()
	frame.this = Value{rt: r, ref: thisRef, borrowed: true}
	frame.call = FunctionCall{rt: r, this: &frame.this, frame: frame}

	vals, ptrs := frame.vals[:0], frame.ptrs[:0]
	if int(argc) > len(frame.vals) {
		vals, ptrs = make([]Value, 0, argc), make([]*Value, 0, argc)
	}

	data := r.view(argv, 8*argc)
	for i := range argc {
		vals = append(vals, Value{rt: r, ref: binary.LittleEndian.Uint64(data[8*i:]), borrowed: true})
	}

	for i := range vals {
		ptrs = append(ptrs, &vals[i])
	}

	frame.call.args = ptrs

	var (
		result uint64
		err    error
	)

	switch fn := entry.(type) {
	case rawFunction:
		result, err = r.runRawGoFunction(fn, &frame.call)
	case Function:
		result, err = r.runGoFunction(fn, &frame.call)
	default:
		err = errors.New("jsFunctionProxy: function not found")
	}

	if ierr := r.checkInterrupted(); ierr != nil {
		return 0, ierr
	}

	if resolvers != 0 {
		return jsUndefined, r.settle(resolvers, result, err)
	}

	if err != nil {
		return r.throw(err), nil
	}

	return result, nil
}

// runRawGoFunction runs a rawFunction, turning a panic into an error.
func (r *Runtime) runRawGoFunction(fn rawFunction, call *FunctionCall) (raw uint64, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			if ierr := r.interruptErr(); ierr != nil {
				err = ierr

				return
			}

			err = newProxyErr(rec)
		}
	}()

	return fn(call)
}

// callFrame returns the frame for a Go function called at the current level
// of nested calls into wasm.
func (r *Runtime) callFrame() *callFrame {
	for len(r.frames) <= r.callDepth {
		r.frames = append(r.frames, new(callFrame))
	}

	return r.frames[r.callDepth]
}

// runGoFunction runs fn, turning a panic into an error, and hands its result
// over as a raw value.
func (r *Runtime) runGoFunction(fn Function, call *FunctionCall) (raw uint64, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			if ierr := r.interruptErr(); ierr != nil {
				err = ierr

				return
			}

			err = newProxyErr(rec)
		}
	}()

	if fn == nil {
		return 0, errors.New("jsFunctionProxy: function not found")
	}

	result, err := fn(call)
	if err != nil {
		result.Free()

		return 0, err
	}

	if result == nil {
		return jsUndefined, nil
	}

	if err := result.check(); err != nil {
		return 0, fmt.Errorf("invalid return value: %w", err)
	}

	return result.take(), nil
}

// settle resolves or rejects the promise of an async function call, by
// calling one of the resolving functions at resolvers.
func (r *Runtime) settle(resolvers uint32, result uint64, callErr error) (err error) {
	defer recoverInterrupt(r, &err)

	data := r.view(resolvers, 16)

	if callErr != nil {
		return r.settleWith(binary.LittleEndian.Uint64(data[8:]), r.NewError(callErr))
	}

	return r.settleWith(binary.LittleEndian.Uint64(data), r.newValue(result))
}

// settleWith calls fn, a resolving function of a promise, with arg, which
// it frees. An error is only returned when the runtime was interrupted.
func (r *Runtime) settleWith(fn uint64, arg *Value) (err error) {
	defer recoverInterrupt(r, &err)
	defer arg.Free()

	argv := r.pushValues(arg.ref)
	defer r.drop(argv)

	// Resolving functions only throw when out of memory; the call itself
	// succeeded either way.
	if v, err := r.result(r.call(xCall, r.jsCtx, fn, jsUndefined, 1, uint64(argv.ptr))); err == nil {
		v.Free()
	}

	return nil
}

// throw throws err into JavaScript and returns the exception marker.
func (r *Runtime) throw(err error) uint64 {
	errVal := r.NewError(err)

	return r.call(xThrow, r.jsCtx, errVal.take())
}

func newProxyErr(r any) error {
	return fmt.Errorf("panic in Go function: %v\n%s", r, debug.Stack())
}

// proxyRegistry stores Go values referenced from JavaScript by ID: the Go
// functions behind JS functions and the values wrapped by ProxyValues.
// Entries are removed when the JavaScript object is garbage collected. Like
// the runtime, it is only used from one goroutine at a time.
type proxyRegistry struct {
	lastID  uint32
	proxies map[uint32]any
}

func newProxyRegistry() *proxyRegistry {
	return &proxyRegistry{proxies: make(map[uint32]any)}
}

// Register adds v and returns its ID, which is never 0.
func (r *proxyRegistry) Register(v any) uint32 {
	if v == nil {
		return 0
	}

	// IDs are only reused after wrapping around, skipping those in use.
	for {
		r.lastID++
		if _, used := r.proxies[r.lastID]; r.lastID != 0 && !used {
			break
		}
	}

	r.proxies[r.lastID] = v

	return r.lastID
}

// Get returns the value registered as id.
func (r *proxyRegistry) Get(id uint32) (any, bool) {
	v, ok := r.proxies[id]

	return v, ok
}

// Unregister removes id and reports whether it was registered.
func (r *proxyRegistry) Unregister(id uint32) bool {
	_, ok := r.proxies[id]
	delete(r.proxies, id)

	return ok
}

// Len returns the number of registered values.
func (r *proxyRegistry) Len() int {
	return len(r.proxies)
}

// Clear removes all registered values.
func (r *proxyRegistry) Clear() {
	clear(r.proxies)
}

// DynamicObject lets Go code back a JavaScript object with dynamic property
// interception (similar to a JavaScript Proxy). Create a JavaScript object from
// it with Runtime.NewDynamicObject.
//
// Get returning nil exposes JavaScript undefined (return rt.NewNull() for JS
// null). Set receives the converted Go value (from Value.Export) and returns
// whether the assignment succeeded.
type DynamicObject interface {
	Get(key string) any
	Set(key string, val any) bool
	Has(key string) bool
	Delete(key string) bool
	Keys() []string
}

// PropertyDescriptor describes a property defined via Value.DefineProperty,
// matching ECMAScript Object.defineProperty semantics.
//
// If Getter or Setter is non-nil, an accessor property is defined and Value and
// Writable are ignored (as required by JavaScript). Otherwise, a data property
// is defined with Value and Writable. Omitted boolean flags default to false,
// matching Object.defineProperty.
type PropertyDescriptor struct {
	Value        any
	Getter       Function
	Setter       Function
	Writable     bool
	Enumerable   bool
	Configurable bool
}

// NewDynamicObject wraps d in a JavaScript Proxy whose get, set, has,
// deleteProperty, ownKeys, and getOwnPropertyDescriptor traps delegate to d.
// Standard operations such as property access, assignment, `in`, `delete`,
// `Object.keys`, `for..in`, `JSON.stringify`, and object spread work naturally.
func (r *Runtime) NewDynamicObject(d DynamicObject) (*Value, error) {
	if r == nil || r.closed {
		return nil, ErrRuntimeClosed
	}

	if d == nil {
		return nil, errors.New("dynamic object is nil")
	}

	getFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		val := d.Get(call.Arg(0).String())
		if val == nil {
			return call.Runtime().NewUndefined(), nil
		}

		return call.Runtime().ToValue(val)
	})
	defer getFn.Free()

	setFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		goVal, err := call.Arg(1).Export()
		if err != nil {
			return nil, err
		}

		return call.Runtime().NewBool(d.Set(call.Arg(0).String(), goVal)), nil
	})
	defer setFn.Free()

	hasFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		return call.Runtime().NewBool(d.Has(call.Arg(0).String())), nil
	})
	defer hasFn.Free()

	delFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		return call.Runtime().NewBool(d.Delete(call.Arg(0).String())), nil
	})
	defer delFn.Free()

	keysFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		keys := d.Keys()
		if keys == nil {
			return call.Runtime().NewArray(), nil
		}

		return call.Runtime().ToValue(keys)
	})
	defer keysFn.Free()

	factory, err := r.evalInternal("<qngg:dynamic>", `(getFn, setFn, hasFn, delFn, keysFn) => new Proxy({}, {
		get(target, prop, receiver) {
			if (typeof prop !== "string") return Reflect.get(target, prop, receiver);
			return getFn(prop);
		},
		set(target, prop, value, receiver) {
			if (typeof prop !== "string") return Reflect.set(target, prop, value, receiver);
			return setFn(prop, value);
		},
		has(target, prop) {
			if (typeof prop !== "string") return Reflect.has(target, prop);
			return hasFn(prop);
		},
		deleteProperty(target, prop) {
			if (typeof prop !== "string") return Reflect.deleteProperty(target, prop);
			return delFn(prop);
		},
		ownKeys() {
			return keysFn();
		},
		getOwnPropertyDescriptor(target, prop) {
			if (typeof prop !== "string" || !hasFn(prop)) return undefined;
			return { enumerable: true, configurable: true, writable: true, value: getFn(prop) };
		},
	})`)
	if err != nil {
		return nil, err
	}
	defer factory.Free()

	return factory.Call(context.Background(), nil, getFn, setFn, hasFn, delFn, keysFn)
}

// DefineProperty defines or modifies an own property on v using
// Object.defineProperty semantics.
func (v *Value) DefineProperty(name string, desc PropertyDescriptor) error {
	if err := v.check(); err != nil {
		return err
	}

	rt := v.rt

	jsDesc := rt.NewObject()
	defer jsDesc.Free()

	if err := jsDesc.Set("enumerable", desc.Enumerable); err != nil {
		return err
	}

	if err := jsDesc.Set("configurable", desc.Configurable); err != nil {
		return err
	}

	if desc.Getter != nil || desc.Setter != nil {
		if desc.Getter != nil {
			getter := rt.NewFunction(desc.Getter)
			defer getter.Free()

			if err := jsDesc.Set("get", getter); err != nil {
				return err
			}
		}

		if desc.Setter != nil {
			setter := rt.NewFunction(desc.Setter)
			defer setter.Free()

			if err := jsDesc.Set("set", setter); err != nil {
				return err
			}
		}
	} else {
		if err := jsDesc.Set("writable", desc.Writable); err != nil {
			return err
		}

		val := desc.Value
		if val == nil {
			undef := rt.NewUndefined()
			defer undef.Free()

			if err := jsDesc.Set("value", undef); err != nil {
				return err
			}
		} else if err := jsDesc.Set("value", val); err != nil {
			return err
		}
	}

	objCtor, err := rt.Get("Object")
	if err != nil {
		return err
	}
	defer objCtor.Free()

	res, err := objCtor.Invoke(context.Background(), "defineProperty", v, name, jsDesc)
	if err != nil {
		return err
	}

	res.Free()

	return nil
}

// Equals reports whether v == other using JavaScript abstract equality.
func (v *Value) Equals(other *Value) (bool, error) {
	if err := checkAll(v, other); err != nil {
		return false, err
	}

	fn, err := v.rt.evalInternal("<qngg:eq>", `(a, b) => a == b`)
	if err != nil {
		return false, err
	}
	defer fn.Free()

	return fn.CallAs[bool](context.Background(), nil, v, other)
}

// StrictEquals reports whether v === other using JavaScript strict equality.
func (v *Value) StrictEquals(other *Value) (bool, error) {
	if err := checkAll(v, other); err != nil {
		return false, err
	}

	fn, err := v.rt.evalInternal("<qngg:seq>", `(a, b) => a === b`)
	if err != nil {
		return false, err
	}
	defer fn.Free()

	return fn.CallAs[bool](context.Background(), nil, v, other)
}

// InstanceOf reports whether v instanceof ctor.
func (v *Value) InstanceOf(ctor *Value) (bool, error) {
	if err := checkAll(v, ctor); err != nil {
		return false, err
	}

	fn, err := v.rt.evalInternal("<qngg:instanceof>", `(a, b) => a instanceof b`)
	if err != nil {
		return false, err
	}
	defer fn.Free()

	return fn.CallAs[bool](context.Background(), nil, v, ctor)
}

// Prototype returns the prototype of v (like Object.getPrototypeOf(v)).
func (v *Value) Prototype() (*Value, error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	objCtor, err := v.rt.Get("Object")
	if err != nil {
		return nil, err
	}
	defer objCtor.Free()

	return objCtor.Invoke(context.Background(), "getPrototypeOf", v)
}

// SetPrototype sets the prototype of v to proto (like Object.setPrototypeOf(v,
// proto)). Pass nil or a null *Value to set a null prototype.
func (v *Value) SetPrototype(proto *Value) error {
	if err := v.check(); err != nil {
		return err
	}

	var protoArg any

	if proto != nil {
		if err := proto.check(); err != nil {
			return err
		}

		protoArg = proto
	}

	objCtor, err := v.rt.Get("Object")
	if err != nil {
		return err
	}
	defer objCtor.Free()

	res, err := objCtor.Invoke(context.Background(), "setPrototypeOf", v, protoArg)
	if err != nil {
		return err
	}

	res.Free()

	return nil
}

// ForOf iterates over a JavaScript iterable (such as an Array, Set, Map,
// String, Generator, or custom [Symbol.iterator] object), calling fn with each
// yielded element. Each item is valid only during fn (Clone it to retain it
// after fn returns). Returning a non-nil error stops iteration immediately and
// returns that error.
func (v *Value) ForOf(ctx context.Context, fn func(item *Value) error) error {
	if err := v.check(); err != nil {
		return err
	}

	if fn == nil {
		return errors.New("callback is nil")
	}

	var stopErr error

	cb := v.rt.NewFunction(func(call *FunctionCall) (*Value, error) {
		if err := fn(call.Arg(0)); err != nil {
			stopErr = err

			return call.Runtime().NewBool(false), nil //nolint:nilerr // return false to stop JS loop cleanly
		}

		return call.Runtime().NewBool(true), nil
	})
	defer cb.Free()

	runner, err := v.rt.evalInternal("<qngg:forof>", `(iter, cb) => {
		for (const item of iter) {
			if (!cb(item)) break;
		}
	}`)
	if err != nil {
		return err
	}
	defer runner.Free()

	res, err := runner.Call(ctx, nil, v, cb)
	if err != nil {
		return err
	}

	res.Free()

	return stopErr
}

// TypedArrayKind is the element type of a TypedArray. Its values are those
// of QuickJS's JSTypedArrayEnum.
type TypedArrayKind int8

// TypedArray kinds, in the order of JSTypedArrayEnum.
const (
	TypedArrayUint8Clamped TypedArrayKind = iota // Uint8ClampedArray
	TypedArrayInt8                               // Int8Array
	TypedArrayUint8                              // Uint8Array
	TypedArrayInt16                              // Int16Array
	TypedArrayUint16                             // Uint16Array
	TypedArrayInt32                              // Int32Array
	TypedArrayUint32                             // Uint32Array
	TypedArrayBigInt64                           // BigInt64Array
	TypedArrayBigUint64                          // BigUint64Array
	TypedArrayFloat16                            // Float16Array
	TypedArrayFloat32                            // Float32Array
	TypedArrayFloat64                            // Float64Array
)

var typedArrayNames = [...]string{
	TypedArrayUint8Clamped: "Uint8ClampedArray",
	TypedArrayInt8:         "Int8Array",
	TypedArrayUint8:        "Uint8Array",
	TypedArrayInt16:        "Int16Array",
	TypedArrayUint16:       "Uint16Array",
	TypedArrayInt32:        "Int32Array",
	TypedArrayUint32:       "Uint32Array",
	TypedArrayBigInt64:     "BigInt64Array",
	TypedArrayBigUint64:    "BigUint64Array",
	TypedArrayFloat16:      "Float16Array",
	TypedArrayFloat32:      "Float32Array",
	TypedArrayFloat64:      "Float64Array",
}

var typedArraySizes = [...]uint8{
	TypedArrayUint8Clamped: 1,
	TypedArrayInt8:         1,
	TypedArrayUint8:        1,
	TypedArrayInt16:        2,
	TypedArrayUint16:       2,
	TypedArrayInt32:        4,
	TypedArrayUint32:       4,
	TypedArrayBigInt64:     8,
	TypedArrayBigUint64:    8,
	TypedArrayFloat16:      2,
	TypedArrayFloat32:      4,
	TypedArrayFloat64:      8,
}

// String returns the name of the kind's constructor, such as
// "Float64Array".
func (k TypedArrayKind) String() string {
	if !k.valid() {
		return "TypedArrayKind(" + strconv.Itoa(int(k)) + ")"
	}

	return typedArrayNames[k]
}

// BytesPerElement returns the size of an element in bytes, like the
// constructor's BYTES_PER_ELEMENT, or 0 if k is not a known kind.
func (k TypedArrayKind) BytesPerElement() int {
	if !k.valid() {
		return 0
	}

	return int(typedArraySizes[k])
}

func (k TypedArrayKind) valid() bool { return k >= 0 && int(k) < len(typedArrayNames) }

// TypedArrayInfo describes the bytes a TypedArray views, as read from the
// object's internal slots by Value.TypedArrayInfo.
type TypedArrayInfo struct {
	// Kind is the element type, from the object's class: unlike its
	// prototype or constructor, JavaScript cannot change or spoof it.
	Kind TypedArrayKind
	// Addr is the address of the first viewed byte in the runtime's linear
	// memory, or 0 when ByteLen is 0. It is only an identity key: two
	// TypedArrays of one runtime share bytes exactly when their
	// [Addr, Addr+ByteLen) ranges intersect. It is valid until JavaScript
	// runs again, which may detach, transfer or resize the buffer and so
	// free or move its bytes, or the TypedArray is freed. It grants no
	// access to the bytes: copy them with Value.ReadTypedArrayBytes and
	// Value.WriteTypedArrayBytes, which look the view up afresh.
	Addr uint32
	// ByteLen is the number of bytes viewed: the length of the TypedArray
	// times Kind.BytesPerElement().
	ByteLen uint32
	// Immutable reports whether the underlying ArrayBuffer is immutable,
	// as made by ArrayBuffer.prototype.transferToImmutable, so that the
	// TypedArray cannot be written.
	Immutable bool
}

var (
	errNotTypedArray       = errors.New("not a TypedArray, or its buffer is detached or out of bounds")
	errImmutableTypedArray = errors.New("TypedArray buffer is immutable")
	errTypedArrayLength    = errors.New("TypedArray byte length mismatch")
)

// TypedArrayInfo reports the kind and the bytes viewed by a TypedArray,
// such as a Float64Array, from the object's internal slots. No JavaScript
// runs: no getter, proxy trap, prototype or constructor is consulted, so
// none can run or spoof the result.
//
// It reports false for every value that is not a TypedArray, including
// DataViews, ArrayBuffers, proxies of TypedArrays and objects merely
// inheriting from a TypedArray prototype, and for TypedArrays whose buffer
// is detached or that a resizable buffer no longer covers.
//
// The result describes the view at the time of the call: any JavaScript
// that runs afterwards may change it (see TypedArrayInfo.Addr).
func (v *Value) TypedArrayInfo() (TypedArrayInfo, bool) {
	v.raw()

	return v.typedArrayInfo()
}

// ReadTypedArrayBytes copies the bytes viewed by a TypedArray into dst and
// returns the number of bytes copied, the smaller of len(dst) and the
// view's byte length. The bytes are the elements' in-memory representation,
// which is little-endian. It fails if TypedArrayInfo would report false.
// No JavaScript runs.
func (v *Value) ReadTypedArrayBytes(dst []byte) (_ int, err error) {
	if err := v.check(); err != nil {
		return 0, err
	}

	defer recoverInterrupt(v.rt, &err)

	info, ok := v.typedArrayInfo()
	if !ok {
		return 0, errNotTypedArray
	}

	n := uint32(min(uint64(len(dst)), uint64(info.ByteLen)))
	if n > 0 {
		copy(dst, v.rt.view(info.Addr, n))
	}

	return int(n), nil
}

// WriteTypedArrayBytes overwrites all the bytes viewed by a TypedArray with
// src, which must be exactly as long as the view, in the little-endian
// in-memory representation of the elements. It fails, writing nothing, if
// TypedArrayInfo would report false, if the underlying ArrayBuffer is
// immutable, or if the lengths differ. No JavaScript runs.
func (v *Value) WriteTypedArrayBytes(src []byte) (err error) {
	if err := v.check(); err != nil {
		return err
	}

	defer recoverInterrupt(v.rt, &err)

	info, ok := v.typedArrayInfo()

	switch {
	case !ok:
		return errNotTypedArray
	case info.Immutable:
		return errImmutableTypedArray
	case uint64(len(src)) != uint64(info.ByteLen):
		return fmt.Errorf("%w: %s views %d bytes, got %d", errTypedArrayLength, info.Kind, info.ByteLen, len(src))
	}

	if len(src) > 0 {
		copy(v.rt.view(info.Addr, info.ByteLen), src)
	}

	return nil
}

// typedArrayInfo is TypedArrayInfo for a value that passed check.
func (v *Value) typedArrayInfo() (TypedArrayInfo, bool) {
	// The kind, when already known, saves a call for other objects.
	if tagOf(v.ref) != tagObject || (v.kindPlus1 != 0 && v.kind() != kindTypedArray) {
		return TypedArrayInfo{}, false
	}

	r := v.rt

	out := r.alloc(16)
	defer r.drop(out)

	// QJS_GetTypedArrayInfo returns an int: -1, with no exception pending,
	// when the value is not a usable TypedArray.
	if int32(r.call(xGetTypedArrayInfo, r.jsCtx, v.ref, uint64(out.ptr))) < 0 {
		return TypedArrayInfo{}, false
	}

	buf := r.view(out.ptr, 16)

	kind := binary.LittleEndian.Uint32(buf[0:])
	if kind >= uint32(len(typedArrayNames)) {
		return TypedArrayInfo{}, false
	}

	v.kindPlus1 = uint8(kindTypedArray) + 1

	return TypedArrayInfo{
		Kind:      TypedArrayKind(kind),
		Addr:      binary.LittleEndian.Uint32(buf[4:]),
		ByteLen:   binary.LittleEndian.Uint32(buf[8:]),
		Immutable: binary.LittleEndian.Uint32(buf[12:]) != 0,
	}, true
}
