package qngg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"time"
)

// toGo converts a JS value to T. A sample of T's dynamic type may be given
// when T is an interface.
func toGo[T any](input *Value, samples ...T) (T, error) {
	var tracker convTracker

	if len(samples) == 0 {
		var zero T

		if ok, err := toGoFast(&tracker, input, any(&zero)); ok {
			return zero, err
		}

		result, err := toGoValue(&tracker, input, reflect.TypeFor[T]())
		v, _ := result.(T)

		return v, err
	}

	result, err := toGoValue(&tracker, input, targetOf(samples...))
	v, _ := result.(T)

	return v, err
}

// toGoFast handles the most common concrete target types without reflect or
// boxing overhead. It returns (false, nil) to fall back to the generic path.
//
//nolint:gocognit,gocyclo // fast concrete type switch for common Go targets
func toGoFast(tracker *convTracker, input *Value, dst any) (bool, error) {
	raw := input.raw()
	tag := tagOf(raw)

	switch p := dst.(type) {
	case *any:
		val, err := elemToGoAny(tracker, input)
		if err != nil {
			return true, fmt.Errorf("[ToGoValue] %w", err)
		}

		*p = val

		return true, nil
	case *map[string]any:
		if tag == tagObject {
			if k := input.kind(); k == kindObject || k == kindMap {
				m, err := jsObjectToMapStringAny(tracker, input)
				if err != nil {
					return true, fmt.Errorf("[ToGoValue] %w", err)
				}

				*p = m

				return true, nil
			}
		}
	case *string:
		if isStringTag(tag) {
			*p = input.String()

			return true, nil
		}
	case *bool:
		if tag == tagBool {
			*p = int32(raw) != 0

			return true, nil
		}
	case *int:
		if tag == tagInt {
			*p = int(int32(raw))

			return true, nil
		}
	case *int32:
		if tag == tagInt {
			*p = int32(raw)

			return true, nil
		}
	case *int64:
		if tag == tagInt {
			*p = int64(int32(raw))

			return true, nil
		}
	case *float64:
		switch {
		case tag == tagInt:
			*p = float64(int32(raw))

			return true, nil
		case isFloat64Tag(tag):
			f := float64Of(raw)
			if !math.IsNaN(f) && !math.IsInf(f, 0) {
				*p = f

				return true, nil
			}
		}
	case *[]any:
		if tag == tagObject && input.kind() == kindArray {
			s, err := jsArrayToAnySlice(tracker, input)
			if err != nil {
				return true, fmt.Errorf("[ToGoValue] %w", err)
			}

			*p = s

			return true, nil
		}
	case *[]string:
		if tag == tagObject && input.kind() == kindArray {
			s, err := jsArrayToStringSlice(tracker, input)
			if err != nil {
				return true, fmt.Errorf("[ToGoValue] %w", err)
			}

			*p = s

			return true, nil
		}
	case *[]int:
		if tag == tagObject && input.kind() == kindArray {
			s, err := jsArrayToIntSlice(tracker, input)
			if err != nil {
				return true, fmt.Errorf("[ToGoValue] %w", err)
			}

			*p = s

			return true, nil
		}
	case *[]int64:
		if tag == tagObject && input.kind() == kindArray {
			s, err := jsArrayToInt64Slice(tracker, input)
			if err != nil {
				return true, fmt.Errorf("[ToGoValue] %w", err)
			}

			*p = s

			return true, nil
		}
	case *[]float64:
		if tag == tagObject && input.kind() == kindArray {
			s, err := jsArrayToFloat64Slice(tracker, input)
			if err != nil {
				return true, fmt.Errorf("[ToGoValue] %w", err)
			}

			*p = s

			return true, nil
		}
	case *[]bool:
		if tag == tagObject && input.kind() == kindArray {
			s, err := jsArrayToBoolSlice(tracker, input)
			if err != nil {
				return true, fmt.Errorf("[ToGoValue] %w", err)
			}

			*p = s

			return true, nil
		}
	}

	return false, nil
}

var (
	valueType    = reflect.TypeFor[Value]()
	valuePtrType = reflect.TypeFor[*Value]()
)

// elemToGoAny converts a JS value to its natural Go any representation without
// reflection or convertResult overhead for primitives, plain objects, and arrays.
func elemToGoAny(tracker *convTracker, v *Value) (any, error) {
	raw := v.ref
	switch tag := tagOf(raw); {
	case tag == tagInt:
		return int64(int32(raw)), nil
	case isStringTag(tag):
		return v.String(), nil
	case tag == tagBool:
		return int32(raw) != 0, nil
	case tag == tagNull || tag == tagUndefined:
		return nil, nil
	case isFloat64Tag(tag):
		f := float64Of(raw)
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			if isFloatWholeNumber(f) {
				return int64(f), nil
			}

			return f, nil
		}
	case tag == tagObject:
		switch v.kind() {
		case kindArray:
			return jsArrayToAnySlice(tracker, v)
		case kindObject:
			return jsObjectToMapStringAny(tracker, v)
		}
	}

	return toGoValue(tracker, v, nil)
}

// toGoValue converts a JS value to the Go type target, or to whatever Go
// value fits it best when target is nil or an interface.
func toGoValue(tracker *convTracker, input *Value, target reflect.Type) (result any, err error) {
	switch {
	case target == nil:
	case target == valuePtrType:
		return input, nil
	case target == valueType:
		return *input, nil
	case target.Kind() == reflect.Interface:
		target = nil
	}

	defer func() {
		result, err = convertResult("ToGoValue", result, err, target)
	}()

	kind := input.kind()

	// A proxy value converts back to the Go value it wraps.
	if kind == kindProxyValue {
		result, _ = input.rt.registry.Get(input.proxyID())

		return result, nil
	}

	var ok bool
	if result, ok, err = jsPrimitivesToGo(input, kind, target); ok {
		return result, err
	}

	switch kind {
	case kindDate:
		result, err = jsTimeToGo(input)
	case kindRegExp:
		result = input.String()
	case kindArrayBuffer:
		result, err = jsArrayBufferToGo(input)
	case kindTypedArray, kindDataView:
		result, err = jsTypedArrayToGo(input)
	case kindSet:
		result, err = jsSetToGo(tracker, input, target)
	case kindArray:
		result, err = jsArrayToGo(tracker, input, target)
	default:
		result, err = jsObjectToGo(tracker, input, target)
	}

	return result, err
}

// elemToGo is toGoValue for a property or element of the value being
// converted, which is only valid during the conversion: *Value and Value
// targets get a clone that the caller owns.
func elemToGo(tracker *convTracker, input *Value, target reflect.Type) (any, error) {
	switch target {
	case nil:
		return elemToGoAny(tracker, input)
	case valuePtrType:
		return input.Clone(), nil
	case valueType:
		clone := input.Clone()
		// The caller frees a copy, which the leak check cannot follow.
		clone.untrack()

		return *clone, nil
	}

	return toGoValue(tracker, input, target)
}

// jsNumberToGo converts JavaScript numbers to Go numeric types.
func jsNumberToGo(input *Value, target reflect.Type) (result any, err error) {
	defer func() {
		result, err = convertResult("JsNumberToGo", result, err, target)
	}()

	if input.IsBigInt() {
		return jsBigIntToGo(input, target)
	}

	if err := canConvertToGoNumber(input); err != nil {
		return nil, err
	}

	floatVal := input.Float64()

	if target == nil {
		// Prefer int64 for whole numbers
		if isFloatWholeNumber(floatVal) {
			return int64(floatVal), nil
		}

		return floatVal, nil
	}

	if isNumericType(target) {
		return convertFloatToGo(floatVal, target)
	}

	return nil, newInvalidGoTypeErr("numeric type", zeroOf(target))
}

var (
	bigIntType    = reflect.TypeFor[big.Int]()
	bigIntPtrType = reflect.TypeFor[*big.Int]()
)

// jsBigIntToGo converts a JS BigInt into the Go *big.Int/big.Int.
func jsBigIntToGo(input *Value, target reflect.Type) (result any, err error) {
	defer func() {
		result, err = convertResult("JsBigIntToGo", result, err, target)
	}()

	bigInt := input.BigInt()
	if bigInt == nil {
		return nil, newJsToGoErr(input, nil, "BigInt")
	}

	switch target {
	case nil, bigIntPtrType:
		return bigInt, nil
	case bigIntType:
		return *bigInt, nil
	}

	result, err = bigIntToGoInteger(bigInt, target)
	if err != nil {
		return nil, fmt.Errorf("cannot convert BigInt %s: %w", bigInt, err)
	}

	return result, nil
}

// bigIntToGoInteger converts n to the integer type t, if it fits.
func bigIntToGoInteger(n *big.Int, t reflect.Type) (any, error) {
	out := reflect.New(t).Elem()

	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if !n.IsInt64() || out.OverflowInt(n.Int64()) {
			return nil, fmt.Errorf("out of range for %s", t)
		}

		out.SetInt(n.Int64())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if !n.IsUint64() || out.OverflowUint(n.Uint64()) {
			return nil, fmt.Errorf("out of range for %s", t)
		}

		out.SetUint(n.Uint64())
	default:
		return nil, newInvalidGoTypeErr("*big.Int, big.Int or an integer", out.Interface())
	}

	return out.Interface(), nil
}

// jsTimeToGo converts a JS Date object into a time.Time value in UTC.
func jsTimeToGo(input *Value) (time.Time, error) {
	t, err := input.Time()
	if err != nil {
		return time.Time{}, newInvokeErr(input, err)
	}

	return t.UTC(), nil
}

// jsArrayBufferToGo converts an ArrayBuffer to a []byte.
func jsArrayBufferToGo(input *Value) ([]byte, error) {
	if !input.IsArrayBuffer() {
		return nil, errNotArrayBuffer
	}

	return input.Bytes()
}

// jsTypedArrayToGo returns a copy of the bytes viewed by a TypedArray or
// DataView.
func jsTypedArrayToGo(input *Value) ([]byte, error) {
	if input.kind().isTypedArray() {
		res := input.rt.call(xGetTypedArrayBytes, input.rt.jsCtx, input.ref)
		if res == outFailed {
			return nil, input.rt.takeException()
		}

		size := uint32(res)
		if size == 0 {
			return nil, nil
		}

		return bytes.Clone(input.rt.view(uint32(res>>32), size)), nil
	}

	buffer, err := input.Get("buffer")
	if err != nil {
		return nil, err
	}
	defer buffer.Free()

	if buffer.IsUndefined() || buffer.IsNull() {
		return nil, errMissingBufferProperty
	}

	if !buffer.IsArrayBuffer() {
		return nil, errNotByteArray
	}

	offset, length := uint(propInt(input, "byteOffset")), uint(propInt(input, "byteLength"))

	fullBytes, err := buffer.Bytes()
	if err != nil {
		return nil, err
	}

	if offset+length > uint(len(fullBytes)) {
		return nil, newMaxLengthExceededErr(length, int64(len(fullBytes)), 0)
	}

	return fullBytes[offset : offset+length], nil
}

func jsSetToGo(tracker *convTracker, input *Value, target reflect.Type) (any, error) {
	if !input.IsSet() {
		return nil, newJsToGoErr(input, nil, "Set")
	}

	arrayVal, err := input.rt.arrayFrom(input)
	if err != nil {
		return nil, err
	}
	defer arrayVal.Free()

	return jsArrayToGo(tracker, arrayVal, target)
}

func jsArrayToGo(tracker *convTracker, input *Value, target reflect.Type) (any, error) {
	return jsArrayToGoValue(tracker, input, target)
}

func mapKeyToString(tracker *convTracker, jsKey *Value) (string, error) {
	if isStringTag(tagOf(jsKey.ref)) {
		return jsKey.String(), nil
	}

	goKey, err := elemToGo(tracker, jsKey, stringType)
	if err != nil {
		return "", newJsToGoErr(jsKey, err, "map key")
	}

	s, _ := goKey.(string)

	return s, nil
}

func jsObjectToMapStringAny(tracker *convTracker, input *Value) (map[string]any, error) {
	raw := input.raw()
	if tracker.track(raw) {
		return nil, newJsToGoErr(input, nil, "circular reference")
	}
	defer tracker.untrack(raw)

	if !input.IsMap() {
		entries, err := input.rt.bulkValues(2, xGetOwnEntries, input.ref, gpnString|gpnSymbol|gpnPrivate|gpnNoLength)
		if err != nil {
			// Objects whose keys cannot be listed, such as revoked proxies,
			// have no entries.
			return make(map[string]any), nil
		}
		defer input.rt.freeBulk(entries)

		vals := entries.vals
		resultMap := make(map[string]any, len(vals)/2)

		for i := 0; i < len(vals); i += 2 {
			k, err := mapKeyToString(tracker, &vals[i])
			if err != nil {
				return nil, err
			}

			val, err := elemToGoAny(tracker, &vals[i+1])
			if err != nil {
				return nil, newJsToGoErr(&vals[i+1], err, "map value")
			}

			resultMap[k] = val
		}

		return resultMap, nil
	}

	resultMap := make(map[string]any)

	err := input.entries(func(key, value *Value) error {
		k, err := mapKeyToString(tracker, key)
		if err != nil {
			return err
		}

		val, err := elemToGoAny(tracker, value)
		if err != nil {
			return newJsToGoErr(value, err, "map value")
		}

		resultMap[k] = val

		return nil
	})
	if err != nil {
		return nil, err
	}

	return resultMap, nil
}

func jsObjectToTypedStringMap[V any](
	tracker *convTracker,
	input *Value,
	valType reflect.Type,
	fast func(v *Value) (V, bool),
) (map[string]V, error) {
	raw := input.raw()
	if tracker.track(raw) {
		return nil, newJsToGoErr(input, nil, "circular reference")
	}
	defer tracker.untrack(raw)

	decodeVal := func(jsVal *Value) (V, error) {
		if v, ok := fast(jsVal); ok {
			return v, nil
		}

		var zero V

		goVal, err := elemToGo(tracker, jsVal, valType)
		if err != nil {
			return zero, newJsToGoErr(jsVal, err, "map value")
		}

		if goVal == nil {
			return zero, nil
		}

		v, _ := goVal.(V)

		return v, nil
	}

	if !input.IsMap() {
		entries, err := input.rt.bulkValues(2, xGetOwnEntries, input.ref, gpnString|gpnSymbol|gpnPrivate|gpnNoLength)
		if err != nil {
			return make(map[string]V), nil
		}
		defer input.rt.freeBulk(entries)

		vals := entries.vals
		resultMap := make(map[string]V, len(vals)/2)

		for i := 0; i < len(vals); i += 2 {
			k, err := mapKeyToString(tracker, &vals[i])
			if err != nil {
				return nil, err
			}

			val, err := decodeVal(&vals[i+1])
			if err != nil {
				return nil, err
			}

			resultMap[k] = val
		}

		return resultMap, nil
	}

	resultMap := make(map[string]V)

	err := input.entries(func(key, value *Value) error {
		k, err := mapKeyToString(tracker, key)
		if err != nil {
			return err
		}

		val, err := decodeVal(value)
		if err != nil {
			return err
		}

		resultMap[k] = val

		return nil
	})
	if err != nil {
		return nil, err
	}

	return resultMap, nil
}

func mapEntryToGo(
	tracker *convTracker,
	jsKey, jsValue *Value,
	goKeyType, goValueType reflect.Type,
) (k, v reflect.Value, err error) {
	goKeyFromJs, keyErr := elemToGo(tracker, jsKey, goKeyType)
	if keyErr != nil {
		return k, v, newJsToGoErr(jsKey, keyErr, "map key")
	}

	k = reflect.ValueOf(goKeyFromJs).Convert(goKeyType)
	goValFromJs, valErr := elemToGo(tracker, jsValue, goValueType)

	switch {
	case valErr != nil:
		return k, v, newJsToGoErr(jsValue, valErr, "map value")
	case goValFromJs == nil:
		v = reflect.Zero(goValueType)
	default:
		v = reflect.ValueOf(goValFromJs).Convert(goValueType)
	}

	return k, v, nil
}

func jsObjectToFastGoMap(tracker *convTracker, input *Value, target reflect.Type) (any, bool, error) {
	var (
		res any
		err error
	)

	switch target {
	case nil, mapStringAnyType:
		res, err = jsObjectToMapStringAny(tracker, input)
	case mapStringStrType:
		res, err = jsObjectToTypedStringMap(tracker, input, stringType, fastElemString)
	case mapStringIntType:
		res, err = jsObjectToTypedStringMap(tracker, input, intType, fastElemInt)
	case mapStringI64Type:
		res, err = jsObjectToTypedStringMap(tracker, input, int64Type, fastElemInt64)
	case mapStringF64Type:
		res, err = jsObjectToTypedStringMap(tracker, input, float64Type, fastElemFloat64)
	case mapStringBolType:
		res, err = jsObjectToTypedStringMap(tracker, input, boolType, fastElemBool)
	default:
		return nil, false, nil
	}

	if err != nil {
		return nil, true, fmt.Errorf("[JsObjectOrMapToGoMap] %w", err)
	}

	return res, true, nil
}

func jsObjectOrMapToGoMap(tracker *convTracker, input *Value, target reflect.Type) (result any, err error) {
	if !input.IsObject() {
		return nil, newInvalidJsInputErr("object", input)
	}

	if res, ok, err := jsObjectToFastGoMap(tracker, input, target); ok {
		return res, err
	}

	defer func() {
		result, err = convertResult("JsObjectOrMapToGoMap", result, err, target)
	}()

	if tracker.track(input.raw()) {
		return nil, newJsToGoErr(input, nil, "circular reference")
	}
	defer tracker.untrack(input.raw())

	mapType := target
	targetKeyType := mapType.Key()
	targetValueType := mapType.Elem()

	if !input.IsMap() {
		entries, err := input.rt.bulkValues(2, xGetOwnEntries, input.ref, gpnString|gpnSymbol|gpnPrivate|gpnNoLength)
		if err != nil {
			return reflect.MakeMap(mapType).Interface(), nil
		}
		defer input.rt.freeBulk(entries)

		vals := entries.vals
		resultMap := reflect.MakeMapWithSize(mapType, len(vals)/2)

		for i := 0; i < len(vals); i += 2 {
			targetKey, targetValue, err := mapEntryToGo(tracker, &vals[i], &vals[i+1], targetKeyType, targetValueType)
			if err != nil {
				return nil, err
			}

			resultMap.SetMapIndex(targetKey, targetValue)
		}

		return resultMap.Interface(), nil
	}

	resultMap := reflect.MakeMap(mapType)

	err = input.entries(func(key, value *Value) error {
		targetKey, targetValue, err := mapEntryToGo(tracker, key, value, targetKeyType, targetValueType)
		if err != nil {
			return err
		}

		resultMap.SetMapIndex(targetKey, targetValue)

		return nil
	})
	if err != nil {
		return nil, err
	}

	return resultMap.Interface(), nil
}

// jsObjectOrMapToGoStruct converts a JS object to target, a struct type
// or a pointer to one.
func jsObjectOrMapToGoStruct(tracker *convTracker, input *Value, target reflect.Type) (result any, err error) {
	if !input.IsObject() {
		return nil, newInvalidJsInputErr("object", input)
	}

	defer func() {
		result, err = convertResult("JsObjectOrMapToGoStruct", result, err, target)
	}()

	structType := target
	if structType.Kind() == reflect.Pointer {
		structType = structType.Elem()
	}

	structPtr := reflect.New(structType)
	fields := structFieldsFor(structType, input.rt.config.fieldNameMapper)

	if err := decodeObjectIntoStruct(tracker, input, structPtr.Elem(), fields); err != nil {
		return nil, err
	}

	if target.Kind() == reflect.Pointer {
		return structPtr.Interface(), nil
	}

	return structPtr.Elem().Interface(), nil
}

func decodeObjectIntoStruct(
	tracker *convTracker,
	input *Value,
	structValue reflect.Value,
	fields *structFields,
) error {
	raw := input.raw()
	if tracker.track(raw) {
		return newJsToGoErr(input, nil, "circular reference")
	}
	defer tracker.untrack(raw)

	return processObjectFields(tracker, input, structValue, fields)
}

// processObjectFields processes each field in the JavaScript object.
func processObjectFields(
	tracker *convTracker,
	obj *Value,
	structValue reflect.Value,
	fields *structFields,
) error {
	if !obj.IsMap() {
		entries, err := obj.rt.bulkValues(2, xGetOwnEntries, obj.ref, gpnString|gpnSymbol|gpnPrivate|gpnNoLength)
		if err != nil {
			return nil
		}
		defer obj.rt.freeBulk(entries)

		vals := entries.vals
		for i := 0; i < len(vals); i += 2 {
			val := &vals[i+1]
			if tag := tagOf(val.ref); tag == tagNull || tag == tagUndefined {
				continue
			}

			idx, ok := fields.byName[vals[i].String()]
			if !ok {
				continue
			}

			field := &fields.list[idx]

			var fv reflect.Value
			if field.singleIndex >= 0 {
				fv = structValue.Field(field.singleIndex)
			} else {
				fv = fieldByIndexAlloc(structValue, field.index)
			}

			if err := setFieldValue(tracker, fv, val, field); err != nil {
				return err
			}
		}

		return nil
	}

	return obj.entries(func(key, value *Value) error {
		if value.IsNull() || value.IsUndefined() {
			return nil
		}

		i, ok := fields.byName[key.String()]
		if !ok {
			return nil
		}

		field := &fields.list[i]

		var fv reflect.Value
		if field.singleIndex >= 0 {
			fv = structValue.Field(field.singleIndex)
		} else {
			fv = fieldByIndexAlloc(structValue, field.index)
		}

		return setFieldValue(tracker, fv, value, field)
	})
}

// fieldByIndexAlloc returns the field at the index path from structValue,
// allocating nil embedded pointers on the way.
func fieldByIndexAlloc(structValue reflect.Value, index []int) reflect.Value {
	fieldValue := structValue
	for _, i := range index {
		if fieldValue.Kind() == reflect.Pointer {
			if fieldValue.IsNil() {
				fieldValue.Set(reflect.New(fieldValue.Type().Elem()))
			}

			fieldValue = fieldValue.Elem()
		}

		fieldValue = fieldValue.Field(i)
	}

	return fieldValue
}

// trySetBuiltinField sets fieldValue directly from jsValue without boxing when
// the JS tag directly matches the Go builtin field kind.
//
//nolint:gocognit,gocyclo // handles all Go builtin primitive kinds directly
func trySetBuiltinField(fieldValue reflect.Value, jsValue *Value, kind reflect.Kind) bool {
	raw := jsValue.ref
	tag := tagOf(raw)

	switch kind {
	case reflect.String:
		if isStringTag(tag) {
			fieldValue.SetString(jsValue.String())

			return true
		}
	case reflect.Bool:
		if tag == tagBool {
			fieldValue.SetBool(int32(raw) != 0)

			return true
		}
	case reflect.Int, reflect.Int64, reflect.Int32:
		if tag == tagInt {
			fieldValue.SetInt(int64(int32(raw)))

			return true
		}

		if isFloat64Tag(tag) {
			f := float64Of(raw)
			if !math.IsNaN(f) && !math.IsInf(f, 0) && numericBoundsCheck(f, kind) == nil {
				fieldValue.SetInt(int64(f))

				return true
			}
		}
	case reflect.Int8:
		if tag == tagInt {
			if n := int32(raw); n >= math.MinInt8 && n <= math.MaxInt8 {
				fieldValue.SetInt(int64(n))

				return true
			}
		}
	case reflect.Int16:
		if tag == tagInt {
			if n := int32(raw); n >= math.MinInt16 && n <= math.MaxInt16 {
				fieldValue.SetInt(int64(n))

				return true
			}
		}
	case reflect.Uint, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if tag == tagInt {
			if n := int32(raw); n >= 0 {
				fieldValue.SetUint(uint64(n))

				return true
			}
		}

		if isFloat64Tag(tag) {
			f := float64Of(raw)
			if !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && numericBoundsCheck(f, kind) == nil {
				fieldValue.SetUint(uint64(f))

				return true
			}
		}
	case reflect.Uint8:
		if tag == tagInt {
			if n := int32(raw); n >= 0 && n <= math.MaxUint8 {
				fieldValue.SetUint(uint64(n))

				return true
			}
		}
	case reflect.Uint16:
		if tag == tagInt {
			if n := int32(raw); n >= 0 && n <= math.MaxUint16 {
				fieldValue.SetUint(uint64(n))

				return true
			}
		}
	case reflect.Float32, reflect.Float64:
		if tag == tagInt {
			fieldValue.SetFloat(float64(int32(raw)))

			return true
		}

		if isFloat64Tag(tag) {
			f := float64Of(raw)
			if !math.IsNaN(f) && !math.IsInf(f, 0) && numericBoundsCheck(f, kind) == nil {
				fieldValue.SetFloat(f)

				return true
			}
		}
	}

	return false
}

// setFieldValue sets a struct field from a JS value, through JSON if the
// field implements json.Unmarshaler.
func setFieldValue(tracker *convTracker, fieldValue reflect.Value, jsValue *Value, field *structField) error {
	if field.jsonUnmarshaler {
		jsonStr, err := jsValue.jsonStringify()
		if err != nil {
			return newJsStringifyErr("object/map field "+field.Name, err)
		}

		if err := unmarshalJSON(jsonStr, fieldValue.Addr().Interface()); err != nil {
			return fmt.Errorf("cannot unmarshal json: %w, %s=%s", err, field.Name, jsonStr)
		}

		return nil
	}

	if field.isBuiltin && trySetBuiltinField(fieldValue, jsValue, field.kind) {
		return nil
	}

	if field.kind == reflect.Struct && !isSpecialStructType(field.Type) && jsValue.kind() == kindObject {
		nestedFields := structFieldsFor(field.Type, jsValue.rt.config.fieldNameMapper)
		if err := decodeObjectIntoStruct(tracker, jsValue, fieldValue, nestedFields); err != nil {
			return newJsToGoErr(
				jsValue, err,
				fmt.Sprintf("object/map field '%s':", field.Name),
			)
		}

		return nil
	}

	converted, err := elemToGo(tracker, jsValue, field.Type)
	if err != nil {
		return newJsToGoErr(
			jsValue, err,
			fmt.Sprintf("object/map field '%s':", field.Name),
		)
	}

	fieldValue.Set(reflect.ValueOf(converted))

	return nil
}

func jsObjectToGo(tracker *convTracker, input *Value, target reflect.Type) (any, error) {
	if !input.IsObject() {
		return nil, newInvalidJsInputErr("object", input)
	}

	switch {
	case target == nil || target.Kind() == reflect.Map:
		return jsObjectOrMapToGoMap(tracker, input, target)
	case isGoStruct(target):
		return jsObjectOrMapToGoStruct(tracker, input, target)
	case input.IsArray():
		return jsArrayToGo(tracker, input, target)
	}

	// Fallback for other types
	tempPtr := reflect.New(target)

	jsonString, err := input.jsonStringify()
	if err != nil {
		return nil, newJsStringifyErr("object", err)
	}

	if err = unmarshalJSON(jsonString, tempPtr.Interface()); err != nil {
		err = fmt.Errorf("can not unmarshal json: %w, input=%s", err, jsonString)
	}

	return convertResult("JsObjectToGo", tempPtr.Elem().Interface(), err, target)
}

func jsFuncToGo(input *Value, target reflect.Type) (result any, err error) {
	if !input.IsFunction() {
		return nil, newInvalidJsInputErr("function", input)
	}

	defer func() {
		result, err = convertResult("JsFuncToGo", result, err, target)
	}()

	fnType, err := createGoBindFuncType(target)
	if err != nil {
		return nil, err
	}

	// The Go function may outlive input, so it keeps its own reference,
	// released once the Go function is garbage collected. Each call
	// converts its result with a tracker of its own.
	jsFn := input.Clone()
	jsFn.freeWhenCollected()

	goFunc := func(args []reflect.Value) (results []reflect.Value) {
		var tracker convTracker

		return createJsFunctionHandler(jsFn, &tracker, fnType, args)
	}

	return reflect.MakeFunc(fnType, goFunc).Interface(), nil
}

// createJsFunctionHandler handles the execution of JavaScript functions from Go.
func createJsFunctionHandler(
	input *Value,
	tracker *convTracker,
	fnType reflect.Type,
	args []reflect.Value,
) (results []reflect.Value) {
	results = make([]reflect.Value, fnType.NumOut())
	for i := range fnType.NumOut() {
		results[i] = reflect.Zero(fnType.Out(i))
	}

	ctx := context.Background()
	argStart := 0

	if fnType.NumIn() > 0 && fnType.In(0) == contextType {
		if c, ok := reflect.TypeAssert[context.Context](args[0]); ok && c != nil {
			ctx = c
		}

		argStart = 1
	}

	jsResult, err := input.Call(ctx, input.rt.global, flattenArgs(fnType, args, argStart)...)
	if err != nil {
		results[len(results)-1] = reflect.ValueOf(
			fmt.Errorf("JS function execution failed: %w", err),
		)

		return results
	}

	defer jsResult.Free()

	return handleJsFunctionResult(jsResult, tracker, fnType, results)
}

// flattenArgs returns the arguments of a call of a Go function of type
// fnType starting at argStart, with the variadic slice spread out.
func flattenArgs(fnType reflect.Type, args []reflect.Value, argStart int) []any {
	flat := make([]any, 0, len(args)-argStart)

	for i := argStart; i < len(args); i++ {
		arg := args[i]
		if fnType.IsVariadic() && i == fnType.NumIn()-1 {
			for j := range arg.Len() {
				flat = append(flat, arg.Index(j).Interface())
			}

			break
		}

		flat = append(flat, arg.Interface())
	}

	return flat
}

// handleJsFunctionResult processes the result of a JavaScript function call.
func handleJsFunctionResult(
	jsResult *Value,
	tracker *convTracker,
	fnType reflect.Type,
	results []reflect.Value,
) []reflect.Value {
	numOut := fnType.NumOut()
	if numOut == 0 || (numOut == 1 && isImplementError(fnType.Out(0))) {
		return results
	}

	targetType := fnType.Out(0)

	if jsResult.IsUndefined() || jsResult.IsNull() {
		results[0] = reflect.Zero(targetType)
		if numOut == 2 {
			results[1] = reflect.Zero(fnType.Out(1))
		}

		return results
	}

	goResult, err := toGoValue(tracker, jsResult, targetType)
	if err != nil {
		results[len(results)-1] = reflect.ValueOf(
			fmt.Errorf("failed to convert JS function result '%s' to Go: %w", jsResult.Type(), err),
		)

		return results
	}

	if goResult == nil {
		results[0] = reflect.Zero(targetType)

		return results
	}

	goResultValue := reflect.ValueOf(goResult)

	switch {
	case goResultValue.Type().AssignableTo(targetType):
		results[0] = goResultValue
	case goResultValue.CanConvert(targetType):
		results[0] = goResultValue.Convert(targetType)
	default:
		results[len(results)-1] = reflect.ValueOf(
			fmt.Errorf("failed to convert JS function return value from %T (%v) to %s", goResult, goResult, targetType),
		)

		return results
	}

	if numOut == 2 {
		results[1] = reflect.Zero(fnType.Out(1))
	}

	return results
}

// jsPrimitivesToGo converts JavaScript primitive types to Go types.
func jsPrimitivesToGo(input *Value, kind objectKind, target reflect.Type) (val any, ok bool, err error) {
	switch {
	case input.IsString():
		val, err = jsStringToGo(input, target)
	case input.IsBigInt():
		val, err = jsBigIntToGo(input, target)
	case input.IsNumber():
		val, err = jsNumberToGo(input, target)
	case input.IsBool():
		val = input.Bool()
	case kind == kindError:
		val = input.toError()
	case input.IsNull() || input.IsUndefined():
	case input.IsSymbol():
		err = errors.New("unsupported type: Symbol")
	case kind.isFunction():
		val, err = jsFuncToGo(input, target)
	default:
		return nil, false, nil // No primitive type matched
	}

	return val, true, err
}

// jsStringToGo handles string to various type conversions.
func jsStringToGo(input *Value, targetType reflect.Type) (any, error) {
	stringVal := input.String()

	if targetType != nil {
		if targetType == stringType {
			return stringVal, nil
		}

		if isNumericType(targetType) {
			return stringToNumeric(stringVal, targetType)
		}

		if targetType.Kind() == reflect.Bool {
			return stringVal != "", nil
		}

		// Handle string-based custom types
		if targetType.Kind() == reflect.String {
			// Convert string to custom string type using reflection
			stringValue := reflect.ValueOf(stringVal)
			if stringValue.Type().ConvertibleTo(targetType) {
				return stringValue.Convert(targetType).Interface(), nil
			}
		}
	}

	return stringVal, nil
}
