package qngg

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
)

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
