package qngg

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func evalInt(t *testing.T, rt *Runtime, code string) int32 {
	t.Helper()
	val, err := rt.Eval(context.Background(), code, WithFilename("test.js"))
	require.NoError(t, err)
	defer val.Free()
	return val.Int32()
}

func TestAOTTableGrowsOnDemand(t *testing.T) {
	t.Parallel()

	rt, err := New(WithMaxAOTTableSlots(0))
	require.NoError(t, err)
	defer rt.Close()

	table := aotTable{rt: rt}
	assert.Equal(t, 32768, table.Available())
	wasmTable, err := rt.ensureAOTTable()
	require.NoError(t, err)
	base := wasmTable.Size(rt.store)

	fn := rt.instance.GetFunc(rt.store, "QJS_GetABIOffsets")
	require.NotNil(t, fn)
	slots, gen, err := table.InstallFuncs([]*wasmtime.Func{fn})
	require.NoError(t, err)
	assert.Equal(t, base+1, wasmTable.Size(rt.store))
	table.FreeSlots(slots, gen)

	slots, gen, err = table.InstallFuncs([]*wasmtime.Func{fn})
	require.NoError(t, err)
	assert.Equal(t, base+1, wasmTable.Size(rt.store))
	table.FreeSlots(slots, gen)
}

func TestRuntime(t *testing.T) {
	t.Run("Creation", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		assert.Contains(t, rt.String(), "qngg.Runtime")
		assert.Equal(t, int32(42), evalInt(t, rt, "40 + 2"))
	})

	t.Run("CloseIsIdempotentAndNilSafe", func(t *testing.T) {
		rt := must(New())
		assert.NoError(t, rt.Close())
		assert.NoError(t, rt.Close())

		var nilRuntime *Runtime
		assert.NoError(t, nilRuntime.Close())
	})

	t.Run("UseAfterClose", func(t *testing.T) {
		rt := must(New())
		val := must(rt.Eval(context.Background(), "({a: 1})", WithFilename("test.js")))
		require.NoError(t, rt.Close())

		_, err := rt.Eval(context.Background(), "1", WithFilename("test.js"))
		assert.ErrorIs(t, err, ErrRuntimeClosed)
		_, err = val.Get("a")
		assert.ErrorIs(t, err, ErrRuntimeClosed)
		assert.NotPanics(t, val.Free, "values freed after Close go with the runtime")
	})

	t.Run("TruncatedWasmBytes", func(t *testing.T) {
		_, err := New(withQuickJSWasm([]byte{0x00, 0x61, 0x73}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to compile qjs module")
	})

	t.Run("InvalidWasmDoesNotPoisonCache", func(t *testing.T) {
		_, err := New(withQuickJSWasm([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}))
		assert.Error(t, err)

		rt, _ := setupRuntime(t)
		assert.Equal(t, int32(42), evalInt(t, rt, "42"))
	})

	t.Run("LookupNonExistentExport", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		assert.Panics(t, func() { rt.lookup("NonExistentFunction") })
	})

	t.Run("MallocAndFree", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ptr := rt.malloc(1024)
		assert.NotZero(t, ptr)
		rt.free(ptr)
	})

	t.Run("CacheDir", func(t *testing.T) {
		cacheDir := t.TempDir()
		rt := must(New(WithCacheDir(cacheDir), WithDisableBuildCache()))
		assert.Equal(t, int32(42), evalInt(t, rt, "21 + 21"))
		require.NoError(t, rt.Close())

		entries, err := os.ReadDir(cacheDir)
		require.NoError(t, err)
		assert.NotEmpty(t, entries)
	})

	t.Run("InvalidCacheDir", func(t *testing.T) {
		// A directory can't be created under a regular file on any platform.
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		_, err := New(WithCacheDir(filepath.Join(file, "cache")), WithDisableBuildCache())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create compilation cache")
	})

	t.Run("IndependentRuntimesInParallel", func(t *testing.T) {
		var wg sync.WaitGroup
		for i := range 10 {
			wg.Go(func() {
				rt := must(New())
				defer rt.Close()

				type data struct {
					ThreadID int
					Name     string
				}
				noErr(rt.Set("data", data{ThreadID: i, Name: fmt.Sprintf("thread%d", i)}))
				assert.Equal(t, int32(i), evalInt(t, rt, "data.ThreadID"))
			})
		}
		wg.Wait()
	})
}

func TestPool(t *testing.T) {
	bg := context.Background()

	t.Run("InvalidSize", func(t *testing.T) {
		_, err := NewPool(0)
		assert.Error(t, err)
	})

	t.Run("SetupAndReuse", func(t *testing.T) {
		setups := 0
		pool := must(NewPool(1, WithSetup(func(rt *Runtime) error {
			setups++
			return rt.Set("initialized", true)
		})))
		defer pool.Close()

		for range 3 {
			require.NoError(t, pool.Do(bg, func(_ context.Context, rt *Runtime) error {
				assert.Equal(t, int32(1), evalInt(t, rt, "initialized ? 1 : 0"))
				return nil
			}))
		}
		assert.Equal(t, 1, setups, "the idle runtime is reused")
	})

	t.Run("StatePersistsAcrossReuse", func(t *testing.T) {
		pool := must(NewPool(1))
		defer pool.Close()

		noErr(pool.Do(bg, func(_ context.Context, rt *Runtime) error { return rt.Set("testValue", 42) }))
		noErr(pool.Do(bg, func(_ context.Context, rt *Runtime) error {
			assert.Equal(t, int32(42), evalInt(t, rt, "testValue"))
			return nil
		}))
	})

	t.Run("ReturnsFnError", func(t *testing.T) {
		pool := must(NewPool(1))
		defer pool.Close()

		want := errors.New("boom")
		assert.ErrorIs(t, pool.Do(bg, func(context.Context, *Runtime) error { return want }), want)
	})

	t.Run("PassesContext", func(t *testing.T) {
		pool := must(NewPool(1))
		defer pool.Close()

		type key struct{}
		ctx := context.WithValue(bg, key{}, "v")
		noErr(pool.Do(ctx, func(got context.Context, _ *Runtime) error {
			assert.Equal(t, "v", got.Value(key{}))

			return nil
		}))
	})

	t.Run("SetupError", func(t *testing.T) {
		want := errors.New("setup failed")
		pool := must(NewPool(1, WithSetup(func(*Runtime) error { return want })))
		defer pool.Close()

		err := pool.Do(bg, func(context.Context, *Runtime) error {
			t.Fatal("fn must not run")
			return nil
		})
		assert.ErrorIs(t, err, want)
	})

	t.Run("InvalidWasm", func(t *testing.T) {
		pool := must(NewPool(1, WithRuntimeOptions(withQuickJSWasm([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}))))
		assert.Error(t, pool.Do(bg, func(context.Context, *Runtime) error { return nil }))
	})

	t.Run("DiscardsInterruptedRuntimes", func(t *testing.T) {
		pool := must(NewPool(1))
		defer pool.Close()

		var first *Runtime
		err := pool.Do(bg, func(_ context.Context, rt *Runtime) error {
			first = rt
			ctx, cancel := context.WithTimeout(bg, timeoutForTest)
			defer cancel()
			_, err := rt.Eval(ctx, "for (;;) {}", WithFilename("loop.js"))
			return err
		})
		require.ErrorIs(t, err, ErrInterrupted)

		noErr(pool.Do(bg, func(_ context.Context, rt *Runtime) error {
			assert.NotSame(t, first, rt)
			assert.Equal(t, int32(2), evalInt(t, rt, "1 + 1"))
			return nil
		}))
	})

	t.Run("DiscardsRuntimeOnPanic", func(t *testing.T) {
		pool := must(NewPool(1))
		defer pool.Close()

		var first *Runtime
		assert.Panics(t, func() {
			_ = pool.Do(bg, func(_ context.Context, rt *Runtime) error {
				first = rt
				panic("boom")
			})
		})
		noErr(pool.Do(bg, func(_ context.Context, rt *Runtime) error {
			assert.NotSame(t, first, rt)
			return nil
		}))
	})

	t.Run("Closed", func(t *testing.T) {
		pool := must(NewPool(1))
		require.NoError(t, pool.Close())
		assert.Error(t, pool.Do(bg, func(context.Context, *Runtime) error { return nil }))
	})

	t.Run("Concurrent", func(t *testing.T) {
		pool := must(NewPool(3, WithSetup(func(rt *Runtime) error {
			result, err := rt.Eval(bg, `export default { hello: (i, getEntity) => getEntity().id }`, WithFilename("<main>"), WithModule())
			if err != nil {
				return err
			}
			defer result.Free()
			return rt.Global().Set("exports", result)
		})))
		defer pool.Close()

		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				err := pool.Do(bg, func(_ context.Context, rt *Runtime) error {
					exports := must(rt.Get("exports"))
					defer exports.Free()

					getEntity := func() map[string]any { return map[string]any{"id": i} }
					result, err := exports.Invoke(bg, "hello", i, getEntity)
					if err != nil {
						return err
					}
					defer result.Free()
					assert.Equal(t, int32(i), result.Int32())
					return nil
				})
				assert.NoError(t, err)
			})
		}
		wg.Wait()
	})
}

func TestRuntimeCollectedWithoutClose(t *testing.T) {
	collected := make(chan struct{})
	func() {
		rt, err := New()
		if err != nil {
			t.Fatal(err)
		}
		runtime.AddCleanup(rt, func(ch chan struct{}) { close(ch) }, collected)
	}()

	for range 50 {
		runtime.GC()
		select {
		case <-collected:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("runtime dropped without Close was never collected")
}

func TestConvertedJSFunctionReleasedWhenCollected(t *testing.T) {
	rt := must(New())
	defer rt.Close()

	calls := 0
	must(0, rt.Set("take", func(cb func() int) { calls += cb() }))

	val, err := rt.Eval(context.Background(), `
		globalThis.refs = [];
		for (let i = 0; i < 10; i++) {
			const cb = () => 1;
			refs.push(new WeakRef(cb));
			take(cb);
		}
	`, WithFilename("setup.js"),
	)
	require.NoError(t, err)
	val.Free()
	require.Equal(t, 10, calls)

	require.Eventually(t, func() bool {
		runtime.GC()

		val := must(rt.Eval(context.Background(), `refs.filter(r => r.deref() !== undefined).length`, WithFilename("check.js")))
		defer val.Free()

		return val.Int32() == 0
	}, time.Second, 10*time.Millisecond, "JavaScript functions converted to Go functions were never released")
}

func BenchmarkRuntimeNew(b *testing.B) {
	for b.Loop() {
		rt, err := New()
		if err != nil {
			b.Fatal(err)
		}
		rt.Close()
	}
}

// noInterrupt compiles QuickJS without the epoch checks that make calls
// interruptible.
var noInterrupt = WithInterruption(InterruptDisabled)

func BenchmarkEvalFactorial(b *testing.B) { benchEvalFactorial(b) }

func BenchmarkEvalFactorialNoInterrupt(b *testing.B) { benchEvalFactorial(b, noInterrupt) }

func BenchmarkEvalFactorialStrict(b *testing.B) {
	benchEvalFactorial(b, WithInterruption(InterruptStrict))
}

func benchEvalFactorial(b *testing.B, opts ...Option) {
	rt, _ := New(opts...)
	defer rt.Close()
	for b.Loop() {
		v, err := rt.Eval(context.Background(), `(() => {
			function f(n) { return n <= 1 ? 1 : n * f(n - 1) }
			let s = 0; for (let i = 0; i < 100000; i++) s += f(10); return s })()`, WithFilename("f.js"),
		)
		if err != nil {
			b.Fatal(err)
		}
		v.Free()
	}
}

func BenchmarkGoFunctionCall(b *testing.B) {
	rt, _ := New()
	defer rt.Close()
	noErr(rt.SetFunc("add", func(call *FunctionCall) (*Value, error) {
		return rt.NewInt32(call.Arg(0).Int32() + call.Arg(1).Int32()), nil
	}))
	for b.Loop() {
		v, err := rt.Eval(context.Background(), `(() => { let s = 0; for (let i = 0; i < 10000; i++) s = add(s, 1); return s })()`, WithFilename("g.js"))
		if err != nil {
			b.Fatal(err)
		}
		v.Free()
	}
}

func BenchmarkValueProperties(b *testing.B) { benchValueProperties(b) }

func BenchmarkValuePropertiesNoInterrupt(b *testing.B) { benchValueProperties(b, noInterrupt) }

func benchValueProperties(b *testing.B, opts ...Option) {
	rt, _ := New(opts...)
	defer rt.Close()
	for b.Loop() {
		o := rt.NewObject()
		for range 100 {
			s := rt.NewString("hello world")
			noErr(o.Set("k", s))
			s.Free()

			v := must(o.Get("k"))
			_ = v.String()
			v.Free()
		}
		o.Free()
	}
}

// BenchmarkBoundaryCall measures one call from Go into qjs.wasm: converting
// a string to a number is a single call that does little work.
func BenchmarkBoundaryCall(b *testing.B) {
	rt, _ := New()
	defer rt.Close()
	s := rt.NewString("42")
	defer s.Free()
	for b.Loop() {
		if s.Int32() != 42 {
			b.Fatal("Int32 != 42")
		}
	}
}

type benchRecord struct {
	ID    int      `json:"id"`
	Name  string   `json:"name"`
	Score float64  `json:"score"`
	Tags  []string `json:"tags"`
	Child *benchRecord
}

var benchRecordValue = benchRecord{
	ID: 1, Name: "alice", Score: 9.5, Tags: []string{"a", "b", "c"},
	Child: &benchRecord{ID: 2, Name: "bob", Tags: []string{"d"}},
}

func BenchmarkToValueStruct(b *testing.B) {
	rt, _ := New()
	defer rt.Close()
	for b.Loop() {
		v, err := rt.ToValue(benchRecordValue)
		if err != nil {
			b.Fatal(err)
		}
		v.Free()
	}
}

func BenchmarkAsStruct(b *testing.B) {
	rt, _ := New()
	defer rt.Close()
	obj := must(rt.Eval(context.Background(),
		`({id: 1, name: "alice", score: 9.5, tags: ["a", "b", "c"], Child: {id: 2, name: "bob", tags: ["d"]}})`, WithFilename("o.js"),
	))
	defer obj.Free()
	for b.Loop() {
		if _, err := obj.As[benchRecord](); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAsAny(b *testing.B) {
	rt, _ := New()
	defer rt.Close()
	obj := must(rt.Eval(context.Background(),
		`({n: 1, s: "x", d: new Date(0), m: new Map([["k", 1]]), a: [1, 2, 3], u: new Uint8Array(4), o: {x: null}})`, WithFilename("o.js"),
	))
	defer obj.Free()
	for b.Loop() {
		if _, err := obj.As[map[string]any](); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCallFromGo(b *testing.B) {
	rt, _ := New()
	defer rt.Close()
	fn := must(rt.Eval(context.Background(), `(a, b) => a + b`, WithFilename("f.js")))
	defer fn.Free()
	ctx := context.Background()
	for b.Loop() {
		for range 100 {
			v, err := fn.Call(ctx, nil, 1, 2)
			if err != nil {
				b.Fatal(err)
			}
			v.Free()
		}
	}
}

func BenchmarkNewFunction(b *testing.B) {
	rt, _ := New()
	defer rt.Close()
	fn := func(*FunctionCall) (*Value, error) { return nil, nil }
	for b.Loop() {
		for range 100 {
			rt.NewFunction(fn).Free()
		}
	}
}

func BenchmarkReflectFuncCall(b *testing.B) {
	rt, _ := New()
	defer rt.Close()
	noErr(rt.Set("add", func(a, b int) int { return a + b }))
	for b.Loop() {
		v, err := rt.Eval(context.Background(), `(() => { let s = 0; for (let i = 0; i < 1000; i++) s = add(s, 1); return s })()`, WithFilename("g.js"))
		if err != nil {
			b.Fatal(err)
		}
		v.Free()
	}
}

// Basic Properties Tests
func TestContextBasicProperties(t *testing.T) {
	_, ctx := setupRuntime(t)

	t.Run("global_object_access", func(t *testing.T) {
		global := ctx.Global()
		assert.True(t, global.IsObject())

		// Check for standard JavaScript global objects
		console := must(global.Get("console"))
		assert.True(t, console.IsObject())
		console.Free()

		object := must(global.Get("Object"))
		assert.True(t, object.IsFunction())
		object.Free()
	})
}

// Value Creation Tests
func TestContextValueCreation(t *testing.T) {
	_, ctx := setupRuntime(t)

	t.Run("proxy_values", func(t *testing.T) {
		type state struct{ hits int }
		shared := &state{}

		noErr(ctx.Set("bump", func(s *state) int { s.hits++; return s.hits }))
		proxy := ctx.NewProxyValue(shared)
		defer proxy.Free()
		noErr(ctx.Global().Set("shared", proxy))

		result := must(ctx.Eval(context.Background(), `bump(shared); bump(shared)`, WithFilename("test.js")))
		defer result.Free()
		assert.Equal(t, int32(2), result.Int32())
		assert.Equal(t, 2, shared.hits, "the Go value itself is passed, not a copy")

		back := must(proxy.As[*state]())
		assert.Same(t, shared, back)
	})

	t.Run("primitive_values", func(t *testing.T) {
		testCases := []struct {
			name     string
			creator  func() *Value
			verifier func(*testing.T, *Value)
		}{
			{
				name:    "null",
				creator: func() *Value { return ctx.NewNull() },
				verifier: func(t *testing.T, val *Value) {
					assert.True(t, val.IsNull())
				},
			},
			{
				name:    "undefined",
				creator: func() *Value { return ctx.NewUndefined() },
				verifier: func(t *testing.T, val *Value) {
					assert.True(t, val.IsUndefined())
				},
			},
			{
				name:    "boolean_true",
				creator: func() *Value { return ctx.NewBool(true) },
				verifier: func(t *testing.T, val *Value) {
					assert.True(t, val.Bool())
				},
			},
			{
				name:    "boolean_false",
				creator: func() *Value { return ctx.NewBool(false) },
				verifier: func(t *testing.T, val *Value) {
					assert.False(t, val.Bool())
				},
			},
			{
				name:    "string",
				creator: func() *Value { return ctx.NewString("Hello, World!") },
				verifier: func(t *testing.T, val *Value) {
					assert.Equal(t, "Hello, World!", val.String())
				},
			},
			{
				name:    "int32",
				creator: func() *Value { return ctx.NewInt32(42) },
				verifier: func(t *testing.T, val *Value) {
					assert.Equal(t, int32(42), val.Int32())
				},
			},
			{
				name:    "int64",
				creator: func() *Value { return ctx.NewInt64(9876543210) },
				verifier: func(t *testing.T, val *Value) {
					assert.Equal(t, int64(9876543210), val.Int64())
				},
			},
			{
				name:    "uint32",
				creator: func() *Value { return ctx.NewUint32(42) },
				verifier: func(t *testing.T, val *Value) {
					assert.Equal(t, uint32(42), val.Uint32())
				},
			},
			{
				name:    "float64",
				creator: func() *Value { return ctx.NewFloat64(3.14159) },
				verifier: func(t *testing.T, val *Value) {
					assert.InEpsilon(t, 3.14159, val.Float64(), 0.00001)
				},
			},
			{
				name:    "bigint64",
				creator: func() *Value { return ctx.NewBigInt64(9876543210) },
				verifier: func(t *testing.T, val *Value) {
					assert.True(t, val.IsBigInt())
				},
			},
			{
				name:    "biguint64",
				creator: func() *Value { return ctx.NewBigUint64(9876543210) },
				verifier: func(t *testing.T, val *Value) {
					assert.True(t, val.IsBigInt())
				},
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				val := tc.creator()
				defer val.Free()
				tc.verifier(t, val)
			})
		}
	})

	t.Run("date_values", func(t *testing.T) {
		tm := time.Date(2023, 10, 1, 12, 0, 0, 0, time.UTC)
		val := ctx.NewDate(tm)
		defer val.Free()
		assert.True(t, val.IsDate())
		// Compare milliseconds due to JavaScript Date precision
		assert.Equal(t, tm.UnixNano()/1e6, must(val.Time()).UnixNano()/1e6)
	})
}

// Objects and Collections Tests
func TestContextObjectsAndCollections(t *testing.T) {
	_, ctx := setupRuntime(t)

	t.Run("object_creation_and_properties", func(t *testing.T) {
		obj := ctx.NewObject()
		defer obj.Free()
		assert.True(t, obj.IsObject())

		noErr(obj.Set("name", ctx.NewString("John")))
		noErr(obj.Set("age", ctx.NewInt32(30)))

		assert.Equal(t, "John", must(obj.Get("name")).String())
		assert.Equal(t, int32(30), must(obj.Get("age")).Int32())
	})

	t.Run("json_parsing", func(t *testing.T) {
		jsonObj := must(ctx.ParseJSON(`{"name":"John","age":30,"isActive":true,"tags":["developer","golang"]}`))
		defer jsonObj.Free()

		assert.True(t, jsonObj.IsObject())
		assert.Equal(t, "John", must(jsonObj.Get("name")).String())
		assert.Equal(t, int32(30), must(jsonObj.Get("age")).Int32())
		assert.True(t, must(jsonObj.Get("isActive")).Bool())

		tags := must(jsonObj.Get("tags"))
		defer tags.Free()
		assert.True(t, tags.IsArray())

		assert.Equal(t, int64(2), tags.Len())

		tag0 := must(tags.Index(0))
		defer tag0.Free()
		assert.Equal(t, "developer", tag0.String())
	})
}

// Error Handling Tests
func TestContextErrorHandling(t *testing.T) {
	_, ctx := setupRuntime(t)

	t.Run("errors_returned_from_functions_are_thrown", func(t *testing.T) {
		testCases := []struct {
			name     string
			err      error
			wantType string
			wantMsg  string
		}{
			{"go_error", errors.New("custom error"), "Error", "Error: custom error"},
			{"syntax_error", &Error{Name: "SyntaxError", Message: "syntax error"}, "SyntaxError", "SyntaxError: syntax error"},
			{"type_error", &Error{Name: "TypeError", Message: "type error"}, "TypeError", "TypeError: type error"},
			{"reference_error", &Error{Name: "ReferenceError", Message: "reference error"}, "ReferenceError", "ReferenceError: reference error"},
			{"range_error", &Error{Name: "RangeError", Message: "range error"}, "RangeError", "RangeError: range error"},
			{"custom_name", &Error{Name: "MyError", Message: "mine"}, "Error", "MyError: mine"},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				noErr(ctx.SetFunc("fail", func(*FunctionCall) (*Value, error) { return nil, tc.err }))

				_, err := ctx.Eval(context.Background(), "fail()", WithFilename("throw.js"))
				var jsErr *Error
				require.ErrorAs(t, err, &jsErr)
				assert.Contains(t, err.Error(), tc.wantMsg)

				caught := must(ctx.Eval(context.Background(),
					"try { fail() } catch (e) { e instanceof "+tc.wantType+" }", WithFilename("catch.js"),
				))
				defer caught.Free()
				assert.True(t, caught.Bool(), "thrown error should be a %s", tc.wantType)
			})
		}

		// QuickJS-NG does not let JavaScript catch an InternalError, which
		// signals a broken engine state.
		t.Run("internal_error", func(t *testing.T) {
			noErr(ctx.SetFunc("fail", func(*FunctionCall) (*Value, error) {
				return nil, &Error{Name: "InternalError", Message: "internal error"}
			}))

			_, err := ctx.Eval(context.Background(), "try { fail() } catch (e) { 'caught' }", WithFilename("catch.js"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "InternalError: internal error")
		})
	})
}

// Script Execution Tests
func TestContextScriptExecution(t *testing.T) {
	_, ctx := setupRuntime(t)

	t.Run("eval_basic", func(t *testing.T) {
		result := must(ctx.Eval(context.Background(), `1 + 2`, WithFilename("test_eval.js")))
		defer result.Free()
		assert.Equal(t, int32(3), result.Int32())
	})

	t.Run("eval_with_module_type", func(t *testing.T) {
		result := must(ctx.Eval(context.Background(), `export default 42;`, WithFilename("test_module.js"), WithModule()))
		defer result.Free()
		assert.Equal(t, int32(42), result.Int32())
	})

	t.Run("compile_and_execute", func(t *testing.T) {
		bytecode := must(ctx.Compile(`2 * 3`, WithFilename("test_compile.js")))
		assert.NotEmpty(t, bytecode)

		result := must(ctx.Run(context.Background(), bytecode))
		defer result.Free()
		assert.Equal(t, int32(6), result.Int32())
	})

	t.Run("load_and_import", func(t *testing.T) {
		moduleCode := `export const value = 42;`
		noErr(ctx.LoadModule(context.Background(), "test_load.js", moduleCode))

		result := must(ctx.Eval(context.Background(), `
			import { value } from 'test_load.js';
			export default value`, WithFilename("test_import.js"), WithModule()))
		defer result.Free()
		assert.Equal(t, int32(42), result.Int32())
	})
}

// Function Binding Tests
func TestContextFunctionBinding(t *testing.T) {
	t.Run("Synchronous_Functions", func(t *testing.T) {
		testSynchronousFunctions(t)
	})

	t.Run("Asynchronous_Functions", func(t *testing.T) {
		testAsynchronousFunctions(t)
	})
}

// Helper structure for function test cases
type functionTestCase struct {
	name              string
	fn                Function
	code              string
	expectErrorString string
	expectError       func(*testing.T, error)
	expectValue       func(*testing.T, *Value)
}

// Synchronous Functions Tests
func testSynchronousFunctions(t *testing.T) {
	t.Run("basic_function_registration", func(t *testing.T) {
		_, ctx := setupRuntime(t)

		ctx.SetFunc("testFunc", func(this *FunctionCall) (*Value, error) {
			args := this.Args()
			if len(args) > 0 {
				return this.Runtime().NewString("Hello " + args[0].String()), nil
			}
			return this.Runtime().NewString("Hello World"), nil
		})

		result := must(ctx.Eval(context.Background(), `testFunc("John")`, WithFilename("test.js")))
		defer result.Free()
		assert.Equal(t, "Hello John", result.String())

		result2 := must(ctx.Eval(context.Background(), "testFunc()", WithFilename("test2.js")))
		defer result2.Free()
		assert.Equal(t, "Hello World", result2.String())
	})

	t.Run("error_handling", func(t *testing.T) {
		tests := createErrorHandlingTests()
		runFunctionTests(t, tests, false)
	})

	t.Run("return_values", func(t *testing.T) {
		tests := createReturnValueTests()
		runFunctionTests(t, tests, false)
	})

	t.Run("argument_handling", func(t *testing.T) {
		tests := createArgumentHandlingTests()
		runFunctionTests(t, tests, false)
	})
}

// Asynchronous Functions Tests
func testAsynchronousFunctions(t *testing.T) {
	t.Run("basic_async_function", func(t *testing.T) {
		_, ctx := setupRuntime(t)

		noErr(ctx.SetAsyncFunc("asyncTestFunc", func(this *FunctionCall) (*Value, error) {
			return this.Runtime().NewString("async result"), nil
		}))

		result := must(ctx.Eval(context.Background(), `async function run() { return await asyncTestFunc(); }; run()`, WithFilename("test_async.js")))
		defer result.Free()
		assert.Equal(t, "async result", result.String())
	})

	t.Run("async_error_handling", func(t *testing.T) {
		tests := createAsyncErrorHandlingTests()
		runFunctionTests(t, tests, true)
	})

	t.Run("async_return_values", func(t *testing.T) {
		tests := createAsyncReturnValueTests()
		runFunctionTests(t, tests, true)
	})

	t.Run("async_argument_handling", func(t *testing.T) {
		tests := createAsyncArgumentHandlingTests()
		runFunctionTests(t, tests, true)
	})
}

func createErrorHandlingTests() []functionTestCase {
	return []functionTestCase{
		{
			name:              "return_error",
			expectErrorString: "error string",
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewUndefined(), errors.New("error string")
			},
		},
		{
			name:              "return_typed_error",
			expectErrorString: "TypeError: bad type",
			fn: func(this *FunctionCall) (*Value, error) {
				return nil, &Error{Name: "TypeError", Message: "bad type"}
			},
		},
		{
			name:              "panic",
			expectErrorString: "panic in Go function: boom",
			fn: func(this *FunctionCall) (*Value, error) {
				panic("boom")
			},
		},
	}
}

func createReturnValueTests() []functionTestCase {
	return []functionTestCase{
		{
			name: "return_string",
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewString("Hello world"), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.Equal(t, "Hello world", val.String())
			},
		},
		{
			name: "return_number",
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewInt32(12345), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.Equal(t, int32(12345), val.Int32())
			},
		},
		{
			name: "return_bool",
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewBool(true), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.True(t, val.Bool())
			},
		},
		{
			name: "return_undefined",
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewUndefined(), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.True(t, val.IsUndefined())
			},
		},
	}
}

func createArgumentHandlingTests() []functionTestCase {
	return []functionTestCase{
		{
			name: "string_argument",
			code: `goFunc('World')`,
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewString(
					"Hello " + this.Args()[0].String(),
				), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.Equal(t, "Hello World", val.String())
			},
		},
		{
			name: "numeric_arguments",
			code: `goFunc(10, 20)`,
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewInt32(
					this.Args()[0].Int32() + this.Args()[1].Int32(),
				), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.Equal(t, int32(30), val.Int32())
			},
		},
		{
			name: "object_argument",
			code: `goFunc({"name": "John Doe", "age": 30})`,
			fn: func(this *FunctionCall) (*Value, error) {
				obj := this.Args()[0].Clone()
				defer obj.Free()
				return this.Runtime().NewString(
					"Hello " + must(obj.Get("name")).String(),
				), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.Equal(t, "Hello John Doe", val.String())
			},
		},
	}
}

func createAsyncErrorHandlingTests() []functionTestCase {
	return []functionTestCase{
		{
			name:              "reject_string",
			expectErrorString: "throw string",
			fn: func(this *FunctionCall) (*Value, error) {
				return nil, errors.New("throw string")
			},
		},
		{
			name:              "reject_number",
			expectErrorString: "12345",
			fn: func(this *FunctionCall) (*Value, error) {
				panic(12345)
			},
		},
		{
			name:              "throw_in_async",
			expectErrorString: "syntax error",
			fn: func(this *FunctionCall) (*Value, error) {
				return nil, &Error{Name: "SyntaxError", Message: "syntax error"}
			},
		},
	}
}

func createAsyncReturnValueTests() []functionTestCase {
	return []functionTestCase{
		{
			name: "resolve_string",
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewString("Hello world"), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.Equal(t, "Hello world", val.String())
			},
		},
		{
			name: "resolve_number",
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewInt32(12345), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.Equal(t, int32(12345), val.Int32())
			},
		},
	}
}

func createAsyncArgumentHandlingTests() []functionTestCase {
	return []functionTestCase{
		{
			name: "async_string_argument",
			code: `await goAsyncFunc('World')`,
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewString(
					"Hello " + this.Args()[0].String(),
				), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.Equal(t, "Hello World", val.String())
			},
		},
		{
			name: "async_numeric_arguments",
			code: `await goAsyncFunc(10, 20)`,
			fn: func(this *FunctionCall) (*Value, error) {
				return this.Runtime().NewInt32(
					this.Args()[0].Int32() + this.Args()[1].Int32(),
				), nil
			},
			expectValue: func(t *testing.T, val *Value) {
				assert.Equal(t, int32(30), val.Int32())
			},
		},
	}
}

// runFunctionTests executes a set of function test cases
func runFunctionTests(t *testing.T, tests []functionTestCase, isAsync bool) {
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rt := must(New())
			defer rt.Close()

			code := test.code
			if test.code == "" {
				if isAsync {
					code = `await goAsyncFunc()`
				} else {
					code = `goFunc()`
				}
			}

			funcName := "goFunc"
			if isAsync {
				funcName = "goAsyncFunc"
				noErr(rt.SetAsyncFunc(funcName, test.fn))
			} else {
				noErr(rt.SetFunc(funcName, test.fn))
			}

			var val *Value
			var err error
			if isAsync {
				val, err = rt.Eval(context.Background(), code, WithFilename(test.name+".js"), WithTopLevelAwait())
			} else {
				val, err = rt.Eval(context.Background(), code, WithFilename(test.name+".js"))
			}
			defer val.Free()

			if test.expectErrorString != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), test.expectErrorString)
			}

			if test.expectError != nil {
				test.expectError(t, err)
				assert.True(t, val.IsUndefined())
			}

			if test.expectValue != nil {
				assert.NoError(t, err)
				test.expectValue(t, val)
			}
		})
	}
}

func TestEvalOptions(t *testing.T) {
	t.Run("DefaultOptions", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		// Use Eval to test the default options (should be global with strict mode)
		val, err := runtime.Eval(context.Background(), "'use strict'; 'test'", WithFilename("test.js"))
		assert.NoError(t, err)
		assert.Equal(t, "test", val.String())
		val.Free()
	})

	t.Run("CWDOption", func(t *testing.T) {
		readFile := `(() => {
			const f = std.open("/hello.txt", "r");
			if (!f) return "no access";
			const s = f.readAsString(); f.close(); return s;
		})()`
		writeFile := `(() => {
			const f = std.open("/new.txt", "w");
			if (!f) return "no access";
			f.puts("written"); f.close(); return "ok";
		})()`

		eval := func(t *testing.T, code string, opts ...Option) string {
			t.Helper()
			rt := must(New(opts...))
			defer rt.Close()
			val, err := rt.Eval(context.Background(), code, WithFilename("test.js"))
			require.NoError(t, err)
			defer val.Free()
			return val.String()
		}

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello"), 0o644))

		t.Run("no_filesystem_by_default", func(t *testing.T) {
			assert.Equal(t, "no access", eval(t, readFile))
		})

		t.Run("read_only_by_default", func(t *testing.T) {
			assert.Equal(t, "hello", eval(t, readFile, WithDir(dir)))
			assert.Equal(t, "no access", eval(t, writeFile, WithDir(dir)))
			assert.NoFileExists(t, filepath.Join(dir, "new.txt"))
		})

		t.Run("writable", func(t *testing.T) {
			assert.Equal(t, "ok", eval(t, writeFile, WithWritableDir(dir)))
			assert.FileExists(t, filepath.Join(dir, "new.txt"))
		})

		t.Run("missing_directory", func(t *testing.T) {
			_, err := New(WithDir(filepath.Join(dir, "missing")))
			assert.Error(t, err)
		})
	})

	t.Run("StdoutOption", func(t *testing.T) {
		var out bytes.Buffer
		rt := must(New(WithStdout(&out)))
		defer rt.Close()
		val := must(rt.Eval(context.Background(), `console.log("hi")`, WithFilename("test.js")))
		val.Free()
		assert.Equal(t, "hi\n", out.String())

		// Without a writer, output is discarded rather than inherited.
		quiet := must(New())
		defer quiet.Close()
		val = must(quiet.Eval(context.Background(), `console.log("hi"); 1`, WithFilename("test.js")))
		val.Free()
	})

	t.Run("CodeOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "42", WithFilename("test.js"))
		assert.NoError(t, err)
		assert.Equal(t, int32(42), val.Int32())
		val.Free()
	})

	t.Run("TypeModuleOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "export default 'module'", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.Equal(t, "module", val.String())
		val.Free()
	})

	t.Run("BytecodeCompileAndEval", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		bytecode, err := runtime.Compile("123 + 456", WithFilename("test.js"))
		assert.NoError(t, err)
		assert.NotEmpty(t, bytecode)

		val, err := runtime.Run(context.Background(), bytecode)
		assert.NoError(t, err)
		assert.Equal(t, int32(579), val.Int32())
		val.Free()
	})

	t.Run("ModuleBytecodeCompileAndEval", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		bytecode, err := runtime.Compile("export default 'module bytecode'", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.NotEmpty(t, bytecode)

		val, err := runtime.Run(context.Background(), bytecode, WithModule())
		assert.NoError(t, err)
		assert.Equal(t, "module bytecode", val.String())
		val.Free()
	})

	t.Run("FlagAsyncOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		// Test async flag with top-level await
		val, err := runtime.Eval(context.Background(), "await Promise.resolve(100)", WithFilename("test.js"), WithTopLevelAwait())
		assert.NoError(t, err)
		assert.Equal(t, int32(100), val.Int32())
		val.Free()
	})

	t.Run("FlagStrictOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		// In strict mode, using undeclared variables throws an error
		_, err := runtime.Eval(context.Background(), "undeclaredVar = 10", WithFilename("test.js"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "ReferenceError")
	})

	t.Run("FlagBacktraceBarrierOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		_, err := runtime.Eval(context.Background(), `
            function outer() {
                throw new Error("test error");
            }
        `, WithFilename("outer.js"),
		)
		assert.NoError(t, err)

		_, err = runtime.Eval(context.Background(), `outer()`, WithFilename("without-barrier.js"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "outer.js")

		_, err = runtime.Eval(context.Background(), `outer()`, WithFilename("with-barrier.js"))
		assert.Error(t, err)
	})

	t.Run("MultipleOptions", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "export default await Promise.resolve('async module')", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.Equal(t, "async module", val.String())
		val.Free()
	})

	t.Run("ExplicitTypeGlobal", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "var x = 100; x;", WithFilename("test.js"))
		assert.NoError(t, err)
		assert.Equal(t, int32(100), val.Int32())
		val.Free()
	})

	t.Run("BytecodeWithModuleAndAsync", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		bytecode, err := runtime.Compile("export default await Promise.resolve(42)", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.NotEmpty(t, bytecode)

		val, err := runtime.Run(context.Background(), bytecode, WithModule())
		assert.NoError(t, err)
		assert.Equal(t, int32(42), val.Int32())
		val.Free()
	})

	t.Run("ModuleWithStrictMode", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "export default 'strict module'", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.Equal(t, "strict module", val.String())
		val.Free()

		_, err = runtime.Eval(context.Background(), "export default (function() { with({}) { return 'test'; } })()", WithFilename("test.js"), WithModule())
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "SyntaxError")
	})
}

func TestAdaptFSDelegation(t *testing.T) {
	root := newTestRoot(t)
	fsys := AdaptFS(root)
	require.Equal(t, root.Name(), fsys.Name())
	require.NoError(t, fsys.MkdirAll("nested/dir", 0o755))
	f, err := fsys.Create("nested/dir/file")
	require.NoError(t, err)
	// The adapter returns the original concrete file, preserving every file
	// operation and avoiding another wrapper with a reduced method set.
	require.IsType(t, (*os.File)(nil), f)
	_, err = f.WriteString("original")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	b, err := root.ReadFile("nested/dir/file")
	require.NoError(t, err)
	require.Equal(t, "original", string(b))

	f, err = fsys.OpenFile("nested/dir/file", os.O_RDWR, 0o600)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte("O"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	f, err = fsys.Open("nested/dir/file")
	require.NoError(t, err)
	b, err = io.ReadAll(f)
	require.NoError(t, err)
	require.Equal(t, "Original", string(b))
	require.NoError(t, f.Close())

	modified := time.Unix(1700000000, 0)
	require.NoError(t, fsys.Chtimes("nested/dir/file", modified, modified))
	info, err := root.Stat("nested/dir/file")
	require.NoError(t, err)
	require.Equal(t, modified, info.ModTime())
	require.NoError(t, fsys.Chmod("nested/dir/file", 0o644))
	require.NoError(t, fsys.Rename("nested/dir/file", "nested/dir/renamed"))
	_, err = root.Stat("nested/dir/file")
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.NoError(t, fsys.Remove("nested/dir/renamed"))
	require.NoError(t, fsys.Mkdir("empty", 0o755))
	require.NoError(t, fsys.RemoveAll("nested"))
	_, err = root.Stat("nested")
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestAdaptFSOpenErrorsAndNil(t *testing.T) {
	root := newTestRoot(t)
	fsys := AdaptFS(root)
	for _, open := range []func() (File, error){
		func() (File, error) { return fsys.Create("missing/file") },
		func() (File, error) { return fsys.Open("missing") },
		func() (File, error) { return fsys.OpenFile("missing", os.O_RDONLY, 0) },
	} {
		file, err := open()
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.Nil(t, file, "an open error must not return an interface holding a nil *os.File")
	}
	var backend FSBackend[*os.File]
	require.Nil(t, AdaptFS(backend))
}

type lstatTestBackend struct {
	FSBackend[*os.File]
	info   os.FileInfo
	err    error
	called string
}

func (s *lstatTestBackend) LstatIfPossible(name string) (os.FileInfo, bool, error) {
	s.called = name
	return s.info, true, s.err
}

type standardLstatTestBackend struct {
	FSBackend[*os.File]
	called string
	err    error
}

func (s *standardLstatTestBackend) Lstat(name string) (os.FileInfo, error) {
	s.called = name
	if s.err != nil {
		return nil, s.err
	}
	return s.Stat(name)
}

func TestAdaptFSLstatDelegation(t *testing.T) {
	root := newTestRoot(t)
	info, err := root.Stat(".")
	require.NoError(t, err)
	backend := &lstatTestBackend{FSBackend: root, info: info}
	fsys := AdaptFS(backend)
	lstater, ok := fsys.(Lstater)
	require.True(t, ok)
	got, supported, err := lstater.LstatIfPossible("sentinel")
	require.NoError(t, err)
	require.True(t, supported)
	require.Same(t, info, got)
	require.Equal(t, "sentinel", backend.called)
	backend.err = fs.ErrPermission
	_, _, err = lstater.LstatIfPossible("denied")
	require.True(t, errors.Is(err, backend.err))

	standard := &standardLstatTestBackend{FSBackend: root}
	lstater = AdaptFS(standard).(Lstater)
	got, supported, err = lstater.LstatIfPossible(".")
	require.NoError(t, err)
	require.True(t, supported)
	require.Equal(t, info.Mode(), got.Mode())
	require.Equal(t, ".", standard.called)
	standard.err = fs.ErrPermission
	_, _, err = lstater.LstatIfPossible("denied")
	require.ErrorIs(t, err, fs.ErrPermission)

	// Embedding only FSBackend hides os.Root's optional Lstat method.
	statOnly := struct{ FSBackend[*os.File] }{root}
	lstater = AdaptFS(statOnly).(Lstater)
	got, supported, err = lstater.LstatIfPossible(".")
	require.NoError(t, err)
	require.False(t, supported)
	require.Equal(t, info.Mode(), got.Mode())
	_, supported, err = lstater.LstatIfPossible("missing")
	require.False(t, supported)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestLeakCheck(t *testing.T) {
	newChecked := func(t *testing.T) *Runtime {
		t.Helper()

		rt := must(New(WithLeakCheck()))
		t.Cleanup(func() { _ = rt.Close() })

		return rt
	}

	t.Run("ReportsUnfreedValues", func(t *testing.T) {
		rt := newChecked(t)

		obj := rt.NewObject()
		_ = obj
		str := must(rt.Eval(context.Background(), `"leaked"`, WithFilename("leak.js")))
		_ = str

		unfreed := rt.UnfreedValues()
		require.Len(t, unfreed, 2)

		types := []string{unfreed[0].Type, unfreed[1].Type}
		assert.ElementsMatch(t, []string{"Object", "String"}, types)

		for _, v := range unfreed {
			assert.Contains(t, v.Origin, "runtime_test.go")
			assert.Contains(t, v.Origin, "TestLeakCheck")
			assert.Contains(t, v.Stack, "runtime_test.go")
		}

		err := rt.Close()
		require.ErrorIs(t, err, ErrLeakedValues)

		var leakErr *LeakError
		require.ErrorAs(t, err, &leakErr)
		assert.Len(t, leakErr.Values, 2)
		assert.Contains(t, err.Error(), "2 values were not freed")
		assert.Contains(t, err.Error(), "1 × Object created at")

		// The runtime is closed all the same.
		_, err = rt.Eval(context.Background(), `1`, WithFilename("after.js"))
		assert.ErrorIs(t, err, ErrRuntimeClosed)
	})

	t.Run("GroupsValuesBySite", func(t *testing.T) {
		rt := newChecked(t)

		for range 3 {
			rt.NewString("leak")
		}

		assert.Contains(t, rt.Close().Error(), "3 × String created at")
	})

	t.Run("FreedAndHandedOverValuesAreNotReported", func(t *testing.T) {
		rt := newChecked(t)
		ctx := context.Background()

		obj := rt.NewObject()
		noErr(obj.Set("x", 1))
		obj.Free()

		v := must(rt.Eval(ctx, `({a: [1, 2, 3]})`, WithFilename("ok.js")))
		a := must(v.Get("a"))
		assert.Equal(t, int64(3), a.Len())
		a.Free()
		v.Free()

		// Values returned from Go functions are handed over to JavaScript.
		noErr(rt.SetFunc("make", func(call *FunctionCall) (*Value, error) {
			return call.Runtime().ToValue(map[string]any{"n": 1})
		}))
		noErr(rt.Set("square", func(n int) int { return n * n }))
		noErr(rt.Set("later", Async(func(n int) int { return n + 1 })))

		r := must(rt.Eval(ctx, `make().n + square(3) + await later(1)`, WithFilename("calls.js"), WithTopLevelAwait()))
		assert.Equal(t, int32(12), r.Int32())
		r.Free()

		// Go functions converted from JavaScript keep their own reference.
		fn := must(rt.Eval(ctx, `(x) => x * 2`, WithFilename("fn.js")))
		double := must(fn.As[func(int) (int, error)]())
		fn.Free()
		assert.Equal(t, 8, must(double(4)))

		assert.Empty(t, rt.UnfreedValues())
		assert.NoError(t, rt.Close())
	})

	t.Run("OffByDefault", func(t *testing.T) {
		t.Setenv(LeakCheckEnv, "")

		rt := must(New())
		rt.NewObject()
		assert.Nil(t, rt.UnfreedValues())
		assert.NoError(t, rt.Close())
	})

	t.Run("Environment", func(t *testing.T) {
		t.Setenv(LeakCheckEnv, "1")

		rt := must(New())
		rt.NewObject()
		assert.Len(t, rt.UnfreedValues(), 1)
		assert.True(t, errors.Is(rt.Close(), ErrLeakedValues))

		t.Setenv(LeakCheckEnv, "0")

		rt = must(New())
		rt.NewObject()
		assert.NoError(t, rt.Close())
	})

	t.Run("InterruptedRuntime", func(t *testing.T) {
		rt := newChecked(t)

		rt.NewObject()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()

		_, err := rt.Eval(ctx, `for (;;) {}`, WithFilename("loop.js"))
		require.ErrorIs(t, err, ErrInterrupted)

		// Types cannot be read anymore, but the leak is still reported.
		unfreed := rt.UnfreedValues()
		require.Len(t, unfreed, 1)
		assert.Empty(t, unfreed[0].Type)
		assert.Contains(t, rt.Close().Error(), "1 × value created at")
	})
}

const deepRecursion = "function f(n){ return n === 0 ? 0 : 1 + f(n - 1); } f(100000)"

// requireJSError checks that err is a JavaScript exception, such as the
// RangeError of a stack overflow, and that the runtime still works.
func requireJSError(t *testing.T, rt *Runtime, err error, name string) {
	t.Helper()

	var jsErr *Error
	require.ErrorAs(t, err, &jsErr)
	if name != "" {
		assert.Equal(t, name, jsErr.Name, jsErr.Message)
	}

	assert.Equal(t, int32(2), evalInt(t, rt, "1 + 1"), "runtime is usable after the overflow")
}

func TestStackOverflow(t *testing.T) {
	configs := map[string][]Option{
		"Default":       nil,
		"Strict":        {WithInterruption(InterruptStrict)},
		"Small":         {WithMaxStackSize(32 << 10)},
		"HugeIsClamped": {WithMaxStackSize(64 << 20)},
		"Negative":      {WithMaxStackSize(-1)},
	}

	for name, opts := range configs {
		t.Run(name, func(t *testing.T) {
			rt := must(New(opts...))
			defer rt.Close()

			_, err := rt.Eval(context.Background(), deepRecursion, WithFilename("test.js"))
			requireJSError(t, rt, err, "RangeError")
		})
	}

	t.Run("DefaultDepth", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()

		// A plain JavaScript call uses about 340 bytes of the C stack.
		depth := int32(defaultMaxStackSize / 400)
		assert.Equal(t, depth, evalInt(t, rt, fmt.Sprintf(
			"function f(n){ return n === 0 ? 0 : 1 + f(n - 1); } f(%d)", depth)))
	})

	t.Run("RepeatedOverflowsCaughtInJS", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()

		assert.Equal(t, int32(500), evalInt(t, rt, `
			function f(n){ return n === 0 ? 0 : 1 + f(n - 1); }
			let caught = 0;
			for (let i = 0; i < 500; i++) {
				try { f(1e6); } catch (e) { if (e instanceof RangeError) caught++; }
			}
			caught`))
	})

	t.Run("ThroughGoFunctions", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()

		require.NoError(t, rt.SetFunc("viaGo", func(c *FunctionCall) (*Value, error) {
			return rt.Global().Invoke(c.Context(), "f", c.Arg(0))
		}))

		_, err := rt.Eval(context.Background(),
			"function f(n){ return n === 0 ? 0 : 1 + viaGo(n - 1); } f(100000)", WithFilename("test.js"),
		)
		requireJSError(t, rt, err, "")
	})

	nested := map[string]string{
		"FunctionExpressions": strings.Repeat("(function(){ return ", 2000) + "1" + strings.Repeat("; })()", 2000),
		"Arrays":              strings.Repeat("[", 100000) + strings.Repeat("]", 100000),
		"JSONParse":           "JSON.parse('['.repeat(100000) + ']'.repeat(100000))",
		"JSONStringify":       "let o = 1; for (let i = 0; i < 100000; i++) o = [o]; JSON.stringify(o)",
	}

	for name, code := range nested {
		for _, strict := range []bool{false, true} {
			t.Run("Nested"+name, func(t *testing.T) {
				mode := InterruptDefault
				if strict {
					mode = InterruptStrict
				}

				rt := must(New(WithInterruption(mode)))
				defer rt.Close()

				// The parser reports some overflows as a SyntaxError.
				_, err := rt.Eval(context.Background(), code, WithFilename("test.js"))
				requireJSError(t, rt, err, "")
			})
		}
	}
}

// A stack limit above the default lets deeply nested JSON exhaust the native
// stack before QuickJS's check: the trap must fail the call, not the process.
func TestNativeStackTrap(t *testing.T) {
	const deepJSON = "JSON.parse('['.repeat(1e6) + ']'.repeat(1e6))"

	t.Run("Runtime", func(t *testing.T) {
		rt := must(New(WithMaxStackSize(64 << 20)))

		_, err := rt.Eval(context.Background(), deepJSON, WithFilename("test.js"))
		require.ErrorIs(t, err, ErrWasmTrap)

		_, err = rt.Eval(context.Background(), "1", WithFilename("test.js"))
		require.ErrorIs(t, err, ErrWasmTrap, "a trapped runtime stays unusable")
		require.ErrorIs(t, rt.Restore(&Snapshot{}), ErrWasmTrap)
		require.NoError(t, rt.Close())
	})

	t.Run("Pool", func(t *testing.T) {
		pool := must(NewPool(1, WithRuntimeOptions(WithMaxStackSize(64<<20))))
		defer pool.Close()

		err := pool.Do(context.Background(), func(ctx context.Context, rt *Runtime) error {
			_, err := rt.Eval(ctx, deepJSON, WithFilename("test.js"))

			return err
		})
		require.ErrorIs(t, err, ErrWasmTrap)

		n, err := pool.DoAs(context.Background(), func(ctx context.Context, rt *Runtime) (int32, error) {
			return rt.EvalAs[int32](ctx, "1 + 1", WithFilename("test.js"))
		})
		require.NoError(t, err, "the pool replaces the trapped runtime")
		assert.Equal(t, int32(2), n)
	})

	t.Run("NestedCall", func(t *testing.T) {
		rt := must(New(WithMaxStackSize(64 << 20)))
		defer rt.Close()

		var inner error
		require.NoError(t, rt.SetFunc("parseInGo", func(c *FunctionCall) (*Value, error) {
			v, err := rt.Eval(c.Context(), deepJSON, WithFilename("inner.js"))
			inner = err

			return v, nil // even if Go ignores the error, the outer call fails
		}))

		_, err := rt.Eval(context.Background(), "parseInGo(); 1", WithFilename("test.js"))
		require.ErrorIs(t, inner, ErrWasmTrap)
		require.ErrorIs(t, err, ErrWasmTrap)
		assert.False(t, errors.Is(err, ErrInterrupted))
	})
}

const timeoutForTest = 100 * time.Millisecond

func TestInterrupt(t *testing.T) {
	bg := context.Background()

	t.Run("DeadlineStopsInfiniteLoop", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()

		start := time.Now()
		_, err := rt.Eval(ctx, `for (;;) {}`, WithFilename("loop.js"))
		require.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 5*time.Second)

		// The interrupted runtime refuses further work, but can be closed.
		_, err = rt.Eval(bg, `1 + 1`, WithFilename("next.js"))
		require.ErrorIs(t, err, ErrInterrupted)
		assert.NoError(t, rt.Close())
	})

	t.Run("CancelStopsInfiniteLoop", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithCancelCause(bg)
		cause := errors.New("stop")
		time.AfterFunc(timeoutForTest, func() { cancel(cause) })

		_, err := rt.Eval(ctx, `for (;;) {}`, WithFilename("loop.js"))
		require.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, err, cause)
	})

	t.Run("DoneContextIsCheckedFirst", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithCancel(bg)
		cancel()

		_, err := rt.Eval(ctx, `1`, WithFilename("test.js"))
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrInterrupted, "nothing ran, so the runtime is still usable")
		assert.Equal(t, int32(1), evalInt(t, rt, "1"))
	})

	t.Run("EachCallHasItsOwnContext", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		for range 3 {
			ctx, cancel := context.WithTimeout(bg, 200*time.Millisecond)
			v, err := rt.Eval(ctx, `{ const end = Date.now() + 60; while (Date.now() < end) {} } 42`, WithFilename("busy.js"))
			cancel()
			require.NoError(t, err)
			assert.Equal(t, int32(42), v.Int32())
			v.Free()
		}
	})

	t.Run("TimeInGoFunctionsCounts", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.SetFunc("slow", func(*FunctionCall) (*Value, error) {
			time.Sleep(3 * timeoutForTest)
			return nil, nil
		}))

		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()
		_, err := rt.Eval(ctx, `slow(); for (let i = 0; i < 1e6; i++) {}`, WithFilename("slow.js"))
		require.ErrorIs(t, err, ErrInterrupted)
	})

	t.Run("GoFunctionsSeeTheCallContext", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		type key struct{}
		noErr(rt.Set("fromCtx", func(ctx context.Context) string { return ctx.Value(key{}).(string) }))

		ctx := context.WithValue(bg, key{}, "hello")
		v, err := rt.Eval(ctx, `fromCtx()`, WithFilename("test.js"))
		require.NoError(t, err)
		defer v.Free()
		assert.Equal(t, "hello", v.String())
	})

	t.Run("OtherRuntimesKeepRunning", func(t *testing.T) {
		victim, _ := setupRuntime(t)
		other, _ := setupRuntime(t)

		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()
		_, err := victim.Eval(ctx, `for (;;) {}`, WithFilename("loop.js"))
		require.ErrorIs(t, err, ErrInterrupted)
		assert.Equal(t, int32(3), evalInt(t, other, "1 + 2"))
	})

	t.Run("CallAndAwaitAreInterruptible", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		fn := must(rt.Eval(bg, `(() => { for (;;) {} })`, WithFilename("fn.js")))
		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()
		_, err := fn.Call(ctx, nil)
		require.ErrorIs(t, err, ErrInterrupted)
	})

	t.Run("DisableInterruption", func(t *testing.T) {
		rt := must(New(WithInterruption(InterruptDisabled)))
		defer rt.Close()

		ctx, cancel := context.WithTimeout(bg, time.Hour)
		defer cancel()
		v, err := rt.Eval(ctx, `6 * 7`, WithFilename("test.js"))
		require.NoError(t, err)
		defer v.Free()
		assert.Equal(t, int32(42), v.Int32())
	})

	t.Run("RegExpReDoSStopped", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()

		start := time.Now()
		_, err := rt.Eval(ctx, `/(a+)+$/.test("a".repeat(40) + "!")`, WithFilename("redos.js"))
		require.ErrorIs(t, err, ErrInterrupted)
		assert.Less(t, time.Since(start), 5*time.Second)
	})

	// QuickJS calls its interrupt handler only every 10000 interrupt
	// checks. Each call of a built-in is one, so in a loop of calls that
	// take ~10 ms each that would be most of a minute.
	t.Run("LoopOfLongBuiltinsStopsPromptly", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()

		start := time.Now()
		_, err := rt.Eval(ctx, `
			let p = "abcdefghij";
			for (let i = 0; i < 19; i++) p += p;
			for (let k = 0; k < 500; k++) p.indexOf("zz");`, WithFilename("scan.js"),
		)
		require.ErrorIs(t, err, ErrInterrupted)
		assert.Less(t, time.Since(start), 3*time.Second, "unpatched, it takes most of a minute")
	})

	// The interrupt of a promise job ends the Eval awaiting the promise
	// rather than being reported on Stderr and dropped.
	t.Run("PromiseJobIsInterrupted", func(t *testing.T) {
		var stderr bytes.Buffer
		rt := must(New(WithStderr(&stderr)))
		defer rt.Close()

		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()

		_, err := rt.Eval(ctx, `(async () => { await null; for (;;) {} })()`, WithFilename("job.js"))
		require.ErrorIs(t, err, ErrInterrupted)
		assert.Empty(t, stderr.String())
	})

	t.Run("StrictInterruption", func(t *testing.T) {
		rt := must(New(WithInterruption(InterruptStrict)))
		defer rt.Close()

		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()

		_, err := rt.Eval(ctx, `for (;;) {}`, WithFilename("strict.js"))
		require.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("InterruptionModes", func(t *testing.T) {
		rt := must(New(WithInterruption(InterruptDisabled)))
		defer rt.Close()
		assert.Equal(t, int32(2), evalInt(t, rt, `1 + 1`))
	})

	t.Run("CanceledPriorContextDoesNotPoisonBackgroundCall", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithTimeout(bg, time.Second)
		v := must(rt.Eval(ctx, `1 + 2`, WithFilename("ok.js")))
		v.Free()
		cancel()
		time.Sleep(10 * time.Millisecond)

		assert.Equal(t, int32(7), evalInt(t, rt, `3 + 4`))
	})
}

// Loops whose back edge is the jump of a with or eval variable lookup
// (OP_with_*), which the bytecode optimizer threads into the loop's goto,
// must still be interrupted without StrictInterruption.
func TestInterruptLoopsThroughScopeLookups(t *testing.T) {
	loops := []string{
		`(0, eval)('function f(){ eval("for(;;) var x = 0;") } f()')`,
		`new Function('with({x:0}) for(;;) x = 0')()`,
		`(0, eval)('with({x:0}) for(;;) x = 0')`,
		`new Function('var o = {i:0}; with (o) { while (true) i++; }')()`,
		`(0, eval)('function f(){ eval("var x"); for(;;) x; } f()')`,
		`(0, eval)('function f(){ eval("var x"); for(;;) typeof x; } f()')`,
	}

	for _, strict := range []bool{false, true} {
		for _, src := range loops {
			t.Run(fmt.Sprintf("Strict=%v/%s", strict, src), func(t *testing.T) {
				mode := InterruptDefault
				if strict {
					mode = InterruptStrict
				}

				// Not closed if the loop never stops: it still runs.
				rt := must(New(WithInterruption(mode)))

				ctx, cancel := context.WithTimeout(context.Background(), timeoutForTest)
				defer cancel()

				done := make(chan error, 1)
				go func() {
					_, err := rt.Eval(ctx, src, WithFilename("loop.js"))
					done <- err
				}()

				select {
				case err := <-done:
					assert.ErrorIs(t, err, ErrInterrupted)
					assert.NoError(t, rt.Close())
				case <-time.After(5 * time.Second):
					t.Error("the deadline did not stop the loop")
				}
			})
		}
	}
}

// failures are the ways a call can leave a runtime dead, each with the
// config that makes it possible.
var failures = []struct {
	name string
	opts []Option
	run  func(t *testing.T, rt *Runtime) error
	want error
}{
	{"Interrupt", nil, runForever, ErrInterrupted},
	{"StrictInterrupt", []Option{WithInterruption(InterruptStrict)}, runForever, ErrInterrupted},
	{"Trap", []Option{WithMaxStackSize(64 << 20)}, func(_ *testing.T, rt *Runtime) error {
		_, err := rt.Eval(context.Background(), "JSON.parse('['.repeat(1e6) + ']'.repeat(1e6))", WithFilename("trap.js"))

		return err
	}, ErrWasmTrap},
	{"NestedTrap", []Option{WithMaxStackSize(64 << 20)}, func(t *testing.T, rt *Runtime) error {
		t.Helper()
		require.NoError(t, rt.SetFunc("parseInGo", func(c *FunctionCall) (*Value, error) {
			v, err := rt.Eval(c.Context(), "JSON.parse('['.repeat(1e6) + ']'.repeat(1e6))", WithFilename("inner.js"))

			return v, err
		}))

		_, err := rt.Eval(context.Background(), "parseInGo(); 1", WithFilename("outer.js"))

		return err
	}, ErrWasmTrap},
}

func runForever(_ *testing.T, rt *Runtime) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := rt.Eval(ctx, "for (;;) {}", WithFilename("loop.js"))

	return err
}

// recursionDepth is a recursion every runtime must reach: the default
// depth test's, which fails if the stack pointer is left lowered.
var recursionDepth = int32(defaultMaxStackSize / 400)

const recurse = "function f(n){ return n === 0 ? 0 : 1 + f(n - 1); } f(%d)"

func TestRestoreRecoversDeadRuntime(t *testing.T) {
	base := must(New())
	defer base.Close()

	_, err := base.Eval(context.Background(), "globalThis.answer = 42", WithFilename("lib.js"))
	require.NoError(t, err)

	snap := must(base.Snapshot())

	for _, f := range failures {
		t.Run(f.name, func(t *testing.T) {
			rt := must(snap.New(f.opts...))
			defer rt.Close()

			require.ErrorIs(t, f.run(t, rt), f.want)

			_, err := rt.Eval(context.Background(), "1", WithFilename("after.js"))
			require.ErrorIs(t, err, f.want, "the runtime is dead until restored")

			require.ErrorIs(t, rt.Restore(&Snapshot{}), f.want, "an empty snapshot cannot recover it")
			_, err = rt.Eval(context.Background(), "1", WithFilename("after.js"))
			require.ErrorIs(t, err, f.want, "a failed Restore leaves it dead")

			require.NoError(t, rt.Restore(snap))
			assert.Equal(t, int32(42), evalInt(t, rt, "answer"))
			assert.Equal(t, recursionDepth, evalInt(t, rt, fmt.Sprintf(recurse, recursionDepth)),
				"the whole stack is available again")

			// A deadline still interrupts the restored runtime, which a
			// further Restore recovers again.
			require.ErrorIs(t, runForever(t, rt), ErrInterrupted)
			require.NoError(t, rt.Restore(snap))
			assert.Equal(t, int32(42), evalInt(t, rt, "answer"))
		})
	}

	t.Run("Repeated", func(t *testing.T) {
		rt := must(snap.New(WithMaxStackSize(64 << 20)))
		defer rt.Close()

		for i := range 100 {
			_, err := rt.Eval(context.Background(), "JSON.parse('['.repeat(1e6) + ']'.repeat(1e6))", WithFilename("trap.js"))
			require.ErrorIs(t, err, ErrWasmTrap, "cycle %d", i)
			require.NoError(t, rt.Restore(snap), "cycle %d", i)
		}

		assert.Equal(t, recursionDepth, evalInt(t, rt, fmt.Sprintf(recurse, recursionDepth)))
	})
}

func TestPoolReusesDeadRuntimes(t *testing.T) {
	base := must(New())
	defer base.Close()

	snap := must(base.Snapshot())

	for _, reset := range []bool{true, false} {
		t.Run(fmt.Sprint("SnapshotReset=", reset), func(t *testing.T) {
			opts := []PoolOption{WithRuntimeOptions(WithSnapshot(snap))}
			if reset {
				opts = append(opts, WithSnapshotReset())
			}

			pool := must(NewPool(1, opts...))
			defer pool.Close()

			var first, second *Runtime

			err := pool.Do(context.Background(), func(_ context.Context, rt *Runtime) error {
				first = rt

				return runForever(t, rt)
			})
			require.ErrorIs(t, err, ErrInterrupted)

			require.NoError(t, pool.Do(context.Background(), func(ctx context.Context, rt *Runtime) error {
				second = rt
				_, err := rt.Eval(ctx, "1", WithFilename("ok.js"))

				return err
			}))

			if reset {
				assert.Same(t, first, second, "a snapshot-reset pool restores the runtime")
			} else {
				assert.NotSame(t, first, second, "a pool without snapshot reset discards it")
			}
		})
	}
}

func TestSnapshotLeavesOutUnusedStack(t *testing.T) {
	rt := must(New())
	defer rt.Close()

	require.True(t, rt.stack.valid, "qjs.wasm exports its stack")
	require.NotNil(t, rt.stackPointer(), "qjs.wasm exports its stack")

	snap := must(rt.Snapshot())
	assert.Equal(t, rt.stack.low, snap.holeLow)
	assert.Equal(t, rt.stack.high, snap.holeHigh, "between calls the stack pointer is at the top")
	assert.Equal(t, int(snap.pages*wasmPageSize)-int(snap.holeHigh-snap.holeLow), snap.Size())

	// Restoring in place zeroes the stack a workload used.
	assert.Equal(t, recursionDepth, evalInt(t, rt, fmt.Sprintf(recurse, recursionDepth)))

	stack := func() []byte { return rt.mem.mem.UnsafeData(rt.store)[snap.holeLow:snap.holeHigh] }
	assert.NotEqual(t, make([]byte, len(stack())), stack())

	require.NoError(t, rt.Restore(snap))
	assert.Equal(t, make([]byte, len(stack())), stack())
	assert.Equal(t, recursionDepth, evalInt(t, rt, fmt.Sprintf(recurse, recursionDepth)))
}

// Restore resets the stack pointer and nothing else outside linear memory:
// qjs.wasm must have no other mutable global, which a trap could leave
// changed.
func TestQJSWasmHasOneMutableGlobal(t *testing.T) {
	var mutable []int

	forEachSection(t, wasmBytes, func(id byte, body []byte) {
		if id != 6 { // global section
			return
		}

		n, i := binary.Uvarint(body)
		for g := range n {
			if body[i+1] == 1 {
				mutable = append(mutable, int(g))
			}

			// The init expression: a constant (whose LEB128 operand
			// Uvarint can skip) or global.get, then end.
			i += 3
			_, k := binary.Uvarint(body[i:])
			i += k
			require.Equal(t, byte(0x0b), body[i], "global %d: init expression", g)
			i++
		}
	})

	assert.Len(t, mutable, 1, "mutable globals")
}

func forEachSection(t *testing.T, wasm []byte, fn func(id byte, body []byte)) {
	t.Helper()

	for i := 8; i < len(wasm); {
		id := wasm[i]
		size, n := binary.Uvarint(wasm[i+1:])
		require.Positive(t, n)

		start := i + 1 + n
		fn(id, wasm[start:start+int(size)])
		i = start + int(size)
	}
}

func TestBulkConversion(t *testing.T) {
	rt := must(New(WithLeakCheck()))
	// Registered first, so it runs after the cleanups freeing the values.
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	ctx := context.Background()
	eval := func(code string) *Value {
		t.Helper()

		v, err := rt.Eval(ctx, code, WithFilename("bulk.js"))
		require.NoError(t, err)
		t.Cleanup(v.Free)

		return v
	}

	t.Run("large_objects_and_strings", func(t *testing.T) {
		// Records past the 4 KiB output buffer come back by pointer.
		v := eval(`const o = {}; for (let i = 0; i < 2000; i++) o["key" + i] = "v".repeat(i % 50) + i; o`)

		m := must(v.As[map[string]string]())
		require.Len(t, m, 2000)
		assert.Equal(t, strings.Repeat("v", 1999%50)+"1999", m["key1999"])

		arr := eval(`Array.from({length: 3000}, (_, i) => i % 2 ? "s" + i : i)`)
		items := must(arr.As[[]any]())
		require.Len(t, items, 3000)
		assert.Equal(t, "s2999", items[2999])
		assert.Equal(t, int64(2998), items[2998])
	})

	t.Run("unicode_and_nul", func(t *testing.T) {
		v := eval(`({"키": "값 🎉", "nul": "a\0b", "": "empty"})`)
		m := must(v.As[map[string]string]())
		assert.Equal(t, map[string]string{"키": "값 🎉", "nul": "a\x00b", "": "empty"}, m)

		back := must(rt.ToValue(m))
		defer back.Free()
		nul := must(back.Get("nul"))
		defer nul.Free()
		assert.Equal(t, "a\x00b", nul.String())
	})

	t.Run("throwing_getters", func(t *testing.T) {
		v := eval(`({a: 1, get b() { throw new Error("no") }, c: 3})`)
		assert.Equal(t, map[string]any{"a": int64(1), "c": int64(3)}, must(v.As[map[string]any]()))

		arr := eval(`const a = [1, 2]; Object.defineProperty(a, 1, {get() { throw new Error("bad element") }}); a`)
		_, err := arr.As[[]int]()
		assert.ErrorContains(t, err, "bad element")
	})

	t.Run("holes_symbols_maps_sets", func(t *testing.T) {
		assert.Equal(t, []any{int64(1), nil, int64(3)}, must(eval(`[1, , 3]`).As[[]any]()))

		jsMap := eval(`new Map([["a", 1], ["b", "two"]])`)
		assert.Equal(t, map[string]any{"a": int64(1), "b": "two"}, must(jsMap.As[map[string]any]()))

		set := eval(`new Set(["x", "y"])`)
		assert.Equal(t, []string{"x", "y"}, must(set.As[[]string]()))
	})

	t.Run("go_to_js", func(t *testing.T) {
		type level string

		type inner struct {
			Level level    `json:"level"`
			Tags  []string `json:"tags"`
		}

		type outer struct {
			Name  string         `json:"name"`
			Count int            `json:"count"`
			Ratio float32        `json:"ratio"`
			On    bool           `json:"on"`
			Big   int64          `json:"big"`
			Any   any            `json:"any"`
			Nil   any            `json:"nil"`
			Inner *inner         `json:"inner"`
			Meta  map[int]string `json:"meta"`
			Proto map[string]int `json:"proto"`
		}

		in := outer{
			Name: "n", Count: 3, Ratio: 0.5, On: true, Big: 1 << 40, Any: []any{"x", 1.5, nil},
			Inner: &inner{Level: "high", Tags: []string{"a", "b"}},
			Meta:  map[int]string{1: "one"},
			Proto: map[string]int{"__proto__": 1},
		}

		v := must(rt.ToValue(in))
		defer v.Free()

		got := must(rt.Eval(ctx, `(o) => JSON.stringify([o.name, o.count, o.ratio, o.on, o.big, o.any, o.nil,
			o.inner.level, o.inner.tags, o.meta[1], Object.getPrototypeOf(o.proto) === Object.prototype,
			Object.hasOwn(o.proto, "__proto__")])`, WithFilename("check.js"),
		))
		defer got.Free()

		out := must(got.Call(ctx, nil, v))
		defer out.Free()
		assert.Equal(t, `["n",3,0.5,true,1099511627776,["x",1.5,null],null,"high",["a","b"],"one",true,true]`, out.String())
	})

	t.Run("go_to_js_errors", func(t *testing.T) {
		// The values converted before the failing one are freed.
		_, err := rt.ToValue([]any{"a", map[string]any{"x": []int{1}}, errors.New("e"), unsafe.Pointer(nil)})
		require.Error(t, err)

		_, err = rt.ToValue(map[string]any{"ok": struct{ S []string }{S: []string{"s"}}, "bad": unsafe.Pointer(nil)})
		require.Error(t, err)

		v := must(rt.ToValue([]string{"still", "works"}))
		defer v.Free()
		assert.Equal(t, "still,works", v.String())
	})
}

// newTestRoot opens a temporary directory as an os.Root closed with the test.
func newTestRoot(t *testing.T) *os.Root {
	t.Helper()

	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	return root
}

func setupTestContext(_ *testing.T) (*Runtime, *Runtime) {
	runtime := must(New())
	ctx := runtime
	// t.Cleanup(runtime.Close)
	return runtime, ctx
}

type CustomUnmarshaler struct {
	Value string
}

func (c *CustomUnmarshaler) UnmarshalJSON(data []byte) error {
	// Fail for specific input to test error handling
	if strings.Contains(string(data), "invalid") {
		return errors.New("custom unmarshaling error")
	}

	// Strip quotes for string
	s := string(data)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}

	c.Value = s
	return nil
}

type EmbeddedStruct struct {
	Name string
	Age  int
}

type unExportedFieldStruct struct {
	Anything string
}

type NestedEmbeddedStruct struct {
	EmbeddedStruct
	unExportedFieldStruct
	Label string
}

func must[T any](val T, err error) T {
	if err != nil {
		panic(err)
	}
	return val
}

func extractErr[T any](_ T, err error) error {
	return err
}

// asTarget runs a converter for T's target type and returns its result as T.
func asTarget[T any](convert func(*Value, reflect.Type) (any, error), v *Value) (T, error) {
	result, err := convert(v, targetOf[T]())
	t, _ := result.(T)

	return t, err
}

func numberToGo[T any](v *Value) (T, error) { return asTarget[T](jsNumberToGo, v) }

func bigIntToGo[T any](v *Value) (T, error) { return asTarget[T](jsBigIntToGo, v) }

func fileContent(file string) string {
	content := must(os.ReadFile(file))
	return string(content)
}

func glob(path string, exts ...string) ([]string, error) {
	var files []string
	must[any](nil, filepath.Walk(path,
		func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !info.IsDir() {
				if slices.Contains(exts, filepath.Ext(path)) {
					files = append(files, path)
				}
			}

			return nil
		}),
	)

	return files, nil
}

type modeGlobalTest struct {
	file      string
	wantError bool
	expect    func(val *Value, err error)
}

type modeModuleTest struct {
	moduleDir string
	wantError bool
	expect    func(val *Value, err error)
}

func genModeGlobalTests(t *testing.T) []modeGlobalTest {
	tests := []modeGlobalTest{
		{
			file:      "01_invalid_syntax.js",
			wantError: true,
			expect: func(val *Value, err error) {
				assert.Nil(t, val)
				assert.Error(t, err)
			},
		},
		{
			wantError: true,
			file:      "02_throw_error.js",
			expect: func(val *Value, err error) {
				assert.Nil(t, val)
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "script error")
			},
		},
		{
			file: "03_result_no_value.js",
			expect: func(val *Value, err error) {
				assert.True(t, val.IsUndefined())
			},
		},
		{
			file: "04_result_number.js",
			expect: func(val *Value, err error) {
				assert.Equal(t, int32(3), val.Int32())
			},
		},
		{
			file: "05_result_string.js",
			expect: func(val *Value, err error) {
				assert.Equal(t, "Hello, World!", val.String())
			},
		},
		{
			file: "06_result_boolean.js",
			expect: func(val *Value, err error) {
				assert.True(t, val.Bool())
			},
		},
		{
			file: "07_result_null.js",
			expect: func(val *Value, err error) {
				assert.True(t, val.IsNull())
			},
		},
		{
			file: "08_result_undefined.js",
			expect: func(val *Value, err error) {
				assert.True(t, val.IsUndefined())
			},
		},
		{
			file: "09_result_object.js",
			expect: func(val *Value, err error) {
				assert.True(t, val.IsObject())
				obj := val.Clone()
				defer obj.Free()
				assert.Equal(t, int32(1), must(obj.Get("a")).Int32())
				assert.Equal(t, "2", must(obj.Get("b")).String())
				assert.True(t, must(obj.Get("c")).Bool())
				assert.True(t, must(obj.Get("d")).IsUndefined())
			},
		},
		{
			wantError: true,
			file:      "10_top_level_await_not_supported.js",
			expect: func(val *Value, err error) {
				assert.Nil(t, val)
				assert.Error(t, err)
			},
		},
		{
			file: "11_empty_script.js",
			expect: func(val *Value, err error) {
				// An empty script should return undefined without error.
				assert.True(t, val.IsUndefined())
				assert.NoError(t, err)
			},
		},
		{
			file: "12_function.js",
			expect: func(val *Value, err error) {
				assert.True(t, val.IsFunction())
			},
		},
		{
			file: "13_array.js",
			expect: func(val *Value, err error) {
				// Assuming arrays are returned as objects with numeric keys.
				assert.True(t, val.IsArray())
				arrObj := val.Clone()
				defer arrObj.Free()
				assert.Equal(t, int32(1), must(arrObj.Get("0")).Int32())
				assert.Equal(t, int32(2), must(arrObj.Get("1")).Int32())
				assert.Equal(t, int32(3), must(arrObj.Get("2")).Int32())
			},
		},
	}

	return tests
}

func runModeGlobalTests(t *testing.T, tests []modeGlobalTest, isScript bool) {
	for _, test := range tests {
		t.Run(test.file, func(t *testing.T) {
			runtime := must(New(WithMaxStackSize(512*1024), WithDir(".")))
			defer runtime.Close()
			var val *Value
			var err error

			fileName := path.Join("./tests/testdata/01_global", test.file)
			if isScript {
				script := fileContent(fileName)
				val, err = runtime.Eval(context.Background(), script, WithFilename(fileName))
			} else {
				val, err = runtime.EvalFile(context.Background(), fileName)
			}

			defer val.Free()
			if !test.wantError {
				assert.NoError(t, err)
			}
			test.expect(val, err)
		})
	}
}

func genModeModuleTests(t *testing.T) []modeModuleTest {
	tests := []modeModuleTest{
		{
			moduleDir: "01_invalid_syntax",
			wantError: true,
			expect: func(val *Value, err error) {
				assert.Nil(t, val)
				assert.Error(t, err)
			},
		},
		{
			moduleDir: "02_throw_error",
			wantError: true,
			expect: func(val *Value, err error) {
				assert.Nil(t, val)
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "module error")
			},
		},
		{
			moduleDir: "03_default_export_return_value",
			expect: func(val *Value, err error) {
				assert.Equal(t, int32(3), val.Int32())
			},
		},
		{
			moduleDir: "04_without_default_export_return_undefined",
			expect: func(val *Value, err error) {
				assert.True(t, val.IsUndefined())
			},
		},
		{
			moduleDir: "05_import_not_exist",
			wantError: true,
			expect: func(val *Value, err error) {
				assert.Nil(t, val)
				assert.Error(t, err)
			},
		},
		{
			moduleDir: "06_import_export",
			expect: func(val *Value, err error) {
				assert.Equal(t, int32(6), val.Int32())
			},
		},
		{
			moduleDir: "07_export_fn_call",
			expect: func(val *Value, err error) {
				assert.Equal(t, int32(20), val.Int32())
			},
		},
		{
			moduleDir: "08_export_empty",
			expect: func(val *Value, err error) {
				assert.True(t, val.IsUndefined())
			},
		},
		{
			moduleDir: "09_side_effect",
			expect: func(val *Value, err error) {
				assert.True(t, val.IsUndefined())
			},
		},
	}

	return tests
}

func runModeModuleTests(t *testing.T, tests []modeModuleTest, isScript bool) {
	for _, test := range tests {
		t.Run(test.moduleDir, func(t *testing.T) {
			runtime := must(New(WithDir(".")))
			defer runtime.Close()

			if !isScript {
				moduleMainFile := filepath.Join("./tests/testdata/02_module", test.moduleDir, "999_index.js")
				val, err := runtime.EvalFile(context.Background(), moduleMainFile, WithModule())
				defer val.Free()
				if !test.wantError {
					require.NoError(t, err)
				}
				test.expect(val, err)
				return
			}

			moduleDir := filepath.Join("./tests/testdata/02_module", test.moduleDir)
			moduleFiles, err := glob(moduleDir, ".js")
			assert.NoError(t, err)

			// main file is the last file in the list.
			mainPath := moduleFiles[len(moduleFiles)-1]
			// Evaluate all dependencies first (all modules except the last one)
			depPaths := moduleFiles[:len(moduleFiles)-1]
			for _, depPath := range depPaths {
				depScript := fileContent(depPath)
				assert.NoError(t, runtime.LoadModule(context.Background(), filepath.ToSlash(depPath), depScript))
			}

			// Evaluate the main module.
			mainScript := fileContent(mainPath)
			val, err := runtime.Eval(context.Background(), mainScript, WithFilename(filepath.ToSlash(mainPath)), WithModule())
			defer val.Free()

			// Check error expectations.
			if !test.wantError {
				assert.NoError(t, err)
			}
			test.expect(val, err)
		})
	}
}

func noErr(err error) {
	if err != nil {
		panic(err)
	}
}

// setupRuntime creates a new runtime for testing, closed at the end of the test.
func setupRuntime(t *testing.T) (*Runtime, *Runtime) {
	t.Helper()
	rt := must(New())
	t.Cleanup(func() { _ = rt.Close() })
	return rt, rt
}

func TestBootSnapshotSparseRestoreMatchesFullCopy(t *testing.T) {
	// Ensure defaultBootSnapshot is populated.
	rt1 := must(New())
	require.NoError(t, rt1.Close())

	bootSnap := defaultBootSnapshot.Load()
	require.NotNil(t, bootSnap, "defaultBootSnapshot should be cached after first New()")
	require.NotEmpty(t, bootSnap.freshSpans, "bootSnapshot should have sparse freshSpans")
	require.NotZero(t, bootSnap.randomStateAddr, "bootSnapshot should record JSContext.random_state address")

	// Verify sparse restore produces bit-for-bit identical linear memory to a
	// full snapshot copy (modulo the intentionally re-seeded 8-byte random_state).
	rt2 := must(New())
	defer rt2.Close()

	got := slices.Clone(rt2.mem.mem.UnsafeData(rt2.store))
	want := make([]byte, bootSnap.pages*wasmPageSize)
	copy(want[:bootSnap.holeLow], bootSnap.memory[:bootSnap.holeLow])
	copy(want[bootSnap.holeHigh:], bootSnap.memory[bootSnap.holeLow:])

	require.Equal(t, len(want), len(got))

	// Zero out the 8-byte random_state slot in both images before comparing,
	// and verify the restored runtime received a fresh seed.
	randOff := bootSnap.randomStateAddr
	origSeed := binary.LittleEndian.Uint64(want[randOff : randOff+8])
	gotSeed := binary.LittleEndian.Uint64(got[randOff : randOff+8])
	assert.NotZero(t, gotSeed)
	assert.NotEqual(t, origSeed, gotSeed)

	clear(want[randOff : randOff+8])
	clear(got[randOff : randOff+8])
	assert.Equal(t, want, got, "sparse freshSpans restore must match full memory copy byte-for-byte")
}

func TestRuntimeWithGoFuncCollectedWithoutClose(t *testing.T) {
	collected := make(chan struct{})
	var slot uint32

	func() {
		rt := must(New())
		require.NoError(t, rt.SetFunc("ping", func(*FunctionCall) (*Value, error) {
			return rt.NewInt32(1), nil
		}))
		slot = rt.funcSlot
		require.NotZero(t, slot)
		assert.Equal(t, int32(1), evalInt(t, rt, "ping()"))
		runtime.AddCleanup(rt, func(ch chan struct{}) { close(ch) }, collected)
	}()

	for range 50 {
		runtime.GC()
		select {
		case <-collected:
			// Wait briefly for slot cleanup to also clear the table entry.
			require.Eventually(t, func() bool {
				return lookupRuntimeSlot(slot) == nil
			}, time.Second, 5*time.Millisecond)

			return
		case <-time.After(10 * time.Millisecond):
		}
	}

	t.Fatal("runtime with registered Go function dropped without Close was never collected")
}
