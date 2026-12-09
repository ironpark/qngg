package qngg_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
