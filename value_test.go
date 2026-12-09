package qngg

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// eval evaluates code and frees the result when the test ends.
func eval(t *testing.T, rt *Runtime, code string) *Value {
	t.Helper()
	v, err := rt.Eval(context.Background(), code, WithFilename("test.js"))
	require.NoError(t, err)
	t.Cleanup(v.Free)
	return v
}

func TestValueOwnership(t *testing.T) {
	rt, _ := setupRuntime(t)

	t.Run("FreeIsIdempotent", func(t *testing.T) {
		v := rt.NewObject()
		v.Free()
		assert.NotPanics(t, v.Free)

		var nilValue *Value
		assert.NotPanics(t, nilValue.Free)
	})

	t.Run("UseAfterFree", func(t *testing.T) {
		v := rt.NewObject()
		v.Free()

		_, err := v.Get("a")
		assert.ErrorIs(t, err, ErrFreed)
		assert.ErrorIs(t, v.Set("a", rt.Global()), ErrFreed)
		assert.PanicsWithError(t, ErrFreed.Error(), func() { v.IsObject() })
		assert.Equal(t, "<invalid qngg.Value>", v.String())
	})

	t.Run("SetDoesNotTakeOwnership", func(t *testing.T) {
		obj := rt.NewObject()
		defer obj.Free()
		val := rt.NewString("kept")
		defer val.Free()

		require.NoError(t, obj.Set("a", val))
		require.NoError(t, obj.SetIndex(0, val))
		assert.Equal(t, "kept", val.String(), "val stays usable after Set")
	})

	t.Run("GlobalIsBorrowed", func(t *testing.T) {
		rt.Global().Free()
		assert.True(t, rt.Global().IsObject(), "freeing the global object is a no-op")
	})

	t.Run("Clone", func(t *testing.T) {
		v := rt.NewString("hello")
		c := v.Clone()
		v.Free()
		defer c.Free()
		assert.Equal(t, "hello", c.String())
	})

	t.Run("FunctionArgumentsAreBorrowed", func(t *testing.T) {
		var kept *Value
		noErr(rt.SetFunc("keep", func(call *FunctionCall) (*Value, error) {
			call.Arg(0).Free() // no-op
			kept = call.Arg(0).Clone()
			return call.Arg(0), nil // returning a borrowed value is fine
		}))

		result := eval(t, rt, `keep({ x: 1 })`)
		defer kept.Free()
		assert.Equal(t, int32(1), must(result.Get("x")).Int32())
		assert.Equal(t, int32(1), must(kept.Get("x")).Int32())
	})

	t.Run("StringConversionsDoNotLeak", func(t *testing.T) {
		str := eval(t, rt, `"x".repeat(4096)`)
		obj := eval(t, rt, `({ a: "x".repeat(4096) })`)
		buf := eval(t, rt, `new ArrayBuffer(4096)`)

		before := rt.mem.Size()
		for range 2000 {
			_ = str.String()
			_, _ = obj.MarshalJSON()
			_ = must(buf.Bytes())
			v := must(obj.Get("a"))
			v.Free()
		}

		// Each iteration copies ~12KiB out of wasm; leaking it would grow
		// memory by about 24MiB.
		assert.Less(t, rt.mem.Size()-before, uint32(1<<20))
	})
}

func TestValueTypeChecks(t *testing.T) {
	rt, _ := setupRuntime(t)

	cases := []struct {
		code  string
		check func(*Value) bool
		want  bool
	}{
		{"42", (*Value).IsNumber, true},
		{"4.5", (*Value).IsNumber, true},
		{"'s'", (*Value).IsNumber, false},
		{"'s'", (*Value).IsString, true},
		{"'a'.repeat(100) + 'b'", (*Value).IsString, true},
		{"true", (*Value).IsBool, true},
		{"null", (*Value).IsNull, true},
		{"undefined", (*Value).IsUndefined, true},
		{"({})", (*Value).IsObject, true},
		{"null", (*Value).IsObject, false},
		{"[1]", (*Value).IsArray, true},
		{"({})", (*Value).IsArray, false},
		{"(() => 1)", (*Value).IsFunction, true},
		{"(class A {})", (*Value).IsConstructor, true},
		{"(() => 1)", (*Value).IsConstructor, false},
		{"Promise.resolve(1).then", (*Value).IsFunction, true},
		{"new Error('x')", (*Value).IsError, true},
		{"10n", (*Value).IsBigInt, true},
		{"2n ** 100n", (*Value).IsBigInt, true},
		{"Symbol('s')", (*Value).IsSymbol, true},
		{"new Map()", (*Value).IsMap, true},
		{"new Set()", (*Value).IsSet, true},
		{"new Map()", (*Value).IsSet, false},
		{"new ArrayBuffer(8)", (*Value).IsArrayBuffer, true},
		{"new Uint8Array(8)", (*Value).IsArrayBuffer, false},
		{"new Date()", (*Value).IsDate, true},
		{"NaN", (*Value).IsNaN, true},
		{"1", (*Value).IsNaN, false},
		{"Infinity", (*Value).IsInfinity, true},
		{"-Infinity", (*Value).IsInfinity, true},
		{"1e308", (*Value).IsInfinity, false},
	}

	for _, c := range cases {
		assert.Equal(t, c.want, c.check(eval(t, rt, c.code)), c.code)
	}

	t.Run("Promise", func(t *testing.T) {
		// Eval awaits promises, so get one through a function.
		fn := eval(t, rt, `() => new Promise(() => {})`)
		p := must(fn.Call(context.Background(), nil))
		defer p.Free()
		assert.True(t, p.IsPromise())
		assert.Equal(t, "Promise", p.Type())
	})

	t.Run("Type", func(t *testing.T) {
		types := map[string]string{
			"42": "Number", "'s'": "String", "true": "Boolean", "null": "Null",
			"undefined": "Undefined", "NaN": "NaN", "Infinity": "Infinity", "10n": "BigInt",
			"Symbol()": "Symbol", "[1]": "Array", "new Map()": "Map", "new Set()": "Set",
			"new Date()": "Date", "new Error('x')": "Error", "(() => 1)": "Function",
			"(class Foo {})": "Constructor Foo", "new ArrayBuffer(1)": "ArrayBuffer", "({})": "Object",
			"/x/": "RegExp", "new Uint8Array(1)": "TypedArray", "new DataView(new ArrayBuffer(1))": "DataView",
		}
		for code, want := range types {
			assert.Equal(t, want, eval(t, rt, code).Type(), code)
		}
	})
}

func TestValueConversions(t *testing.T) {
	rt, _ := setupRuntime(t)

	t.Run("Numbers", func(t *testing.T) {
		assert.Equal(t, int32(42), eval(t, rt, "42").Int32())
		assert.Equal(t, int32(-3), eval(t, rt, "-3.7").Int32())
		assert.Equal(t, int64(1)<<40, eval(t, rt, "2 ** 40").Int64())
		assert.Equal(t, uint32(math.MaxUint32), eval(t, rt, "-1").Uint32())
		assert.InDelta(t, 3.14, eval(t, rt, "3.14").Float64(), 1e-9)
		assert.InDelta(t, 12.5, eval(t, rt, "'12.5'").Float64(), 1e-9, "strings are coerced")
		assert.True(t, math.IsNaN(eval(t, rt, "'x'").Float64()))
	})

	t.Run("ThrowingCoercionReturnsZero", func(t *testing.T) {
		v := eval(t, rt, "({ valueOf() { throw new Error('no') } })")
		assert.Equal(t, int32(0), v.Int32())
		assert.Equal(t, int32(1), eval(t, rt, "1").Int32(), "the exception does not linger")
	})

	t.Run("Bool", func(t *testing.T) {
		assert.True(t, eval(t, rt, "true").Bool())
		assert.True(t, eval(t, rt, "'x'").Bool())
		assert.False(t, eval(t, rt, "0").Bool())
		assert.False(t, eval(t, rt, "''").Bool())
	})

	t.Run("String", func(t *testing.T) {
		assert.Equal(t, "hello", eval(t, rt, "'hello'").String())
		assert.Equal(t, "1,2", eval(t, rt, "[1, 2]").String())
		assert.Equal(t, "[object Object]", eval(t, rt, "({})").String())
		assert.Equal(t, "", eval(t, rt, "({ toString() { throw 1 } })").String())
	})

	t.Run("BigInt", func(t *testing.T) {
		want, _ := new(big.Int).SetString("1267650600228229401496703205376", 10)
		assert.Equal(t, want, eval(t, rt, "2n ** 100n").BigInt())
		assert.Nil(t, eval(t, rt, "1").BigInt())
	})

	t.Run("Time", func(t *testing.T) {
		got, err := eval(t, rt, "new Date(Date.UTC(2024, 0, 2, 3, 4, 5, 678))").Time()
		require.NoError(t, err)
		assert.True(t, got.Equal(time.Date(2024, 1, 2, 3, 4, 5, 678e6, time.UTC)))

		_, err = eval(t, rt, "new Date(NaN)").Time()
		assert.Error(t, err)
		_, err = eval(t, rt, "1").Time()
		assert.Error(t, err)
	})

	t.Run("Bytes", func(t *testing.T) {
		assert.Equal(t, []byte{1, 2, 3}, must(eval(t, rt, "new Uint8Array([1, 2, 3]).buffer").Bytes()))
		assert.Equal(t, []byte{2, 3}, must(eval(t, rt, "new Uint8Array([1, 2, 3, 4]).subarray(1, 3)").Bytes()))
		_, err := eval(t, rt, "1").Bytes()
		assert.Error(t, err)
	})

	t.Run("MarshalJSON", func(t *testing.T) {
		b, err := json.Marshal(map[string]any{"v": eval(t, rt, "({ a: [1, 'x'] })")})
		require.NoError(t, err)
		assert.JSONEq(t, `{"v":{"a":[1,"x"]}}`, string(b))

		b, err = eval(t, rt, "undefined").MarshalJSON()
		require.NoError(t, err)
		assert.Equal(t, "null", string(b))

		_, err = eval(t, rt, "(() => { const o = {}; o.o = o; return o })()").MarshalJSON()
		assert.Error(t, err)
	})

	t.Run("As", func(t *testing.T) {
		type user struct {
			Name string `json:"name"`
			Age  int    `json:"age"`
		}

		u, err := eval(t, rt, "({ name: 'Ann', age: 30 })").As[user]()
		require.NoError(t, err)
		assert.Equal(t, user{"Ann", 30}, u)

		nums, err := eval(t, rt, "[1, 2, 3]").As[[]int]()
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2, 3}, nums)

		add, err := eval(t, rt, "(a, b) => a + b").As[func(int, int) (int, error)]()
		require.NoError(t, err)
		assert.Equal(t, 5, must(add(2, 3)))

		_, err = eval(t, rt, "'x'").As[int]()
		assert.Error(t, err)
	})
}

func TestValueProperties(t *testing.T) {
	rt, _ := setupRuntime(t)
	bg := context.Background()

	t.Run("GetSet", func(t *testing.T) {
		obj := rt.NewObject()
		defer obj.Free()

		v := rt.NewString("John")
		defer v.Free()
		require.NoError(t, obj.Set("name", v))

		got := must(obj.Get("name"))
		defer got.Free()
		assert.Equal(t, "John", got.String())

		missing := must(obj.Get("missing"))
		defer missing.Free()
		assert.True(t, missing.IsUndefined())
	})

	t.Run("SetConvertsGoValues", func(t *testing.T) {
		obj := rt.NewObject()
		defer obj.Free()

		require.NoError(t, obj.Set("n", 42))
		require.NoError(t, obj.Set("list", []string{"a", "b"}))
		require.NoError(t, obj.Set("none", nil))
		require.NoError(t, obj.SetKey(eval(t, rt, "Symbol.toStringTag"), "Tagged"))

		arr := rt.NewArray()
		defer arr.Free()
		require.NoError(t, arr.SetIndex(0, true))

		assert.JSONEq(t, `{"n":42,"list":["a","b"],"none":null}`, string(must(obj.MarshalJSON())))
		assert.Equal(t, `[true]`, string(must(arr.MarshalJSON())))

		tag := must(eval(t, rt, "Object.prototype.toString").Call(bg, obj))
		defer tag.Free()
		assert.Equal(t, "[object Tagged]", tag.String())

		type node struct{ Next *node }
		cyclic := &node{}
		cyclic.Next = cyclic
		assert.ErrorContains(t, obj.Set("bad", cyclic), "recursive pointer", "unconvertible values fail")
	})

	t.Run("SetKeepsValueOwnership", func(t *testing.T) {
		obj := rt.NewObject()
		defer obj.Free()

		v := rt.NewString("kept")
		defer v.Free()
		require.NoError(t, obj.Set("a", v))
		require.NoError(t, obj.SetIndex(0, v))
		require.NoError(t, obj.SetKey(eval(t, rt, "Symbol('s')"), v))
		assert.Equal(t, "kept", v.String(), "the caller still owns a *Value it passes")
	})

	t.Run("GetterAndSetterExceptions", func(t *testing.T) {
		obj := eval(t, rt, `({ get bad() { throw new TypeError('getter') }, set bad(v) { throw new RangeError('setter') } })`)

		_, err := obj.Get("bad")
		var jsErr *Error
		require.ErrorAs(t, err, &jsErr)
		assert.Equal(t, "TypeError", jsErr.Name)
		assert.Equal(t, "getter", jsErr.Message)

		err = obj.Set("bad", rt.Global())
		require.ErrorAs(t, err, &jsErr)
		assert.Equal(t, "RangeError", jsErr.Name)
	})

	t.Run("GetOnNullThrows", func(t *testing.T) {
		_, err := eval(t, rt, "null").Get("x")
		assert.Error(t, err)
	})

	t.Run("Keys", func(t *testing.T) {
		obj := eval(t, rt, `(() => { const o = { a: 1, b: 2 }; Object.defineProperty(o, 'hidden', { value: 3 }); return o })()`)
		assert.Equal(t, []string{"a", "b"}, must(obj.Keys()))
	})

	t.Run("KeyedAndIndexed", func(t *testing.T) {
		arr := rt.NewArray()
		defer arr.Free()

		for i, s := range []string{"a", "b"} {
			v := rt.NewString(s)
			require.NoError(t, arr.SetIndex(uint32(i), v))
			v.Free()
		}
		assert.Equal(t, int64(2), arr.Len())
		assert.Equal(t, "b", must(arr.Index(1)).String())

		sym := eval(t, rt, "Symbol('k')")
		obj := rt.NewObject()
		defer obj.Free()
		require.NoError(t, obj.SetKey(sym, rt.Global()))
		got := must(obj.GetKey(sym))
		defer got.Free()
		assert.True(t, got.IsObject())
	})

	t.Run("HasAndDelete", func(t *testing.T) {
		obj := eval(t, rt, `(() => { const o = { a: 1 }; Object.defineProperty(o, 'fixed', { value: 2 }); return o })()`)

		assert.True(t, must(obj.Has("a")))
		assert.True(t, must(obj.Has("toString")), "inherited properties count")
		assert.False(t, must(obj.Has("b")))

		assert.True(t, must(obj.Delete("a")))
		assert.False(t, must(obj.Has("a")))
		assert.False(t, must(obj.Delete("fixed")), "non-configurable")
	})

	t.Run("Invoke", func(t *testing.T) {
		obj := eval(t, rt, `({ add(a, b) { return a + b }, fail() { throw new Error('nope') } })`)

		sum := must(obj.Invoke(bg, "add", 2, 3))
		defer sum.Free()
		assert.Equal(t, int32(5), sum.Int32())

		three := rt.NewInt32(3)
		defer three.Free()
		sum2 := must(obj.Invoke(bg, "add", three, 4))
		defer sum2.Free()
		assert.Equal(t, int32(7), sum2.Int32(), "*Value and Go arguments mix")

		_, err := obj.Invoke(bg, "fail")
		assert.ErrorContains(t, err, "nope")
		_, err = obj.Invoke(bg, "missing")
		assert.ErrorContains(t, err, "is not a function")
		_, err = eval(t, rt, "1").Invoke(bg, "toString")
		assert.Error(t, err, "Invoke needs an object")
	})

	t.Run("CallWithThis", func(t *testing.T) {
		fn := eval(t, rt, `(function (x) { return this.base + x })`)
		this := eval(t, rt, `({ base: 10 })`)

		v := must(fn.Call(bg, this, 5))
		defer v.Free()
		assert.Equal(t, int32(15), v.Int32())
	})

	t.Run("New", func(t *testing.T) {
		date := must(must(rt.Get("Date")).New(bg, 0))
		defer date.Free()
		assert.True(t, date.IsDate())

		_, err := eval(t, rt, "(() => 1)").New(bg)
		assert.Error(t, err)
	})
}

func TestValueAwait(t *testing.T) {
	rt, _ := setupRuntime(t)
	bg := context.Background()

	t.Run("Resolved", func(t *testing.T) {
		fn := eval(t, rt, `async (x) => { await null; return x * 2 }`)
		p := must(fn.Call(bg, nil, 21))
		defer p.Free()

		v := must(p.Await(bg))
		defer v.Free()
		assert.Equal(t, int32(42), v.Int32())
		assert.True(t, p.IsPromise(), "the promise stays usable after Await")
	})

	t.Run("Rejected", func(t *testing.T) {
		fn := eval(t, rt, `async () => { throw new Error('rejected') }`)
		p := must(fn.Call(bg, nil))
		defer p.Free()

		_, err := p.Await(bg)
		assert.ErrorContains(t, err, "rejected")
	})

	t.Run("Timers", func(t *testing.T) {
		fn := eval(t, rt, `() => new Promise(resolve => setTimeout(() => resolve('done'), 10))`)
		p := must(fn.Call(bg, nil))
		defer p.Free()

		v := must(p.Await(bg))
		defer v.Free()
		assert.Equal(t, "done", v.String())
	})

	t.Run("NotAPromise", func(t *testing.T) {
		_, err := eval(t, rt, "1").Await(bg)
		assert.Error(t, err)
	})

	t.Run("AsyncGoFunction", func(t *testing.T) {
		noErr(rt.SetAsyncFunc("double", func(call *FunctionCall) (*Value, error) {
			if call.Arg(0).IsUndefined() {
				return nil, &Error{Name: "TypeError", Message: "missing argument"}
			}
			return call.Runtime().NewInt32(call.Arg(0).Int32() * 2), nil
		}))

		assert.Equal(t, int32(42), eval(t, rt, `double(21)`).Int32())
		assert.Equal(t, "TypeError: missing argument",
			eval(t, rt, `double().catch(e => e.toString())`).String())
	})
}

func TestScopeAutoFree(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("BasicAndLeakCheck", func(t *testing.T) {
		rt, err := New(WithLeakCheck())
		require.NoError(t, err)

		s := rt.Scope()
		v, err := rt.Eval(ctx, `({ a: 1, b: [10, 20, 30] })`)
		require.NoError(t, err)

		a, err := v.Get("a")
		require.NoError(t, err)
		assert.Equal(t, int32(1), a.Int32())

		arr, err := v.Get("b")
		require.NoError(t, err)

		elem, err := arr.Index(2)
		require.NoError(t, err)
		assert.Equal(t, int32(30), elem.Int32())

		// None of v, a, arr, elem were manually freed.
		assert.NotEmpty(t, rt.UnfreedValues())

		s.Close()
		s.Close() // idempotent

		assert.Empty(t, rt.UnfreedValues())
		assert.NoError(t, rt.Close())
	})

	t.Run("NestedScopesAndKeep", func(t *testing.T) {
		rt, err := New(WithLeakCheck())
		require.NoError(t, err)

		outer := rt.Scope()

		inner := rt.Scope()
		keptInOuter, err := rt.Eval(ctx, `"kept-outer"`)
		require.NoError(t, err)
		discarded, err := rt.Eval(ctx, `"discarded"`)
		require.NoError(t, err)

		inner.Keep(keptInOuter)
		inner.Close()

		// discarded was freed; keptInOuter is still alive in outer scope.
		_, err = discarded.Export()
		assert.ErrorIs(t, err, ErrFreed)
		assert.Equal(t, "kept-outer", keptInOuter.String())

		// Keep out of outer scope transfers ownership to caller.
		outer.Keep(keptInOuter)
		outer.Close()

		assert.Equal(t, "kept-outer", keptInOuter.String())
		assert.Len(t, rt.UnfreedValues(), 1)

		keptInOuter.Free()
		assert.Empty(t, rt.UnfreedValues())
		assert.NoError(t, rt.Close())
	})

	t.Run("ClosingOuterClosesUnclosedInner", func(t *testing.T) {
		rt, err := New(WithLeakCheck())
		require.NoError(t, err)

		outer := rt.Scope()
		_ = rt.Scope() // intentionally never closed
		v, err := rt.Eval(ctx, `({ ok: true })`)
		require.NoError(t, err)

		outer.Close()

		_, err = v.Export()
		assert.ErrorIs(t, err, ErrFreed)
		assert.Empty(t, rt.UnfreedValues())
		assert.NoError(t, rt.Close())
	})

	t.Run("WithScopeAndWithScopeAs", func(t *testing.T) {
		rt, err := New(WithLeakCheck())
		require.NoError(t, err)

		err = rt.WithScope(func(_ *Scope) error {
			v, evalErr := rt.Eval(ctx, `({ x: 42 })`)
			require.NoError(t, evalErr)

			x, getErr := v.Get("x")
			require.NoError(t, getErr)
			assert.Equal(t, int32(42), x.Int32())

			return nil
		})
		require.NoError(t, err)
		assert.Empty(t, rt.UnfreedValues())

		sum, err := rt.WithScopeAs[int64](func(_ *Scope) (int64, error) {
			a, err := rt.Eval(ctx, `20`)
			if err != nil {
				return 0, err
			}

			b, err := rt.Eval(ctx, `22`)
			if err != nil {
				return 0, err
			}

			return a.Int64() + b.Int64(), nil
		})
		require.NoError(t, err)
		assert.Equal(t, int64(42), sum)
		assert.Empty(t, rt.UnfreedValues())
		assert.NoError(t, rt.Close())
	})

	t.Run("LIFODetachPreventsLoopGrowth", func(t *testing.T) {
		rt, err := New(WithLeakCheck())
		require.NoError(t, err)

		s := rt.Scope()
		for range 1000 {
			tmp := rt.NewString("ephemeral")
			tmp.Free()
		}

		assert.Empty(t, s.vals, "LIFO manual frees should pop from scope slice")
		s.Close()
		assert.NoError(t, rt.Close())
	})
}

type proxyFunctionTestCase struct {
	name     string
	setupFn  func(*Runtime)
	testCode string
	validate func(*testing.T, *Value, error)
}

type proxyErrorTestCase struct {
	name        string
	setupFn     func(*Runtime)
	testCode    string
	expectError bool
	errorCheck  func(*testing.T, error)
}

// setupTestRuntime creates a runtime with cleanup for proxy tests
func setupProxyTestRuntime(t *testing.T) *Runtime {
	runtime := must(New())
	t.Cleanup(func() { runtime.Close() })
	return runtime
}

// TestBasicFunctionCall tests basic function calls (maintains original test)
func TestBasicFunctionCall(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	runtime.SetFunc("add", func(this *FunctionCall) (*Value, error) {
		if len(this.Args()) != 2 {
			return this.Runtime().NewUndefined(), errors.New("add requires 2 arguments")
		}

		a := this.Args()[0].Int32()
		b := this.Args()[1].Int32()
		return this.Runtime().NewInt32(a + b), nil
	})

	val, err := runtime.Eval(context.Background(), `
        const result = add(5, 7);
        result;
    `, WithFilename("test.js"),
	)
	defer val.Free()

	require.NoError(t, err)
	assert.Equal(t, int32(12), val.Int32())
}

// TestBasicFunctionCalls tests fundamental function calling functionality
func TestBasicFunctionCalls(t *testing.T) {
	testCases := []proxyFunctionTestCase{
		{
			name: "simple_addition_function",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("add", func(this *FunctionCall) (*Value, error) {
					if len(this.Args()) != 2 {
						return this.Runtime().NewUndefined(), errors.New("add requires 2 arguments")
					}
					a := this.Args()[0].Int32()
					b := this.Args()[1].Int32()
					return this.Runtime().NewInt32(a + b), nil
				})
			},
			testCode: "add(5, 7)",
			validate: func(t *testing.T, val *Value, err error) {
				require.NoError(t, err)
				assert.Equal(t, int32(12), val.Int32())
			},
		},
		{
			name: "string_number_concatenation",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("concat", func(this *FunctionCall) (*Value, error) {
					if len(this.Args()) != 2 {
						return this.Runtime().NewUndefined(), errors.New("concat requires 2 arguments")
					}
					str := this.Args()[0].String()
					num := this.Args()[1].Int32()
					result := fmt.Sprintf("%s-%d", str, num)
					return this.Runtime().NewString(result), nil
				})
			},
			testCode: `concat("test", 42)`,
			validate: func(t *testing.T, val *Value, err error) {
				require.NoError(t, err)
				assert.Equal(t, "test-42", val.String())
			},
		},
		{
			name: "no_arguments_function",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("getConstant", func(this *FunctionCall) (*Value, error) {
					return this.Runtime().NewString("constant value"), nil
				})
			},
			testCode: "getConstant()",
			validate: func(t *testing.T, val *Value, err error) {
				require.NoError(t, err)
				assert.Equal(t, "constant value", val.String())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			runtime := setupProxyTestRuntime(t)
			tc.setupFn(runtime)

			val, err := runtime.Eval(context.Background(), tc.testCode, WithFilename("test.js"))
			defer func() {
				if val != nil {
					val.Free()
				}
			}()

			tc.validate(t, val, err)
		})
	}
}

// TestArgumentValidation tests function argument validation and type checking
func TestArgumentValidation(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	// Setup validation function
	runtime.SetFunc("validateArgs", func(this *FunctionCall) (*Value, error) {
		args := this.Args()

		if len(args) < 2 {
			return this.Runtime().NewUndefined(), errors.New("requires at least 2 arguments")
		}

		if !args[0].IsString() {
			return this.Runtime().NewUndefined(), errors.New("first argument must be a string")
		}

		if !args[1].IsNumber() {
			return this.Runtime().NewUndefined(), errors.New("second argument must be a number")
		}

		return this.Runtime().NewBool(true), nil
	})

	t.Run("valid_arguments", func(t *testing.T) {
		val, err := runtime.Eval(context.Background(), `validateArgs("test", 123)`, WithFilename("test.js"))
		defer val.Free()

		require.NoError(t, err)
		assert.True(t, val.Bool())
	})

	t.Run("insufficient_arguments", func(t *testing.T) {
		_, err := runtime.Eval(context.Background(), `validateArgs("test")`, WithFilename("test.js"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "requires at least 2 arguments")
	})

	t.Run("wrong_argument_type", func(t *testing.T) {
		_, err := runtime.Eval(context.Background(), `validateArgs("test", "not a number")`, WithFilename("test.js"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "second argument must be a number")
	})

	t.Run("missing_first_argument", func(t *testing.T) {
		_, err := runtime.Eval(context.Background(), `validateArgs()`, WithFilename("test.js"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "requires at least 2 arguments")
	})
}

// TestReturnValueTypes tests different return value types from Go functions
func TestReturnValueTypes(t *testing.T) {
	testCases := []struct {
		name     string
		setupFn  func(*Runtime)
		testCode string
		validate func(*testing.T, *Value)
	}{
		{
			name: "return_string",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("getString", func(this *FunctionCall) (*Value, error) {
					return this.Runtime().NewString("hello world"), nil
				})
			},
			testCode: "getString()",
			validate: func(t *testing.T, val *Value) {
				assert.Equal(t, "hello world", val.String())
			},
		},
		{
			name: "return_number",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("getNumber", func(this *FunctionCall) (*Value, error) {
					return this.Runtime().NewInt32(42), nil
				})
			},
			testCode: "getNumber()",
			validate: func(t *testing.T, val *Value) {
				assert.Equal(t, int32(42), val.Int32())
			},
		},
		{
			name: "return_boolean_true",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("getBoolTrue", func(this *FunctionCall) (*Value, error) {
					return this.Runtime().NewBool(true), nil
				})
			},
			testCode: "getBoolTrue()",
			validate: func(t *testing.T, val *Value) {
				assert.True(t, val.Bool())
			},
		},
		{
			name: "return_boolean_false",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("getBoolFalse", func(this *FunctionCall) (*Value, error) {
					return this.Runtime().NewBool(false), nil
				})
			},
			testCode: "getBoolFalse()",
			validate: func(t *testing.T, val *Value) {
				assert.False(t, val.Bool())
			},
		},
		{
			name: "return_null",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("getNull", func(this *FunctionCall) (*Value, error) {
					return this.Runtime().NewNull(), nil
				})
			},
			testCode: "getNull()",
			validate: func(t *testing.T, val *Value) {
				assert.True(t, val.IsNull())
			},
		},
		{
			name: "return_undefined",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("getUndefined", func(this *FunctionCall) (*Value, error) {
					return this.Runtime().NewUndefined(), nil
				})
			},
			testCode: "getUndefined()",
			validate: func(t *testing.T, val *Value) {
				assert.True(t, val.IsUndefined())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			runtime := setupProxyTestRuntime(t)
			tc.setupFn(runtime)

			val, err := runtime.Eval(context.Background(), tc.testCode, WithFilename("test.js"))
			defer val.Free()

			require.NoError(t, err)
			tc.validate(t, val)
		})
	}
}

// TestComplexReturnTypes tests complex JavaScript return types (objects, arrays)
func TestComplexReturnTypes(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	t.Run("return_object", func(t *testing.T) {
		_, err := runtime.Eval(context.Background(), `
			function returnObject() {
				return {name: "test", id: 123};
			}
		`, WithFilename("setup.js"),
		)
		require.NoError(t, err)

		val, err := runtime.Eval(context.Background(), "returnObject()", WithFilename("test.js"))
		defer val.Free()

		require.NoError(t, err)
		assert.True(t, val.IsObject())

		obj := val.Clone()
		defer obj.Free()
		assert.Equal(t, "test", must(obj.Get("name")).String())
		assert.Equal(t, int32(123), must(obj.Get("id")).Int32())
	})

	t.Run("return_array", func(t *testing.T) {
		_, err := runtime.Eval(context.Background(), `
			function returnArray() {
				return [1, 2, 3];
			}
		`, WithFilename("setup.js"),
		)
		require.NoError(t, err)

		val, err := runtime.Eval(context.Background(), "returnArray()", WithFilename("test.js"))
		defer val.Free()

		require.NoError(t, err)
		assert.True(t, val.IsArray())

		arr := val.Clone()
		defer arr.Free()
		assert.Equal(t, int32(1), must(arr.Get("0")).Int32())
		assert.Equal(t, int32(2), must(arr.Get("1")).Int32())
		assert.Equal(t, int32(3), must(arr.Get("2")).Int32())
	})

	t.Run("return_nested_object", func(t *testing.T) {
		_, err := runtime.Eval(context.Background(), `
			function returnNestedObject() {
				return {
					user: {name: "john", age: 30},
					meta: {created: true, version: 1}
				};
			}
		`, WithFilename("setup.js"),
		)
		require.NoError(t, err)

		val, err := runtime.Eval(context.Background(), "returnNestedObject()", WithFilename("test.js"))
		defer val.Free()

		require.NoError(t, err)
		assert.True(t, val.IsObject())

		obj := val.Clone()
		defer obj.Free()

		user := must(obj.Get("user")).Clone()
		defer user.Free()
		assert.Equal(t, "john", must(user.Get("name")).String())
		assert.Equal(t, int32(30), must(user.Get("age")).Int32())

		meta := must(obj.Get("meta")).Clone()
		defer meta.Free()
		assert.True(t, must(meta.Get("created")).Bool())
		assert.Equal(t, int32(1), must(meta.Get("version")).Int32())
	})
}

// TestProxyErrorHandling tests error propagation and handling
func TestProxyErrorHandling(t *testing.T) {
	testCases := []proxyErrorTestCase{
		{
			name: "function_returns_error",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("failingFunction", func(this *FunctionCall) (*Value, error) {
					return this.Runtime().NewUndefined(), errors.New("this function fails")
				})
			},
			testCode:    "failingFunction()",
			expectError: true,
			errorCheck: func(t *testing.T, err error) {
				assert.Contains(t, err.Error(), "this function fails")
			},
		},
		{
			name: "function_throws_error",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("throwingFunction", func(this *FunctionCall) (*Value, error) {
					return nil, &Error{Name: "TypeError", Message: "thrown error"}
				})
			},
			testCode:    "throwingFunction()",
			expectError: true,
			errorCheck: func(t *testing.T, err error) {
				assert.Contains(t, err.Error(), "thrown error")
			},
		},
		{
			name: "custom_error_message",
			setupFn: func(ctx *Runtime) {
				ctx.SetFunc("customError", func(this *FunctionCall) (*Value, error) {
					return this.Runtime().NewUndefined(), fmt.Errorf("custom error with code: %d", 404)
				})
			},
			testCode:    "customError()",
			expectError: true,
			errorCheck: func(t *testing.T, err error) {
				assert.Contains(t, err.Error(), "custom error with code: 404")
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			runtime := setupProxyTestRuntime(t)
			tc.setupFn(runtime)

			_, err := runtime.Eval(context.Background(), tc.testCode, WithFilename("test.js"))

			if tc.expectError {
				assert.Error(t, err)
				if tc.errorCheck != nil {
					tc.errorCheck(t, err)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestPanicRecovery(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	t.Run("panic_with_string", func(t *testing.T) {
		runtime.SetFunc("panicFunction", func(this *FunctionCall) (*Value, error) {
			panic("this function panics")
		})

		_, err := runtime.Eval(context.Background(), `
			try {
				panicFunction();
			} catch (e) {
				throw new Error("Caught: " + e.message);
			}
		`, WithFilename("test.js"),
		)

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "this function panics")
	})

	t.Run("panic_with_error", func(t *testing.T) {
		runtime.SetFunc("panicWithError", func(this *FunctionCall) (*Value, error) {
			panic(errors.New("panic error"))
		})

		_, err := runtime.Eval(context.Background(), "panicWithError()", WithFilename("test.js"))

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "panic error")
	})

	t.Run("panic_recovery_continues_execution", func(t *testing.T) {
		runtime.SetFunc("sometimesPanics", func(this *FunctionCall) (*Value, error) {
			if len(this.Args()) > 0 && this.Args()[0].Bool() {
				panic("intentional panic")
			}
			return this.Runtime().NewString("success"), nil
		})

		// Test that after a panic, we can still call functions
		_, err1 := runtime.Eval(context.Background(), "sometimesPanics(true)", WithFilename("test1.js"))
		assert.Error(t, err1)

		val2, err2 := runtime.Eval(context.Background(), "sometimesPanics(false)", WithFilename("test2.js"))
		defer val2.Free()
		require.NoError(t, err2)
		assert.Equal(t, "success", val2.String())
	})
}

// TestAsyncFunctions tests asynchronous function handling
func TestAsyncFunctions(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	t.Run("async_function_success", func(t *testing.T) {
		noErr(runtime.SetAsyncFunc("asyncSuccess", func(this *FunctionCall) (*Value, error) {
			return this.Runtime().NewString("async success"), nil
		}))

		val, err := runtime.Eval(context.Background(), `
			async function test() {
				const result = await asyncSuccess();
				return result;
			}
			await test();
		`, WithFilename("test.js"), WithTopLevelAwait())
		defer val.Free()

		require.NoError(t, err)
		assert.Equal(t, "async success", val.String())
	})

	t.Run("async_function_failure", func(t *testing.T) {
		noErr(runtime.SetAsyncFunc("asyncFailure", func(*FunctionCall) (*Value, error) {
			return nil, errors.New("async failure")
		}))

		_, err := runtime.Eval(context.Background(), `await asyncFailure();`, WithFilename("test.js"), WithTopLevelAwait())
		assert.ErrorContains(t, err, "async failure")
	})

	t.Run("async_function_with_data", func(t *testing.T) {
		noErr(runtime.SetAsyncFunc("asyncWithData", func(this *FunctionCall) (*Value, error) {
			if len(this.Args()) == 0 {
				return nil, errors.New("no data provided")
			}
			return this.Runtime().NewString(fmt.Sprintf("processed: %s", this.Arg(0).String())), nil
		}))

		val, err := runtime.Eval(context.Background(), `await asyncWithData("test data");`, WithFilename("test.js"), WithTopLevelAwait())
		defer val.Free()

		require.NoError(t, err)
		assert.Equal(t, "processed: test data", val.String())

		_, err = runtime.Eval(context.Background(), `await asyncWithData();`, WithFilename("test.js"), WithTopLevelAwait())
		assert.ErrorContains(t, err, "no data provided")
	})

	t.Run("async_function_returns_promise", func(t *testing.T) {
		noErr(runtime.SetAsyncFunc("later", func(this *FunctionCall) (*Value, error) {
			return this.Runtime().NewString("async result"), nil
		}))

		result := must(runtime.Eval(context.Background(), `({ promise: later() })`, WithFilename("test.js")))
		defer result.Free()

		promise := must(result.Get("promise"))
		defer promise.Free()
		assert.True(t, promise.IsPromise())

		a := must(promise.Await(context.Background()))
		defer a.Free()
		assert.Equal(t, "async result", a.String())
	})
}

// TestThisContext tests "this" context handling
func TestThisContext(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	t.Run("this_object_property_access", func(t *testing.T) {
		runtime.SetFunc("getThisProperty", func(this *FunctionCall) (*Value, error) {
			thisValue := this.This()
			if !thisValue.IsObject() {
				return this.Runtime().NewUndefined(), errors.New("'this' is not an object")
			}

			prop := must(thisValue.Get("name"))
			return prop, nil
		})

		val, err := runtime.Eval(context.Background(), `
			const obj = { name: "test object" };
			const result = getThisProperty.call(obj);
			result;
		`, WithFilename("test.js"),
		)
		defer val.Free()

		require.NoError(t, err)
		assert.Equal(t, "test object", val.String())
	})

	t.Run("this_context_modification", func(t *testing.T) {
		runtime.SetFunc("modifyThis", func(this *FunctionCall) (*Value, error) {
			thisValue := this.This()
			if !thisValue.IsObject() {
				return this.Runtime().NewUndefined(), errors.New("'this' is not an object")
			}

			// Modify the this object
			noErr(thisValue.Set("modified", this.Runtime().NewBool(true)))
			return this.Runtime().NewString("modified"), nil
		})

		val, err := runtime.Eval(context.Background(), `
			const testObj = { name: "test" };
			modifyThis.call(testObj);
			testObj.modified;
		`, WithFilename("test_modify.js"),
		)
		defer val.Free()

		require.NoError(t, err)
		assert.True(t, val.Bool())
	})

	t.Run("this_global_context", func(t *testing.T) {
		runtime.SetFunc("checkGlobalThis", func(this *FunctionCall) (*Value, error) {
			// When called without explicit this, should be global object
			return this.Runtime().NewBool(this.This().IsObject()), nil
		})

		val, err := runtime.Eval(context.Background(), "checkGlobalThis()", WithFilename("test.js"))
		defer val.Free()

		require.NoError(t, err)
		assert.True(t, val.Bool())
	})
}

// TestMultipleFunctionInteraction tests interaction between multiple registered functions
func TestMultipleFunctionInteraction(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	// Setup multiple interacting functions
	runtime.SetFunc("setGlobalValue", func(this *FunctionCall) (*Value, error) {
		if len(this.Args()) != 1 {
			return this.Runtime().NewUndefined(), errors.New("requires 1 argument")
		}

		value := this.Args()[0]
		global := this.Runtime().Global()
		noErr(global.Set("testValue", value))

		return this.Runtime().NewUndefined(), nil
	})

	runtime.SetFunc("getGlobalValue", func(this *FunctionCall) (*Value, error) {
		global := this.Runtime().Global()
		return must(global.Get("testValue")), nil
	})

	runtime.SetFunc("processGlobalValue", func(this *FunctionCall) (*Value, error) {
		global := this.Runtime().Global()
		value := must(global.Get("testValue"))

		if value.IsUndefined() {
			return this.Runtime().NewString("no value set"), nil
		}

		processed := fmt.Sprintf("processed: %s", value.String())
		return this.Runtime().NewString(processed), nil
	})

	t.Run("function_chain_interaction", func(t *testing.T) {
		_, err := runtime.Eval(context.Background(), `setGlobalValue("global test value")`, WithFilename("test.js"))
		require.NoError(t, err)

		val, err := runtime.Eval(context.Background(), `getGlobalValue()`, WithFilename("test.js"))
		defer val.Free()
		require.NoError(t, err)
		assert.Equal(t, "global test value", val.String())

		processedVal, err := runtime.Eval(context.Background(), `processGlobalValue()`, WithFilename("test.js"))
		defer processedVal.Free()
		require.NoError(t, err)
		assert.Equal(t, "processed: global test value", processedVal.String())
	})

	t.Run("function_state_persistence", func(t *testing.T) {
		// Set initial value
		_, err := runtime.Eval(context.Background(), `setGlobalValue("persistent value")`, WithFilename("test1.js"))
		require.NoError(t, err)

		// Access from different eval call
		val, err := runtime.Eval(context.Background(), `getGlobalValue()`, WithFilename("test2.js"))
		defer val.Free()
		require.NoError(t, err)
		assert.Equal(t, "persistent value", val.String())
	})
}

// TestProxyRegistryOperations tests the improved ProxyRegistry functionality
func TestProxyRegistryOperations(t *testing.T) {
	t.Run("registry_basic_operations", func(t *testing.T) {
		registry := newProxyRegistry()

		// Test registration
		fn1 := func() string { return "test1" }
		fn2 := func() string { return "test2" }

		id1 := registry.Register(fn1)
		id2 := registry.Register(fn2)

		assert.NotEqual(t, id1, id2)
		assert.NotZero(t, id1)
		assert.NotZero(t, id2)

		// Test retrieval
		retrieved1, ok1 := registry.Get(id1)
		assert.True(t, ok1)
		assert.NotNil(t, retrieved1)

		retrieved2, ok2 := registry.Get(id2)
		assert.True(t, ok2)
		assert.NotNil(t, retrieved2)

		// Test length
		assert.Equal(t, 2, registry.Len())
	})

	t.Run("registry_nil_handling", func(t *testing.T) {
		registry := newProxyRegistry()

		// Test nil registration
		id := registry.Register(nil)
		assert.Zero(t, id)

		// Test invalid ID retrieval
		_, ok := registry.Get(0)
		assert.False(t, ok)

		// Test non-existent ID
		_, ok = registry.Get(999)
		assert.False(t, ok)
	})

	t.Run("registry_unregister", func(t *testing.T) {
		registry := newProxyRegistry()

		fn := func() string { return "test" }
		id := registry.Register(fn)

		assert.Equal(t, 1, registry.Len())

		// Test successful unregistration
		removed := registry.Unregister(id)
		assert.True(t, removed)
		assert.Equal(t, 0, registry.Len())

		// Test retrieval after unregistration
		_, ok := registry.Get(id)
		assert.False(t, ok)

		// Test duplicate unregistration
		removed = registry.Unregister(id)
		assert.False(t, removed)

		// Test unregistration zero ID
		removed = registry.Unregister(0)
		assert.False(t, removed)
	})

	t.Run("registry_clear", func(t *testing.T) {
		registry := newProxyRegistry()

		// Register multiple functions
		for i := range 5 {
			registry.Register(func() int { return i })
		}

		assert.Equal(t, 5, registry.Len())

		// Clear registry
		registry.Clear()
		assert.Equal(t, 0, registry.Len())
	})
}

// TestFunctionWithDifferentArgTypes maintains original test compatibility
func TestFunctionWithDifferentArgTypes(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	runtime.SetFunc("concat", func(this *FunctionCall) (*Value, error) {
		if len(this.Args()) != 2 {
			return this.Runtime().NewUndefined(), errors.New("concat requires 2 arguments")
		}

		str := this.Args()[0].String()
		num := this.Args()[1].Int32()
		result := fmt.Sprintf("%s-%d", str, num)

		return this.Runtime().NewString(result), nil
	})

	val, err := runtime.Eval(context.Background(), `
        const result = concat("test", 42);
        result;
    `, WithFilename("test.js"),
	)
	defer val.Free()

	require.NoError(t, err)
	assert.Equal(t, "test-42", val.String())
}

// TestFunctionWithThis maintains original test compatibility
func TestFunctionWithThis(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	// Function that uses the "this" value
	runtime.SetFunc("getThisProperty", func(this *FunctionCall) (*Value, error) {
		thisValue := this.This()
		if !thisValue.IsObject() {
			return this.Runtime().NewUndefined(), errors.New("'this' is not an object")
		}

		prop := must(thisValue.Get("name"))
		return prop, nil
	})

	val, err := runtime.Eval(context.Background(), `
        const obj = { name: "test object" };
        const result = getThisProperty.call(obj);
        result;
    `, WithFilename("test.js"),
	)
	defer val.Free()

	require.NoError(t, err)
	assert.Equal(t, "test object", val.String())
}

// TestPanicHandling maintains original test compatibility
func TestPanicHandling(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	runtime.SetFunc("panicFunction", func(this *FunctionCall) (*Value, error) {
		panic("this function panics")
	})

	_, err := runtime.Eval(context.Background(), `
			try {
					panicFunction();
			} catch (e) {
					throw new Error("Caught: " + e.message);
			}
	`, WithFilename("test.js"),
	)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "this function panics")
}

// TestMultipleFunctions maintains original test compatibility
func TestMultipleFunctions(t *testing.T) {
	runtime := setupProxyTestRuntime(t)

	runtime.SetFunc(
		"setGlobalValue",
		func(this *FunctionCall) (*Value, error) {
			if len(this.Args()) != 1 {
				return this.Runtime().NewUndefined(), errors.New("requires 1 argument")
			}

			value := this.Args()[0]
			global := this.Runtime().Global()
			noErr(global.Set("testValue", value))

			return this.Runtime().NewUndefined(), nil
		},
	)

	runtime.SetFunc(
		"getGlobalValue",
		func(this *FunctionCall) (*Value, error) {
			global := this.Runtime().Global()
			return must(global.Get("testValue")), nil
		},
	)

	_, err := runtime.Eval(context.Background(), `
		setGlobalValue("global test value");
	`, WithFilename("test.js"),
	)
	require.NoError(t, err)

	val, err := runtime.Eval(context.Background(), `
		getGlobalValue();
	`, WithFilename("test.js"),
	)
	defer val.Free()

	require.NoError(t, err)
	assert.Equal(t, "global test value", val.String())
}

// Frames of Go function calls are reused per level of nesting: a nested
// call must not clobber the arguments and this of the call around it.
func TestNestedGoCallsKeepTheirFrames(t *testing.T) {
	rt, _ := setupRuntime(t)

	noErr(rt.SetFunc("inner", func(call *FunctionCall) (*Value, error) {
		return call.Runtime().NewString("inner:" + call.Arg(0).String()), nil
	}))
	noErr(rt.SetFunc("outer", func(call *FunctionCall) (*Value, error) {
		before := call.Arg(0).String() + "," + call.Arg(1).String() + "," + must(call.This().Get("tag")).String()

		nested := must(call.Arg(2).Call(context.Background(), nil, "x"))
		defer nested.Free()

		after := call.Arg(0).String() + "," + call.Arg(1).String() + "," + must(call.This().Get("tag")).String()
		if before != after {
			return nil, fmt.Errorf("frame clobbered: %q became %q", before, after)
		}

		return call.Runtime().NewString(after + "|" + nested.String()), nil
	}))

	v := eval(t, rt, `
		const obj = { tag: 'outer-this', outer };
		obj.outer('a', 'b', (x) => ({ tag: 'inner-this', inner }).inner(x + 'y'));
	`)
	assert.Equal(t, "a,b,outer-this|inner:xy", v.String())
}

// taRuntime returns a runtime closed with the test.
func taRuntime(t *testing.T) *Runtime {
	t.Helper()

	rt, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	return rt
}

// taEval evaluates code and frees the result when the test ends.
func taEval(t *testing.T, rt *Runtime, code string) *Value {
	t.Helper()

	v, err := rt.Eval(context.Background(), code, WithFilename("typedarray_test.js"))
	require.NoError(t, err)
	t.Cleanup(v.Free)

	return v
}

// taEvalAs evaluates code and converts its result to T.
func taEvalAs[T any](t *testing.T, rt *Runtime, code string) T {
	t.Helper()

	v, err := rt.EvalAs[T](context.Background(), code, WithFilename("typedarray_test.js"))
	require.NoError(t, err)

	return v
}

// taItems evaluates code returning an array and returns its elements, freed
// when the test ends.
func taItems(t *testing.T, rt *Runtime, code string) []*Value {
	t.Helper()

	arr := taEval(t, rt, code)
	items := make([]*Value, arr.Len())

	for i := range items {
		item, err := arr.Index(uint32(i))
		require.NoError(t, err)
		t.Cleanup(item.Free)

		items[i] = item
	}

	return items
}

// taInfo returns the TypedArrayInfo of v, which must be a usable TypedArray.
func taInfo(t *testing.T, v *Value) TypedArrayInfo {
	t.Helper()

	info, ok := v.TypedArrayInfo()
	require.True(t, ok, "TypedArrayInfo reported false")

	return info
}

// taNoException asserts that no exception is pending in rt.
func taNoException(t *testing.T, rt *Runtime) {
	t.Helper()
	assert.Zero(t, uint32(rt.call(xHasException, rt.jsCtx)), "exception left pending")
}

// taOverlap reports whether the byte ranges of two views intersect.
func taOverlap(a, b TypedArrayInfo) bool {
	return a.ByteLen > 0 && b.ByteLen > 0 &&
		uint64(a.Addr) < uint64(b.Addr)+uint64(b.ByteLen) &&
		uint64(b.Addr) < uint64(a.Addr)+uint64(a.ByteLen)
}

func taFloat64Bytes(bits ...uint64) []byte {
	b := make([]byte, 8*len(bits))
	for i, x := range bits {
		binary.LittleEndian.PutUint64(b[8*i:], x)
	}

	return b
}

func TestTypedArrayKind(t *testing.T) {
	tests := []struct {
		kind TypedArrayKind
		enum int
		name string
		size int
	}{
		{TypedArrayUint8Clamped, 0, "Uint8ClampedArray", 1},
		{TypedArrayInt8, 1, "Int8Array", 1},
		{TypedArrayUint8, 2, "Uint8Array", 1},
		{TypedArrayInt16, 3, "Int16Array", 2},
		{TypedArrayUint16, 4, "Uint16Array", 2},
		{TypedArrayInt32, 5, "Int32Array", 4},
		{TypedArrayUint32, 6, "Uint32Array", 4},
		{TypedArrayBigInt64, 7, "BigInt64Array", 8},
		{TypedArrayBigUint64, 8, "BigUint64Array", 8},
		{TypedArrayFloat16, 9, "Float16Array", 2},
		{TypedArrayFloat32, 10, "Float32Array", 4},
		{TypedArrayFloat64, 11, "Float64Array", 8},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.enum, int(tt.kind), "JSTypedArrayEnum value of %s", tt.name)
		assert.Equal(t, tt.name, tt.kind.String())
		assert.Equal(t, tt.size, tt.kind.BytesPerElement(), tt.name)
	}

	for _, k := range []TypedArrayKind{-1, 12, math.MaxInt8} {
		assert.Equal(t, fmt.Sprintf("TypedArrayKind(%d)", k), k.String())
		assert.Zero(t, k.BytesPerElement(), "unknown kind %d", k)
	}
}

func TestTypedArrayInfoKinds(t *testing.T) {
	rt := taRuntime(t)

	tests := []struct {
		ctor string
		kind TypedArrayKind
	}{
		{"Uint8ClampedArray", TypedArrayUint8Clamped},
		{"Int8Array", TypedArrayInt8},
		{"Uint8Array", TypedArrayUint8},
		{"Int16Array", TypedArrayInt16},
		{"Uint16Array", TypedArrayUint16},
		{"Int32Array", TypedArrayInt32},
		{"Uint32Array", TypedArrayUint32},
		{"BigInt64Array", TypedArrayBigInt64},
		{"BigUint64Array", TypedArrayBigUint64},
		{"Float16Array", TypedArrayFloat16},
		{"Float32Array", TypedArrayFloat32},
		{"Float64Array", TypedArrayFloat64},
	}
	for _, tt := range tests {
		t.Run(tt.ctor, func(t *testing.T) {
			v := taEval(t, rt, fmt.Sprintf("globalThis.ta = new %s(5); ta", tt.ctor))
			info := taInfo(t, v)

			assert.Equal(t, tt.kind, info.Kind)
			assert.Equal(t, tt.ctor, info.Kind.String())
			assert.Equal(t, taEvalAs[int](t, rt, "ta.BYTES_PER_ELEMENT"), info.Kind.BytesPerElement())
			assert.Equal(t, taEvalAs[uint32](t, rt, "ta.byteLength"), info.ByteLen)
			assert.Equal(t, uint32(5*info.Kind.BytesPerElement()), info.ByteLen)
			assert.NotZero(t, info.Addr)
			assert.False(t, info.Immutable)
		})
	}

	t.Run("Subclass", func(t *testing.T) {
		v := taEval(t, rt, `class F64 extends Float64Array {}; new F64(3)`)
		info := taInfo(t, v)
		assert.Equal(t, TypedArrayFloat64, info.Kind)
		assert.Equal(t, uint32(24), info.ByteLen)
	})
}

func TestTypedArrayInfoViews(t *testing.T) {
	rt := taRuntime(t)

	views := taItems(t, rt, `
		globalThis.buf = new ArrayBuffer(64);
		new Uint8Array(buf).forEach((_, i, a) => { a[i] = i; });
		globalThis.views = [
			new Uint8Array(buf),               // 0: the whole buffer
			new Float64Array(buf, 16, 4),      // 1: [16, 48)
			new Float64Array(buf, 16, 4).subarray(1, 3), // 2: [24, 40)
			new Uint8Array(buf, 20, 8),        // 3: [20, 28)
			new Float64Array(buf, 48, 2),      // 4: [48, 64), adjacent to 1
			new Float64Array(buf, 16, 4),      // 5: same bytes as 1
			new Float64Array(8),               // 6: another buffer
		];
		views`)

	infos := make([]TypedArrayInfo, len(views))
	for i, v := range views {
		infos[i] = taInfo(t, v)
	}

	base := infos[0]
	require.NotZero(t, base.Addr)

	offsets := taEvalAs[[]uint32](t, rt, `views.map(v => v.byteOffset)`)
	lengths := taEvalAs[[]uint32](t, rt, `views.map(v => v.byteLength)`)

	for i := range 6 {
		assert.Equal(t, base.Addr+offsets[i], infos[i].Addr, "view %d: Addr = base + byteOffset", i)
		assert.Equal(t, lengths[i], infos[i].ByteLen, "view %d: ByteLen = byteLength", i)
	}

	assert.Equal(t, infos[1].Addr, infos[5].Addr, "views of the same bytes share Addr")
	assert.Equal(t, infos[1].ByteLen, infos[5].ByteLen)

	overlaps := []struct {
		a, b int
		want bool
	}{
		{0, 1, true}, {0, 2, true}, {0, 3, true}, {0, 4, true},
		{1, 2, true}, {1, 3, true}, {2, 3, true}, {1, 5, true},
		{1, 4, false}, {2, 4, false}, {3, 4, false},
		{0, 6, false}, {1, 6, false}, {4, 6, false},
	}
	for _, o := range overlaps {
		assert.Equal(t, o.want, taOverlap(infos[o.a], infos[o.b]), "views %d and %d overlap", o.a, o.b)
		assert.Equal(t, o.want, taOverlap(infos[o.b], infos[o.a]), "views %d and %d overlap", o.b, o.a)
	}

	// Reads go through the view's offset.
	got := make([]byte, 8)
	n, err := views[3].ReadTypedArrayBytes(got)
	require.NoError(t, err)
	assert.Equal(t, 8, n)
	assert.Equal(t, []byte{20, 21, 22, 23, 24, 25, 26, 27}, got)
}

func TestTypedArrayInfoRejects(t *testing.T) {
	rt := taRuntime(t)

	taEval(t, rt, `
		globalThis.hits = 0;
		globalThis.counting = (target) => new Proxy(target, {
			get(t, k, r) { hits++; return Reflect.get(t, k, r); },
			getPrototypeOf(t) { hits++; return Reflect.getPrototypeOf(t); },
			has(t, k) { hits++; return Reflect.has(t, k); },
			ownKeys(t) { hits++; return Reflect.ownKeys(t); },
			getOwnPropertyDescriptor(t, k) { hits++; return Reflect.getOwnPropertyDescriptor(t, k); },
		});
		globalThis.trap = (name) => ({ get() { hits++; throw new Error(name); } });
		undefined`)

	tests := []struct{ name, code string }{
		{"Array", `[1, 2, 3]`},
		{"EmptyArray", `[]`},
		{"DataView", `new DataView(new ArrayBuffer(16))`},
		{"ArrayBuffer", `new ArrayBuffer(16)`},
		{"SharedArrayBuffer", `typeof SharedArrayBuffer === "function" ? new SharedArrayBuffer(16) : {}`},
		{"Proxy", `counting(new Float64Array(2))`},
		{"RevokedProxy", `{ const p = Proxy.revocable(new Float64Array(2), {}); p.revoke(); p.proxy }`},
		{"Spoofed", `({
			constructor: { name: "Float64Array" },
			buffer: new ArrayBuffer(16), byteOffset: 0, byteLength: 16, length: 2,
			BYTES_PER_ELEMENT: 8, [Symbol.toStringTag]: "Float64Array",
		})`},
		{"SpoofedGetters", `Object.defineProperties({}, {
			constructor: trap("constructor"), buffer: trap("buffer"),
			byteOffset: trap("byteOffset"), length: trap("length"),
		})`},
		{"InheritsFloat64ArrayPrototype", `Object.create(Float64Array.prototype)`},
		{"Constructor", `Float64Array`},
		{"Object", `({})`},
		{"Function", `(function () {})`},
		{"Int", `42`},
		{"Float", `1.5`},
		{"NaN", `NaN`},
		{"String", `"Float64Array"`},
		{"Null", `null`},
		{"Undefined", `undefined`},
		{"Bool", `true`},
		{"BigInt", `10n`},
		{"Symbol", `Symbol("x")`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := taEval(t, rt, tt.code)

			info, ok := v.TypedArrayInfo()
			assert.False(t, ok)
			assert.Zero(t, info)

			n, err := v.ReadTypedArrayBytes(make([]byte, 16))
			require.ErrorIs(t, err, errNotTypedArray)
			assert.Zero(t, n)
			require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 16)), errNotTypedArray)

			taNoException(t, rt)
			assert.Zero(t, taEvalAs[int](t, rt, "hits"), "no JavaScript runs")
		})
	}

	t.Run("GoValues", func(t *testing.T) {
		for _, v := range []*Value{rt.NewFloat64(1), rt.NewString("x"), rt.NewObject(), rt.NewArray(), rt.NewNull()} {
			_, ok := v.TypedArrayInfo()
			assert.False(t, ok, v.Type())
			v.Free()
		}

		buf := rt.NewArrayBuffer([]byte{1, 2, 3})
		defer buf.Free()

		_, ok := buf.TypedArrayInfo()
		assert.False(t, ok)
	})

	// Runs last: the counting traps above do count when JavaScript runs.
	t.Run("TrapsAreLive", func(t *testing.T) {
		assert.Positive(t, taEvalAs[int](t, rt, "counting(new Float64Array(2))[0]; hits"))
	})
}

func TestTypedArrayInfoRunsNoJavaScript(t *testing.T) {
	rt := taRuntime(t)

	keys := `["buffer", "byteOffset", "byteLength", "length", "constructor", "BYTES_PER_ELEMENT", Symbol.toStringTag]`
	v := taEval(t, rt, `
		globalThis.hits = 0;
		const trap = (name) => ({ get() { hits++; throw new Error("getter " + String(name)); }, configurable: true });
		const keys = `+keys+`;
		const proto = {};
		for (const k of keys) Object.defineProperty(proto, k, trap(k));
		globalThis.a = new Float64Array([1.5, 2.5]);
		Object.setPrototypeOf(a, proto);
		for (const k of keys) Object.defineProperty(a, k, trap(k));
		// Replacing the global constructor does not matter either.
		Object.defineProperty(globalThis, "Float64Array", trap("Float64Array"));
		a`)

	info := taInfo(t, v)
	assert.Equal(t, TypedArrayFloat64, info.Kind)
	assert.Equal(t, uint32(16), info.ByteLen)
	assert.False(t, info.Immutable)

	got := make([]byte, 16)
	n, err := v.ReadTypedArrayBytes(got)
	require.NoError(t, err)
	assert.Equal(t, 16, n)
	assert.Equal(t, taFloat64Bytes(math.Float64bits(1.5), math.Float64bits(2.5)), got)

	require.NoError(t, v.WriteTypedArrayBytes(taFloat64Bytes(math.Float64bits(3), math.Float64bits(4))))

	assert.Zero(t, taEvalAs[int](t, rt, "hits"), "no getter ran")
	taNoException(t, rt)
	// Element access does not go through the prototype either.
	assert.Equal(t, []float64{3, 4}, taEvalAs[[]float64](t, rt, "[a[0], a[1]]"))
	assert.Zero(t, taEvalAs[int](t, rt, "hits"))

	// The guard sees through the getters, the caller's Get does not.
	_, err = v.Get("length")
	require.Error(t, err)
	assert.Equal(t, 1, taEvalAs[int](t, rt, "hits"))
}

func TestTypedArrayInfoDetached(t *testing.T) {
	rt := taRuntime(t)

	v := taEval(t, rt, `
		const ab = new ArrayBuffer(16);
		globalThis.det = new Float64Array(ab);
		globalThis.moved = ab.transfer();
		det`)
	require.True(t, taEvalAs[bool](t, rt, "det.buffer.detached && det.length === 0 && moved.byteLength === 16"))

	info, ok := v.TypedArrayInfo()
	assert.False(t, ok)
	assert.Zero(t, info)
	taNoException(t, rt)

	_, err := v.ReadTypedArrayBytes(make([]byte, 16))
	require.ErrorIs(t, err, errNotTypedArray)
	require.ErrorIs(t, v.WriteTypedArrayBytes(nil), errNotTypedArray)
	require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 16)), errNotTypedArray)
	taNoException(t, rt)

	// The bytes moved to the new buffer, which views see.
	moved := taEval(t, rt, `new Float64Array(moved)`)
	assert.Equal(t, uint32(16), taInfo(t, moved).ByteLen)
}

func TestTypedArrayInfoResizable(t *testing.T) {
	rt := taRuntime(t)

	views := taItems(t, rt, `
		globalThis.rab = new ArrayBuffer(16, { maxByteLength: 64 });
		globalThis.views = [
			new Float64Array(rab),       // 0: length-tracking
			new Float64Array(rab, 8),    // 1: length-tracking, at offset 8
			new Float64Array(rab, 8, 1), // 2: fixed length
		];
		views`)
	tracking := []bool{true, true, false}

	// state returns [byteOffset, byteLength, inBounds] of each view, as
	// JavaScript sees them. A view is out of bounds when it does not fit in
	// the buffer; a length-tracking view only when its offset does not.
	state := func() [][]int {
		return taEvalAs[[][]int](t, rt, `views.map((v, i) => {
			const off = [0, 8, 8][i], fixed = i === 2;
			const inBounds = fixed ? off + 8 <= rab.byteLength : off <= rab.byteLength;
			return [off, v.byteLength, inBounds ? 1 : 0];
		})`)
	}

	// Before any resize, every view is exact.
	for i, s := range state() {
		info := taInfo(t, views[i])
		assert.Equal(t, uint32(s[1]), info.ByteLen, "view %d before resize", i)
		assert.Equal(t, uint32(16-s[0]), info.ByteLen, "view %d before resize", i)
	}

	// Length-tracking views whose ByteLen differs from their byteLength.
	var stale []string

	for _, size := range []int{48, 12, 4, 16} {
		_ = taEval(t, rt, fmt.Sprintf("rab.resize(%d)", size))

		for i, s := range state() {
			v := views[i]
			off, byteLen, inBounds := s[0], uint32(s[1]), s[2] == 1
			info, ok := v.TypedArrayInfo()
			taNoException(t, rt)

			if !inBounds {
				assert.False(t, ok, "size %d, view %d: out of bounds", size, i)

				_, err := v.ReadTypedArrayBytes(make([]byte, 8))
				require.ErrorIs(t, err, errNotTypedArray)
				require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 8)), errNotTypedArray)

				continue
			}

			if !tracking[i] {
				require.True(t, ok, "size %d, view %d", size, i)
				assert.Equal(t, byteLen, info.ByteLen, "size %d, view %d", size, i)

				continue
			}

			// Whatever ByteLen is reported is memory-safe: whole elements,
			// no more than the view's byteLength, within the buffer.
			if ok {
				assert.LessOrEqual(t, info.ByteLen, byteLen, "size %d, view %d", size, i)
				assert.Zero(t, info.ByteLen%8, "size %d, view %d: whole elements", size, i)
				assert.LessOrEqual(t, off+int(info.ByteLen), size, "size %d, view %d: within the buffer", size, i)
			}

			if !ok || info.ByteLen != byteLen {
				stale = append(stale, fmt.Sprintf("size %d view %d: ok=%v ByteLen=%d, byteLength=%d",
					size, i, ok, info.ByteLen, byteLen))
			}
		}
	}

	t.Run("LengthTrackingByteLenAfterResize", func(t *testing.T) {
		// Before quickjs-ng 947ffe4, JS_GetTypedArrayBuffer reported
		// ta->length, which a resize never updates for length-tracking
		// views: growing a buffer handed compiled code a truncated array.
		if len(stale) > 0 {
			t.Errorf("stale ByteLen of length-tracking views after resize:\n%v", stale)
		}
	})
}

func TestTypedArrayImmutable(t *testing.T) {
	rt := taRuntime(t)

	if !taEvalAs[bool](t, rt, `typeof ArrayBuffer.prototype.transferToImmutable === "function"`) {
		t.Skip("this QuickJS-NG build has no ArrayBuffer.prototype.transferToImmutable")
	}

	v := taEval(t, rt, `globalThis.imm = new Float64Array(new Float64Array([1, 2]).buffer.transferToImmutable()); imm`)
	require.True(t, taEvalAs[bool](t, rt, "imm.buffer.immutable"))

	info := taInfo(t, v)
	assert.True(t, info.Immutable)
	assert.Equal(t, TypedArrayFloat64, info.Kind)
	assert.Equal(t, uint32(16), info.ByteLen)

	got := make([]byte, 16)
	n, err := v.ReadTypedArrayBytes(got)
	require.NoError(t, err)
	assert.Equal(t, 16, n)
	assert.Equal(t, taFloat64Bytes(math.Float64bits(1), math.Float64bits(2)), got)

	require.ErrorIs(t, v.WriteTypedArrayBytes(taFloat64Bytes(0, 0)), errImmutableTypedArray)
	require.ErrorIs(t, v.WriteTypedArrayBytes(nil), errImmutableTypedArray)
	assert.Equal(t, []float64{1, 2}, taEvalAs[[]float64](t, rt, "[imm[0], imm[1]]"), "nothing written")

	// Mutable views report false.
	mut := taEval(t, rt, `new Float64Array(2)`)
	assert.False(t, taInfo(t, mut).Immutable)
}

func TestTypedArrayEmpty(t *testing.T) {
	rt := taRuntime(t)

	tests := []struct {
		name, code string
		kind       TypedArrayKind
	}{
		{"Zero", `new Float64Array(0)`, TypedArrayFloat64},
		{"AtEnd", `new Uint8Array(new ArrayBuffer(8), 8)`, TypedArrayUint8},
		{"ZeroLength", `new Int32Array(new ArrayBuffer(8), 4, 0)`, TypedArrayInt32},
		{"EmptySubarray", `new Float64Array(16).subarray(3, 3)`, TypedArrayFloat64},
		{"EmptyBuffer", `new Uint16Array(new ArrayBuffer(0))`, TypedArrayUint16},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := taEval(t, rt, tt.code)

			info := taInfo(t, v)
			assert.Equal(t, TypedArrayInfo{Kind: tt.kind}, info, "empty views have Addr 0")

			dst := []byte{7, 7, 7}
			n, err := v.ReadTypedArrayBytes(dst)
			require.NoError(t, err)
			assert.Zero(t, n)
			assert.Equal(t, []byte{7, 7, 7}, dst)

			n, err = v.ReadTypedArrayBytes(nil)
			require.NoError(t, err)
			assert.Zero(t, n)

			require.NoError(t, v.WriteTypedArrayBytes(nil))
			require.NoError(t, v.WriteTypedArrayBytes([]byte{}))
			require.ErrorIs(t, v.WriteTypedArrayBytes([]byte{1}), errTypedArrayLength)
		})
	}
}

func TestTypedArrayReadWrite(t *testing.T) {
	rt := taRuntime(t)

	t.Run("Float64BitPatterns", func(t *testing.T) {
		v := taEval(t, rt, `globalThis.f64 = new Float64Array(9); f64`)

		bits := []uint64{
			0x8000000000000000, // -0
			0x7ff8000000000001, // quiet NaN with a payload
			0x7ff0000000000001, // signaling NaN
			0x7ff0000000000000, // +Inf
			0xfff0000000000000, // -Inf
			0x0000000000000001, // smallest subnormal
			0x7fefffffffffffff, // largest finite
			math.Float64bits(1.5),
			0xfff8000000000000, // negative quiet NaN
		}
		src := taFloat64Bytes(bits...)
		require.NoError(t, v.WriteTypedArrayBytes(src))

		got := make([]byte, len(src))
		n, err := v.ReadTypedArrayBytes(got)
		require.NoError(t, err)
		assert.Equal(t, len(src), n)
		assert.Equal(t, src, got, "bit patterns round-trip exactly")

		checks := taEvalAs[[]bool](t, rt, `{
			const a = f64, u = new Uint32Array(a.buffer, a.byteOffset, 2 * a.length);
			[
				Object.is(a[0], -0),
				Number.isNaN(a[1]) && u[2] === 1 && u[3] === 0x7ff80000,
				Number.isNaN(a[2]) && u[4] === 1 && u[5] === 0x7ff00000,
				a[3] === Infinity,
				a[4] === -Infinity,
				a[5] === Number.MIN_VALUE,
				a[6] === Number.MAX_VALUE,
				a[7] === 1.5,
				Number.isNaN(a[8]),
			]
		}`)
		for i, ok := range checks {
			assert.True(t, ok, "JavaScript observes element %d (bits %#x)", i, bits[i])
		}
	})

	t.Run("LittleEndian", func(t *testing.T) {
		v := taEval(t, rt, `globalThis.i16 = new Int16Array([-2, 513]); i16`)

		got := make([]byte, 4)
		_, err := v.ReadTypedArrayBytes(got)
		require.NoError(t, err)
		assert.Equal(t, []byte{0xfe, 0xff, 0x01, 0x02}, got)

		require.NoError(t, v.WriteTypedArrayBytes([]byte{0x00, 0x80, 0x34, 0x12}))
		assert.Equal(t, []int{-32768, 0x1234}, taEvalAs[[]int](t, rt, "Array.from(i16)"))
	})

	t.Run("OffsetViewWritesOnlyItsBytes", func(t *testing.T) {
		v := taEval(t, rt, `
			globalThis.whole = new Uint8Array(32).fill(0xaa);
			new Float64Array(whole.buffer, 8, 2)`)

		require.NoError(t, v.WriteTypedArrayBytes(taFloat64Bytes(math.Float64bits(-1), math.Float64bits(0.25))))

		assert.True(t, taEvalAs[bool](t, rt, `
			whole.slice(0, 8).every(b => b === 0xaa) && whole.slice(24).every(b => b === 0xaa)`),
			"bytes around the view are untouched")
		assert.Equal(t, []float64{-1, 0.25}, taEvalAs[[]float64](t, rt, "Array.from(new Float64Array(whole.buffer, 8, 2))"))
	})

	t.Run("PartialRead", func(t *testing.T) {
		v := taEval(t, rt, `new Uint8Array([1, 2, 3, 4, 5])`)

		short := make([]byte, 3)
		n, err := v.ReadTypedArrayBytes(short)
		require.NoError(t, err)
		assert.Equal(t, 3, n)
		assert.Equal(t, []byte{1, 2, 3}, short)

		long := []byte{9, 9, 9, 9, 9, 9, 9, 9}
		n, err = v.ReadTypedArrayBytes(long)
		require.NoError(t, err)
		assert.Equal(t, 5, n)
		assert.Equal(t, []byte{1, 2, 3, 4, 5, 9, 9, 9}, long, "bytes past the view are untouched")
	})

	t.Run("WrongLengthWritesNothing", func(t *testing.T) {
		v := taEval(t, rt, `globalThis.wl = new Float64Array([1, 2]); wl`)
		before := make([]byte, 16)
		_, err := v.ReadTypedArrayBytes(before)
		require.NoError(t, err)

		for _, size := range []int{0, 1, 8, 15, 17, 24} {
			err := v.WriteTypedArrayBytes(make([]byte, size))
			require.ErrorIs(t, err, errTypedArrayLength, "%d bytes", size)
			assert.ErrorContains(t, err, fmt.Sprintf("Float64Array views 16 bytes, got %d", size))
		}

		after := make([]byte, 16)
		_, err = v.ReadTypedArrayBytes(after)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		assert.Equal(t, []float64{1, 2}, taEvalAs[[]float64](t, rt, "Array.from(wl)"))
	})
}

// TestTypedArrayInFunction uses the methods on the borrowed argument of a
// Function, during the JavaScript call that passed it.
func TestTypedArrayInFunction(t *testing.T) {
	rt := taRuntime(t)

	require.NoError(t, rt.SetFunc("double", func(call *FunctionCall) (*Value, error) {
		arg := call.Arg(0)

		info, ok := arg.TypedArrayInfo()
		if !ok || info.Kind != TypedArrayFloat64 {
			return call.Runtime().NewFloat64(-1), nil
		}

		buf := make([]byte, info.ByteLen)
		if _, err := arg.ReadTypedArrayBytes(buf); err != nil {
			return nil, err
		}

		for i := 0; i < len(buf); i += 8 {
			x := math.Float64frombits(binary.LittleEndian.Uint64(buf[i:]))
			binary.LittleEndian.PutUint64(buf[i:], math.Float64bits(2*x))
		}

		if err := arg.WriteTypedArrayBytes(buf); err != nil {
			return nil, err
		}

		return call.Runtime().NewFloat64(float64(len(buf) / 8)), nil
	}))

	got := taEvalAs[[]float64](t, rt, `
		const a = new Float64Array([1, 2.5, -3]);
		const n = double(a);
		[n, ...a, double([1, 2]), double(new Float32Array(2)), double(new Proxy(a, {}))]`)
	assert.Equal(t, []float64{3, 2, 5, -6, -1, -1, -1}, got)
}

func TestTypedArrayUseAfterFreeAndClose(t *testing.T) {
	t.Run("Free", func(t *testing.T) {
		rt := taRuntime(t)

		v, err := rt.Eval(context.Background(), `new Float64Array(2)`, WithFilename("typedarray_test.js"))
		require.NoError(t, err)
		v.Free()

		assert.PanicsWithError(t, ErrFreed.Error(), func() { v.TypedArrayInfo() })

		_, err = v.ReadTypedArrayBytes(make([]byte, 16))
		require.ErrorIs(t, err, ErrFreed)
		require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 16)), ErrFreed)
	})

	t.Run("Close", func(t *testing.T) {
		rt, err := New()
		require.NoError(t, err)

		v, err := rt.Eval(context.Background(), `new Float64Array(2)`, WithFilename("typedarray_test.js"))
		require.NoError(t, err)
		require.NoError(t, rt.Close())

		assert.PanicsWithError(t, ErrRuntimeClosed.Error(), func() { v.TypedArrayInfo() })

		_, err = v.ReadTypedArrayBytes(make([]byte, 16))
		require.ErrorIs(t, err, ErrRuntimeClosed)
		require.ErrorIs(t, v.WriteTypedArrayBytes(make([]byte, 16)), ErrRuntimeClosed)

		assert.NotPanics(t, v.Free)
	})
}

// Bytes copies what JavaScript sees through a view of a resizable buffer,
// including length-tracking views after the buffer grew or shrank.
func TestTypedArrayBytesResizable(t *testing.T) {
	rt := taRuntime(t)

	views := taItems(t, rt, `
		globalThis.rab = new ArrayBuffer(16, { maxByteLength: 64 });
		new Uint8Array(rab).forEach((_, i, a) => { a[i] = i + 1; });
		globalThis.views = [
			new Uint8Array(rab),         // 0: length-tracking
			new Uint8Array(rab, 8),      // 1: length-tracking, at offset 8
			new Uint8Array(rab, 8, 4),   // 2: fixed length
			new Float64Array(rab),       // 3: length-tracking
			new DataView(rab, 4),        // 4: length-tracking DataView
		];
		views`)

	for _, size := range []int{16, 48, 13, 6, 16} {
		_ = taEval(t, rt, fmt.Sprintf(`rab.resize(%d); new Uint8Array(rab).forEach((_, i, a) => { a[i] = i + 1; })`, size))

		// The bytes JavaScript sees, or [-1] when the view is out of bounds:
		// when it does not fit in the buffer, or, length-tracking, when its
		// offset does not.
		want := taEvalAs[[][]int](t, rt, `views.map((v, i) => {
			const off = [0, 8, 8, 0, 4][i], fixedLen = [0, 0, 4, 0, 0][i];
			if (off + fixedLen > rab.byteLength) return [-1];
			return Array.from(new Uint8Array(rab, off, v.byteLength));
		})`)

		for i, v := range views {
			got, err := v.Bytes()
			taNoException(t, rt)

			if len(want[i]) == 1 && want[i][0] == -1 {
				assert.Empty(t, got, "size %d, view %d: out of bounds", size, i)

				continue
			}

			wantBytes := make([]byte, len(want[i]))
			for k, b := range want[i] {
				wantBytes[k] = byte(b)
			}

			if !assert.NoError(t, err, "size %d, view %d", size, i) {
				continue
			}

			if len(wantBytes) == 0 {
				assert.Empty(t, got, "size %d, view %d", size, i)
			} else {
				assert.Equal(t, wantBytes, got, "size %d, view %d", size, i)
			}
		}
	}
}

// streamedText implements only the json/v2 streaming unmarshaler.
type streamedText struct {
	S string
}

func (t *streamedText) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	return jsonv2.UnmarshalDecode(dec, &t.S)
}

func TestJsonUnmarshalerFromField(t *testing.T) {
	_, ctx := setupTestContext(t)

	type target struct {
		Text streamedText `json:"text"`
	}

	assert.True(t, implementsJSONUnmarshaler(reflect.TypeFor[streamedText]()))

	t.Run("plain", func(t *testing.T) {
		v := must(ctx.Eval(context.Background(), `({ text: "hello" })`, WithFilename("test.js")))
		defer v.Free()

		got, err := toGo[target](v)
		require.NoError(t, err)
		assert.Equal(t, "hello", got.Text.S)
	})

	// JS strings may hold lone surrogates; JSON.stringify escapes them and
	// they must decode as U+FFFD instead of failing.
	t.Run("lone surrogate", func(t *testing.T) {
		v := must(ctx.Eval(context.Background(), `({ text: "a\ud800b" })`, WithFilename("test.js")))
		defer v.Free()

		got, err := toGo[target](v)
		require.NoError(t, err)
		assert.Equal(t, "a�b", got.Text.S)
	})
}

func TestJSONStringifyPrimitives(t *testing.T) {
	_, ctx := setupTestContext(t)

	for src, want := range map[string]string{
		`"hi"`:          `"hi"`,
		`"hello"`:       `"hello"`,
		`[1,2]`:         `[1,2]`,
		`({a:"hello"})`: `{"a":"hello"}`,
		`42`:            `42`,
		`undefined`:     `undefined`,
	} {
		v := must(ctx.Eval(context.Background(), src, WithFilename("test.js")))
		got, err := v.jsonStringify()
		v.Free()
		require.NoError(t, err, src)
		assert.Equal(t, want, got, src)
	}

	v := must(ctx.Eval(context.Background(), `const o = {}; o.self = o; o`, WithFilename("test.js")))
	defer v.Free()

	_, err := v.jsonStringify()
	assert.Error(t, err)
}
