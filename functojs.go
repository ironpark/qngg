package qngg

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
)

var contextType = reflect.TypeFor[context.Context]()

// funcToJS converts a Go function to a JavaScript function.
func funcToJS(rt *Runtime, v any) (_ *Value, err error) {
	if v == nil {
		return rt.NewNull(), nil
	}

	defer func() {
		if err != nil {
			err = fmt.Errorf("[FuncToJS] %w", err)
		}
	}()

	if rawFn, ok := fastFuncToJS(rt, v); ok {
		if rawFn == nil {
			return rt.NewNull(), nil
		}

		return rt.newRawFunction("", rawFn), nil
	}

	rval := reflect.ValueOf(v)
	rtype := reflect.TypeOf(v)

	if rtype.Kind() == reflect.Pointer {
		if rval.IsNil() {
			return rt.NewNull(), nil
		}

		rval = rval.Elem()
		rtype = rtype.Elem()
	}

	if rtype.Kind() != reflect.Func {
		return nil, newInvalidGoTypeErr("function", v)
	}

	if rval.IsNil() {
		return rt.NewNull(), nil
	}

	fnType := rval.Type()
	if err := verifyGoFunc(fnType, v); err != nil {
		return nil, err
	}

	// A leading context.Context parameter receives the call's context, and
	// JavaScript arguments fill the parameters after it.
	argsType, takesContext := jsArgsType(fnType)
	isVariadic := fnType.IsVariadic()
	numOut := fnType.NumOut()
	hasErrReturn := numOut > 0 && isImplementError(fnType.Out(numOut-1))

	return rt.newRawFunction("", func(call *FunctionCall) (uint64, error) {
		var goArgs []reflect.Value
		if call.frame != nil {
			goArgs = call.frame.goArgs[:0]
		}

		if takesContext {
			goArgs = append(goArgs, reflect.ValueOf(call.Context()))
		}

		goArgs, err := jsFuncArgsToGo(goArgs, call.Args(), argsType)
		if err != nil {
			clear(goArgs)

			return 0, err
		}

		var results []reflect.Value
		if isVariadic {
			results = rval.CallSlice(goArgs)
		} else {
			results = rval.Call(goArgs)
		}

		clear(goArgs)

		return goFuncResultToRaw(rt, results, hasErrReturn)
	}), nil
}

// fastFuncToJS bypasses reflection for common concrete Go function signatures.
// It returns (nil, true) for a typed nil function, or (nil, false) when v
// should use the generic reflection path.
func fastFuncToJS(rt *Runtime, v any) (rawFunction, bool) {
	if fn, ok := fastZeroArgFunc(rt, v); ok {
		return fn, true
	}

	if fn, ok := fastIntFunc(v); ok {
		return fn, true
	}

	if fn, ok := fastWideNumericFunc(v); ok {
		return fn, true
	}

	return fastStringFunc(rt, v)
}

func fastZeroArgFunc(rt *Runtime, v any) (rawFunction, bool) {
	switch fn := v.(type) {
	case func():
		if fn == nil {
			return nil, true
		}

		return func(*FunctionCall) (uint64, error) {
			fn()

			return jsUndefined, nil
		}, true

	case func() error:
		if fn == nil {
			return nil, true
		}

		return func(*FunctionCall) (uint64, error) {
			if err := fn(); err != nil {
				return 0, err
			}

			return jsUndefined, nil
		}, true

	case func() int:
		if fn == nil {
			return nil, true
		}

		return func(*FunctionCall) (uint64, error) {
			return int64Raw(int64(fn())), nil
		}, true

	case func() string:
		if fn == nil {
			return nil, true
		}

		return func(*FunctionCall) (uint64, error) {
			return rt.NewString(fn()).take(), nil
		}, true

	case func() bool:
		if fn == nil {
			return nil, true
		}

		return func(*FunctionCall) (uint64, error) {
			return boolRaw(fn()), nil
		}, true

	case func() float64:
		if fn == nil {
			return nil, true
		}

		return func(*FunctionCall) (uint64, error) {
			return float64Raw(fn()), nil
		}, true
	}

	return nil, false
}

func fastIntFunc(v any) (rawFunction, bool) {
	switch fn := v.(type) {
	case func(int) int:
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgInt(call.args, 0)
			if err != nil {
				return 0, err
			}

			return int64Raw(int64(fn(a))), nil
		}, true

	case func(int, int) int:
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgInt(call.args, 0)
			if err != nil {
				return 0, err
			}

			b, err := jsArgInt(call.args, 1)
			if err != nil {
				return 0, err
			}

			return int64Raw(int64(fn(a, b))), nil
		}, true

	case func(int, int) (int, error):
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgInt(call.args, 0)
			if err != nil {
				return 0, err
			}

			b, err := jsArgInt(call.args, 1)
			if err != nil {
				return 0, err
			}

			res, err := fn(a, b)
			if err != nil {
				return 0, err
			}

			return int64Raw(int64(res)), nil
		}, true
	}

	return nil, false
}

func fastWideNumericFunc(v any) (rawFunction, bool) {
	switch fn := v.(type) {
	case func(int64, int64) int64:
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgInt64(call.args, 0)
			if err != nil {
				return 0, err
			}

			b, err := jsArgInt64(call.args, 1)
			if err != nil {
				return 0, err
			}

			return int64Raw(fn(a, b)), nil
		}, true

	case func(float64, float64) float64:
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgFloat64(call.args, 0)
			if err != nil {
				return 0, err
			}

			b, err := jsArgFloat64(call.args, 1)
			if err != nil {
				return 0, err
			}

			return float64Raw(fn(a, b)), nil
		}, true
	}

	return nil, false
}

func fastStringFunc(rt *Runtime, v any) (rawFunction, bool) {
	switch fn := v.(type) {
	case func(string) string:
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgString(call.args, 0)
			if err != nil {
				return 0, err
			}

			return rt.NewString(fn(a)).take(), nil
		}, true

	case func(string) (string, error):
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgString(call.args, 0)
			if err != nil {
				return 0, err
			}

			res, err := fn(a)
			if err != nil {
				return 0, err
			}

			return rt.NewString(res).take(), nil
		}, true

	case func(string, string) string:
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgString(call.args, 0)
			if err != nil {
				return 0, err
			}

			b, err := jsArgString(call.args, 1)
			if err != nil {
				return 0, err
			}

			return rt.NewString(fn(a, b)).take(), nil
		}, true

	case func(context.Context, string) (string, error):
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgString(call.args, 0)
			if err != nil {
				return 0, err
			}

			res, err := fn(call.Context(), a)
			if err != nil {
				return 0, err
			}

			return rt.NewString(res).take(), nil
		}, true
	}

	return nil, false
}

func boolRaw(b bool) uint64 {
	raw := uint64(tagBool) << 32
	if b {
		raw |= 1
	}

	return raw
}

func jsArgInt(args []*Value, idx int) (int, error) {
	if idx >= len(args) {
		return 0, nil
	}

	arg := args[idx]
	if tagOf(arg.ref) == tagInt {
		return int(int32(arg.ref)), nil
	}

	if isFloat64Tag(tagOf(arg.ref)) {
		f := float64Of(arg.ref)
		if !math.IsNaN(f) && !math.IsInf(f, 0) && f >= math.MinInt && f <= math.MaxInt {
			return int(f), nil
		}
	}

	rv, err := jsArgToGo(arg, intType)
	if err != nil {
		return 0, newArgConversionErr(idx, err)
	}

	return int(rv.Int()), nil
}

func jsArgInt64(args []*Value, idx int) (int64, error) {
	if idx >= len(args) {
		return 0, nil
	}

	arg := args[idx]
	if tagOf(arg.ref) == tagInt {
		return int64(int32(arg.ref)), nil
	}

	if isFloat64Tag(tagOf(arg.ref)) {
		f := float64Of(arg.ref)
		if !math.IsNaN(f) && !math.IsInf(f, 0) && f >= math.MinInt64 && f <= math.MaxInt64 {
			return int64(f), nil
		}
	}

	rv, err := jsArgToGo(arg, int64Type)
	if err != nil {
		return 0, newArgConversionErr(idx, err)
	}

	return rv.Int(), nil
}

func jsArgFloat64(args []*Value, idx int) (float64, error) {
	if idx >= len(args) {
		return 0, nil
	}

	arg := args[idx]
	switch tag := tagOf(arg.ref); {
	case tag == tagInt:
		return float64(int32(arg.ref)), nil
	case isFloat64Tag(tag):
		f := float64Of(arg.ref)
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, nil
		}
	}

	rv, err := jsArgToGo(arg, float64Type)
	if err != nil {
		return 0, newArgConversionErr(idx, err)
	}

	return rv.Float(), nil
}

func jsArgString(args []*Value, idx int) (string, error) {
	if idx >= len(args) {
		return "", nil
	}

	arg := args[idx]
	if isStringTag(tagOf(arg.ref)) {
		return arg.String(), nil
	}

	rv, err := jsArgToGo(arg, stringType)
	if err != nil {
		return "", newArgConversionErr(idx, err)
	}

	return rv.String(), nil
}

// jsFuncArgsToGo converts JS arguments to Go arguments in both variadic and non-variadic functions,
// filling missing arguments with zero values. It appends them to goArgs.
func jsFuncArgsToGo(goArgs []reflect.Value, jsArgs []*Value, fnType reflect.Type) ([]reflect.Value, error) {
	numGoArgs := fnType.NumIn()
	goArgs = slices.Grow(goArgs, numGoArgs)
	numJSArgs := len(jsArgs)

	if fnType.IsVariadic() {
		fixedArgs := min(numGoArgs-1, numJSArgs)
		for i := range fixedArgs {
			goVal, err := jsArgToGo(jsArgs[i], fnType.In(i))
			if err != nil {
				return nil, newArgConversionErr(i, err)
			}

			goArgs = append(goArgs, goVal)
		}

		// Handle variadic slice
		variadicSlice, err := createVariadicSlice(jsArgs[fixedArgs:], fnType.In(numGoArgs-1), fixedArgs)
		if err != nil {
			return nil, err
		}

		return append(goArgs, variadicSlice), nil
	}

	// Limit JS args to Go args count to avoid index out of bounds
	argsToProcess := min(numJSArgs, numGoArgs)
	for i := range argsToProcess {
		goVal, err := jsArgToGo(jsArgs[i], fnType.In(i))
		if err != nil {
			return nil, newArgConversionErr(i, err)
		}

		goArgs = append(goArgs, goVal)
	}

	// Fill missing arguments with zero values
	for i := argsToProcess; i < numGoArgs; i++ {
		goArgs = append(goArgs, reflect.Zero(fnType.In(i)))
	}

	return goArgs, nil
}

// handlePointerArgument processes JS arguments for pointer types.
func handlePointerArgument(jsArg *Value, argType reflect.Type) (reflect.Value, error) {
	if jsArg.IsNull() || jsArg.IsUndefined() {
		return reflect.Zero(argType), nil
	}

	underlyingType := argType.Elem()

	goVal, err := toGoValue(newConvTracker(), jsArg, underlyingType)
	if err != nil {
		return reflect.Value{}, newJsToGoErr(jsArg, err, "function param pointer to "+jsArg.Type())
	}

	ptrVal := reflect.New(underlyingType)
	ptrVal.Elem().Set(reflect.ValueOf(goVal))

	return ptrVal, nil
}

// jsArgToGo converts a single JS argument to a Go value with enhanced type handling.
func jsArgToGo(jsArg *Value, argType reflect.Type) (reflect.Value, error) {
	// A ProxyValue stands for the Go value it wraps, pointers included.
	if jsArg.isProxyValue() {
		goVal, err := toGoValue(newConvTracker(), jsArg, nil)
		if err != nil {
			return reflect.Value{}, err
		}

		rv := reflect.ValueOf(goVal)
		if !rv.IsValid() {
			return reflect.Zero(argType), nil
		}

		if !rv.Type().AssignableTo(argType) {
			return reflect.Value{}, newInvalidGoTypeErr(argType.String(), goVal)
		}

		return rv, nil
	}

	if argType.Kind() == reflect.Pointer {
		return handlePointerArgument(jsArg, argType)
	}

	if goVal, ok := jsBasicToGo(jsArg, argType); ok {
		return goVal, nil
	}

	goVal, err := toGoValue(newConvTracker(), jsArg, argType)
	if err != nil {
		return reflect.Value{}, newJsToGoErr(jsArg, err, "function param "+jsArg.Type())
	}

	return reflect.ValueOf(goVal), nil
}

// createVariadicSlice creates a reflect.Value slice for variadic arguments.
// Converts remaining JS arguments to the slice element type and returns as a slice value.
func createVariadicSlice(jsArgs []*Value, sliceType reflect.Type, fixedArgsCount int) (reflect.Value, error) {
	varArgType := sliceType.Elem()
	numVarArgs := len(jsArgs)
	variadicSlice := reflect.MakeSlice(sliceType, numVarArgs, numVarArgs)

	for i, jsArg := range jsArgs {
		goVal, err := jsArgToGo(jsArg, varArgType)
		if err != nil {
			return reflect.Value{}, newArgConversionErr(fixedArgsCount+i, err)
		}

		variadicSlice.Index(i).Set(goVal)
	}

	return variadicSlice, nil
}

// goFuncResultToRaw converts Go function results directly into a raw JSValue,
// avoiding *Value heap allocation for primitive returns.
func goFuncResultToRaw(rt *Runtime, results []reflect.Value, hasErrReturn bool) (uint64, error) {
	if len(results) == 0 {
		return jsUndefined, nil
	}

	if hasErrReturn {
		lastIdx := len(results) - 1
		if lastResult := results[lastIdx]; !lastResult.IsNil() {
			resultErr, _ := reflect.TypeAssert[error](lastResult)

			return 0, resultErr
		}

		results = results[:lastIdx]
		if len(results) == 0 {
			return jsUndefined, nil
		}
	}

	if len(results) == 1 {
		if raw, ok := basicResultToRaw(rt, results[0]); ok {
			return raw, nil
		}

		v, err := rt.ToValue(results[0].Interface())
		if err != nil {
			return 0, err
		}

		return v.take(), nil
	}

	jsValues := make([]any, len(results))
	for i, result := range results {
		jsValues[i] = result.Interface()
	}

	v, err := rt.ToValue(jsValues)
	if err != nil {
		return 0, err
	}

	return v.take(), nil
}

// goFuncResultToJs processes Go function call results and converts them to JS values.
// If last return value is a non-nil error, it's thrown in JS context.
// The remaining return values are converted to JS value or JS array if there are multiple.
func goFuncResultToJs(rt *Runtime, results []reflect.Value) (*Value, error) {
	if len(results) == 0 {
		return nil, nil
	}

	// Check if last return value is an error
	lastIdx := len(results) - 1
	lastResult := results[lastIdx]

	// Last return is error
	if isImplementError(lastResult.Type()) {
		// Last return is non-nil error -> throw in JS context
		if !lastResult.IsNil() {
			resultErr, _ := reflect.TypeAssert[error](lastResult)

			return nil, resultErr
		}

		// Error is nil, handle remaining return values
		remaining := results[:lastIdx]

		if len(remaining) == 0 {
			return nil, nil
		}

		// Single remaining value -> return that value
		if len(remaining) == 1 {
			if v, ok := basicResultToJs(rt, remaining[0]); ok {
				return v, nil
			}

			return rt.ToValue(remaining[0].Interface())
		}

		// Multiple remaining values -> return as JS array
		jsValues := make([]any, len(remaining))
		for i, result := range remaining {
			jsValues[i] = result.Interface()
		}

		return rt.ToValue(jsValues)
	}

	// Single return value -> return that value
	if len(results) == 1 {
		if v, ok := basicResultToJs(rt, results[0]); ok {
			return v, nil
		}

		return rt.ToValue(results[0].Interface())
	}

	// Multiple return values -> return as JS array
	jsValues := make([]any, len(results))
	for i, result := range results {
		jsValues[i] = result.Interface()
	}

	return rt.ToValue(jsValues)
}

// jsBasicToGo converts a string, boolean or finite number to a Go type of
// the same basic kind, like the generic conversion but without its
// overhead. It reports false for other combinations and for values the
// generic conversion rejects, so that it reports the error.
func jsBasicToGo(jsArg *Value, argType reflect.Type) (reflect.Value, bool) {
	switch kind := argType.Kind(); {
	case kind == reflect.String && jsArg.IsString():
		return convertTo(reflect.ValueOf(jsArg.String()), argType), true
	case kind == reflect.Bool && jsArg.IsBool():
		return convertTo(reflect.ValueOf(jsArg.Bool()), argType), true
	case kind >= reflect.Int && kind <= reflect.Float64 && canConvertToGoNumber(jsArg) == nil:
		f := jsArg.Float64()
		if numericBoundsCheck(f, kind) != nil {
			return reflect.Value{}, false
		}

		n, err := floatToInt(f, kind)
		if err != nil {
			return reflect.Value{}, false
		}

		return convertTo(reflect.ValueOf(n), argType), true
	}

	return reflect.Value{}, false
}

// convertTo converts v to t, which it already is for parameters of
// predeclared types such as int and string.
func convertTo(v reflect.Value, t reflect.Type) reflect.Value {
	if v.Type() == t {
		return v
	}

	return v.Convert(t)
}

// basicResultToRaw converts a predeclared basic result directly to a raw JSValue.
func basicResultToRaw(rt *Runtime, v reflect.Value) (uint64, bool) {
	switch v.Type() {
	case intType, int64Type:
		return int64Raw(v.Int()), true
	case int32Type:
		return int64Raw(int64(int32(v.Int()))), true
	case float64Type:
		return float64Raw(v.Float()), true
	case boolType:
		return boolRaw(v.Bool()), true
	case stringType:
		return rt.NewString(v.String()).take(), true
	}

	return 0, false
}

// basicResultToJs converts a result of a predeclared basic type as ToValue
// would, without boxing it in an interface first. It reports false for
// other types, named ones included.
func basicResultToJs(rt *Runtime, v reflect.Value) (*Value, bool) {
	switch v.Type() {
	case intType:
		return rt.NewInt64(v.Int()), true
	case int32Type:
		return rt.NewInt32(int32(v.Int())), true
	case int64Type:
		return rt.NewInt64(v.Int()), true
	case float64Type:
		return rt.NewFloat64(v.Float()), true
	case boolType:
		return rt.NewBool(v.Bool()), true
	case stringType:
		return rt.NewString(v.String()), true
	}

	return nil, false
}

var (
	intType     = reflect.TypeFor[int]()
	int32Type   = reflect.TypeFor[int32]()
	int64Type   = reflect.TypeFor[int64]()
	float64Type = reflect.TypeFor[float64]()
	boolType    = reflect.TypeFor[bool]()
	stringType  = reflect.TypeFor[string]()
)
