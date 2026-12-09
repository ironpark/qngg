package qngg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
