package qngg

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
			assert.Contains(t, v.Origin, "leak_test.go")
			assert.Contains(t, v.Origin, "TestLeakCheck")
			assert.Contains(t, v.Stack, "leak_test.go")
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
