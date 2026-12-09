package qngg_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvalOptionalFilenameAndNonStrict(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { assert.NoError(t, rt.Close()) }()

	got, err := rt.EvalAs[int](ctx, `40 + 2`)
	require.NoError(t, err)
	assert.Equal(t, 42, got)

	// Default filename appears in stack traces when omitted.
	_, err = rt.Eval(ctx, `throw new Error("boom")`)
	var jsErr *qngg.Error
	require.ErrorAs(t, err, &jsErr)
	assert.Contains(t, jsErr.Stack, "<eval>")

	// WithFilename overrides stack trace filename.
	_, err = rt.Eval(ctx, `throw new Error("boom")`, qngg.WithFilename("app.js"))
	require.ErrorAs(t, err, &jsErr)
	assert.Contains(t, jsErr.Stack, "app.js")

	// Strict by default.
	_, err = rt.Eval(ctx, `sloppyGlobal = 123`)
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "ReferenceError", jsErr.Name)

	// WithNonStrict allows classic sloppy-mode assignments.
	n, err := rt.EvalAs[int](ctx, `sloppyGlobal = 123; sloppyGlobal`, qngg.WithNonStrict())
	require.NoError(t, err)
	assert.Equal(t, 123, n)

	// Modules remain strict even when WithNonStrict is also passed.
	_, err = rt.Eval(ctx, `anotherSloppy = 1; export default 1`, qngg.WithModule(), qngg.WithNonStrict())
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "ReferenceError", jsErr.Name)
}

func TestEvalFileAs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "calc.js"), []byte(`6 * 7`), 0o600))

	rt, err := qngg.New(qngg.WithDir(dir), qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { assert.NoError(t, rt.Close()) }()

	got, err := rt.EvalFileAs[int](context.Background(), "calc.js")
	require.NoError(t, err)
	assert.Equal(t, 42, got)
}

func TestPackageCompileAndProgram(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	prog, err := qngg.Compile(`(() => { let s = 0; for (let i = 1; i <= 10; i++) s += i; return s; })()`, qngg.WithFilename("sum.js"))
	require.NoError(t, err)
	assert.Equal(t, "sum.js", prog.Name())
	assert.False(t, prog.IsModule())
	assert.NotEmpty(t, prog.Bytes())

	// Round-trip through ProgramFromBytes.
	restored, err := qngg.ProgramFromBytes(prog.Bytes())
	require.NoError(t, err)

	// Concurrent execution across distinct runtimes.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			rt, err := qngg.New(qngg.WithLeakCheck())
			require.NoError(t, err)
			defer func() { assert.NoError(t, rt.Close()) }()

			got, err := rt.RunAs[int](ctx, prog)
			require.NoError(t, err)
			assert.Equal(t, 55, got)

			got2, err := rt.RunAs[int](ctx, restored)
			require.NoError(t, err)
			assert.Equal(t, 55, got2)
		})
	}
	wg.Wait()

	// Concurrent package-level Compile calls are goroutine-safe.
	for i := range 8 {
		wg.Go(func() {
			p, err := qngg.Compile(fmt.Sprintf("%d * 2", i))
			require.NoError(t, err)
			assert.NotEmpty(t, p.Bytes())
		})
	}
	wg.Wait()

	// Module Program + LoadModuleProgram.
	modProg, err := qngg.Compile(`export const answer = 42;`, qngg.WithFilename("ans.mjs"), qngg.WithModule())
	require.NoError(t, err)
	assert.True(t, modProg.IsModule())

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { assert.NoError(t, rt.Close()) }()

	require.NoError(t, rt.LoadModuleProgram(ctx, modProg))
	got, err := rt.EvalAs[int](ctx, `import { answer } from "ans.mjs"; export default answer;`, qngg.WithModule())
	require.NoError(t, err)
	assert.Equal(t, 42, got)
}

type customDomainError struct {
	Code int
	Msg  string
}

func (e *customDomainError) Error() string { return fmt.Sprintf("domain(%d): %s", e.Code, e.Msg) }

func TestErrorUnwrapValueAndTypedConstructors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sentinel := errors.New("db connection refused")

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { assert.NoError(t, rt.Close()) }()

	require.NoError(t, rt.Set("failSentinel", func() error {
		return fmt.Errorf("query failed: %w", sentinel)
	}))
	require.NoError(t, rt.Set("failDomain", func() error {
		return &customDomainError{Code: 503, Msg: "overloaded"}
	}))
	require.NoError(t, rt.Set("failTypeErr", func() error {
		return qngg.NewTypeError("expected %s", "string")
	}))
	require.NoError(t, rt.Set("failRangeErr", func() error {
		return qngg.NewRangeError("out of bounds: %d", 99)
	}))
	require.NoError(t, rt.Set("failRefErr", func() error {
		return qngg.NewReferenceError("missing ref")
	}))
	require.NoError(t, rt.Set("failSyntaxErr", func() error {
		return qngg.NewSyntaxError("bad token")
	}))

	// Go -> JS -> Go preserves errors.Is!
	_, err = rt.Eval(ctx, `failSentinel()`)
	require.Error(t, err)
	assert.ErrorIs(t, err, sentinel)

	var jsErr *qngg.Error
	require.ErrorAs(t, err, &jsErr)
	assert.Contains(t, jsErr.Message, "db connection refused")
	assert.NotEmpty(t, jsErr.Stack)

	// JS catches and rethrows Go error -> still preserves errors.As!
	_, err = rt.Eval(ctx, `try { failDomain(); } catch (e) { throw e; }`)
	require.Error(t, err)

	var domErr *customDomainError
	require.ErrorAs(t, err, &domErr)
	assert.Equal(t, 503, domErr.Code)
	assert.Equal(t, "overloaded", domErr.Msg)

	// Typed JS error constructors.
	for _, tc := range []struct {
		call string
		name string
		msg  string
	}{
		{"failTypeErr()", "TypeError", "expected string"},
		{"failRangeErr()", "RangeError", "out of bounds: 99"},
		{"failRefErr()", "ReferenceError", "missing ref"},
		{"failSyntaxErr()", "SyntaxError", "bad token"},
	} {
		_, err := rt.Eval(ctx, tc.call)
		require.ErrorAs(t, err, &jsErr)
		assert.Equal(t, tc.name, jsErr.Name)
		assert.Equal(t, tc.msg, jsErr.Message)
		assert.Nil(t, jsErr.Cause)
	}

	// Non-Error throws populate Error.Value.
	_, err = rt.Eval(ctx, `throw { code: 404, detail: "not found" }`)
	require.ErrorAs(t, err, &jsErr)
	assert.Empty(t, jsErr.Name)
	assert.Equal(t, map[string]any{"code": int64(404), "detail": "not found"}, jsErr.Value)

	// Error objects with custom own enumerable properties populate Error.Value.
	_, err = rt.Eval(ctx, `const e = new Error("bad"); e.code = 422; throw e;`)
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "Error", jsErr.Name)
	assert.Equal(t, "bad", jsErr.Message)
	assert.Equal(t, map[string]any{"code": int64(422)}, jsErr.Value)
}

type mappedUser struct {
	FirstName string `json:"first_name"`
	Age       int    `json:"age"`
	Secret    string `json:"-"`
}

func (u mappedUser) FullGreeting(prefix string) string {
	return prefix + " " + u.FirstName
}

type hidingMapper struct{}

func (hidingMapper) FieldName(_ reflect.Type, f reflect.StructField) string {
	if f.Name == "Age" {
		return ""
	}

	return "f_" + f.Name
}

func (hidingMapper) MethodName(_ reflect.Type, _ reflect.Method) string {
	return ""
}

func TestFieldNameMapper(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("UncapFieldNameMapper", func(t *testing.T) {
		rt, err := qngg.New(qngg.WithFieldNameMapper(qngg.UncapFieldNameMapper()), qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { assert.NoError(t, rt.Close()) }()

		require.NoError(t, rt.Set("u", mappedUser{FirstName: "Alice", Age: 30, Secret: "x"}))

		got, err := rt.EvalAs[string](ctx, `u.firstName + ":" + u.age + ":" + u.fullGreeting("Hi") + ":" + (u.secret === undefined)`)
		require.NoError(t, err)
		assert.Equal(t, "Alice:30:Hi Alice:true", got)

		// Round-trip JS -> Go struct respects the mapper too!
		back, err := rt.EvalAs[mappedUser](ctx, `({ firstName: "Bob", age: 25 })`)
		require.NoError(t, err)
		assert.Equal(t, mappedUser{FirstName: "Bob", Age: 25}, back)
	})

	t.Run("TagFieldNameMapper", func(t *testing.T) {
		rt, err := qngg.New(qngg.WithFieldNameMapper(qngg.TagFieldNameMapper("json", true)), qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { assert.NoError(t, rt.Close()) }()

		require.NoError(t, rt.Set("u", mappedUser{FirstName: "Alice", Age: 30, Secret: "x"}))

		got, err := rt.EvalAs[string](ctx, `u.first_name + ":" + u.fullGreeting("Hey")`)
		require.NoError(t, err)
		assert.Equal(t, "Alice:Hey Alice", got)
	})

	t.Run("CustomMapperHidesMembers", func(t *testing.T) {
		rt, err := qngg.New(qngg.WithFieldNameMapper(hidingMapper{}), qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { assert.NoError(t, rt.Close()) }()

		require.NoError(t, rt.Set("u", mappedUser{FirstName: "Alice", Age: 30}))

		got, err := rt.EvalAs[bool](ctx, `u.f_FirstName === "Alice" && !("f_Age" in u) && !("FullGreeting" in u)`)
		require.NoError(t, err)
		assert.True(t, got)
	})
}

func TestHooksConsoleTimeRandAndSnapshotRestore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Capture a clean snapshot with no hooks registered.
	base, err := qngg.New()
	require.NoError(t, err)
	v, err := base.Eval(ctx, `globalThis.preloaded = 7`)
	require.NoError(t, err)
	v.Free()
	snap, err := base.Snapshot()
	require.NoError(t, err)
	require.NoError(t, base.Close())

	var logs []string

	fixedTime := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	randSeq := []float64{0.125, 0.5, 0.875}
	randIdx := 0

	rt, err := snap.New(
		qngg.WithLeakCheck(),
		qngg.WithTransform(func(name, src string) (string, error) {
			return src, nil
		}),
		qngg.WithConsoleHandler(func(msg qngg.ConsoleMessage) {
			logs = append(logs, string(msg.Level)+":"+msg.Text())
		}),
		qngg.WithTimeSource(func() time.Time { return fixedTime }),
		qngg.WithRandSource(func() float64 {
			x := randSeq[randIdx%len(randSeq)]
			randIdx++

			return x
		}),
	)
	require.NoError(t, err)
	defer func() { assert.NoError(t, rt.Close()) }()

	runChecks := func() {
		logs = nil
		randIdx = 0

		res, err := rt.EvalAs[map[string]any](ctx, `
			console.log("hello", 1);
			console.info("i");
			console.warn("w");
			console.error("e");
			console.debug("d");
			const d0 = new Date();
			const d1 = new Date(1000);
			({
				preloaded,
				now: Date.now(),
				d0Ms: d0.getTime(),
				d1Ms: d1.getTime(),
				isDate: d0 instanceof Date,
				r0: Math.random(),
				r1: Math.random(),
				r2: Math.random(),
			})
		`)
		require.NoError(t, err)
		assert.Equal(t, []string{"log:hello 1", "info:i", "warn:w", "error:e", "debug:d"}, logs)
		assert.Equal(t, int64(7), res["preloaded"])
		assert.Equal(t, fixedTime.UnixMilli(), res["now"])
		assert.Equal(t, fixedTime.UnixMilli(), res["d0Ms"])
		assert.Equal(t, int64(1000), res["d1Ms"])
		assert.Equal(t, true, res["isDate"])
		assert.Equal(t, 0.125, res["r0"])
		assert.Equal(t, 0.5, res["r1"])
		assert.Equal(t, 0.875, res["r2"])
	}

	runChecks()

	// Restore must automatically re-install all configured hooks!
	require.NoError(t, rt.Restore(snap))
	runChecks()
}

type mapDynamicObject struct {
	data map[string]any
}

func (m *mapDynamicObject) Get(key string) any         { return m.data[key] }
func (m *mapDynamicObject) Has(key string) bool        { _, ok := m.data[key]; return ok }
func (m *mapDynamicObject) Delete(key string) bool     { delete(m.data, key); return true }
func (m *mapDynamicObject) Set(key string, v any) bool { m.data[key] = v; return true }
func (m *mapDynamicObject) Keys() []string {
	out := make([]string, 0, len(m.data))
	for k := range m.data {
		out = append(out, k)
	}

	return out
}

func TestDynamicObjectAndDefineProperty(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { assert.NoError(t, rt.Close()) }()

	// DynamicObject
	store := &mapDynamicObject{data: map[string]any{"a": int64(1), "b": "two"}}
	dyn, err := rt.NewDynamicObject(store)
	require.NoError(t, err)
	require.NoError(t, rt.Set("dyn", dyn))
	dyn.Free()

	ok, err := rt.EvalAs[bool](ctx, `
		dyn.a === 1 &&
		dyn.b === "two" &&
		dyn.missing === undefined &&
		("a" in dyn) &&
		!("missing" in dyn) &&
		Object.keys(dyn).sort().join(",") === "a,b" &&
		JSON.parse(JSON.stringify(dyn)).b === "two" &&
		((dyn.c = 3), dyn.c === 3) &&
		delete dyn.a &&
		!("a" in dyn)
	`)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, int64(3), store.data["c"])
	assert.NotContains(t, store.data, "a")

	// DefineProperty: data + accessor
	obj := rt.NewObject()
	defer obj.Free()

	require.NoError(t, obj.DefineProperty("readonly", qngg.PropertyDescriptor{
		Value:      99,
		Enumerable: true,
	}))

	backing := int32(10)
	require.NoError(t, obj.DefineProperty("computed", qngg.PropertyDescriptor{
		Enumerable:   true,
		Configurable: true,
		Getter: func(call *qngg.FunctionCall) (*qngg.Value, error) {
			return call.Runtime().NewInt32(backing * 2), nil
		},
		Setter: func(call *qngg.FunctionCall) (*qngg.Value, error) {
			backing = call.Arg(0).Int32()

			return nil, nil
		},
	}))

	require.NoError(t, rt.Set("obj", obj))

	res, err := rt.EvalAs[int](ctx, `const x = obj.readonly + obj.computed; obj.computed = 25; x + obj.computed`)
	require.NoError(t, err)
	assert.Equal(t, 99+20+50, res)

	// Writing to non-writable property throws TypeError in strict mode.
	_, err = rt.Eval(ctx, `obj.readonly = 1`)
	var jsErr *qngg.Error
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "TypeError", jsErr.Name)
}

func TestValueHelpersAndForOf(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { assert.NoError(t, rt.Close()) }()

	s := rt.Scope()
	defer s.Close()

	require.NoError(t, rt.Set("answer", 42))
	gotAnswer, err := rt.GetAs[int](`answer`)
	require.NoError(t, err)
	assert.Equal(t, 42, gotAnswer)

	arr, err := rt.NewArrayOf(10, "twenty", true)
	require.NoError(t, err)
	assert.Equal(t, int64(3), arr.Len())

	i0, err := arr.IndexAs[int](0)
	require.NoError(t, err)
	assert.Equal(t, 10, i0)

	i1, err := arr.IndexAs[string](1)
	require.NoError(t, err)
	assert.Equal(t, "twenty", i1)

	obj, err := rt.Eval(ctx, `({ name: "qngg", ver: 5 })`)
	require.NoError(t, err)
	name, err := obj.GetAs[string]("name")
	require.NoError(t, err)
	assert.Equal(t, "qngg", name)

	exported, err := obj.Export()
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"name": "qngg", "ver": int64(5)}, exported)

	// Predicates
	re, err := rt.Eval(ctx, `/abc/gi`)
	require.NoError(t, err)
	assert.True(t, re.IsRegExp())
	assert.False(t, obj.IsRegExp())

	pv := rt.NewProxyValue("opaque")
	assert.True(t, pv.IsProxyValue())
	assert.False(t, obj.IsProxyValue())

	assert.True(t, rt.NewNull().IsNullOrUndefined())
	assert.True(t, rt.NewUndefined().IsNullOrUndefined())
	assert.False(t, rt.NewInt32(0).IsNullOrUndefined())

	// Equals / StrictEquals
	num1 := rt.NewInt32(1)
	str1 := rt.NewString("1")
	eq, err := num1.Equals(str1)
	require.NoError(t, err)
	assert.True(t, eq)

	seq, err := num1.StrictEquals(str1)
	require.NoError(t, err)
	assert.False(t, seq)

	// InstanceOf / Prototype / SetPrototype
	dateVal, err := rt.Eval(ctx, `new Date()`)
	require.NoError(t, err)
	dateCtor, err := rt.Get("Date")
	require.NoError(t, err)
	isInst, err := dateVal.InstanceOf(dateCtor)
	require.NoError(t, err)
	assert.True(t, isInst)

	proto, err := rt.Eval(ctx, `({ greet() { return "hi"; } })`)
	require.NoError(t, err)
	child := rt.NewObject()
	require.NoError(t, child.SetPrototype(proto))
	gotProto, err := child.Prototype()
	require.NoError(t, err)
	sameProto, err := gotProto.StrictEquals(proto)
	require.NoError(t, err)
	assert.True(t, sameProto)

	greeting, err := child.InvokeAs[string](ctx, "greet")
	require.NoError(t, err)
	assert.Equal(t, "hi", greeting)

	// ForOf on generator + early termination
	gen, err := rt.Eval(ctx, `(function*() { yield 1; yield 2; yield 3; yield 4; })()`)
	require.NoError(t, err)

	var seen []int32
	stopSentinel := errors.New("stop early")
	err = gen.ForOf(ctx, func(item *qngg.Value) error {
		v := item.Int32()
		seen = append(seen, v)
		if v == 3 {
			return stopSentinel
		}

		return nil
	})
	assert.ErrorIs(t, err, stopSentinel)
	assert.Equal(t, []int32{1, 2, 3}, seen)
}

type countingCache struct {
	inner qngg.Cache
	gets  atomic.Int64
	hits  atomic.Int64
	puts  atomic.Int64
}

func (c *countingCache) Get(key qngg.CacheKey) ([]byte, bool) {
	c.gets.Add(1)

	b, ok := c.inner.Get(key)
	if ok {
		c.hits.Add(1)
	}

	return b, ok
}

func (c *countingCache) Put(key qngg.CacheKey, artifact []byte) {
	c.puts.Add(1)
	c.inner.Put(key, artifact)
}

func TestMemoryCache(t *testing.T) {
	t.Parallel()

	k1 := sha256.Sum256([]byte("k1"))
	k2 := sha256.Sum256([]byte("k2"))
	k3 := sha256.Sum256([]byte("k3"))

	c := qngg.NewMemoryCache(2)
	_, ok := c.Get(k1)
	assert.False(t, ok)

	src := []byte("alpha")
	c.Put(k1, src)
	src[0] = 'X' // Put must copy defensively

	got, ok := c.Get(k1)
	require.True(t, ok)
	assert.Equal(t, []byte("alpha"), got)

	c.Put(k2, []byte("beta"))
	// Touch k1 so k2 becomes the LRU entry.
	_, ok = c.Get(k1)
	require.True(t, ok)

	c.Put(k3, []byte("gamma"))

	_, ok = c.Get(k2)
	assert.False(t, ok, "k2 should have been evicted")

	got1, ok := c.Get(k1)
	require.True(t, ok)
	assert.Equal(t, []byte("alpha"), got1)

	got3, ok := c.Get(k3)
	require.True(t, ok)
	assert.Equal(t, []byte("gamma"), got3)

	// Concurrency safety under -race.
	concurrent := qngg.NewMemoryCache(16)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 50 {
				k := sha256.Sum256([]byte{byte(i), byte(j % 20)})
				concurrent.Put(k, []byte("payload"))
				_, _ = concurrent.Get(k)
			}
		})
	}
	wg.Wait()
}

func TestWithCacheForRuntime(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("MemoryCache", func(t *testing.T) {
		cc := &countingCache{inner: qngg.NewMemoryCache()}

		rt1, err := qngg.New(qngg.WithCache(cc), qngg.WithDisableBuildCache(), qngg.WithLeakCheck())
		require.NoError(t, err)
		got1, err := rt1.EvalAs[int](ctx, `20 + 22`)
		require.NoError(t, err)
		assert.Equal(t, 42, got1)
		require.NoError(t, rt1.Close())

		assert.Equal(t, int64(1), cc.puts.Load())
		assert.Equal(t, int64(0), cc.hits.Load())

		rt2, err := qngg.New(qngg.WithCache(cc), qngg.WithDisableBuildCache(), qngg.WithLeakCheck())
		require.NoError(t, err)
		got2, err := rt2.EvalAs[int](ctx, `21 * 2`)
		require.NoError(t, err)
		assert.Equal(t, 42, got2)
		require.NoError(t, rt2.Close())

		assert.Equal(t, int64(1), cc.hits.Load(), "second runtime should deserialize qjs.wasm from MemoryCache")
	})

	t.Run("DirCache", func(t *testing.T) {
		var opts []qngg.DirCacheOption
		if runtime.GOOS == "windows" {
			key := make([]byte, 32)
			for i := range key {
				key[i] = byte(i + 1)
			}

			opts = append(opts, qngg.WithHMACKey(key))
		}

		dc, err := qngg.NewDirCache(t.TempDir(), opts...)
		require.NoError(t, err)

		cc := &countingCache{inner: dc}

		rt1, err := qngg.New(qngg.WithCache(cc), qngg.WithDisableBuildCache(), qngg.WithLeakCheck())
		require.NoError(t, err)
		require.NoError(t, rt1.Close())
		assert.Equal(t, int64(1), cc.puts.Load())

		rt2, err := qngg.New(qngg.WithCache(cc), qngg.WithDisableBuildCache(), qngg.WithLeakCheck())
		require.NoError(t, err)
		got, err := rt2.EvalAs[int](ctx, `1 + 2`)
		require.NoError(t, err)
		assert.Equal(t, 3, got)
		require.NoError(t, rt2.Close())
		assert.Equal(t, int64(1), cc.hits.Load(), "second runtime should hit DirCache")
	})
}

func TestWithExtensionLifecycle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("InitAndReverseCleanupOrder", func(t *testing.T) {
		var events []string

		rt, err := qngg.New(
			qngg.WithLeakCheck(),
			qngg.WithExtension(func(r *qngg.Runtime) (func() error, error) {
				events = append(events, "init-1")
				require.NoError(t, r.Set("ext1", 10))

				return func() error {
					events = append(events, "close-1")

					return nil
				}, nil
			}),
			qngg.WithExtension(func(r *qngg.Runtime) (func() error, error) {
				events = append(events, "init-2")
				require.NoError(t, r.Set("ext2", 32))

				return func() error {
					events = append(events, "close-2")

					return nil
				}, nil
			}),
		)
		require.NoError(t, err)
		assert.Equal(t, []string{"init-1", "init-2"}, events)

		got, err := rt.EvalAs[int](ctx, `ext1 + ext2`)
		require.NoError(t, err)
		assert.Equal(t, 42, got)

		require.NoError(t, rt.Close())
		assert.Equal(t, []string{"init-1", "init-2", "close-2", "close-1"}, events)
	})

	t.Run("SetupFailureRollsBackPreviousCleanups", func(t *testing.T) {
		var closedFirst bool
		boom := errors.New("ext-2 failed")

		rt, err := qngg.New(
			qngg.WithExtension(func(_ *qngg.Runtime) (func() error, error) {
				return func() error {
					closedFirst = true

					return nil
				}, nil
			}),
			qngg.WithExtension(func(_ *qngg.Runtime) (func() error, error) {
				return nil, boom
			}),
		)
		require.ErrorIs(t, err, boom)
		assert.Nil(t, rt)
		assert.True(t, closedFirst, "earlier extension cleanup should run when a later extension fails")
	})

	t.Run("RestoreReattachesExtensionsEvenAfterInterrupt", func(t *testing.T) {
		base, err := qngg.New()
		require.NoError(t, err)
		v, err := base.Eval(ctx, `globalThis.baseVal = 100`)
		require.NoError(t, err)
		v.Free()
		snap, err := base.Snapshot()
		require.NoError(t, err)
		require.NoError(t, base.Close())

		initCount := 0
		closeCount := 0

		rt, err := snap.New(
			qngg.WithLeakCheck(),
			qngg.WithExtension(func(r *qngg.Runtime) (func() error, error) {
				initCount++
				if err := r.Set("extVal", initCount); err != nil {
					return nil, err
				}

				return func() error {
					closeCount++

					return nil
				}, nil
			}),
		)
		require.NoError(t, err)
		assert.Equal(t, 1, initCount)
		assert.Equal(t, 0, closeCount)

		got, err := rt.EvalAs[int](ctx, `baseVal + extVal`)
		require.NoError(t, err)
		assert.Equal(t, 101, got)

		// Interrupt the runtime, then recover via Restore.
		tctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		_, err = rt.Eval(tctx, `for (;;) {}`)
		require.ErrorIs(t, err, qngg.ErrInterrupted)

		require.NoError(t, rt.Restore(snap))
		assert.Equal(t, 2, initCount)
		assert.Equal(t, 1, closeCount)

		got2, err := rt.EvalAs[int](ctx, `baseVal + extVal`)
		require.NoError(t, err)
		assert.Equal(t, 102, got2)

		require.NoError(t, rt.Close())
		assert.Equal(t, 2, closeCount)
	})
}

func TestSnapshotBasicAndIsolation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New()
	require.NoError(t, err)
	defer base.Close()

	v, err := base.Eval(ctx, `
		globalThis.counter = 10;
		globalThis.items = ["a", "b"];
		globalThis.add = (x) => {
			globalThis.counter += x;
			return globalThis.counter;
		};
	`, qngg.WithFilename("init.js"),
	)
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)
	assert.Positive(t, snap.Size())

	// Original runtime remains usable and independent from restored runtimes.
	vOrig, err := base.EvalAs[int](ctx, `add(5)`, qngg.WithFilename("orig.js"))
	require.NoError(t, err)
	assert.Equal(t, 15, vOrig)

	// Restore two runtimes (one via snap.New, one via qngg.New with Config.Snapshot).
	rt1, err := snap.New()
	require.NoError(t, err)
	defer rt1.Close()

	rt2, err := qngg.New(qngg.WithSnapshot(snap))
	require.NoError(t, err)
	defer rt2.Close()

	// Mutate rt1 heavily and confirm rt2 is completely isolated.
	v1, err := rt1.EvalAs[int](ctx, `items.push("c"); add(100)`, qngg.WithFilename("rt1.js"))
	require.NoError(t, err)
	assert.Equal(t, 110, v1)

	len1, err := rt1.EvalAs[int](ctx, `items.length`, qngg.WithFilename("rt1len.js"))
	require.NoError(t, err)
	assert.Equal(t, 3, len1)

	v2, err := rt2.EvalAs[int](ctx, `add(1)`, qngg.WithFilename("rt2.js"))
	require.NoError(t, err)
	assert.Equal(t, 11, v2)

	len2, err := rt2.EvalAs[int](ctx, `items.length`, qngg.WithFilename("rt2len.js"))
	require.NoError(t, err)
	assert.Equal(t, 2, len2)
}

func TestSnapshotModulesAndGoBindings(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New()
	require.NoError(t, err)
	defer base.Close()

	require.NoError(t, base.LoadModule(ctx, "math.js", `
		export function square(n) { return n * n; }
		export const VERSION = "1.0";
	`))

	v, err := base.Eval(ctx, `
		import { square, VERSION } from "math.js";
		globalThis.compute = (x) => ({ version: VERSION, sq: square(x), tag: hostTag(x) });
	`, qngg.WithFilename("boot.js"), qngg.WithModule())
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)

	rt, err := snap.New()
	require.NoError(t, err)
	defer rt.Close()

	// Register Go functions and ProxyValues on the restored runtime.
	require.NoError(t, rt.Set("hostTag", func(n int) string {
		return fmt.Sprintf("tag-%d", n)
	}))

	type out struct {
		Version string `json:"version"`
		Sq      int    `json:"sq"`
		Tag     string `json:"tag"`
	}

	got, err := rt.EvalAs[out](ctx, `compute(7)`, qngg.WithFilename("run.js"))
	require.NoError(t, err)
	assert.Equal(t, out{Version: "1.0", Sq: 49, Tag: "tag-7"}, got)

	// Modules loaded before snapshot remain importable in restored runtimes.
	got2, err := rt.EvalAs[int](ctx, `import { square } from "math.js"; export default square(9);`, qngg.WithFilename("import.js"), qngg.WithModule())
	require.NoError(t, err)
	assert.Equal(t, 81, got2)
}

func TestSnapshotHostCapabilitiesAndLimits(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "data.txt"), []byte("from-A"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dirB, "data.txt"), []byte("from-B"), 0o600))

	// Snapshot taken from a runtime with CWD=dirA and buffered stdout output.
	var baseOut bytes.Buffer

	base, err := qngg.New(qngg.WithStdout(&baseOut), qngg.WithDir(dirA), qngg.WithInterruption(qngg.InterruptDisabled))
	require.NoError(t, err)
	defer base.Close()

	// Exercise preopen + un-newlined buffered stdout before snapshotting.
	vA, err := base.EvalAs[string](ctx, `
		import * as std from "qjs:std";
		globalThis.readData = () => std.loadFile("/data.txt");
		std.out.puts("boot-no-newline");
		export default globalThis.readData();
	`, qngg.WithFilename("pre.js"), qngg.WithModule())
	require.NoError(t, err)
	assert.Equal(t, "from-A", vA)

	snap, err := base.Snapshot()
	require.NoError(t, err)
	assert.Equal(t, "boot-no-newline", baseOut.String())

	// Restore into a runtime with CWD=dirB, its own Stdout, and interruption enabled.
	var outB bytes.Buffer

	rtB, err := snap.New(qngg.WithStdout(&outB), qngg.WithDir(dirB))
	require.NoError(t, err)
	defer rtB.Close()

	gotB, err := rtB.EvalAs[string](ctx, `console.log("hello-B"); readData()`, qngg.WithFilename("readB.js"))
	require.NoError(t, err)
	assert.Equal(t, "from-B", gotB)
	assert.Equal(t, "hello-B\n", outB.String())

	// Verify interruption works even when snapshot was taken with DisableInterruption: true.
	timeoutCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()

	_, err = rtB.Eval(timeoutCtx, `for (;;) {}`, qngg.WithFilename("loop.js"))
	require.ErrorIs(t, err, qngg.ErrInterrupted)

	// Restore with no filesystem: file read must fail cleanly (sandboxed).
	rtNoFS, err := snap.New()
	require.NoError(t, err)
	defer rtNoFS.Close()

	gotNil, err := rtNoFS.Eval(ctx, `readData()`, qngg.WithFilename("nofs.js"))
	require.NoError(t, err)
	assert.True(t, gotNil.IsNull())
	gotNil.Free()

	// Restore with a tight MemoryLimit applied after restore.
	rtSmall, err := snap.New(qngg.WithMemoryLimit(2 << 20))
	require.NoError(t, err)
	defer rtSmall.Close()

	_, err = rtSmall.Eval(ctx, `const a = []; for (let i = 0; i < 1000000; i++) a.push("x".repeat(64));`, qngg.WithFilename("oom.js"))
	require.Error(t, err)
}

func TestSnapshotLargeHeapAndMemoryGrowth(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New()
	require.NoError(t, err)
	defer base.Close()

	// Allocate several megabytes so wasm memory grows well past initial pages.
	v, err := base.Eval(ctx, `
		globalThis.bigBuf = new Uint8Array(4 * 1024 * 1024);
		for (let i = 0; i < globalThis.bigBuf.length; i += 4096) {
			globalThis.bigBuf[i] = (i / 4096) & 255;
		}
		globalThis.checksum = () => {
			let s = 0;
			for (let i = 0; i < globalThis.bigBuf.length; i += 4096) s += globalThis.bigBuf[i];
			return s;
		};
	`, qngg.WithFilename("big.js"),
	)
	require.NoError(t, err)
	v.Free()

	want, err := base.EvalAs[int](ctx, `checksum()`, qngg.WithFilename("want.js"))
	require.NoError(t, err)

	snap, err := base.Snapshot()
	require.NoError(t, err)
	assert.Greater(t, snap.Size(), 4<<20)

	rt, err := snap.New()
	require.NoError(t, err)
	defer rt.Close()

	got, err := rt.EvalAs[int](ctx, `checksum()`, qngg.WithFilename("check.js"))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	// Grow memory further after restore.
	extra, err := rt.EvalAs[int](ctx, `const b = new Uint8Array(2 * 1024 * 1024); b[b.length - 1] = 42; b[b.length - 1]`, qngg.WithFilename("grow.js"))
	require.NoError(t, err)
	assert.Equal(t, 42, extra)
}

func TestSnapshotConcurrentRestoreAndPool(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New()
	require.NoError(t, err)
	defer base.Close()

	v, err := base.Eval(ctx, `
		globalThis.fib = (n) => n <= 1 ? n : fib(n - 1) + fib(n - 2);
	`, qngg.WithFilename("lib.js"),
	)
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)

	// Concurrent direct restores from the same Snapshot.
	const workers = 8

	var wg sync.WaitGroup

	errs := make(chan error, workers)

	for i := range workers {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			rt, err := snap.New()
			if err != nil {
				errs <- err

				return
			}
			defer rt.Close()

			got, err := rt.EvalAs[int](ctx, fmt.Sprintf(`fib(12) + %d`, id), qngg.WithFilename("run.js"))
			if err != nil {
				errs <- err

				return
			}

			if got != 144+id {
				errs <- fmt.Errorf("worker %d: got %d, want %d", id, got, 144+id)
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	// Pool backed by Config.Snapshot with per-worker Go binding setup.
	pool, err := qngg.NewPool(4, qngg.WithRuntimeOptions(qngg.WithSnapshot(snap)), qngg.WithSetup(func(rt *qngg.Runtime) error {
		return rt.Set("scale", func(n int) int { return n * 2 })
	}))
	require.NoError(t, err)
	defer pool.Close()

	got, err := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
		return rt.EvalAs[int](ctx, `scale(fib(10))`, qngg.WithFilename("pool.js"))
	})
	require.NoError(t, err)
	assert.Equal(t, 110, got)
}

func TestSnapshotErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("NilAndEmptySnapshot", func(t *testing.T) {
		t.Parallel()

		var nilSnap *qngg.Snapshot
		assert.Equal(t, 0, nilSnap.Size())

		_, err := nilSnap.New()
		require.Error(t, err)

		empty := &qngg.Snapshot{}
		assert.Equal(t, 0, empty.Size())

		_, err = qngg.New(qngg.WithSnapshot(empty))
		require.Error(t, err)
	})

	t.Run("ClosedRuntime", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		require.NoError(t, rt.Close())

		_, err = rt.Snapshot()
		require.ErrorIs(t, err, qngg.ErrRuntimeClosed)
	})

	t.Run("InterruptedRuntime", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		tctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()

		_, err = rt.Eval(tctx, `for (;;) {}`, qngg.WithFilename("inf.js"))
		require.ErrorIs(t, err, qngg.ErrInterrupted)

		_, err = rt.Snapshot()
		require.ErrorIs(t, err, qngg.ErrInterrupted)
	})

	t.Run("WhileExecuting", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		var snapErr error

		require.NoError(t, rt.Set("takeSnap", func() {
			_, snapErr = rt.Snapshot()
		}))

		v, err := rt.Eval(ctx, `takeSnap()`, qngg.WithFilename("reenter.js"))
		require.NoError(t, err)
		v.Free()
		require.Error(t, snapErr)
		assert.Contains(t, snapErr.Error(), "executing")
	})

	t.Run("WithRegisteredGoFunction", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		require.NoError(t, rt.Set("fn", func() int { return 1 }))

		_, err = rt.Snapshot()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Go functions")

		// Removing the reference lets Snapshot's GC collect it and succeed.
		v, err := rt.Eval(ctx, `delete globalThis.fn;`, qngg.WithFilename("clear.js"))
		require.NoError(t, err)
		v.Free()

		snap, err := rt.Snapshot()
		require.NoError(t, err)
		assert.Positive(t, snap.Size())
	})

	t.Run("WithPendingAsyncPromise", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		p, res := rt.NewPromise()
		defer p.Free()
		defer res.Reject(errors.New("cleanup"))

		_, err = rt.Snapshot()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pending async")
	})
}

func TestSnapshotRestoreInPlace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New()
	require.NoError(t, err)
	defer base.Close()

	v, err := base.Eval(ctx, `
		globalThis.counter = 10;
		globalThis.bump = (n) => { globalThis.counter += n; return globalThis.counter; };
	`, qngg.WithFilename("init.js"),
	)
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)

	var out bytes.Buffer

	rt, err := snap.New(qngg.WithStdout(&out))
	require.NoError(t, err)

	// Grow memory beyond snapshot pages and leave buffered stdout before Restore.
	v, err = rt.Eval(ctx, `
		import * as std from "qjs:std";
		globalThis.big = new Uint8Array(3 * 1024 * 1024);
		globalThis.big.fill(0xAB);
		std.out.puts("before-restore;");
		export default bump(90);
	`, qngg.WithFilename("dirty.js"), qngg.WithModule())
	require.NoError(t, err)
	assert.Equal(t, int32(100), v.Int32())
	v.Free()

	require.NoError(t, rt.Set("hostFn", func() int { return 99 }))

	// Restore in place: state, globals, and Go bindings reset cleanly; stdout flushed.
	require.NoError(t, rt.Restore(snap))
	assert.Equal(t, "before-restore;", out.String())

	got, err := rt.EvalAs[int](ctx, `typeof hostFn === "undefined" && typeof big === "undefined" ? bump(5) : -1`, qngg.WithFilename("clean.js"))
	require.NoError(t, err)
	assert.Equal(t, 15, got)

	// Verify further large allocation works after restoring into a previously grown memory.
	extra, err := rt.EvalAs[int](ctx, `const b = new Uint8Array(4 * 1024 * 1024); b[b.length - 1] = 77; b[b.length - 1]`, qngg.WithFilename("alloc.js"))
	require.NoError(t, err)
	assert.Equal(t, 77, extra)

	// Buffered stdout written before Close must be flushed by fast Close.
	v, err = rt.Eval(ctx, `
		import * as std from "qjs:std";
		std.out.puts("before-close");
	`, qngg.WithFilename("flush.js"), qngg.WithModule())
	require.NoError(t, err)
	v.Free()

	require.NoError(t, rt.Close())
	assert.Equal(t, "before-restore;before-close", out.String())

	// Restore on a closed runtime returns ErrRuntimeClosed.
	require.ErrorIs(t, rt.Restore(snap), qngg.ErrRuntimeClosed)
}

func TestPoolWithSnapshotReset(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// WithSnapshotReset requires Config.Snapshot.
	_, err := qngg.NewPool(2, qngg.WithSnapshotReset())
	require.Error(t, err)

	base, err := qngg.New()
	require.NoError(t, err)
	defer base.Close()

	v, err := base.Eval(ctx, `globalThis.visits = 0;`, qngg.WithFilename("init.js"))
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)

	// Pool of size 1 forces reuse of the exact same Runtime across all calls.
	pool, err := qngg.NewPool(1, qngg.WithRuntimeOptions(qngg.WithSnapshot(snap)), qngg.WithSetup(func(rt *qngg.Runtime) error {
		return rt.Set("bonus", 10)
	}), qngg.WithSnapshotReset())
	require.NoError(t, err)
	defer pool.Close()

	for i := range 5 {
		got, err := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
			return rt.EvalAs[int](ctx, fmt.Sprintf(`
				if (globalThis.leaked) throw new Error("state leaked!");
				globalThis.leaked = "req-%d";
				globalThis.visits += 1;
				globalThis.visits + bonus;
			`, i), qngg.WithFilename("req.js"),
			)
		})
		require.NoError(t, err)
		assert.Equal(t, 11, got)
	}
}

func BenchmarkSnapshotRestore(b *testing.B) {
	ctx := context.Background()

	// Build a ~250 KB JS library that defines lookup tables and helper functions.
	var sb strings.Builder
	sb.WriteString("globalThis.LIB = {};\n")

	for i := range 2000 {
		fmt.Fprintf(&sb, "globalThis.LIB.fn%d = function(x) { return x * %d + %d; };\n", i, i+1, i*7)
	}

	bundle := sb.String()

	b.Run("FreshEval", func(b *testing.B) {
		for b.Loop() {
			rt, err := qngg.New()
			if err != nil {
				b.Fatal(err)
			}

			v, err := rt.Eval(ctx, bundle, qngg.WithFilename("bundle.js"))
			if err != nil {
				b.Fatal(err)
			}

			v.Free()

			got, err := rt.EvalAs[int](ctx, `LIB.fn1234(10)`, qngg.WithFilename("call.js"))
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}

			rt.Close()
		}
	})

	// Precompile bytecode once.
	bcRT, err := qngg.New()
	if err != nil {
		b.Fatal(err)
	}

	bc, err := bcRT.Compile(bundle, qngg.WithFilename("bundle.js"))
	if err != nil {
		b.Fatal(err)
	}

	bcRT.Close()

	b.Run("BytecodeEval", func(b *testing.B) {
		for b.Loop() {
			rt, err := qngg.New()
			if err != nil {
				b.Fatal(err)
			}

			v, err := rt.Run(ctx, bc)
			if err != nil {
				b.Fatal(err)
			}

			v.Free()

			got, err := rt.EvalAs[int](ctx, `LIB.fn1234(10)`, qngg.WithFilename("call.js"))
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}

			rt.Close()
		}
	})

	// Capture snapshot once.
	snapRT, err := qngg.New()
	if err != nil {
		b.Fatal(err)
	}

	v, err := snapRT.Eval(ctx, bundle, qngg.WithFilename("bundle.js"))
	if err != nil {
		b.Fatal(err)
	}

	v.Free()

	snap, err := snapRT.Snapshot()
	if err != nil {
		b.Fatal(err)
	}

	snapRT.Close()
	b.Logf("bundle=%d KB, bytecode=%d KB, snapshot=%d KB", len(bundle)>>10, len(bc.Bytes())>>10, snap.Size()>>10)

	b.Run("SnapshotRestore", func(b *testing.B) {
		for b.Loop() {
			rt, err := snap.New()
			if err != nil {
				b.Fatal(err)
			}

			got, err := rt.EvalAs[int](ctx, `LIB.fn1234(10)`, qngg.WithFilename("call.js"))
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}

			rt.Close()
		}
	})

	b.Run("InPlaceRestore", func(b *testing.B) {
		rt, err := snap.New()
		if err != nil {
			b.Fatal(err)
		}
		defer rt.Close()

		for b.Loop() {
			if err := rt.Restore(snap); err != nil {
				b.Fatal(err)
			}

			got, err := rt.EvalAs[int](ctx, `LIB.fn1234(10)`, qngg.WithFilename("call.js"))
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}
		}
	})

	b.Run("PoolSnapshotReset", func(b *testing.B) {
		pool, err := qngg.NewPool(1, qngg.WithRuntimeOptions(qngg.WithSnapshot(snap)), qngg.WithSnapshotReset())
		if err != nil {
			b.Fatal(err)
		}
		defer pool.Close()

		for b.Loop() {
			got, err := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
				return rt.EvalAs[int](ctx, `LIB.fn1234(10)`, qngg.WithFilename("call.js"))
			})
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}
		}
	})
}

func ExampleRuntime_Snapshot() {
	ctx := context.Background()

	// Initialize a JavaScript library once and capture a snapshot.
	base, err := qngg.New()
	if err != nil {
		log.Fatal(err)
	}

	v, err := base.Eval(ctx, `
		globalThis.count = 0;
		globalThis.greet = (name) => {
			globalThis.count++;
			return prefix() + " " + name + " (#" + globalThis.count + ")";
		};
	`, qngg.WithFilename("bundle.js"),
	)
	if err != nil {
		log.Fatal(err)
	}
	v.Free()

	snap, err := base.Snapshot()
	if err != nil {
		log.Fatal(err)
	}
	base.Close()

	// Restore isolated runtimes from the snapshot and bind per-runtime Go functions.
	for _, label := range []string{"TenantA", "TenantB"} {
		rt, err := snap.New()
		if err != nil {
			log.Fatal(err)
		}

		if err := rt.Set("prefix", func() string { return "[" + label + "]" }); err != nil {
			log.Fatal(err)
		}

		msg, err := rt.EvalAs[string](ctx, `greet("Alice")`, qngg.WithFilename("req.js"))
		if err != nil {
			log.Fatal(err)
		}

		fmt.Println(msg)
		rt.Close()
	}

	// Output:
	// [TenantA] Alice (#1)
	// [TenantB] Alice (#1)
}

func ExampleSnapshot_pool() {
	ctx := context.Background()

	base, err := qngg.New()
	if err != nil {
		log.Fatal(err)
	}

	v, err := base.Eval(ctx, `globalThis.double = (n) => n * 2;`, qngg.WithFilename("math.js"))
	if err != nil {
		log.Fatal(err)
	}
	v.Free()

	snap, err := base.Snapshot()
	if err != nil {
		log.Fatal(err)
	}
	base.Close()

	pool, err := qngg.NewPool(4, qngg.WithRuntimeOptions(qngg.WithSnapshot(snap)), qngg.WithSetup(func(rt *qngg.Runtime) error {
		return rt.Set("offset", 1)
	}))
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	out, err := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
		return rt.EvalAs[int](ctx, `double(20) + offset`, qngg.WithFilename("calc.js"))
	})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(out)
	// Output:
	// 41
}

func TestBootSnapshotRandomnessAndTimeOrigin(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Warm up the cached boot snapshot, then sleep briefly so WASI monotonic
	// clock differences between snapshot capture and restore are exercised.
	warm, err := qngg.New()
	require.NoError(t, err)
	require.NoError(t, warm.Close())

	time.Sleep(15 * time.Millisecond)

	const numRuntimes = 20
	seen := make(map[string]struct{}, numRuntimes)

	for range numRuntimes {
		rt, err := qngg.New()
		require.NoError(t, err)

		res, err := rt.EvalAs[map[string]any](ctx, `({
			r: [Math.random(), Math.random(), Math.random(), Math.random()],
			t0: performance.now(),
			t1: performance.now(),
		})`)
		require.NoError(t, err)
		require.NoError(t, rt.Close())

		vals, ok := res["r"].([]any)
		require.True(t, ok)
		require.Len(t, vals, 4)

		for _, v := range vals {
			f, ok := v.(float64)
			require.True(t, ok)
			assert.GreaterOrEqual(t, f, 0.0)
			assert.Less(t, f, 1.0)
		}

		key := fmt.Sprintf("%.17g,%.17g,%.17g,%.17g", vals[0], vals[1], vals[2], vals[3])
		_, dup := seen[key]
		assert.False(t, dup, "separate qngg.New() runtimes produced identical Math.random() sequence: %s", key)
		seen[key] = struct{}{}

		t0, ok := res["t0"].(float64)
		require.True(t, ok)
		t1, ok := res["t1"].(float64)
		require.True(t, ok)
		assert.GreaterOrEqual(t, t0, 0.0, "performance.now() must never be negative on a fresh runtime")
		assert.GreaterOrEqual(t, t1, t0, "performance.now() must be monotonically non-decreasing")
	}
}

func TestBootSnapshotOptionsAndIsolation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Ensure boot snapshot is active.
	warm, err := qngg.New()
	require.NoError(t, err)
	require.NoError(t, warm.Close())

	t.Run("LimitsDoNotLeakAcrossRuntimes", func(t *testing.T) {
		// Tight memory limit (>= 1 MiB, uses boot snapshot + QJS_Configure).
		rtMem, err := qngg.New(qngg.WithMemoryLimit(2 << 20))
		require.NoError(t, err)
		defer rtMem.Close()

		_, err = rtMem.Eval(ctx, `const a = []; for (let i = 0; i < 1000000; i++) a.push("x".repeat(64));`)
		require.Error(t, err)

		// Tiny memory limit (< 1 MiB, falls back to direct initialization).
		rtTiny, err := qngg.New(qngg.WithMemoryLimit(1024))
		if err == nil {
			_, evalErr := rtTiny.Eval(ctx, `const a = new Array(10000).fill("abc"); a.length`)
			assert.Error(t, evalErr)
			_ = rtTiny.Close()
		}

		// Tight stack limit + GC threshold.
		rtStack, err := qngg.New(qngg.WithMaxStackSize(16<<10), qngg.WithGCThreshold(64<<10))
		require.NoError(t, err)
		defer rtStack.Close()

		_, err = rtStack.Eval(ctx, `function f(n) { return n <= 0 ? 0 : 1 + f(n - 1); } f(500);`)
		require.Error(t, err)

		// Subsequent default runtime must keep default limits (no leakage).
		rtDefault, err := qngg.New()
		require.NoError(t, err)
		defer rtDefault.Close()

		got, err := rtDefault.EvalAs[int](ctx, `
			const a = [];
			for (let i = 0; i < 10000; i++) a.push("x".repeat(64));
			a.length;
		`)
		require.NoError(t, err)
		assert.Equal(t, 10000, got)
	})

	t.Run("StdoutStderrDirFS", func(t *testing.T) {
		dirA := t.TempDir()
		dirB := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dirA, "id.txt"), []byte("A"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dirB, "id.txt"), []byte("B"), 0o600))

		var outA, errA, outB, errB bytes.Buffer

		rtA, err := qngg.New(qngg.WithDir(dirA), qngg.WithStdout(&outA), qngg.WithStderr(&errA))
		require.NoError(t, err)
		rtB, err := qngg.New(qngg.WithDir(dirB), qngg.WithStdout(&outB), qngg.WithStderr(&errB))
		require.NoError(t, err)

		gotA, err := rtA.EvalAs[string](ctx, `
			import * as std from "qjs:std";
			console.log("out-A");
			std.err.puts("err-A");
			export default std.loadFile("/id.txt");
		`, qngg.WithModule())
		require.NoError(t, err)

		gotB, err := rtB.EvalAs[string](ctx, `
			import * as std from "qjs:std";
			console.log("out-B");
			std.err.puts("err-B");
			export default std.loadFile("/id.txt");
		`, qngg.WithModule())
		require.NoError(t, err)

		require.NoError(t, rtA.Close())
		require.NoError(t, rtB.Close())

		assert.Equal(t, "A", gotA)
		assert.Equal(t, "B", gotB)
		assert.Equal(t, "out-A\n", outA.String())
		assert.Equal(t, "err-A", errA.String())
		assert.Equal(t, "out-B\n", outB.String())
		assert.Equal(t, "err-B", errB.String())
	})

	t.Run("HooksLeakCheckExtensionAndNestedSnapshot", func(t *testing.T) {
		fixedTime := time.Date(2035, 6, 7, 8, 9, 10, 0, time.UTC)
		var logs []string
		extSetup, extCleaned := false, false

		rt, err := qngg.New(
			qngg.WithLeakCheck(),
			qngg.WithConsoleHandler(func(msg qngg.ConsoleMessage) {
				logs = append(logs, string(msg.Level)+":"+msg.Text())
			}),
			qngg.WithTimeSource(func() time.Time { return fixedTime }),
			qngg.WithRandSource(func() float64 { return 0.42 }),
			qngg.WithExtension(func(r *qngg.Runtime) (func() error, error) {
				extSetup = true

				return func() error {
					extCleaned = true

					return nil
				}, r.Set("extVal", 99)
			}),
		)
		require.NoError(t, err)

		res, err := rt.EvalAs[map[string]any](ctx, `
			console.log("hi");
			({ now: Date.now(), r: Math.random(), extVal })
		`)
		require.NoError(t, err)
		assert.Equal(t, []string{"log:hi"}, logs)
		assert.Equal(t, fixedTime.UnixMilli(), res["now"])
		assert.Equal(t, 0.42, res["r"])
		assert.Equal(t, int64(99), res["extVal"])
		assert.True(t, extSetup)
		assert.Empty(t, rt.UnfreedValues())
		require.NoError(t, rt.Close())
		assert.True(t, extCleaned)

		// Snapshot taken from a boot-snapshot-restored runtime must work cleanly.
		srcRT, err := qngg.New()
		require.NoError(t, err)
		v, err := srcRT.Eval(ctx, `globalThis.seeded = 1234`)
		require.NoError(t, err)
		v.Free()
		snap, err := srcRT.Snapshot()
		require.NoError(t, err)
		require.NoError(t, srcRT.Close())

		restored, err := snap.New()
		require.NoError(t, err)
		defer restored.Close()

		got, err := restored.EvalAs[int](ctx, `seeded`)
		require.NoError(t, err)
		assert.Equal(t, 1234, got)

		v2, err := restored.Eval(ctx, `globalThis.seeded = 9999`)
		require.NoError(t, err)
		v2.Free()
		require.NoError(t, restored.Restore(snap))

		got, err = restored.EvalAs[int](ctx, `seeded`)
		require.NoError(t, err)
		assert.Equal(t, 1234, got)
	})

	t.Run("InterruptionModes", func(t *testing.T) {
		for _, mode := range []qngg.InterruptionMode{qngg.InterruptDefault, qngg.InterruptStrict} {
			rt, err := qngg.New(qngg.WithInterruption(mode))
			require.NoError(t, err)

			tctx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
			_, err = rt.Eval(tctx, `for (;;) {}`)
			cancel()
			require.ErrorIs(t, err, qngg.ErrInterrupted)
			require.NoError(t, rt.Close())
		}
	})
}

func TestBootSnapshotConcurrentNewAndSharedLinker(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const workers = 16
	const iters = 10

	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := range workers {
		wg.Go(func() {
			for i := range iters {
				var opts []qngg.Option
				switch (w + i) % 4 {
				case 1:
					opts = append(opts, qngg.WithInterruption(qngg.InterruptStrict))
				case 2:
					opts = append(opts, qngg.WithMemoryLimit(4<<20))
				case 3:
					opts = append(opts, qngg.WithMaxStackSize(64<<10))
				}

				rt, err := qngg.New(opts...)
				if err != nil {
					errs <- err

					return
				}

				expected := w*100 + i
				if err := rt.SetFunc("id", func(*qngg.FunctionCall) (*qngg.Value, error) {
					return rt.NewInt32(int32(expected)), nil
				}); err != nil {
					_ = rt.Close()
					errs <- err

					return
				}

				got, err := rt.EvalAs[int](ctx, `id() + (Math.random() >= 0 ? 0 : -1)`)
				closeErr := rt.Close()
				if err != nil {
					errs <- err

					return
				}
				if closeErr != nil {
					errs <- closeErr

					return
				}
				if got != expected {
					errs <- fmt.Errorf("worker %d iter %d: got %d, want %d", w, i, got, expected)

					return
				}
			}
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
}
