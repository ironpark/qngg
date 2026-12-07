package qngg

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const timeoutForTest = 100 * time.Millisecond

func TestInterrupt(t *testing.T) {
	bg := context.Background()

	t.Run("DeadlineStopsInfiniteLoop", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()

		start := time.Now()
		_, err := rt.Eval(ctx, "loop.js", `for (;;) {}`)
		require.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 5*time.Second)

		// The interrupted runtime refuses further work, but can be closed.
		_, err = rt.Eval(bg, "next.js", `1 + 1`)
		require.ErrorIs(t, err, ErrInterrupted)
		assert.NoError(t, rt.Close())
	})

	t.Run("CancelStopsInfiniteLoop", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithCancelCause(bg)
		cause := errors.New("stop")
		time.AfterFunc(timeoutForTest, func() { cancel(cause) })

		_, err := rt.Eval(ctx, "loop.js", `for (;;) {}`)
		require.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, err, cause)
	})

	t.Run("DoneContextIsCheckedFirst", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithCancel(bg)
		cancel()

		_, err := rt.Eval(ctx, "test.js", `1`)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrInterrupted, "nothing ran, so the runtime is still usable")
		assert.Equal(t, int32(1), evalInt(t, rt, "1"))
	})

	t.Run("EachCallHasItsOwnContext", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		for range 3 {
			ctx, cancel := context.WithTimeout(bg, 200*time.Millisecond)
			v, err := rt.Eval(ctx, "busy.js", `{ const end = Date.now() + 60; while (Date.now() < end) {} } 42`)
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
		_, err := rt.Eval(ctx, "slow.js", `slow(); for (let i = 0; i < 1e6; i++) {}`)
		require.ErrorIs(t, err, ErrInterrupted)
	})

	t.Run("GoFunctionsSeeTheCallContext", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		type key struct{}
		noErr(rt.Set("fromCtx", func(ctx context.Context) string { return ctx.Value(key{}).(string) }))

		ctx := context.WithValue(bg, key{}, "hello")
		v, err := rt.Eval(ctx, "test.js", `fromCtx()`)
		require.NoError(t, err)
		defer v.Free()
		assert.Equal(t, "hello", v.String())
	})

	t.Run("OtherRuntimesKeepRunning", func(t *testing.T) {
		victim, _ := setupRuntime(t)
		other, _ := setupRuntime(t)

		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()
		_, err := victim.Eval(ctx, "loop.js", `for (;;) {}`)
		require.ErrorIs(t, err, ErrInterrupted)
		assert.Equal(t, int32(3), evalInt(t, other, "1 + 2"))
	})

	t.Run("CallAndAwaitAreInterruptible", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		fn := must(rt.Eval(bg, "fn.js", `(() => { for (;;) {} })`))
		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()
		_, err := fn.Call(ctx, nil)
		require.ErrorIs(t, err, ErrInterrupted)
	})

	t.Run("DisableInterruption", func(t *testing.T) {
		rt := must(New(Config{DisableInterruption: true}))
		defer rt.Close()

		ctx, cancel := context.WithTimeout(bg, time.Hour)
		defer cancel()
		v, err := rt.Eval(ctx, "test.js", `6 * 7`)
		require.NoError(t, err)
		defer v.Free()
		assert.Equal(t, int32(42), v.Int32())
	})

	t.Run("RegExpReDoSStopped", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()

		start := time.Now()
		_, err := rt.Eval(ctx, "redos.js", `/(a+)+$/.test("a".repeat(40) + "!")`)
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
		_, err := rt.Eval(ctx, "scan.js", `
			let p = "abcdefghij";
			for (let i = 0; i < 19; i++) p += p;
			for (let k = 0; k < 500; k++) p.indexOf("zz");`)
		require.ErrorIs(t, err, ErrInterrupted)
		assert.Less(t, time.Since(start), 3*time.Second, "unpatched, it takes most of a minute")
	})

	// The interrupt of a promise job ends the Eval awaiting the promise
	// rather than being reported on Stderr and dropped.
	t.Run("PromiseJobIsInterrupted", func(t *testing.T) {
		var stderr bytes.Buffer
		rt := must(New(Config{Stderr: &stderr}))
		defer rt.Close()

		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()

		_, err := rt.Eval(ctx, "job.js", `(async () => { await null; for (;;) {} })()`)
		require.ErrorIs(t, err, ErrInterrupted)
		assert.Empty(t, stderr.String())
	})

	t.Run("StrictInterruption", func(t *testing.T) {
		rt := must(New(Config{StrictInterruption: true}))
		defer rt.Close()

		ctx, cancel := context.WithTimeout(bg, timeoutForTest)
		defer cancel()

		_, err := rt.Eval(ctx, "strict.js", `for (;;) {}`)
		require.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("MutuallyExclusiveInterruptFlags", func(t *testing.T) {
		_, err := New(Config{DisableInterruption: true, StrictInterruption: true})
		require.Error(t, err)
	})

	t.Run("CanceledPriorContextDoesNotPoisonBackgroundCall", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		ctx, cancel := context.WithTimeout(bg, time.Second)
		v := must(rt.Eval(ctx, "ok.js", `1 + 2`))
		v.Free()
		cancel()
		time.Sleep(10 * time.Millisecond)

		assert.Equal(t, int32(7), evalInt(t, rt, `3 + 4`))
	})
}
