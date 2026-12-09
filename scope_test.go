package qngg

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
