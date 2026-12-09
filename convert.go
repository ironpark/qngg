package qngg

import (
	"context"
	"encoding/binary"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// convTracker tracks the objects being converted, Go pointers or JS
// values, to detect circular references. Small nesting depths stay in an
// inline array without allocating a map.
type convTracker struct {
	small      [8]uint64
	n          int
	processing map[uint64]bool
}

func newConvTracker() *convTracker {
	return &convTracker{}
}

// track registers an object for circular reference detection.
// Returns true if the object is already being processed (circular reference detected).
func (tracker *convTracker) track(key uint64) bool {
	if tracker.processing != nil {
		if tracker.processing[key] {
			return true
		}

		tracker.processing[key] = true

		return false
	}

	for i := range tracker.n {
		if tracker.small[i] == key {
			return true
		}
	}

	if tracker.n < len(tracker.small) {
		tracker.small[tracker.n] = key
		tracker.n++

		return false
	}

	tracker.processing = make(map[uint64]bool, len(tracker.small)+4)
	for i := range tracker.n {
		tracker.processing[tracker.small[i]] = true
	}

	tracker.processing[key] = true

	return false
}

// untrack removes an object from circular reference tracking.
func (tracker *convTracker) untrack(key uint64) {
	if tracker.processing != nil {
		delete(tracker.processing, key)

		return
	}

	for i := tracker.n - 1; i >= 0; i-- {
		if tracker.small[i] == key {
			tracker.n--
			tracker.small[i] = tracker.small[tracker.n]

			return
		}
	}
}

// targetOf returns the type a JS value converts to for T: the dynamic type
// of sample if given, else T, or nil when that is an interface, meaning any
// Go value fits.
func targetOf[T any](samples ...T) reflect.Type {
	var sample T
	if len(samples) > 0 {
		sample = samples[0]
	}

	return reflect.TypeOf(sample)
}

// zeroOf returns the zero value of t, or nil when t is nil, for errors that
// name the type.
func zeroOf(t reflect.Type) any {
	if t == nil {
		return nil
	}

	return reflect.Zero(t).Interface()
}

// convertResult checks that temp, converted to target, is a valid result,
// converting it when it has a different but convertible type. An error is
// wrapped with prefix.
func convertResult(prefix string, temp any, err error, target reflect.Type) (any, error) {
	if err != nil {
		return nil, fmt.Errorf("[%s] %w", prefix, err)
	}

	if target == nil || reflect.TypeOf(temp) == target {
		return temp, nil
	}

	tempValue := reflect.ValueOf(temp)
	if tempValue.IsValid() && tempValue.Type().ConvertibleTo(target) {
		return tempValue.Convert(target).Interface(), nil
	}

	return nil, newInvalidGoTypeErr(goTypeName(target), temp)
}

func isGoStruct(goType reflect.Type) bool {
	return goType.Kind() == reflect.Struct ||
		(goType.Kind() == reflect.Pointer && goType.Elem().Kind() == reflect.Struct)
}

// verifyGoFunc validates that a function signature is compatible with JS conversion.
func verifyGoFunc(fnType reflect.Type, sample any) error {
	if fnType == nil || fnType.Kind() != reflect.Func {
		return newInvalidGoTypeErr("function", sample)
	}

	if err, ok := funcChecks.Load(fnType); ok {
		err, _ := err.(error)

		return err
	}

	err := checkGoFunc(fnType)
	funcChecks.Store(fnType, err)

	return err
}

// funcChecks caches the result of checkGoFunc per function type.
var funcChecks sync.Map // reflect.Type -> error

// checkGoFunc reports whether the parameters and results of a function type
// can be converted.
func checkGoFunc(fnType reflect.Type) error {
	// Validate that all return values are convertible to JS
	for out := range fnType.Outs() {
		err := isConvertibleToJs(out, make(map[reflect.Type]bool), "func return")
		if err != nil {
			return err
		}
	}

	// Validate that all parameters are convertible from JS
	for i := range fnType.NumIn() {
		err := isConvertibleToJs(fnType.In(i), make(map[reflect.Type]bool), "func param")
		if err != nil {
			return fmt.Errorf("parameter %d error: %w", i, err)
		}
	}

	return nil
}

// createGoBindFuncType returns target if it is a function type that can be
// converted.
func createGoBindFuncType(target reflect.Type) (fnType reflect.Type, err error) {
	if target != nil && target.Kind() == reflect.Func {
		fnType = target
	}

	if err = verifyGoFunc(fnType, zeroOf(target)); err != nil {
		return fnType, err
	}

	return fnType, nil
}

var (
	anySliceType            = reflect.TypeFor[[]any]()
	stringSliceType         = reflect.TypeFor[[]string]()
	intSliceType            = reflect.TypeFor[[]int]()
	int64SliceType          = reflect.TypeFor[[]int64]()
	float64SliceType        = reflect.TypeFor[[]float64]()
	boolSliceType           = reflect.TypeFor[[]bool]()
	byteSliceType           = reflect.TypeFor[[]byte]()
	mapStringAnyType        = reflect.TypeFor[map[string]any]()
	mapStringStrType        = reflect.TypeFor[map[string]string]()
	mapStringIntType        = reflect.TypeFor[map[string]int]()
	mapStringI64Type        = reflect.TypeFor[map[string]int64]()
	mapStringF64Type        = reflect.TypeFor[map[string]float64]()
	mapStringBolType        = reflect.TypeFor[map[string]bool]()
	timeType                = reflect.TypeFor[time.Time]()
	timePtrType             = reflect.TypeFor[*time.Time]()
	asyncFuncType           = reflect.TypeFor[AsyncFunc]()
	jsonUnmarshalerType     = reflect.TypeFor[json.Unmarshaler]()
	jsonUnmarshalerFromType = reflect.TypeFor[json.UnmarshalerFrom]()
)

func isSpecialStructType(t reflect.Type) bool {
	return t == timeType || t == bigIntType || t == asyncFuncType || t == valueType
}

// jsArrayToGoValue converts a JavaScript array into a Go slice, array, or JSON-unmarshaled value.
func jsArrayToGoValue(tracker *convTracker, jsArray *Value, targetType reflect.Type) (any, error) {
	if !jsArray.IsArray() {
		return nil, newJsToGoErr(jsArray, newInvalidJsInputErr("array", jsArray), "Array")
	}

	if targetType == nil || targetType == anySliceType {
		return jsArrayToAnySlice(tracker, jsArray)
	}

	switch targetType.Kind() {
	case reflect.Slice:
		return jsArrayToSlice(tracker, jsArray, targetType)
	case reflect.Array:
		return jsArrayToArray(tracker, jsArray, targetType)
	default:
		return jsArrayViaJSON(jsArray, targetType)
	}
}

func jsArrayToAnySlice(tracker *convTracker, jsArray *Value) ([]any, error) {
	items, err := jsArray.arrayItems()
	if err != nil {
		return nil, newJsToGoErr(jsArray, err, "array/set elements")
	}
	defer jsArray.rt.freeBulk(items)

	result := make([]any, len(items.vals))
	for i := range items.vals {
		goElem, err := elemToGoAny(tracker, &items.vals[i])
		if err != nil {
			return nil, newJsToGoErr(jsArray, err, fmt.Sprintf("array/set element at index %d", i))
		}

		result[i] = goElem
	}

	return result, nil
}

func jsArrayToTypedSlice[T any](
	tracker *convTracker,
	jsArray *Value,
	elemType reflect.Type,
	fast func(item *Value) (T, bool),
) ([]T, error) {
	items, err := jsArray.arrayItems()
	if err != nil {
		return nil, newJsToGoErr(jsArray, err, "array/set elements")
	}
	defer jsArray.rt.freeBulk(items)

	result := make([]T, len(items.vals))
	for i := range items.vals {
		item := &items.vals[i]
		if v, ok := fast(item); ok {
			result[i] = v

			continue
		}

		goElem, err := elemToGo(tracker, item, elemType)
		if err != nil {
			return nil, newJsToGoErr(jsArray, err, fmt.Sprintf("array/set element at index %d", i))
		}

		if goElem != nil {
			result[i], _ = goElem.(T)
		}
	}

	return result, nil
}

func fastElemString(item *Value) (string, bool) {
	if isStringTag(tagOf(item.ref)) {
		return item.String(), true
	}

	return "", false
}

func fastElemInt(item *Value) (int, bool) {
	if tagOf(item.ref) == tagInt {
		return int(int32(item.ref)), true
	}

	return 0, false
}

func fastElemInt64(item *Value) (int64, bool) {
	if tagOf(item.ref) == tagInt {
		return int64(int32(item.ref)), true
	}

	return 0, false
}

func fastElemFloat64(item *Value) (float64, bool) {
	switch tag := tagOf(item.ref); {
	case tag == tagInt:
		return float64(int32(item.ref)), true
	case isFloat64Tag(tag):
		f := float64Of(item.ref)
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	}

	return 0, false
}

func fastElemBool(item *Value) (bool, bool) {
	if tagOf(item.ref) == tagBool {
		return int32(item.ref) != 0, true
	}

	return false, false
}

func jsArrayToStringSlice(tracker *convTracker, jsArray *Value) ([]string, error) {
	return jsArrayToTypedSlice(tracker, jsArray, stringType, fastElemString)
}

func jsArrayToIntSlice(tracker *convTracker, jsArray *Value) ([]int, error) {
	return jsArrayToTypedSlice(tracker, jsArray, intType, fastElemInt)
}

func jsArrayToInt64Slice(tracker *convTracker, jsArray *Value) ([]int64, error) {
	return jsArrayToTypedSlice(tracker, jsArray, int64Type, fastElemInt64)
}

func jsArrayToFloat64Slice(tracker *convTracker, jsArray *Value) ([]float64, error) {
	return jsArrayToTypedSlice(tracker, jsArray, float64Type, fastElemFloat64)
}

func jsArrayToBoolSlice(tracker *convTracker, jsArray *Value) ([]bool, error) {
	return jsArrayToTypedSlice(tracker, jsArray, boolType, fastElemBool)
}

func jsArrayToSlice(tracker *convTracker, jsArray *Value, targetType reflect.Type) (any, error) {
	switch targetType {
	case stringSliceType:
		return jsArrayToStringSlice(tracker, jsArray)
	case intSliceType:
		return jsArrayToIntSlice(tracker, jsArray)
	case int64SliceType:
		return jsArrayToInt64Slice(tracker, jsArray)
	case float64SliceType:
		return jsArrayToFloat64Slice(tracker, jsArray)
	case boolSliceType:
		return jsArrayToBoolSlice(tracker, jsArray)
	}

	items, err := jsArray.arrayItems()
	if err != nil {
		return nil, newJsToGoErr(jsArray, err, "array/set elements")
	}
	defer jsArray.rt.freeBulk(items)

	elemType := targetType.Elem()
	sliceValue := reflect.MakeSlice(targetType, len(items.vals), len(items.vals))

	var structElemFields *structFields
	if elemType.Kind() == reflect.Struct && !isSpecialStructType(elemType) && !implementsJSONUnmarshaler(elemType) {
		structElemFields = structFieldsFor(elemType, jsArray.rt.config.fieldNameMapper)
	}

	for i := range items.vals {
		item := &items.vals[i]
		if structElemFields != nil && item.kind() == kindObject {
			if err := decodeObjectIntoStruct(tracker, item, sliceValue.Index(i), structElemFields); err != nil {
				return nil, newJsToGoErr(jsArray, err, fmt.Sprintf("array/set element at index %d", i))
			}

			continue
		}

		goElem, err := elemToGo(tracker, item, elemType)
		if err != nil {
			return nil, newJsToGoErr(jsArray, err, fmt.Sprintf("array/set element at index %d", i))
		}

		if goElem != nil {
			sliceValue.Index(i).Set(reflect.ValueOf(goElem))
		}
	}

	return sliceValue.Interface(), nil
}

func jsArrayToArray(tracker *convTracker, jsArray *Value, targetType reflect.Type) (any, error) {
	items, err := jsArray.arrayItems()
	if err != nil {
		return nil, newJsToGoErr(jsArray, err, "array/set elements")
	}
	defer jsArray.rt.freeBulk(items)

	goArrayLen := targetType.Len()
	if len(items.vals) > goArrayLen {
		return nil, fmt.Errorf("JS array/set length (%d) exceeds Go array length (%d)", len(items.vals), goArrayLen)
	}

	elemType := targetType.Elem()
	goArrayValue := reflect.New(targetType).Elem()

	for i := range items.vals {
		goElem, err := elemToGo(tracker, &items.vals[i], elemType)
		if err != nil {
			return nil, newJsToGoErr(jsArray, err, fmt.Sprintf("array/set element at index %d", i))
		}

		if goElem != nil {
			goArrayValue.Index(i).Set(reflect.ValueOf(goElem))
		}
	}

	return goArrayValue.Interface(), nil
}

func jsArrayViaJSON(jsArray *Value, targetType reflect.Type) (any, error) {
	jsonString, err := jsArray.jsonStringify()
	if err != nil {
		return nil, newJsStringifyErr("array", err)
	}

	temp := reflect.New(targetType).Interface()
	if err = unmarshalJSON(jsonString, temp); err != nil {
		return nil, fmt.Errorf("can not unmarshal json: %w, input=%s", err, jsonString)
	}

	return reflect.ValueOf(temp).Elem().Interface(), nil
}

// channelToJSObjectValue converts a Go channel to a JavaScript object whose
// send and receive methods never block: they fail when the channel is not
// ready, since JavaScript cannot wait for another goroutine.
func channelToJSObjectValue(
	rt *Runtime,
	rtype reflect.Type,
	rval reflect.Value,
) (*Value, error) {
	if rval.IsNil() {
		return rt.NewNull(), nil
	}

	return withJSObject(rt, func(obj *Value) error {
		// Check channel direction
		chanDir := rtype.ChanDir()
		canSend := chanDir == reflect.BothDir || chanDir == reflect.SendDir
		canRecv := chanDir == reflect.BothDir || chanDir == reflect.RecvDir
		objMethods := map[string]any{
			"close":    createChannelCloseFunc(rval),
			"length":   rval.Len,
			"capacity": rval.Cap,
		}

		for name, value := range map[string]*Value{
			"type":        rt.NewString("channel"),
			"elementType": rt.NewString(goTypeName(rtype.Elem())),
			"canSend":     rt.NewBool(canSend),
			"canReceive":  rt.NewBool(canRecv),
		} {
			if err := setTake(obj, name, value); err != nil {
				return err
			}
		}

		if canSend {
			objMethods["send"] = createChannelSendFunc(rval)
		}

		if canRecv {
			objMethods["receive"] = createChannelReceiveFunc(rval)
		}

		for name, method := range objMethods {
			// Skip error check since we know the function signatures are correct
			jsMethod, _ := funcToJS(rt, method)
			if err := setTake(obj, name, jsMethod); err != nil {
				return err
			}
		}

		return nil
	})
}

// createChannelSendFunc creates 'func(T) error' for sending T to a channel.
func createChannelSendFunc(chanRValue reflect.Value) any {
	chanElemRType := chanRValue.Type().Elem()
	funcRType := reflect.FuncOf(
		[]reflect.Type{chanElemRType}, // params
		[]reflect.Type{errRType},      // returns
		false,                         // variadic
	)

	fn := reflect.MakeFunc(funcRType, func(args []reflect.Value) []reflect.Value {
		valueToSend := args[0]
		errValue := errZeroRValue
		chosen, _, _ := reflect.Select([]reflect.SelectCase{
			{Dir: reflect.SelectSend, Chan: chanRValue, Send: valueToSend},
			{Dir: reflect.SelectDefault},
		})

		// Default case was chosen - send would block
		if chosen == 1 {
			errValue = reflect.ValueOf(errChanSend)
		}

		return []reflect.Value{errValue}
	})

	// Successful send
	return fn.Interface()
}

// createChannelReceiveFunc creates a function for receiving values from a channel.
func createChannelReceiveFunc(chanRValue reflect.Value) func() (any, error) {
	return func() (any, error) {
		chosen, recv, ok := reflect.Select([]reflect.SelectCase{
			{Dir: reflect.SelectRecv, Chan: chanRValue},
			{Dir: reflect.SelectDefault},
		})

		// First: Check default case was chosen - no data available
		if chosen == 1 {
			return nil, errChanReceive
		}

		// Receive case was chosen but channel is closed
		if !ok {
			return nil, errChanClosed
		}

		// Successful receive
		return recv.Interface(), nil
	}
}

// createChannelCloseFunc creates a function for closing a channel.
func createChannelCloseFunc(rval reflect.Value) func() error {
	return func() error {
		// Only close if it's a send or bidirectional channel
		if rval.Type().ChanDir() == reflect.RecvDir {
			return errChanCloseReceiveOnly
		}

		rval.Close()

		return nil
	}
}

const (
	// nanosToMillis is the conversion factor from nanoseconds to milliseconds.
	nanosToMillis = 1e6
	// uint64SignBitPosition is the bit position of the sign bit in a 64-bit unsigned integer.
	uint64SignBitPosition = 63
)

type numberType interface {
	int |
		int8 |
		int16 |
		int32 |
		int64 |
		uint |
		uint8 |
		uint16 |
		uint32 |
		uint64 |
		uintptr |
		float32 |
		float64
}

var (
	// Overflow bounds for numeric types, indexed by reflect.Kind.
	numericBounds = [27][2]float64{
		reflect.Int8:    {math.MinInt8, math.MaxInt8},
		reflect.Int16:   {math.MinInt16, math.MaxInt16},
		reflect.Int32:   {math.MinInt32, math.MaxInt32},
		reflect.Int64:   {math.MinInt64, math.MaxInt64},
		reflect.Uint8:   {0, math.MaxUint8},
		reflect.Uint16:  {0, math.MaxUint16},
		reflect.Uint32:  {0, math.MaxUint32},
		reflect.Uint64:  {0, math.MaxUint64},
		reflect.Float32: {-math.MaxFloat32, math.MaxFloat32},
		reflect.Float64: {-math.MaxFloat64, math.MaxFloat64},
	}

	hasNumericBounds = [27]bool{
		reflect.Int8:    true,
		reflect.Int16:   true,
		reflect.Int32:   true,
		reflect.Int64:   true,
		reflect.Uint8:   true,
		reflect.Uint16:  true,
		reflect.Uint32:  true,
		reflect.Uint64:  true,
		reflect.Float32: true,
		reflect.Float64: true,
	}
)

// convertFloatToGo converts a float64 to targetType (or a pointer to it)
// without allocating an intermediate converter object.
func convertFloatToGo(floatVal float64, targetType reflect.Type) (any, error) {
	isPointer := targetType.Kind() == reflect.Pointer
	if isPointer {
		targetType = targetType.Elem()
	}

	targetKind := targetType.Kind()
	if err := numericBoundsCheck(floatVal, targetKind); err != nil {
		return nil, err
	}

	result, err := floatToInt(floatVal, targetKind)
	if err != nil {
		return nil, err
	}

	if isPointer {
		ptr := reflect.New(targetType)
		ptr.Elem().Set(reflect.ValueOf(result))
		result = ptr.Interface()
	}

	return result, nil
}

func floatToInt(floatVal float64, targetKind reflect.Kind) (any, error) {
	var result any

	switch targetKind {
	case reflect.Int:
		result = int(floatVal)
	case reflect.Int8:
		result = int8(floatVal)
	case reflect.Int16:
		result = int16(floatVal)
	case reflect.Int32:
		result = int32(floatVal)
	case reflect.Int64:
		result = int64(floatVal)
	case reflect.Uint:
		result = uint(floatVal)
	case reflect.Uint8:
		result = uint8(floatVal)
	case reflect.Uint16:
		result = uint16(floatVal)
	case reflect.Uint32:
		result = uint32(floatVal)
	case reflect.Uint64:
		result = uint64(floatVal)
	case reflect.Uintptr:
		result = uintptr(floatVal)
	case reflect.Float32:
		result = float32(floatVal)
	case reflect.Float64:
		result = floatVal
	case reflect.Complex64:
		result = complex(float32(floatVal), 0)
	case reflect.Complex128:
		result = complex(floatVal, 0)
	default:
		return nil, fmt.Errorf("unsupported numeric type: %s", targetKind.String())
	}

	return result, nil
}

func isValid32BitFloat(floatVal float64, targetKind reflect.Kind) error {
	var bounds [2]float64
	if targetKind == reflect.Int {
		bounds = [2]float64{math.MinInt32, math.MaxInt32}
	} else {
		bounds = [2]float64{0, math.MaxUint32}
	}

	if floatVal < bounds[0] || floatVal > bounds[1] {
		return newOverflowErr(floatVal, targetKind.String())
	}

	return nil
}

func numericBoundsCheck(floatVal float64, targetKind reflect.Kind) error {
	if int(targetKind) < len(hasNumericBounds) && hasNumericBounds[targetKind] {
		bounds := numericBounds[targetKind]
		if floatVal < bounds[0] || floatVal > bounds[1] {
			return newOverflowErr(floatVal, targetKind.String())
		}
	}

	// Special handling for int/uint on 32-bit platforms
	isIntUint := targetKind == reflect.Int || targetKind == reflect.Uint
	if isIntUint && is32BitPlatform() {
		return isValid32BitFloat(floatVal, targetKind)
	}

	return nil
}

//nolint:gocognit,gocyclo // handles all Go numeric target kinds
func stringToNumeric(s string, targetType reflect.Type) (result any, err error) {
	s = strings.TrimSpace(s)

	if targetType.Kind() == reflect.Pointer {
		elemType := targetType.Elem()

		result, err := stringToNumeric(s, elemType)
		if err != nil {
			return nil, err
		}

		ptrVal := reflect.New(elemType)
		ptrVal.Elem().Set(reflect.ValueOf(result))

		return ptrVal.Interface(), nil
	}

	if s == "" {
		return nil, errEmptyStringToNumber
	}

	// For integer types, try to parse as float first (JavaScript-style conversion)
	// then truncate to integer, which mimics JavaScript's Number() conversion
	switch targetType.Kind() {
	case reflect.Int:
		if val, err := strconv.ParseFloat(s, 64); err == nil {
			return int(val), nil
		}
	case reflect.Int8:
		if val, err := strconv.ParseFloat(s, 64); err == nil {
			intVal := int8(val)
			if float64(intVal) == val || (val >= -128 && val <= 127) {
				return intVal, nil
			}
		}
	case reflect.Int16:
		if val, err := strconv.ParseFloat(s, 64); err == nil {
			intVal := int16(val)
			if float64(intVal) == val || (val >= -32768 && val <= 32767) {
				return intVal, nil
			}
		}
	case reflect.Int32:
		if val, err := strconv.ParseFloat(s, 64); err == nil {
			intVal := int32(val)
			if float64(intVal) == val || (val >= -2147483648 && val <= 2147483647) {
				return intVal, nil
			}
		}
	case reflect.Int64:
		if val, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(val), nil
		}
	case reflect.Uint:
		if val, err := strconv.ParseFloat(s, 64); err == nil && val >= 0 {
			return uint(val), nil
		}
	case reflect.Uint8:
		if val, err := strconv.ParseFloat(s, 64); err == nil && val >= 0 {
			intVal := uint8(val)
			if float64(intVal) == val || (val >= 0 && val <= 255) {
				return intVal, nil
			}
		}
	case reflect.Uint16:
		if val, err := strconv.ParseFloat(s, 64); err == nil && val >= 0 {
			intVal := uint16(val)
			if float64(intVal) == val || (val >= 0 && val <= 65535) {
				return intVal, nil
			}
		}
	case reflect.Uint32:
		if val, err := strconv.ParseFloat(s, 64); err == nil && val >= 0 {
			intVal := uint32(val)
			if float64(intVal) == val || (val >= 0 && val <= 4294967295) {
				return intVal, nil
			}
		}
	case reflect.Uint64:
		if val, err := strconv.ParseFloat(s, 64); err == nil && val >= 0 {
			return uint64(val), nil
		}
	case reflect.Uintptr:
		if val, err := strconv.ParseFloat(s, 64); err == nil && val >= 0 {
			return uintptr(val), nil
		}
	case reflect.Float32:
		if val, err := strconv.ParseFloat(s, 32); err == nil {
			return float32(val), nil
		}
	case reflect.Float64:
		if val, err := strconv.ParseFloat(s, 64); err == nil {
			return val, nil
		}
	}

	return nil, fmt.Errorf("cannot convert JS string %q to %s", s, targetType.String())
}

// canConvertToGoNumber performs common validation for number inputs.
func canConvertToGoNumber(input *Value) error {
	if !input.IsNumber() {
		return newJsToGoErr(input, nil, "number")
	}

	if input.IsNaN() {
		return newJsToGoErr(input, nil, "NaN")
	}

	if input.IsInfinity() {
		return newJsToGoErr(input, nil, "Infinity")
	}

	return nil
}

func isFloatWholeNumber(floatVal float64) bool {
	return floatVal == float64(int64(floatVal)) &&
		floatVal >= math.MinInt64 &&
		floatVal <= math.MaxInt64
}

// is32BitPlatform check if the platform is 32-bit by comparing the size of uintptr.
func is32BitPlatform() bool {
	return strconv.IntSize == 32
}

// arrayFrom returns Array.from(v), such as the entries of a Map or the
// values of a Set.
func (r *Runtime) arrayFrom(v *Value) (*Value, error) {
	array, err := r.global.Get("Array")
	if err != nil {
		return nil, err
	}
	defer array.Free()

	return array.Invoke(context.Background(), "from", v)
}

// entries calls fn with each key and value of a Map, or with each own
// property of another object (see forEach), until fn returns an error. Both
// values are only valid during the call.
func (v *Value) entries(fn func(key, value *Value) error) error {
	if !v.IsMap() {
		return v.forEach(fn)
	}

	pairs, err := v.rt.arrayFrom(v)
	if err != nil {
		return err
	}
	defer pairs.Free()

	return pairs.items(func(_ int, pair *Value) error {
		var key *Value

		return pair.items(func(i int, item *Value) error {
			if i == 0 {
				key = item

				return nil
			}

			return fn(key, item)
		})
	})
}

// FieldNameMapper controls how Go struct fields and methods are named when
// converted to and from JavaScript objects via Runtime.ToValue and Value.As.
// Returning an empty string hides the field or method from JavaScript.
type FieldNameMapper interface {
	FieldName(t reflect.Type, f reflect.StructField) string
	MethodName(t reflect.Type, m reflect.Method) string
}

// TagFieldNameMapper returns a FieldNameMapper that derives struct field names
// from the given struct tag (for example "json"), ignoring fields tagged "-".
// When uncapMethods is true, exported method names have their leading
// uppercase character lowercased (e.g. "GetUser" -> "getUser").
func TagFieldNameMapper(tag string, uncapMethods bool) FieldNameMapper {
	return tagFieldNameMapper{tag: tag, uncapMethods: uncapMethods}
}

// UncapFieldNameMapper returns a FieldNameMapper that lowercases the leading
// character of exported Go field and method names (e.g. "FirstName" ->
// "firstName", "GetUser" -> "getUser"). Fields tagged json:"-" are still
// omitted.
func UncapFieldNameMapper() FieldNameMapper {
	return uncapFieldNameMapper{}
}

type tagFieldNameMapper struct {
	tag          string
	uncapMethods bool
}

func (m tagFieldNameMapper) FieldName(_ reflect.Type, f reflect.StructField) string {
	if !f.IsExported() {
		return ""
	}

	if m.tag != "" {
		name, _, _ := strings.Cut(f.Tag.Get(m.tag), ",")

		switch name {
		case "-":
			return ""
		case "":
			return f.Name
		default:
			return name
		}
	}

	return f.Name
}

func (m tagFieldNameMapper) MethodName(_ reflect.Type, method reflect.Method) string {
	if m.uncapMethods {
		return uncapitalize(method.Name)
	}

	return method.Name
}

type uncapFieldNameMapper struct{}

func (uncapFieldNameMapper) FieldName(_ reflect.Type, f reflect.StructField) string {
	if !f.IsExported() {
		return ""
	}

	if tag, _, _ := strings.Cut(f.Tag.Get("json"), ","); tag == "-" {
		return ""
	}

	return uncapitalize(f.Name)
}

func (uncapFieldNameMapper) MethodName(_ reflect.Type, method reflect.Method) string {
	return uncapitalize(method.Name)
}

func uncapitalize(name string) string {
	if name == "" {
		return ""
	}

	r, size := utf8.DecodeRuneInString(name)
	if !unicode.IsUpper(r) {
		return name
	}

	return string(unicode.ToLower(r)) + name[size:]
}

// structField is a field of a struct type that converts to and from a
// property of a JavaScript object, possibly promoted from an embedded struct.
type structField struct {
	reflect.StructField

	name            string       // property name: mapped name, json tag name, or field name
	index           []int        // path from the outer struct, through exported embedded structs
	singleIndex     int          // index[0] when len(index) == 1, else -1
	keyRec          []byte       // pre-encoded objectBuilder key record ([4B LE len][utf8])
	kind            reflect.Kind // field.Type.Kind()
	isBuiltin       bool         // field.Type.PkgPath() == ""
	jsonUnmarshaler bool         // implementsJSONUnmarshaler(field.Type)
}

// structMethod is a precomputed method descriptor for Go struct -> JS conversion.
type structMethod struct {
	index   int
	name    string // mapped JS property name
	rawName string // Go method name, for error messages
	keyRec  []byte // pre-encoded objectBuilder key record
}

// structFields lists the fields of a struct type in declaration order, with
// the fields of embedded structs in place of them.
type structFields struct {
	list   []structField
	byName map[string]int // index in list
}

// structPlan caches the complete Go <-> JS conversion plan for a struct or
// pointer-to-struct type under a FieldNameMapper.
type structPlan struct {
	fields  *structFields
	methods []structMethod
	isError bool
}

type mappedFieldCacheKey struct {
	typ    reflect.Type
	mapper FieldNameMapper
}

var (
	structFieldCache       sync.Map // reflect.Type -> *structFields (default mapper)
	mappedStructFieldCache sync.Map // mappedFieldCacheKey -> *structFields
	structPlanCache        sync.Map // reflect.Type -> *structPlan (default mapper)
	mappedStructPlanCache  sync.Map // mappedFieldCacheKey -> *structPlan
)

func encodeBuilderKey(name string) []byte {
	rec := make([]byte, 4+len(name))
	binary.LittleEndian.PutUint32(rec, uint32(len(name)))
	copy(rec[4:], name)

	return rec
}

func isMapperComparable(mapper FieldNameMapper) bool {
	switch mapper.(type) {
	case tagFieldNameMapper, uncapFieldNameMapper:
		return true
	default:
		return reflect.TypeOf(mapper).Comparable()
	}
}

func loadMappedCache[T any](
	defaultCache, mappedCache *sync.Map,
	t reflect.Type,
	mapper FieldNameMapper,
	build func(reflect.Type, FieldNameMapper) *T,
) *T {
	if mapper == nil {
		if v, ok := defaultCache.Load(t); ok {
			return v.(*T) //nolint:forcetypeassert // only *T is stored
		}

		v := build(t, nil)
		actual, _ := defaultCache.LoadOrStore(t, v)

		return actual.(*T) //nolint:forcetypeassert // only *T is stored
	}

	if isMapperComparable(mapper) {
		key := mappedFieldCacheKey{typ: t, mapper: mapper}
		if v, ok := mappedCache.Load(key); ok {
			return v.(*T) //nolint:forcetypeassert // only *T is stored
		}

		v := build(t, mapper)
		actual, _ := mappedCache.LoadOrStore(key, v)

		return actual.(*T) //nolint:forcetypeassert // only *T is stored
	}

	return build(t, mapper)
}

// structPlanFor returns the cached conversion plan for rtype (a struct or
// pointer to struct) using mapper (or default encoding/json rules when nil).
func structPlanFor(rtype reflect.Type, mapper FieldNameMapper) *structPlan {
	return loadMappedCache(&structPlanCache, &mappedStructPlanCache, rtype, mapper, buildStructPlan)
}

func buildStructPlan(rtype reflect.Type, mapper FieldNameMapper) *structPlan {
	structType := rtype
	if structType.Kind() == reflect.Pointer {
		structType = structType.Elem()
	}

	fields := structFieldsFor(structType, mapper)

	var methods []structMethod

	if n := rtype.NumMethod(); n > 0 {
		methods = make([]structMethod, 0, n)

		for i := range n {
			method := rtype.Method(i)

			name := method.Name
			if mapper != nil {
				name = mapper.MethodName(rtype, method)
				if name == "" {
					continue
				}
			}

			methods = append(methods, structMethod{
				index:   i,
				name:    name,
				rawName: method.Name,
				keyRec:  encodeBuilderKey(name),
			})
		}
	}

	return &structPlan{
		fields:  fields,
		methods: methods,
		isError: rtype.Implements(errRType),
	}
}

// structFieldsOf returns the fields of the struct type t using the default
// encoding/json naming rules.
func structFieldsOf(t reflect.Type) *structFields {
	return structFieldsFor(t, nil)
}

// structFieldsFor returns the fields of struct type t using mapper (or the
// default encoding/json rules when mapper is nil).
func structFieldsFor(t reflect.Type, mapper FieldNameMapper) *structFields {
	return loadMappedCache(&structFieldCache, &mappedStructFieldCache, t, mapper, buildStructFields)
}

func buildStructFields(t reflect.Type, mapper FieldNameMapper) *structFields {
	var candidates []structField

	collectFields(t, nil, map[reflect.Type]bool{t: true}, mapper, &candidates)

	fields := &structFields{
		list:   make([]structField, 0, len(candidates)),
		byName: make(map[string]int, len(candidates)),
	}
	depth := make(map[string]int, len(candidates))

	for _, f := range candidates {
		if d, seen := depth[f.name]; seen && d <= len(f.index) {
			continue
		}

		depth[f.name] = len(f.index)
	}

	for _, f := range candidates {
		if _, taken := fields.byName[f.name]; !taken && depth[f.name] == len(f.index) {
			f.singleIndex = -1
			if len(f.index) == 1 {
				f.singleIndex = f.index[0]
			}

			f.keyRec = encodeBuilderKey(f.name)
			f.kind = f.Type.Kind()
			f.isBuiltin = f.Type.PkgPath() == ""
			f.jsonUnmarshaler = implementsJSONUnmarshaler(f.Type)

			fields.byName[f.name] = len(fields.list)
			fields.list = append(fields.list, f)
		}
	}

	return fields
}

// collectFields appends the fields of t, under the index path prefix, to
// fields. visited holds the embedded struct types on the path, to stop at
// types that embed themselves.
func collectFields(
	t reflect.Type,
	prefix []int,
	visited map[reflect.Type]bool,
	mapper FieldNameMapper,
	fields *[]structField,
) {
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}

		index := append(append([]int{}, prefix...), i)

		if field.Anonymous {
			ft := field.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}

			if ft.Kind() == reflect.Struct {
				if visited[ft] {
					continue
				}

				visited[ft] = true
				collectFields(ft, index, visited, mapper, fields)
				delete(visited, ft)

				continue
			}
		}

		var name string
		if mapper != nil {
			name = mapper.FieldName(t, field)
		} else {
			name = jsonFieldName(field)
		}

		if name == "" {
			continue
		}

		*fields = append(*fields, structField{StructField: field, name: name, index: index})
	}
}

// jsonFieldName returns the property name of field: its json tag name, or
// its name if the tag has none. It is empty for fields tagged json:"-".
func jsonFieldName(field reflect.StructField) string {
	tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")

	switch tag {
	case "-":
		return ""
	case "":
		return field.Name
	default:
		return tag
	}
}

func isImplementError(rtype reflect.Type) bool {
	return rtype.Implements(errRType)
}

// implementsJSONUnmarshaler checks if a type implements json.Unmarshaler
// or json.UnmarshalerFrom.
func implementsJSONUnmarshaler(t reflect.Type) bool {
	if t.Implements(jsonUnmarshalerType) || t.Implements(jsonUnmarshalerFromType) {
		return true
	}

	pt := reflect.PointerTo(t)

	return pt.Implements(jsonUnmarshalerType) || pt.Implements(jsonUnmarshalerFromType)
}

// unmarshalJSON decodes the output of JS JSON.stringify into out. Strings in
// JS may hold lone surrogates, which JSON.stringify escapes, so invalid UTF-8
// is accepted (and replaced) rather than rejected.
func unmarshalJSON(s string, out any) error {
	return json.Unmarshal([]byte(s), out, jsontext.AllowInvalidUTF8(true)) //nolint:wrapcheck // wrapped by callers
}

// goTypeName creates a descriptive string for complex types.
func goTypeName(input any) string {
	var t reflect.Type

	switch v := input.(type) {
	case reflect.Type:
		t = v
	default:
		t = reflect.TypeOf(v)
	}

	switch t.Kind() {
	case reflect.Pointer:
		return "*" + goTypeName(t.Elem())
	case reflect.Slice:
		return "[]" + goTypeName(t.Elem())
	case reflect.Array:
		return fmt.Sprintf("[%d]%s", t.Len(), goTypeName(t.Elem()))
	case reflect.Map:
		return fmt.Sprintf("map[%s]%s", goTypeName(t.Key()), goTypeName(t.Elem()))
	case reflect.Chan:
		return "chan " + goTypeName(t.Elem())
	case reflect.Func:
		return goFuncSignature(t)
	default:
		return t.String()
	}
}

// goFuncSignature creates a readable string for function types.
func goFuncSignature(fnType reflect.Type) string {
	parts := []string{"func("}
	params := []string{}

	for i := range fnType.NumIn() {
		paramType := fnType.In(i)
		if fnType.IsVariadic() && i == fnType.NumIn()-1 {
			params = append(params, "..."+goTypeName(paramType.Elem()))
		} else {
			params = append(params, goTypeName(paramType))
		}
	}

	parts = append(parts, strings.Join(params, ", "))
	parts = append(parts, ")")

	if fnType.NumOut() > 0 {
		parts = append(parts, " ")
		if fnType.NumOut() > 1 {
			parts = append(parts, "(")
		}

		returns := []string{}
		for out := range fnType.Outs() {
			returns = append(returns, goTypeName(out))
		}

		parts = append(parts, strings.Join(returns, ", "))
		if fnType.NumOut() > 1 {
			parts = append(parts, ")")
		}
	}

	return strings.Join(parts, "")
}

// isConvertibleToJs checks if a Go type can be converted to a JavaScript type.
func isConvertibleToJs(rType reflect.Type, visited map[reflect.Type]bool, detail string) (err error) {
	// Prevent infinite recursion for recursive types
	if visited[rType] {
		return nil
	}

	visited[rType] = true
	if rType.Kind() == reflect.Pointer {
		return isConvertibleToJs(rType.Elem(), visited, detail)
	}

	switch rType.Kind() {
	case reflect.Chan:
		return nil
	case reflect.UnsafePointer:
		return newGoToJsErr("unsafe.Pointer", nil, detail)
	case reflect.Func:
		return nil
	case reflect.Slice:
		err := isConvertibleToJs(rType.Elem(), visited, detail)
		if err != nil {
			return newGoToJsErr("slice: "+goTypeName(rType.Elem()), nil, detail)
		}

		return nil
	case reflect.Array:
		err := isConvertibleToJs(rType.Elem(), visited, detail)
		if err != nil {
			return newGoToJsErr("array: "+goTypeName(rType.Elem()), nil, detail)
		}

		return nil
	case reflect.Map:
		keyType := rType.Key()

		err := isConvertibleToJs(keyType, visited, detail)
		if err != nil {
			return newGoToJsErr("map key: "+goTypeName(keyType), nil, detail)
		}

		valueType := rType.Elem()
		if err := isConvertibleToJs(valueType, visited, detail); err != nil {
			return newGoToJsErr("map value: "+goTypeName(valueType), nil, detail)
		}

		return nil
	case reflect.Struct:
		for _, field := range structFieldsOf(rType).list {
			if err := isConvertibleToJs(field.Type, visited, detail); err != nil {
				return newGoToJsErr(goTypeName(rType)+"."+field.Name, err)
			}
		}

		return nil
	case reflect.Interface:
		return nil
	}

	return nil
}

// isNumericType checks if a reflect.Type represents a numeric type.
func isNumericType(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128:
		return true
	default:
		return false
	}
}
