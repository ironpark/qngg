package qngg

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"time"
)

// buildRaw creates the JS object or array from b and returns its raw JSValue
// without allocating a *Value wrapper.
func buildRaw(b *objectBuilder, array bool) (_ uint64, err error) {
	r := b.rt
	defer b.release()
	defer recoverInterrupt(r, &err)

	data := r.push(b.data)
	defer r.drop(data)

	raw := r.call(xNewObjectFrom, r.jsCtx, boolArg(array), uint64(data.ptr), uint64(b.n))

	// The values belong to the object now, or were freed.
	b.refs = b.refs[:0]

	if tagOf(raw) == tagException {
		return 0, r.takeException()
	}

	return raw, nil
}

// newStringRaw creates a JS string and returns its raw JSValue without
// allocating a *Value wrapper.
func newStringRaw(rt *Runtime, s string) uint64 {
	str := rt.push(s)
	defer rt.drop(str)

	return rt.call(xNewStringLen, rt.jsCtx, uint64(str.ptr), uint64(len(s)))
}

// newArrayBufferRaw creates a JS ArrayBuffer holding a copy of data and returns
// its raw JSValue without allocating a *Value wrapper.
func newArrayBufferRaw(rt *Runtime, data []byte) uint64 {
	buf := rt.push(data)
	defer rt.drop(buf)

	return rt.call(xNewArrayBufferCopy, rt.jsCtx, uint64(buf.ptr), uint64(len(data)))
}

func addBuilderString(b *objectBuilder, s string) {
	b.data = append(b.data, recordString)
	b.data = binary.LittleEndian.AppendUint32(b.data, uint32(len(s)))
	b.data = append(b.data, s...)
	b.n++
}

func addBuilderOwnedRaw(b *objectBuilder, raw uint64) {
	if hasRefCount(raw) {
		b.refs = append(b.refs, raw)
	}

	b.addRaw(raw)
}

// goStructToJs converts a Go struct to a JavaScript object.
// Includes both fields and methods as object properties.
func (tracker *convTracker) goStructToJs(
	rt *Runtime,
	rtype reflect.Type,
	rval reflect.Value,
) (*Value, error) {
	b := rt.newObjectBuilder()
	plan := structPlanFor(rtype, rt.config.fieldNameMapper)

	if err := tracker.populateStructBuilder(b, rtype, rval, plan); err != nil {
		b.release()

		return nil, err
	}

	return b.build(false)
}

func (tracker *convTracker) goStructToRaw(
	rt *Runtime,
	rtype reflect.Type,
	rval reflect.Value,
	plan *structPlan,
) (uint64, error) {
	b := rt.newObjectBuilder()

	if err := tracker.populateStructBuilder(b, rtype, rval, plan); err != nil {
		b.release()

		return 0, err
	}

	return buildRaw(b, false)
}

func (tracker *convTracker) populateStructBuilder(
	b *objectBuilder,
	rtype reflect.Type,
	rval reflect.Value,
	plan *structPlan,
) error {
	// Fields come from the struct, methods from the original type and
	// value, which keep the methods of pointer receivers.
	structVal := rval
	if rtype.Kind() == reflect.Pointer {
		structVal = rval.Elem()
	}

	if err := tracker.addStructFieldsPlan(b, structVal, plan.fields); err != nil {
		return err
	}

	if len(plan.methods) > 0 {
		return tracker.addStructMethodsPlan(b, rtype, rval, plan.methods)
	}

	return nil
}

// goSliceToJs converts a Go slice to a JavaScript array.
func (tracker *convTracker) goSliceToJs(rt *Runtime, rval reflect.Value) (*Value, error) {
	return tracker.arrayLikeToJS(rt, rval, "slice")
}

// goArrayToJs converts a Go array to a JavaScript array without unnecessary copying.
func (tracker *convTracker) goArrayToJs(rt *Runtime, rval reflect.Value) (*Value, error) {
	return tracker.arrayLikeToJS(rt, rval, "array")
}

func (tracker *convTracker) arrayLikeToJS(
	rt *Runtime,
	rval reflect.Value,
	typeName string,
) (*Value, error) {
	b := rt.newObjectBuilder()

	n := rval.Len()
	for i := range n {
		if err := tracker.addBuilderValue(b, rval.Index(i)); err != nil {
			b.release()

			return nil, newGoToJsErr(typeName+": "+goTypeName(rval.Type()), err)
		}
	}

	return b.build(true)
}

// goMapToJs converts a Go map to a JavaScript object.
// Non-string keys are converted to string representation.
func (tracker *convTracker) goMapToJs(
	rt *Runtime,
	rval reflect.Value,
) (*Value, error) {
	b := rt.newObjectBuilder()

	if err := tracker.populateMapBuilder(b, rval); err != nil {
		b.release()

		return nil, err
	}

	return b.build(false)
}

func (tracker *convTracker) goMapToRaw(
	rt *Runtime,
	rval reflect.Value,
) (uint64, error) {
	b := rt.newObjectBuilder()

	if err := tracker.populateMapBuilder(b, rval); err != nil {
		b.release()

		return 0, err
	}

	return buildRaw(b, false)
}

func (tracker *convTracker) populateMapBuilder(b *objectBuilder, rval reflect.Value) error {
	for iter := rval.MapRange(); iter.Next(); {
		key := iter.Key()

		var keyStr string
		if key.Kind() == reflect.String {
			keyStr = key.String()
		} else {
			keyStr = fmt.Sprintf("%v", key.Interface())
		}

		b.key(keyStr)

		if err := tracker.addBuilderValue(b, iter.Value()); err != nil {
			return newGoToJsErr("map key: "+keyStr, err)
		}
	}

	return nil
}

func (tracker *convTracker) mapStringAnyToRaw(rt *Runtime, m map[string]any) (uint64, error) {
	if m == nil {
		return uint64(tagNull) << 32, nil
	}

	b := rt.newObjectBuilder()

	for k, v := range m {
		b.key(k)

		if err := tracker.addBuilderAny(b, v); err != nil {
			b.release()

			return 0, newGoToJsErr("map key: "+k, err)
		}
	}

	return buildRaw(b, false)
}

func (tracker *convTracker) anySliceToRaw(rt *Runtime, s []any) (uint64, error) {
	if s == nil {
		return uint64(tagNull) << 32, nil
	}

	b := rt.newObjectBuilder()

	for _, item := range s {
		if err := tracker.addBuilderAny(b, item); err != nil {
			b.release()

			return 0, newGoToJsErr("slice: []interface {}", err)
		}
	}

	return buildRaw(b, true)
}

func stringSliceToRaw(rt *Runtime, s []string) (uint64, error) {
	if s == nil {
		return uint64(tagNull) << 32, nil
	}

	b := rt.newObjectBuilder()
	for _, item := range s {
		addBuilderString(b, item)
	}

	return buildRaw(b, true)
}

func intSliceToRaw(rt *Runtime, s []int) (uint64, error) {
	if s == nil {
		return uint64(tagNull) << 32, nil
	}

	b := rt.newObjectBuilder()
	for _, item := range s {
		b.addRaw(int64Raw(int64(item)))
	}

	return buildRaw(b, true)
}

func int64SliceToRaw(rt *Runtime, s []int64) (uint64, error) {
	if s == nil {
		return uint64(tagNull) << 32, nil
	}

	b := rt.newObjectBuilder()
	for _, item := range s {
		b.addRaw(int64Raw(item))
	}

	return buildRaw(b, true)
}

func float64SliceToRaw(rt *Runtime, s []float64) (uint64, error) {
	if s == nil {
		return uint64(tagNull) << 32, nil
	}

	b := rt.newObjectBuilder()
	for _, item := range s {
		b.addRaw(float64Raw(item))
	}

	return buildRaw(b, true)
}

func boolSliceToRaw(rt *Runtime, s []bool) (uint64, error) {
	if s == nil {
		return uint64(tagNull) << 32, nil
	}

	b := rt.newObjectBuilder()
	for _, item := range s {
		b.addRaw(boolRaw(item))
	}

	return buildRaw(b, true)
}

// goNumberToJs converts Go numeric types to appropriate JS number types.
func goNumberToJs[T numberType](rt *Runtime, i T) *Value {
	switch v := any(i).(type) {
	case int32:
		return rt.NewInt32(v)
	case uint32:
		return rt.NewUint32(v)
	case int64:
		return rt.NewInt64(v)
	case float64:
		return rt.NewFloat64(v)
	case float32:
		return rt.NewFloat64(float64(v))
	default:
		// Convert other integer types to int64, floats to float64
		switch any(i).(type) {
		case int, int8, int16:
			return rt.NewInt64(int64(i))
		case uint, uint8, uint16, uint64:
			if uint64(i) > math.MaxInt64 {
				return rt.NewBigUint64(uint64(i))
			}

			return rt.NewInt64(int64(i))
		default:
			return rt.NewFloat64(float64(i))
		}
	}
}

// goComplexToJs converts Go complex numbers to JS objects with real/imag properties.
func goComplexToJs[T complex64 | complex128](rt *Runtime, z T) *Value {
	obj := rt.NewObject()

	var realPart, imagPart float64

	switch v := any(z).(type) {
	case complex64:
		realPart = float64(real(v))
		imagPart = float64(imag(v))
	case complex128:
		realPart = real(v)
		imagPart = imag(v)
	}

	_ = setTake(obj, "real", rt.NewFloat64(realPart))
	_ = setTake(obj, "imag", rt.NewFloat64(imagPart))

	return obj
}

// tryConvertBuiltinTypes handles built-in Go types that don't require reflection.
func tryConvertBuiltinTypes(rt *Runtime, v any) *Value {
	switch val := v.(type) {
	case bool:
		return rt.NewBool(val)
	case string:
		return rt.NewString(val)
	case []byte:
		if val == nil {
			return rt.NewNull()
		}

		return rt.NewArrayBuffer(val)
	case time.Time:
		return rt.NewDate(val)
	case *time.Time:
		if val == nil {
			return rt.NewNull()
		}

		return rt.NewDate(*val)
	case uintptr:
		return rt.NewInt64(int64(val))
	}

	return nil
}

// tryConvertNumeric handles all numeric types in a consolidated way.
func tryConvertNumeric(rt *Runtime, v any) *Value {
	switch val := v.(type) {
	case int:
		return rt.NewInt64(int64(val))
	case int64:
		return rt.NewInt64(val)
	case int32:
		return rt.NewInt32(val)
	case int16:
		return rt.NewInt64(int64(val))
	case int8:
		return rt.NewInt64(int64(val))
	case float64:
		return rt.NewFloat64(val)
	case float32:
		return rt.NewFloat64(float64(val))
	case uint:
		if uint64(val) > math.MaxInt64 {
			return rt.NewBigUint64(uint64(val))
		}

		return rt.NewInt64(int64(val))
	case uint64:
		// Large uint64 values use float64 to avoid overflow
		if val&(uint64(1)<<uint64SignBitPosition) == 0 {
			return rt.NewInt64(int64(val))
		}

		return rt.NewFloat64(float64(val))
	case uint32:
		return rt.NewUint32(val)
	case uint16:
		return rt.NewInt64(int64(val))
	case uint8:
		return rt.NewInt64(int64(val))
	case complex64:
		return goComplexToJs(rt, val)
	case complex128:
		return goComplexToJs(rt, val)
	}

	return nil
}

// convertReflectValue handles types that require reflection.
func (tracker *convTracker) convertReflectValue(rt *Runtime, v any) (*Value, error) {
	rtype := reflect.TypeOf(v)
	rval := reflect.ValueOf(v)

	if rtype.Kind() == reflect.Pointer {
		if rval.IsNil() {
			return rt.NewNull(), nil
		}

		ptr := uint64(rval.Pointer())
		if tracker.track(ptr) {
			return nil, newGoToJsErr(goTypeName(rtype), nil, "recursive pointer")
		}
		defer tracker.untrack(ptr)

		if rtype.Elem().Kind() == reflect.Struct {
			return tracker.goStructToJs(rt, rtype, rval)
		}

		return tracker.toJsValue(rt, rval.Elem().Interface())
	}

	switch rtype.Kind() {
	case reflect.Struct:
		return tracker.goStructToJs(rt, rtype, rval)
	case reflect.Slice:
		if rval.IsNil() {
			return rt.NewNull(), nil
		}

		return tracker.goSliceToJs(rt, rval)
	case reflect.Map:
		if rval.IsNil() {
			return rt.NewNull(), nil
		}

		return tracker.goMapToJs(rt, rval)
	case reflect.Array:
		return tracker.goArrayToJs(rt, rval)
	}

	raw, err := tracker.convertReflectRaw(rt, v)
	if err != nil {
		return nil, err
	}

	return rt.newValue(raw), nil
}

func (tracker *convTracker) convertReflectRaw(rt *Runtime, v any) (uint64, error) {
	rtype := reflect.TypeOf(v)
	rval := reflect.ValueOf(v)

	if rtype.Kind() == reflect.Pointer {
		if rval.IsNil() {
			return uint64(tagNull) << 32, nil
		}

		// Track pointer address for circular reference detection.
		ptr := uint64(rval.Pointer())
		if tracker.track(ptr) {
			return 0, newGoToJsErr(goTypeName(rtype), nil, "recursive pointer")
		}
		defer tracker.untrack(ptr)

		// If pointer points to a struct,
		// preserve the pointer type for method resolution.
		elemType := rtype.Elem()
		if elemType.Kind() == reflect.Struct {
			plan := structPlanFor(rtype, rt.config.fieldNameMapper)

			return tracker.goStructToRaw(rt, rtype, rval, plan)
		}

		return tracker.toJsRaw(rt, rval.Elem().Interface())
	}

	switch rtype.Kind() {
	case reflect.Func:
		fnVal, err := funcToJS(rt, v)
		if err != nil {
			return 0, err
		}

		return fnVal.take(), nil
	case reflect.Struct:
		plan := structPlanFor(rtype, rt.config.fieldNameMapper)

		return tracker.goStructToRaw(rt, rtype, rval, plan)
	case reflect.Slice:
		if rval.IsNil() {
			return uint64(tagNull) << 32, nil
		}

		return tracker.arrayLikeToRaw(rt, rval, "slice")
	case reflect.Map:
		if rval.IsNil() {
			return uint64(tagNull) << 32, nil
		}

		return tracker.goMapToRaw(rt, rval)
	case reflect.Array:
		return tracker.arrayLikeToRaw(rt, rval, "array")
	case reflect.Chan:
		chVal, err := channelToJSObjectValue(rt, rtype, rval)
		if err != nil {
			return 0, err
		}

		return chVal.take(), nil
	case reflect.UnsafePointer:
		return 0, newGoToJsErr(goTypeName(rtype), nil)

	// Handle custom types based on their underlying type.
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return int64Raw(rval.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		uintVal := rval.Uint()
		if uintVal > math.MaxInt64 {
			return float64Raw(float64(uintVal)), nil
		}

		return int64Raw(int64(uintVal)), nil
	case reflect.Float32, reflect.Float64:
		return float64Raw(rval.Float()), nil
	case reflect.String:
		return newStringRaw(rt, rval.String()), nil
	case reflect.Bool:
		return boolRaw(rval.Bool()), nil
	}

	return 0, newGoToJsErr(rtype.Name(), nil)
}

// withJSObject returns a new object that fn fills.
func withJSObject(rt *Runtime, fn func(*Value) error) (*Value, error) {
	obj := rt.NewObject()
	if err := fn(obj); err != nil {
		obj.Free()

		return nil, err
	}

	return obj, nil
}

// addStructFieldsPlan adds the fields of structVal to b using a precomputed
// structFields plan. Fields promoted through a nil embedded pointer are skipped.
func (tracker *convTracker) addStructFieldsPlan(b *objectBuilder, structVal reflect.Value, fields *structFields) error {
	for i := range fields.list {
		field := &fields.list[i]

		var fieldValue reflect.Value

		if field.singleIndex >= 0 {
			fieldValue = structVal.Field(field.singleIndex)
		} else {
			var ok bool

			fieldValue, ok = fieldByIndex(structVal, field.index)
			if !ok {
				continue
			}
		}

		b.data = append(b.data, field.keyRec...)

		if err := tracker.addBuilderValue(b, fieldValue); err != nil {
			return err
		}
	}

	return nil
}

// fieldByIndex returns the field at the index path from structValue, or
// false if the path goes through a nil embedded pointer. Unlike
// reflect.Value.FieldByIndexErr, it does not allocate an error then.
func fieldByIndex(structValue reflect.Value, index []int) (reflect.Value, bool) {
	fieldValue := structValue
	for _, i := range index {
		if fieldValue.Kind() == reflect.Pointer {
			if fieldValue.IsNil() {
				return reflect.Value{}, false
			}

			fieldValue = fieldValue.Elem()
		}

		fieldValue = fieldValue.Field(i)
	}

	return fieldValue, true
}

// addStructMethodsPlan adds the precomputed methods of rval to b.
func (tracker *convTracker) addStructMethodsPlan(
	b *objectBuilder,
	rtype reflect.Type,
	rval reflect.Value,
	methods []structMethod,
) error {
	for i := range methods {
		m := &methods[i]

		jsMethod, err := funcToJS(b.rt, rval.Method(m.index).Interface())
		if err != nil {
			return newGoToJsErr(
				goTypeName(rtype)+"."+m.rawName,
				err,
				"struct method",
			)
		}

		b.data = append(b.data, m.keyRec...)
		b.addValue(jsMethod)
	}

	return nil
}

// arrayLikeToRaw converts arrays and slices to a raw JS array value without
// allocating an intermediate *Value.
func (tracker *convTracker) arrayLikeToRaw(
	rt *Runtime,
	rval reflect.Value,
	typeName string,
) (uint64, error) {
	b := rt.newObjectBuilder()

	n := rval.Len()
	for i := range n {
		if err := tracker.addBuilderValue(b, rval.Index(i)); err != nil {
			b.release()

			return 0, newGoToJsErr(typeName+": "+goTypeName(rval.Type()), err)
		}
	}

	return buildRaw(b, true)
}

// addBuilderValue adds rv directly into b without boxing into any or allocating
// intermediate *Value wrappers for primitives, structs, slices, arrays, maps, or pointers.
//
//nolint:gocognit,gocyclo // handles all Go reflect kinds on the hot Go->JS path
func (tracker *convTracker) addBuilderValue(b *objectBuilder, rv reflect.Value) error {
	if rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			b.addRaw(uint64(tagNull) << 32)

			return nil
		}

		rv = rv.Elem()
	}

	if !rv.IsValid() {
		b.addRaw(uint64(tagNull) << 32)

		return nil
	}

	kind := rv.Kind()
	t := rv.Type()

	switch kind {
	case reflect.String:
		if t == stringType {
			addBuilderString(b, rv.String())

			return nil
		}
	case reflect.Bool:
		if t.PkgPath() == "" {
			b.addRaw(boolRaw(rv.Bool()))

			return nil
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if t.PkgPath() == "" {
			b.addRaw(int64Raw(rv.Int()))

			return nil
		}
	case reflect.Uint8, reflect.Uint16, reflect.Uint32:
		if t.PkgPath() == "" {
			b.addRaw(int64Raw(int64(rv.Uint())))

			return nil
		}
	case reflect.Uint, reflect.Uint64:
		if t.PkgPath() == "" {
			if u := rv.Uint(); u <= math.MaxInt64 {
				b.addRaw(int64Raw(int64(u)))

				return nil
			}
		}
	case reflect.Float32, reflect.Float64:
		if t.PkgPath() == "" {
			b.addRaw(float64Raw(rv.Float()))

			return nil
		}
	case reflect.Struct:
		if !isSpecialStructType(t) {
			plan := structPlanFor(t, b.rt.config.fieldNameMapper)
			if !plan.isError {
				raw, err := tracker.goStructToRaw(b.rt, t, rv, plan)
				if err != nil {
					return err
				}

				addBuilderOwnedRaw(b, raw)

				return nil
			}
		}
	case reflect.Slice:
		switch {
		case rv.IsNil():
			if t.PkgPath() == "" || !t.Implements(errRType) {
				b.addRaw(uint64(tagNull) << 32)

				return nil
			}
		case t == byteSliceType:
			addBuilderOwnedRaw(b, newArrayBufferRaw(b.rt, rv.Bytes()))

			return nil
		case t.PkgPath() == "" || !t.Implements(errRType):
			raw, err := tracker.arrayLikeToRaw(b.rt, rv, "slice")
			if err != nil {
				return err
			}

			addBuilderOwnedRaw(b, raw)

			return nil
		}
	case reflect.Array:
		if t.PkgPath() == "" || !t.Implements(errRType) {
			raw, err := tracker.arrayLikeToRaw(b.rt, rv, "array")
			if err != nil {
				return err
			}

			addBuilderOwnedRaw(b, raw)

			return nil
		}
	case reflect.Map:
		if rv.IsNil() {
			if t.PkgPath() == "" || !t.Implements(errRType) {
				b.addRaw(uint64(tagNull) << 32)

				return nil
			}
		} else if t.PkgPath() == "" || !t.Implements(errRType) {
			raw, err := tracker.goMapToRaw(b.rt, rv)
			if err != nil {
				return err
			}

			addBuilderOwnedRaw(b, raw)

			return nil
		}
	case reflect.Pointer:
		return tracker.addBuilderPointer(b, t, rv)
	}

	return b.value(tracker, rv)
}

func (tracker *convTracker) addBuilderPointer(b *objectBuilder, t reflect.Type, rv reflect.Value) error {
	if t == valuePtrType || t == timePtrType || t == bigIntPtrType {
		return b.convert(tracker, rv)
	}

	if t.Implements(errRType) {
		return b.convert(tracker, rv)
	}

	if rv.IsNil() {
		b.addRaw(uint64(tagNull) << 32)

		return nil
	}

	ptr := uint64(rv.Pointer())
	if tracker.track(ptr) {
		return newGoToJsErr(goTypeName(t), nil, "recursive pointer")
	}
	defer tracker.untrack(ptr)

	if t.Elem().Kind() == reflect.Struct {
		plan := structPlanFor(t, b.rt.config.fieldNameMapper)

		raw, err := tracker.goStructToRaw(b.rt, t, rv, plan)
		if err != nil {
			return err
		}

		addBuilderOwnedRaw(b, raw)

		return nil
	}

	return tracker.addBuilderValue(b, rv.Elem())
}

// addBuilderAny adds a boxed Go value directly into b without allocating an
// intermediate *Value for primitives, strings, maps, slices, or structs.
func (tracker *convTracker) addBuilderAny(b *objectBuilder, v any) error {
	switch val := v.(type) {
	case nil:
		b.addRaw(uint64(tagNull) << 32)

		return nil
	case string:
		addBuilderString(b, val)

		return nil
	case bool:
		b.addRaw(boolRaw(val))

		return nil
	case int:
		b.addRaw(int64Raw(int64(val)))

		return nil
	case int64:
		b.addRaw(int64Raw(val))

		return nil
	case int32:
		b.addRaw(int64Raw(int64(val)))

		return nil
	case int16:
		b.addRaw(int64Raw(int64(val)))

		return nil
	case int8:
		b.addRaw(int64Raw(int64(val)))

		return nil
	case float64:
		b.addRaw(float64Raw(val))

		return nil
	case float32:
		b.addRaw(float64Raw(float64(val)))

		return nil
	case uint8:
		b.addRaw(int64Raw(int64(val)))

		return nil
	case uint16:
		b.addRaw(int64Raw(int64(val)))

		return nil
	case uint32:
		b.addRaw(int64Raw(int64(val)))

		return nil
	}

	raw, err := tracker.toJsRaw(b.rt, v)
	if err != nil {
		return err
	}

	addBuilderOwnedRaw(b, raw)

	return nil
}

// toJsRaw converts any Go value to a raw QuickJS JSValue without allocating
// intermediate *Value wrappers.
//
//nolint:gocyclo // fast concrete type switch for all common Go types
func (tracker *convTracker) toJsRaw(rt *Runtime, v any) (uint64, error) {
	if v == nil {
		return uint64(tagNull) << 32, nil
	}

	switch val := v.(type) {
	case *Value:
		if err := val.check(); err != nil {
			return 0, err
		}

		return rt.dupValue(val.ref), nil
	case string:
		return newStringRaw(rt, val), nil
	case bool:
		return boolRaw(val), nil
	case int:
		return int64Raw(int64(val)), nil
	case int64:
		return int64Raw(val), nil
	case int32:
		return int64Raw(int64(val)), nil
	case int16:
		return int64Raw(int64(val)), nil
	case int8:
		return int64Raw(int64(val)), nil
	case float64:
		return float64Raw(val), nil
	case float32:
		return float64Raw(float64(val)), nil
	case uint8:
		return int64Raw(int64(val)), nil
	case uint16:
		return int64Raw(int64(val)), nil
	case uint32:
		return int64Raw(int64(val)), nil
	case uint:
		if uint64(val) > math.MaxInt64 {
			return rt.call(xNewBigUint64, rt.jsCtx, uint64(val)), nil
		}

		return int64Raw(int64(val)), nil
	case uint64:
		if val&(uint64(1)<<uint64SignBitPosition) == 0 {
			return int64Raw(int64(val)), nil
		}

		return float64Raw(float64(val)), nil
	case uintptr:
		return int64Raw(int64(val)), nil
	case []byte:
		if val == nil {
			return uint64(tagNull) << 32, nil
		}

		return newArrayBufferRaw(rt, val), nil
	case map[string]any:
		return tracker.mapStringAnyToRaw(rt, val)
	case []any:
		return tracker.anySliceToRaw(rt, val)
	case []string:
		return stringSliceToRaw(rt, val)
	case []int:
		return intSliceToRaw(rt, val)
	case []int64:
		return int64SliceToRaw(rt, val)
	case []float64:
		return float64SliceToRaw(rt, val)
	case []bool:
		return boolSliceToRaw(rt, val)
	case error:
		return rt.NewError(val).take(), nil
	case AsyncFunc:
		fnVal, err := asyncFuncToJS(rt, val.fn)
		if err != nil {
			return 0, err
		}

		return fnVal.take(), nil
	case time.Time:
		return rt.NewDate(val).take(), nil
	case *time.Time:
		if val == nil {
			return uint64(tagNull) << 32, nil
		}

		return rt.NewDate(*val).take(), nil
	case *big.Int:
		if val == nil {
			return uint64(tagNull) << 32, nil
		}

		bi, err := rt.newBigInt(val)
		if err != nil {
			return 0, err
		}

		return bi.take(), nil
	case big.Int:
		bi, err := rt.newBigInt(&val)
		if err != nil {
			return 0, err
		}

		return bi.take(), nil
	case complex64:
		return goComplexToJs(rt, val).take(), nil
	case complex128:
		return goComplexToJs(rt, val).take(), nil
	}

	return tracker.convertReflectRaw(rt, v)
}

// toJsValue converts any Go value to a QuickJS Value using the conversion context.
func (tracker *convTracker) toJsValue(rt *Runtime, v any) (*Value, error) {
	if v == nil {
		return rt.NewNull(), nil
	}

	if jsVal, ok := v.(*Value); ok {
		if err := jsVal.check(); err != nil {
			return nil, err
		}

		return jsVal.Clone(), nil
	}

	if err, ok := v.(error); ok {
		return rt.NewError(err), nil
	}

	switch n := v.(type) {
	case AsyncFunc:
		return asyncFuncToJS(rt, n.fn)
	case *big.Int:
		if n == nil {
			return rt.NewNull(), nil
		}

		return rt.newBigInt(n)
	case big.Int:
		return rt.newBigInt(&n)
	case map[string]any:
		raw, err := tracker.mapStringAnyToRaw(rt, n)
		if err != nil {
			return nil, err
		}

		return rt.newValue(raw), nil
	case []any:
		raw, err := tracker.anySliceToRaw(rt, n)
		if err != nil {
			return nil, err
		}

		return rt.newValue(raw), nil
	case []string:
		raw, err := stringSliceToRaw(rt, n)
		if err != nil {
			return nil, err
		}

		return rt.newValue(raw), nil
	case []int:
		raw, err := intSliceToRaw(rt, n)
		if err != nil {
			return nil, err
		}

		return rt.newValue(raw), nil
	case []int64:
		raw, err := int64SliceToRaw(rt, n)
		if err != nil {
			return nil, err
		}

		return rt.newValue(raw), nil
	case []float64:
		raw, err := float64SliceToRaw(rt, n)
		if err != nil {
			return nil, err
		}

		return rt.newValue(raw), nil
	case []bool:
		raw, err := boolSliceToRaw(rt, n)
		if err != nil {
			return nil, err
		}

		return rt.newValue(raw), nil
	}

	if jsVal := tryConvertBuiltinTypes(rt, v); jsVal != nil {
		return jsVal, nil
	}

	if jsVal := tryConvertNumeric(rt, v); jsVal != nil {
		return jsVal, nil
	}

	return tracker.convertReflectValue(rt, v)
}
