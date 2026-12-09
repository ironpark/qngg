package qngg

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sync"
)

var contextType = reflect.TypeFor[context.Context]()

// goFuncPlan caches precomputed reflection metadata for a Go function type
// so the generic host-call path avoids repeated reflect.Type queries and
// zero-value allocations on every JS -> Go invocation.
type goFuncPlan struct {
	takesContext      bool
	isVariadic        bool
	argTypes          []reflect.Type
	argZeros          []reflect.Value
	variadicSliceType reflect.Type
	variadicElemType  reflect.Type
	hasErrReturn      bool
}

var goFuncPlanCache sync.Map // reflect.Type -> *goFuncPlan

func goFuncPlanFor(fnType reflect.Type) *goFuncPlan {
	if p, ok := goFuncPlanCache.Load(fnType); ok {
		return p.(*goFuncPlan) //nolint:forcetypeassert // only *goFuncPlan is stored
	}

	argsType, takesContext := jsArgsType(fnType)
	numIn := argsType.NumIn()
	isVariadic := argsType.IsVariadic()

	argTypes := make([]reflect.Type, numIn)
	argZeros := make([]reflect.Value, numIn)

	for i := range numIn {
		t := argsType.In(i)
		argTypes[i] = t
		argZeros[i] = reflect.Zero(t)
	}

	var variadicSliceType, variadicElemType reflect.Type
	if isVariadic && numIn > 0 {
		variadicSliceType = argTypes[numIn-1]
		variadicElemType = variadicSliceType.Elem()
	}

	numOut := fnType.NumOut()
	plan := &goFuncPlan{
		takesContext:      takesContext,
		isVariadic:        isVariadic,
		argTypes:          argTypes,
		argZeros:          argZeros,
		variadicSliceType: variadicSliceType,
		variadicElemType:  variadicElemType,
		hasErrReturn:      numOut > 0 && isImplementError(fnType.Out(numOut-1)),
	}

	actual, _ := goFuncPlanCache.LoadOrStore(fnType, plan)

	return actual.(*goFuncPlan) //nolint:forcetypeassert // only *goFuncPlan is stored
}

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
	plan := goFuncPlanFor(fnType)

	return rt.newRawFunction("", func(call *FunctionCall) (uint64, error) {
		var goArgs []reflect.Value
		if call.frame != nil {
			goArgs = call.frame.goArgs[:0]
		}

		if plan.takesContext {
			goArgs = append(goArgs, reflect.ValueOf(call.Context()))
		}

		goArgs, err := jsFuncArgsToGoPlan(goArgs, call.Args(), plan)
		if err != nil {
			clear(goArgs)

			return 0, err
		}

		var results []reflect.Value
		if plan.isVariadic {
			results = rval.CallSlice(goArgs)
		} else {
			results = rval.Call(goArgs)
		}

		clear(goArgs)

		return goFuncResultToRaw(rt, results, plan.hasErrReturn)
	}), nil
}

type argDecoder[T any] func(args []*Value, idx int) (T, error)

func intToRaw(v int) uint64     { return int64Raw(int64(v)) }
func int32ToRaw(v int32) uint64 { return int64Raw(int64(v)) }

func wrap0[R any](fn func() R, ret func(R) uint64) rawFunction {
	if fn == nil {
		return nil
	}

	return func(*FunctionCall) (uint64, error) {
		return ret(fn()), nil
	}
}

func wrap0Err[R any](fn func() (R, error), ret func(R) uint64) rawFunction {
	if fn == nil {
		return nil
	}

	return func(*FunctionCall) (uint64, error) {
		res, err := fn()
		if err != nil {
			return 0, err
		}

		return ret(res), nil
	}
}

func wrap1Void[A any](fn func(A), a0 argDecoder[A]) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		fn(a)

		return jsUndefined, nil
	}
}

func wrap1ErrOnly[A any](fn func(A) error, a0 argDecoder[A]) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		if err := fn(a); err != nil {
			return 0, err
		}

		return jsUndefined, nil
	}
}

func wrap1[A, R any](fn func(A) R, a0 argDecoder[A], ret func(R) uint64) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		return ret(fn(a)), nil
	}
}

func wrap1Err[A, R any](fn func(A) (R, error), a0 argDecoder[A], ret func(R) uint64) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		res, err := fn(a)
		if err != nil {
			return 0, err
		}

		return ret(res), nil
	}
}

func wrap2Void[A, B any](fn func(A, B), a0 argDecoder[A], a1 argDecoder[B]) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		b, err := a1(call.args, 1)
		if err != nil {
			return 0, err
		}

		fn(a, b)

		return jsUndefined, nil
	}
}

func wrap2ErrOnly[A, B any](fn func(A, B) error, a0 argDecoder[A], a1 argDecoder[B]) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		b, err := a1(call.args, 1)
		if err != nil {
			return 0, err
		}

		if err := fn(a, b); err != nil {
			return 0, err
		}

		return jsUndefined, nil
	}
}

func wrap2[A, B, R any](fn func(A, B) R, a0 argDecoder[A], a1 argDecoder[B], ret func(R) uint64) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		b, err := a1(call.args, 1)
		if err != nil {
			return 0, err
		}

		return ret(fn(a, b)), nil
	}
}

func wrap2Err[A, B, R any](
	fn func(A, B) (R, error),
	a0 argDecoder[A],
	a1 argDecoder[B],
	ret func(R) uint64,
) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		b, err := a1(call.args, 1)
		if err != nil {
			return 0, err
		}

		res, err := fn(a, b)
		if err != nil {
			return 0, err
		}

		return ret(res), nil
	}
}

func wrapCtx0Err[R any](fn func(context.Context) (R, error), ret func(R) uint64) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		res, err := fn(call.Context())
		if err != nil {
			return 0, err
		}

		return ret(res), nil
	}
}

func wrapCtx1Err[A, R any](fn func(context.Context, A) (R, error), a0 argDecoder[A], ret func(R) uint64) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		res, err := fn(call.Context(), a)
		if err != nil {
			return 0, err
		}

		return ret(res), nil
	}
}

func wrapCtx2Err[A, B, R any](
	fn func(context.Context, A, B) (R, error),
	a0 argDecoder[A],
	a1 argDecoder[B],
	ret func(R) uint64,
) rawFunction {
	if fn == nil {
		return nil
	}

	return func(call *FunctionCall) (uint64, error) {
		a, err := a0(call.args, 0)
		if err != nil {
			return 0, err
		}

		b, err := a1(call.args, 1)
		if err != nil {
			return 0, err
		}

		res, err := fn(call.Context(), a, b)
		if err != nil {
			return 0, err
		}

		return ret(res), nil
	}
}

// fastFuncToJS bypasses reflection for common concrete Go function signatures.
// It returns (nil, true) for a typed nil function, or (nil, false) when v
// should use the generic reflection path.
func fastFuncToJS(rt *Runtime, v any) (rawFunction, bool) {
	if fn, ok := fastHotFunc(rt, v); ok {
		return fn, true
	}

	if fn, ok := fastZeroArgFunc(rt, v); ok {
		return fn, true
	}

	if fn, ok := fastIntFunc(rt, v); ok {
		return fn, true
	}

	if fn, ok := fastWideNumericFunc(v); ok {
		return fn, true
	}

	if fn, ok := fastStringFunc(rt, v); ok {
		return fn, true
	}

	return fastContextFunc(rt, v)
}

// fastHotFunc provides direct zero-indirection fast paths for the hottest
// host-call signatures.
func fastHotFunc(rt *Runtime, v any) (rawFunction, bool) {
	switch fn := v.(type) {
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

	case func(string) string:
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgString(call.args, 0)
			if err != nil {
				return 0, err
			}

			return newStringRaw(rt, fn(a)), nil
		}, true
	}

	return nil, false
}

func fastZeroArgFunc(rt *Runtime, v any) (rawFunction, bool) {
	strRet := func(s string) uint64 { return newStringRaw(rt, s) }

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
		return wrap0(fn, intToRaw), true
	case func() (int, error):
		return wrap0Err(fn, intToRaw), true
	case func() int32:
		return wrap0(fn, int32ToRaw), true
	case func() int64:
		return wrap0(fn, int64Raw), true
	case func() (int64, error):
		return wrap0Err(fn, int64Raw), true
	case func() string:
		return wrap0(fn, strRet), true
	case func() (string, error):
		return wrap0Err(fn, strRet), true
	case func() bool:
		return wrap0(fn, boolRaw), true
	case func() (bool, error):
		return wrap0Err(fn, boolRaw), true
	case func() float64:
		return wrap0(fn, float64Raw), true
	case func() (float64, error):
		return wrap0Err(fn, float64Raw), true
	}

	return nil, false
}

func fastIntFunc(rt *Runtime, v any) (rawFunction, bool) {
	switch fn := v.(type) {
	case func(int):
		return wrap1Void(fn, jsArgInt), true
	case func(int) error:
		return wrap1ErrOnly(fn, jsArgInt), true
	case func(int) int:
		return wrap1(fn, jsArgInt, intToRaw), true
	case func(int) (int, error):
		return wrap1Err(fn, jsArgInt, intToRaw), true
	case func(int) bool:
		return wrap1(fn, jsArgInt, boolRaw), true
	case func(int) string:
		return wrap1(fn, jsArgInt, func(s string) uint64 { return newStringRaw(rt, s) }), true
	case func(int, int):
		return wrap2Void(fn, jsArgInt, jsArgInt), true
	case func(int, int) error:
		return wrap2ErrOnly(fn, jsArgInt, jsArgInt), true
	case func(int, int) (int, error):
		return wrap2Err(fn, jsArgInt, jsArgInt, intToRaw), true
	case func(int, int) bool:
		return wrap2(fn, jsArgInt, jsArgInt, boolRaw), true
	case func(int32) int32:
		return wrap1(fn, jsArgInt32, int32ToRaw), true
	case func(int32, int32) int32:
		return wrap2(fn, jsArgInt32, jsArgInt32, int32ToRaw), true
	}

	return nil, false
}

func fastWideNumericFunc(v any) (rawFunction, bool) {
	switch fn := v.(type) {
	case func(int64):
		return wrap1Void(fn, jsArgInt64), true
	case func(int64) int64:
		return wrap1(fn, jsArgInt64, int64Raw), true
	case func(int64) (int64, error):
		return wrap1Err(fn, jsArgInt64, int64Raw), true
	case func(int64, int64) (int64, error):
		return wrap2Err(fn, jsArgInt64, jsArgInt64, int64Raw), true
	case func(float64):
		return wrap1Void(fn, jsArgFloat64), true
	case func(float64) float64:
		return wrap1(fn, jsArgFloat64, float64Raw), true
	case func(float64) (float64, error):
		return wrap1Err(fn, jsArgFloat64, float64Raw), true
	case func(float64, float64) (float64, error):
		return wrap2Err(fn, jsArgFloat64, jsArgFloat64, float64Raw), true
	case func(bool):
		return wrap1Void(fn, jsArgBool), true
	case func(bool) bool:
		return wrap1(fn, jsArgBool, boolRaw), true
	case func(bool) error:
		return wrap1ErrOnly(fn, jsArgBool), true
	}

	return nil, false
}

func fastStringFunc(rt *Runtime, v any) (rawFunction, bool) {
	strRet := func(s string) uint64 { return newStringRaw(rt, s) }

	switch fn := v.(type) {
	case func(string):
		return wrap1Void(fn, jsArgString), true
	case func(string) error:
		return wrap1ErrOnly(fn, jsArgString), true
	case func(string) (string, error):
		return wrap1Err(fn, jsArgString, strRet), true
	case func(string) bool:
		return wrap1(fn, jsArgString, boolRaw), true
	case func(string) int:
		return wrap1(fn, jsArgString, intToRaw), true
	case func(string) (int, error):
		return wrap1Err(fn, jsArgString, intToRaw), true
	case func(string, string):
		return wrap2Void(fn, jsArgString, jsArgString), true
	case func(string, string) error:
		return wrap2ErrOnly(fn, jsArgString, jsArgString), true
	case func(string, string) string:
		return wrap2(fn, jsArgString, jsArgString, strRet), true
	case func(string, string) (string, error):
		return wrap2Err(fn, jsArgString, jsArgString, strRet), true
	case func(string, string) bool:
		return wrap2(fn, jsArgString, jsArgString, boolRaw), true
	}

	return nil, false
}

func fastContextFunc(rt *Runtime, v any) (rawFunction, bool) {
	strRet := func(s string) uint64 { return newStringRaw(rt, s) }

	switch fn := v.(type) {
	case func(context.Context) error:
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			if err := fn(call.Context()); err != nil {
				return 0, err
			}

			return jsUndefined, nil
		}, true
	case func(context.Context) (string, error):
		return wrapCtx0Err(fn, strRet), true
	case func(context.Context) (int, error):
		return wrapCtx0Err(fn, intToRaw), true
	case func(context.Context, int) (int, error):
		return wrapCtx1Err(fn, jsArgInt, intToRaw), true
	case func(context.Context, int, int) (int, error):
		return wrapCtx2Err(fn, jsArgInt, jsArgInt, intToRaw), true
	case func(context.Context, int64, int64) (int64, error):
		return wrapCtx2Err(fn, jsArgInt64, jsArgInt64, int64Raw), true
	case func(context.Context, float64, float64) (float64, error):
		return wrapCtx2Err(fn, jsArgFloat64, jsArgFloat64, float64Raw), true
	case func(context.Context, string) error:
		if fn == nil {
			return nil, true
		}

		return func(call *FunctionCall) (uint64, error) {
			a, err := jsArgString(call.args, 0)
			if err != nil {
				return 0, err
			}

			if err := fn(call.Context(), a); err != nil {
				return 0, err
			}

			return jsUndefined, nil
		}, true
	case func(context.Context, string) (string, error):
		return wrapCtx1Err(fn, jsArgString, strRet), true
	case func(context.Context, string, string) (string, error):
		return wrapCtx2Err(fn, jsArgString, jsArgString, strRet), true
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

func jsArgInt32(args []*Value, idx int) (int32, error) {
	if idx >= len(args) {
		return 0, nil
	}

	arg := args[idx]
	if tagOf(arg.ref) == tagInt {
		return int32(arg.ref), nil
	}

	if isFloat64Tag(tagOf(arg.ref)) {
		f := float64Of(arg.ref)
		if !math.IsNaN(f) && !math.IsInf(f, 0) && f >= math.MinInt32 && f <= math.MaxInt32 {
			return int32(f), nil
		}
	}

	rv, err := jsArgToGo(arg, int32Type)
	if err != nil {
		return 0, newArgConversionErr(idx, err)
	}

	return int32(rv.Int()), nil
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

func jsArgBool(args []*Value, idx int) (bool, error) {
	if idx >= len(args) {
		return false, nil
	}

	arg := args[idx]
	if tagOf(arg.ref) == tagBool {
		return int32(arg.ref) != 0, nil
	}

	rv, err := jsArgToGo(arg, boolType)
	if err != nil {
		return false, newArgConversionErr(idx, err)
	}

	return rv.Bool(), nil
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

func jsFuncArgsToGoPlan(goArgs []reflect.Value, jsArgs []*Value, plan *goFuncPlan) ([]reflect.Value, error) {
	numGoArgs := len(plan.argTypes)
	goArgs = slices.Grow(goArgs, numGoArgs)
	numJSArgs := len(jsArgs)

	if plan.isVariadic {
		fixedArgs := min(numGoArgs-1, numJSArgs)
		for i := range fixedArgs {
			goVal, err := jsArgToGo(jsArgs[i], plan.argTypes[i])
			if err != nil {
				return nil, newArgConversionErr(i, err)
			}

			goArgs = append(goArgs, goVal)
		}

		// Fill missing fixed arguments with precomputed zero values.
		for i := fixedArgs; i < numGoArgs-1; i++ {
			goArgs = append(goArgs, plan.argZeros[i])
		}

		var varJSArgs []*Value
		if numJSArgs > fixedArgs {
			varJSArgs = jsArgs[fixedArgs:]
		}

		variadicSlice, err := createVariadicSlice(varJSArgs, plan.variadicSliceType, fixedArgs)
		if err != nil {
			return nil, err
		}

		return append(goArgs, variadicSlice), nil
	}

	argsToProcess := min(numJSArgs, numGoArgs)
	for i := range argsToProcess {
		goVal, err := jsArgToGo(jsArgs[i], plan.argTypes[i])
		if err != nil {
			return nil, newArgConversionErr(i, err)
		}

		goArgs = append(goArgs, goVal)
	}

	for i := argsToProcess; i < numGoArgs; i++ {
		goArgs = append(goArgs, plan.argZeros[i])
	}

	return goArgs, nil
}

// jsFuncArgsToGo converts JS arguments to Go arguments in both variadic and non-variadic functions,
// filling missing arguments with zero values. It appends them to goArgs.
func jsFuncArgsToGo(goArgs []reflect.Value, jsArgs []*Value, fnType reflect.Type) ([]reflect.Value, error) {
	return jsFuncArgsToGoPlan(goArgs, jsArgs, goFuncPlanFor(fnType))
}

// handlePointerArgument processes JS arguments for pointer types.
func handlePointerArgument(jsArg *Value, argType reflect.Type) (reflect.Value, error) {
	if jsArg.IsNull() || jsArg.IsUndefined() {
		return reflect.Zero(argType), nil
	}

	underlyingType := argType.Elem()

	var tracker convTracker

	goVal, err := toGoValue(&tracker, jsArg, underlyingType)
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
		var tracker convTracker

		goVal, err := toGoValue(&tracker, jsArg, nil)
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

	var tracker convTracker

	goVal, err := toGoValue(&tracker, jsArg, argType)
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
// avoiding *Value heap allocation for primitive and composite returns.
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

		var tracker convTracker

		raw, err := tracker.toJsRaw(rt, results[0].Interface())
		if err != nil {
			return 0, fmt.Errorf("[ToValue] %w", err)
		}

		return raw, nil
	}

	var tracker convTracker

	b := rt.newObjectBuilder()
	for _, result := range results {
		if err := tracker.addBuilderValue(b, result); err != nil {
			b.release()

			return 0, fmt.Errorf("[ToValue] %w", err)
		}
	}

	raw, err := buildRaw(b, true)
	if err != nil {
		return 0, fmt.Errorf("[ToValue] %w", err)
	}

	return raw, nil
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
	raw := jsArg.raw()
	tag := tagOf(raw)

	switch kind := argType.Kind(); {
	case kind == reflect.String && isStringTag(tag):
		return convertTo(reflect.ValueOf(jsArg.String()), argType), true
	case kind == reflect.Bool && tag == tagBool:
		return convertTo(reflect.ValueOf(int32(raw) != 0), argType), true
	case kind >= reflect.Int && kind <= reflect.Float64 && isNumberTag(tag):
		var f float64
		if tag == tagInt {
			f = float64(int32(raw))
		} else {
			f = float64Of(raw)
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return reflect.Value{}, false
			}
		}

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
	t := v.Type()
	if t.PkgPath() != "" {
		return 0, false
	}

	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return int64Raw(v.Int()), true
	case reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return int64Raw(int64(v.Uint())), true
	case reflect.Uint, reflect.Uint64:
		if u := v.Uint(); u <= math.MaxInt64 {
			return int64Raw(int64(u)), true
		}

		return 0, false
	case reflect.Float32, reflect.Float64:
		return float64Raw(v.Float()), true
	case reflect.Bool:
		return boolRaw(v.Bool()), true
	case reflect.String:
		return newStringRaw(rt, v.String()), true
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
