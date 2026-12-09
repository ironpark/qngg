package qngg_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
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
