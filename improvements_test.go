package qngg

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvalCallInvokeAs(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)

	ctx := context.Background()

	type item struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}

	got, err := rt.EvalAs[item](ctx, `({ name: "widget", count: 7 })`, WithFilename("item.js"))
	require.NoError(t, err)
	assert.Equal(t, item{Name: "widget", Count: 7}, got)

	_, err = rt.EvalAs[int](ctx, `throw new RangeError("bad")`, WithFilename("err.js"))
	var jsErr *Error
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "RangeError", jsErr.Name)
	assert.Equal(t, "bad", jsErr.Message)

	fn, err := rt.Eval(ctx, `(a, b) => a + b`, WithFilename("fn.js"))
	require.NoError(t, err)
	sum, err := fn.CallAs[int](ctx, nil, 19, 23)
	require.NoError(t, err)
	assert.Equal(t, 42, sum)
	fn.Free()

	obj, err := rt.Eval(ctx, `({ greet(who) { return "hi " + who } })`, WithFilename("obj.js"))
	require.NoError(t, err)
	msg, err := obj.InvokeAs[string](ctx, "greet", "alice")
	require.NoError(t, err)
	assert.Equal(t, "hi alice", msg)
	obj.Free()

	// LeakCheck ensures EvalAs/CallAs/InvokeAs free all intermediate values.
	assert.NoError(t, rt.Close())
}

func TestJsFuncToGoContextAndStructReturn(t *testing.T) {
	t.Run("StructAndSliceReturn", func(t *testing.T) {
		rt, err := New(WithLeakCheck())
		require.NoError(t, err)

		type User struct {
			ID   int      `json:"id"`
			Name string   `json:"name"`
			Tags []string `json:"tags"`
		}

		fnVal, err := rt.Eval(context.Background(), `
			(id, name) => ({ id, name: name.toUpperCase(), tags: ["a", "b"] })
		`, WithFilename("user.js"),
		)
		require.NoError(t, err)
		defer fnVal.Free()

		makeUser, err := fnVal.As[func(context.Context, int, string) (User, error)]()
		require.NoError(t, err)

		u, err := makeUser(context.Background(), 42, "alice")
		require.NoError(t, err)
		assert.Equal(t, User{ID: 42, Name: "ALICE", Tags: []string{"a", "b"}}, u)

		fnVal.Free()
		// Close without leak error (the bound JS fn clone is freed by GC/Close).
		_ = rt.Close()
	})

	t.Run("ContextCancellation", func(t *testing.T) {
		rt, err := New()
		require.NoError(t, err)
		defer rt.Close()

		fnVal, err := rt.Eval(context.Background(), `() => { for (;;) {} }`, WithFilename("spin.js"))
		require.NoError(t, err)
		defer fnVal.Free()

		spin, err := fnVal.As[func(context.Context) error]()
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		err = spin(ctx)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestPoolOptionsAndDoAs(t *testing.T) {
	t.Run("ErrPoolClosed", func(t *testing.T) {
		pool, err := NewPool(2, WithMaxActive(2))
		require.NoError(t, err)
		require.NoError(t, pool.Close())
		require.NoError(t, pool.Close()) // idempotent

		err = pool.Do(context.Background(), func(context.Context, *Runtime) error { return nil })
		assert.ErrorIs(t, err, ErrPoolClosed)
	})

	t.Run("WithMaxActiveAndDoAs", func(t *testing.T) {
		const maxActive = 2
		pool, err := NewPool(maxActive, WithMaxActive(maxActive))
		require.NoError(t, err)
		defer pool.Close()

		var active, peak atomic.Int32
		var wg sync.WaitGroup

		for i := range 8 {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()

				got, err := pool.DoAs[int](context.Background(), func(ctx context.Context, rt *Runtime) (int, error) {
					cur := active.Add(1)
					for {
						prev := peak.Load()
						if cur <= prev || peak.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(15 * time.Millisecond)
					defer active.Add(-1)

					return rt.EvalAs[int](ctx, `1 + 1`, WithFilename("n.js"))
				})
				assert.NoError(t, err)
				assert.Equal(t, 2, got)
			}(i)
		}

		wg.Wait()
		assert.LessOrEqual(t, peak.Load(), int32(maxActive))
	})

	t.Run("WithMaxActiveWaitCanceled", func(t *testing.T) {
		pool, err := NewPool(1, WithMaxActive(1))
		require.NoError(t, err)
		defer pool.Close()

		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)

		go func() {
			done <- pool.Do(context.Background(), func(context.Context, *Runtime) error {
				close(entered)
				<-release

				return nil
			})
		}()

		<-entered

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		err = pool.Do(ctx, func(context.Context, *Runtime) error { return nil })
		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)

		close(release)
		assert.NoError(t, <-done)
	})
}

func TestRuntimeGCAndMemoryUsage(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)

	before := rt.MemoryUsage()
	assert.Greater(t, before.MallocSize, int64(0))
	assert.Greater(t, before.ObjectCount, int64(0))

	_, err = rt.EvalAs[int](context.Background(), `
		(() => {
			let a = [];
			for (let i = 0; i < 2000; i++) a.push({ i, s: "item-" + i });
			return a.length;
		})()
	`, WithFilename("alloc.js"),
	)
	require.NoError(t, err)

	rt.GC()
	after := rt.MemoryUsage()
	assert.Greater(t, after.MallocSize, int64(0))

	require.NoError(t, rt.Close())

	// Safe no-ops after Close.
	assert.NotPanics(t, rt.GC)
	assert.Equal(t, MemoryUsage{}, rt.MemoryUsage())
}

func TestNewErrorNil(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)

	v := rt.NewError(nil)
	assert.True(t, v.IsError())
	v.Free()

	assert.NoError(t, rt.Close())
}

func TestConfigModuleLoader(t *testing.T) {
	t.Run("CustomModulesAndTransform", func(t *testing.T) {
		modules := map[string]string{
			"virtual:math":  `export const double = (x) => x * 2;`,
			"virtual:entry": `import { double } from "virtual:math"; export default double(21);`,
		}

		type ctxKey struct{}
		var sawCtxVal string

		rt, err := New(WithLeakCheck(), WithModuleLoader(func(ctx context.Context, name string) (string, error) {
			if v, ok := ctx.Value(ctxKey{}).(string); ok {
				sawCtxVal = v
			}
			src, ok := modules[name]
			if !ok {
				return "", fs.ErrNotExist
			}

			return src, nil
		}), WithTransform(func(name, src string) (string, error) {
			return strings.ReplaceAll(src, "21", "22"), nil
		}),
		)
		require.NoError(t, err)

		ctx := context.WithValue(context.Background(), ctxKey{}, "req-1")
		got, err := rt.EvalAs[int](ctx, `
			import answer from "virtual:entry";
			export default answer;
		`, WithFilename("main.js"), WithModule())
		require.NoError(t, err)
		assert.Equal(t, 44, got)
		assert.Equal(t, "req-1", sawCtxVal)

		assert.NoError(t, rt.Close())
	})

	t.Run("FallbackToCWD", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "disk.js"), []byte(`export const fromDisk = 99;`), 0o644))

		rt, err := New(WithLeakCheck(), WithModuleLoader(func(_ context.Context, name string) (string, error) {
			if name == "mem:val" {
				return `export const fromMem = 1;`, nil
			}

			return "", fs.ErrNotExist
		}), WithDir(dir),
		)
		require.NoError(t, err)

		got, err := rt.EvalAs[int](context.Background(), `
			import { fromMem } from "mem:val";
			import { fromDisk } from "./disk.js";
			export default fromMem + fromDisk;
		`, WithFilename("main.js"), WithModule())
		require.NoError(t, err)
		assert.Equal(t, 100, got)
		assert.NoError(t, rt.Close())
	})

	t.Run("ErrorAndPanic", func(t *testing.T) {
		rt, err := New(WithLeakCheck(), WithModuleLoader(func(_ context.Context, name string) (string, error) {
			if name == "boom" {
				panic("loader panic")
			}

			return "", errors.New("denied: " + name)
		}),
		)
		require.NoError(t, err)

		_, err = rt.Eval(context.Background(), `import "secret";`, WithFilename("main.js"), WithModule())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "denied: secret")

		_, err = rt.Eval(context.Background(), `import "boom";`, WithFilename("main2.js"), WithModule())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "loader panic")

		assert.NoError(t, rt.Close())
	})
}

func TestBulkRopesKeysAndDeepTracker(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)
	ctx := context.Background()

	// String ropes created by concatenation must convert cleanly in bulk.
	got, err := rt.EvalAs[map[string]string](ctx, `
		(() => {
			const a = "hello-".repeat(20);
			const b = "world-".repeat(20);
			return { joined: a + b, empty: "", unicode: "안녕" + "🚀" };
		})()
	`, WithFilename("rope.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("hello-", 20)+strings.Repeat("world-", 20), got["joined"])
	assert.Equal(t, "", got["empty"])
	assert.Equal(t, "안녕🚀", got["unicode"])

	// Value.Keys single-call bulk path including UTF-8 keys.
	obj, err := rt.Eval(ctx, `({ a: 1, "한글": 2, "🚀": 3 })`, WithFilename("keys.js"))
	require.NoError(t, err)
	keys, err := obj.Keys()
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "한글", "🚀"}, keys)
	obj.Free()

	// convTracker promotion beyond inline depth 8, plus cycle detection at depth > 8.
	type node struct {
		Val  int   `json:"val"`
		Next *node `json:"next"`
	}
	head := &node{Val: 0}
	cur := head
	for i := 1; i <= 12; i++ {
		cur.Next = &node{Val: i}
		cur = cur.Next
	}
	v, err := rt.ToValue(head)
	require.NoError(t, err)
	v.Free()

	// Cycle at depth 12 must still be detected after map promotion.
	cur.Next = head
	_, err = rt.ToValue(head)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "recursive pointer")

	assert.NoError(t, rt.Close())
}

func TestFastFuncToJSPaths(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, rt.Set("addInt", func(a, b int) int { return a + b }))
	require.NoError(t, rt.Set("addIntErr", func(a, b int) (int, error) {
		if b == 0 {
			return 0, errors.New("zero")
		}

		return a / b, nil
	}))
	require.NoError(t, rt.Set("echo", func(s string) string { return s + "!" }))
	require.NoError(t, rt.Set("ctxEcho", func(c context.Context, s string) (string, error) {
		if c == nil {
			return "", errors.New("nil ctx")
		}

		return "ok:" + s, nil
	}))
	var nilFn func(int, int) int
	require.NoError(t, rt.Set("nilFn", nilFn))

	n, err := rt.EvalAs[int](ctx, `addInt(20, 22) + addInt(5)`, WithFilename("f1.js")) // missing 2nd arg -> 0
	require.NoError(t, err)
	assert.Equal(t, 47, n)

	_, err = rt.Eval(ctx, `addInt("not-a-number", 1)`, WithFilename("f2.js"))
	require.Error(t, err)

	_, err = rt.Eval(ctx, `addIntErr(10, 0)`, WithFilename("f3.js"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "zero")

	s, err := rt.EvalAs[string](ctx, `echo("hi") + " " + ctxEcho("go")`, WithFilename("f4.js"))
	require.NoError(t, err)
	assert.Equal(t, "hi! ok:go", s)

	isNull, err := rt.EvalAs[bool](ctx, `nilFn === null`, WithFilename("f5.js"))
	require.NoError(t, err)
	assert.True(t, isNull)

	assert.NoError(t, rt.Close())
}
