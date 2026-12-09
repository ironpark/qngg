package qngg

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"sync"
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

// jsArrayToGoConverter handles array conversions with better error handling and performance.
type jsArrayToGoConverter struct {
	tracker    *convTracker
	input      *Value
	targetType reflect.Type // nil for any
}

func (ac *jsArrayToGoConverter) Convert() (any, error) {
	jsArray := ac.input
	if !jsArray.IsArray() {
		return nil, newJsToGoErr(ac.input, newInvalidJsInputErr("array", jsArray), "Array")
	}

	if ac.targetType == nil {
		return ac.convertToInterface(jsArray)
	}

	switch ac.targetType.Kind() {
	case reflect.Slice:
		return ac.convertToSlice(jsArray)
	case reflect.Array:
		return ac.convertToArray(jsArray)
	default:
		return ac.convertViaJSON(jsArray)
	}
}

// forEachElem converts each element of jsArray to elemType: it calls start
// with the number of elements, then set with the index and Go value of each.
func (ac *jsArrayToGoConverter) forEachElem(
	jsArray *Value,
	elemType reflect.Type,
	start func(n int) error,
	set func(i int, goElem any),
) error {
	items, err := jsArray.arrayItems()
	if err != nil {
		return newJsToGoErr(jsArray, err, "array/set elements")
	}
	defer jsArray.rt.freeBulk(items)

	if err := start(len(items.vals)); err != nil {
		return err
	}

	for i := range items.vals {
		goElem, err := elemToGo(ac.tracker, &items.vals[i], elemType)
		if err != nil {
			return newJsToGoErr(jsArray, err, fmt.Sprintf("array/set element at index %d", i))
		}

		set(i, goElem)
	}

	return nil
}

func (ac *jsArrayToGoConverter) convertToInterface(jsArray *Value) (any, error) {
	var result []any

	err := ac.forEachElem(jsArray, nil,
		func(n int) error {
			result = make([]any, n)

			return nil
		},
		func(i int, goElem any) { result[i] = goElem })
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (ac *jsArrayToGoConverter) convertToSlice(jsArray *Value) (any, error) {
	elemType := ac.targetType.Elem()

	var sliceValue reflect.Value

	err := ac.forEachElem(jsArray, elemType,
		func(n int) error {
			sliceValue = reflect.MakeSlice(ac.targetType, n, n)

			return nil
		},
		func(i int, goElem any) {
			if goElem != nil {
				sliceValue.Index(i).Set(reflect.ValueOf(goElem))
			}
		})
	if err != nil {
		return nil, err
	}

	return sliceValue.Interface(), nil
}

func (ac *jsArrayToGoConverter) convertToArray(jsArray *Value) (any, error) {
	elemType := ac.targetType.Elem()
	goArrayLen := ac.targetType.Len()
	goArrayValue := reflect.New(ac.targetType).Elem()

	err := ac.forEachElem(jsArray, elemType,
		func(n int) error {
			if n > goArrayLen {
				return fmt.Errorf("JS array/set length (%d) exceeds Go array length (%d)", n, goArrayLen)
			}

			return nil
		},
		func(i int, goElem any) {
			if goElem != nil {
				goArrayValue.Index(i).Set(reflect.ValueOf(goElem))
			}
		})
	if err != nil {
		return nil, err
	}

	return goArrayValue.Interface(), nil
}

func (ac *jsArrayToGoConverter) convertViaJSON(jsArray *Value) (any, error) {
	jsonString, err := jsArray.jsonStringify()
	if err != nil {
		return nil, newJsStringifyErr("array", err)
	}

	temp := reflect.New(ac.targetType).Interface()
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

	name  string // property name: mapped name, json tag name, or field name
	index []int  // path from the outer struct, through exported embedded structs
}

// structFields lists the fields of a struct type in declaration order, with
// the fields of embedded structs in place of them.
type structFields struct {
	list   []structField
	byName map[string]int // index in list
}

type mappedFieldCacheKey struct {
	typ    reflect.Type
	mapper FieldNameMapper
}

var (
	structFieldCache       sync.Map // reflect.Type -> *structFields (default mapper)
	mappedStructFieldCache sync.Map // mappedFieldCacheKey -> *structFields
)

// structFieldsOf returns the fields of the struct type t using the default
// encoding/json naming rules.
func structFieldsOf(t reflect.Type) *structFields {
	return structFieldsFor(t, nil)
}

// structFieldsFor returns the fields of struct type t using mapper (or the
// default encoding/json rules when mapper is nil).
func structFieldsFor(t reflect.Type, mapper FieldNameMapper) *structFields {
	if mapper == nil {
		if fields, ok := structFieldCache.Load(t); ok {
			return fields.(*structFields) //nolint:forcetypeassert // only *structFields is stored
		}

		fields := buildStructFields(t, nil)
		actual, _ := structFieldCache.LoadOrStore(t, fields)

		return actual.(*structFields) //nolint:forcetypeassert // only *structFields is stored
	}

	comparableMapper := reflect.TypeOf(mapper).Comparable()
	if comparableMapper {
		key := mappedFieldCacheKey{typ: t, mapper: mapper}
		if fields, ok := mappedStructFieldCache.Load(key); ok {
			return fields.(*structFields) //nolint:forcetypeassert // only *structFields is stored
		}

		fields := buildStructFields(t, mapper)
		actual, _ := mappedStructFieldCache.LoadOrStore(key, fields)

		return actual.(*structFields) //nolint:forcetypeassert // only *structFields is stored
	}

	return buildStructFields(t, mapper)
}

func buildStructFields(t reflect.Type, mapper FieldNameMapper) *structFields {
	var candidates []structField

	collectFields(t, nil, map[reflect.Type]bool{t: true}, mapper, &candidates)

	fields := &structFields{byName: make(map[string]int)}
	depth := make(map[string]int)

	for _, f := range candidates {
		if d, seen := depth[f.name]; seen && d <= len(f.index) {
			continue
		}

		depth[f.name] = len(f.index)
	}

	for _, f := range candidates {
		if _, taken := fields.byName[f.name]; !taken && depth[f.name] == len(f.index) {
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
	return rtype.Implements(reflect.TypeFor[error]())
}

// implementsJSONUnmarshaler checks if a type implements json.Unmarshaler
// or json.UnmarshalerFrom.
func implementsJSONUnmarshaler(t reflect.Type) bool {
	implements := func(t reflect.Type) bool {
		return t.Implements(reflect.TypeFor[json.Unmarshaler]()) ||
			t.Implements(reflect.TypeFor[json.UnmarshalerFrom]())
	}

	return implements(t) || implements(reflect.PointerTo(t))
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
