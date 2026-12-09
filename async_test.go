package qngg

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// asyncCtx bounds a test that would otherwise hang if the event loop did
// not wait for, or did not settle, async Go calls.
func asyncCtx(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	return ctx
}

func evalAsync(t *testing.T, rt *Runtime, code string) *Value {
	t.Helper()

	v, err := rt.Eval(asyncCtx(t), code, WithFilename("async.js"), WithTopLevelAwait())
	require.NoError(t, err)
	t.Cleanup(v.Free)

	return v
}

func TestAsync(t *testing.T) {
	t.Run("ReturnsPromise", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("double", Async(func(n int) int { return n * 2 })))

		assert.True(t, evalAsync(t, rt, `double(21) instanceof Promise`).Bool())
		assert.Equal(t, int32(42), evalAsync(t, rt, `await double(21)`).Int32())
	})

	t.Run("CallsRunConcurrently", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		// Each call waits for the other to start: run one after the other,
		// they would never finish.
		const calls = 3
		var started sync.WaitGroup
		started.Add(calls)
		noErr(rt.Set("meet", Async(func(ctx context.Context, i int) (int, error) {
			started.Done()

			met := make(chan struct{})
			go func() { started.Wait(); close(met) }()

			select {
			case <-met:
				return i, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		})))

		v := evalAsync(t, rt, `(await Promise.all([meet(1), meet(2), meet(3)])).join()`)
		assert.Equal(t, "1,2,3", v.String())
	})

	t.Run("TimersRunWhileWaiting", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		release := make(chan struct{})
		noErr(rt.Set("release", func() { close(release) }))
		noErr(rt.Set("wait", Async(func(ctx context.Context) (string, error) {
			select {
			case <-release:
				return "released", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		})))

		v := evalAsync(t, rt, `
			let ticks = 0;
			const id = setInterval(() => {
				if (++ticks === 3) {
					clearInterval(id);
					release();
				}
			}, 1);
			const result = await wait();
			result + ' after ' + ticks;
		`)
		assert.Equal(t, "released after 3", v.String())
	})

	t.Run("Results", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		type point struct {
			X int `json:"x"`
			Y int `json:"y"`
		}

		noErr(rt.Set("point", Async(func(x, y int) point { return point{x, y} })))
		noErr(rt.Set("pair", Async(func() (string, int, error) { return "a", 1, nil })))
		noErr(rt.Set("nothing", Async(func() {})))

		assert.Equal(t, `{"x":1,"y":2}`, evalAsync(t, rt, `JSON.stringify(await point(1, 2))`).String())
		assert.Equal(t, `["a",1]`, evalAsync(t, rt, `JSON.stringify(await pair())`).String())
		assert.True(t, evalAsync(t, rt, `await nothing()`).IsUndefined())
	})

	t.Run("ErrorRejects", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("fail", Async(func() (int, error) { return 0, errors.New("boom") })))

		v := evalAsync(t, rt, `
			try { await fail(); 'resolved' } catch (e) { (e instanceof Error) + ' ' + e.message }
		`)
		assert.Equal(t, "true boom", v.String())

		_, err := rt.Eval(asyncCtx(t), `await fail()`, WithFilename("async.js"), WithTopLevelAwait())
		assert.ErrorContains(t, err, "boom")
	})

	t.Run("PanicRejects", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("explode", Async(func() int { panic("kaboom") })))

		v := evalAsync(t, rt, `try { await explode() } catch (e) { e.message }`)
		assert.Contains(t, v.String(), "kaboom")
	})

	t.Run("BadArgumentsReject", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("square", Async(func(n int) int { return n * n })))

		v := evalAsync(t, rt, `
			let p;
			try { p = square('not a number') } catch { 'threw' }
			p instanceof Promise ? await p.then(() => 'resolved', () => 'rejected') : p;
		`)
		assert.Equal(t, "rejected", v.String())
	})

	t.Run("ReceivesCallContext", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		type key struct{}
		noErr(rt.Set("fromContext", Async(func(ctx context.Context) any { return ctx.Value(key{}) })))

		ctx := context.WithValue(asyncCtx(t), key{}, "value")
		v, err := rt.Eval(ctx, `await fromContext()`, WithFilename("async.js"), WithTopLevelAwait())
		require.NoError(t, err)
		defer v.Free()
		assert.Equal(t, "value", v.String())
	})

	t.Run("EvalWaitsForUnawaitedCalls", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("slow", Async(func() string {
			time.Sleep(20 * time.Millisecond)

			return "done"
		})))

		evalAsync(t, rt, `globalThis.result = 'pending'; slow().then(v => { result = v })`)
		assert.Equal(t, "done", evalAsync(t, rt, `result`).String())
	})

	t.Run("Await", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("later", Async(func(s string) string {
			time.Sleep(5 * time.Millisecond)

			return s + "!"
		})))

		fn := evalAsync(t, rt, `(s) => later(s).then(v => v + '?')`)
		p := must(fn.Call(asyncCtx(t), nil, "hi"))
		defer p.Free()

		v := must(p.Await(asyncCtx(t)))
		defer v.Free()
		assert.Equal(t, "hi!?", v.String())
	})

	t.Run("CancelInterrupts", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		stopped := make(chan error, 1)
		noErr(rt.Set("forever", Async(func(ctx context.Context) error {
			<-ctx.Done()
			stopped <- ctx.Err()

			return ctx.Err()
		})))

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err := rt.Eval(ctx, `await forever()`, WithFilename("async.js"), WithTopLevelAwait())
		require.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, <-stopped, context.DeadlineExceeded)

		_, err = rt.Eval(context.Background(), `1`, WithFilename("next.js"))
		assert.ErrorIs(t, err, ErrInterrupted)
	})

	t.Run("InvalidParameters", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		assert.ErrorContains(t, rt.Set("f", Async(func(*Value) {})), "runtime's goroutine")
		assert.ErrorContains(t, rt.Set("f", Async(func(func()) {})), "runtime's goroutine")
		assert.Error(t, rt.Set("f", Async(42)))

		var nilFunc func()
		v := must(rt.ToValue(Async(nilFunc)))
		defer v.Free()
		assert.True(t, v.IsNull())
	})

	t.Run("InStructs", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("api", map[string]any{
			"upper": Async(func(s string) string { return s + s }),
		}))

		assert.Equal(t, "abab", evalAsync(t, rt, `await api.upper('ab')`).String())
	})
}

func TestNewPromise(t *testing.T) {
	t.Run("ResolveFromGoroutine", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.SetFunc("fetch", func(call *FunctionCall) (*Value, error) {
			name := call.Arg(0).String()
			p, res := call.Runtime().NewPromise()

			go func() {
				time.Sleep(5 * time.Millisecond)
				res.Resolve(map[string]any{"name": name, "size": 3})
			}()

			return p, nil
		}))

		v := evalAsync(t, rt, `const r = await fetch('a.txt'); r.name + ':' + r.size`)
		assert.Equal(t, "a.txt:3", v.String())
	})

	t.Run("Reject", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		p, res := rt.NewPromise()
		defer p.Free()
		go res.Reject(&Error{Name: "RangeError", Message: "out of range"})

		_, err := p.Await(asyncCtx(t))

		var jsErr *Error
		require.ErrorAs(t, err, &jsErr)
		assert.Equal(t, "RangeError", jsErr.Name)
		assert.Equal(t, "out of range", jsErr.Message)
	})

	t.Run("RejectNil", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.SetFunc("rejectNil", func(call *FunctionCall) (*Value, error) {
			p, res := call.Runtime().NewPromise()
			go res.Reject(nil)

			return p, nil
		}))

		v := evalAsync(t, rt, `await rejectNil().then(() => 'resolved', e => typeof e)`)
		assert.Equal(t, "undefined", v.String())
	})

	t.Run("FirstSettlementWins", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		p, res := rt.NewPromise()
		defer p.Free()
		res.Resolve("first")
		res.Resolve("second")
		res.Reject(errors.New("third"))

		v := must(p.Await(asyncCtx(t)))
		defer v.Free()
		assert.Equal(t, "first", v.String())
	})

	t.Run("UnconvertibleValueRejects", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		type node struct{ Next *node }
		cycle := &node{}
		cycle.Next = cycle

		p, res := rt.NewPromise()
		defer p.Free()
		res.Resolve(cycle)

		_, err := p.Await(asyncCtx(t))
		assert.Error(t, err)
	})

	t.Run("CollectedResolverRejects", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		p, _ := rt.NewPromise()
		defer p.Free()
		runtime.GC()

		_, err := p.Await(asyncCtx(t))
		assert.ErrorContains(t, err, "garbage collected")
	})

	t.Run("AfterClose", func(t *testing.T) {
		rt := must(New())

		p, res := rt.NewPromise()
		p.Free()
		noErr(rt.Close())

		assert.NotPanics(t, func() { res.Resolve(1) })
	})
}

func TestEventLoop(t *testing.T) {
	t.Run("UnsettleablePromiseFails", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		start := time.Now()
		_, err := rt.Eval(asyncCtx(t), `await new Promise(() => {})`, WithFilename("never.js"), WithTopLevelAwait())
		assert.ErrorContains(t, err, "can never settle")
		assert.Less(t, time.Since(start), time.Second)

		// The runtime is still usable.
		assert.Equal(t, int32(2), evalInt(t, rt, `1 + 1`))
	})

	t.Run("CancelEndsTimerWait", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := rt.Eval(ctx, `await new Promise(r => setTimeout(r, 60000))`, WithFilename("timer.js"), WithTopLevelAwait())
		require.ErrorIs(t, err, ErrInterrupted)
		assert.Less(t, time.Since(start), 5*time.Second)
	})

	t.Run("JobsRunBeforeTimers", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		// A pending timer must not delay the jobs of the awaited promise.
		start := time.Now()
		v := evalAsync(t, rt, `
			const id = setTimeout(() => {}, 2000);
			let n = 0;
			for (let i = 0; i < 100; i++) await null, n++;
			clearTimeout(id);
			n;
		`)
		assert.Equal(t, int32(100), v.Int32())
		assert.Less(t, time.Since(start), time.Second)
	})

	t.Run("ThrowingTimerFailsEval", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		_, err := rt.Eval(asyncCtx(t), `setTimeout(() => { throw new Error('in timer') }, 1)`, WithFilename("timer.js"))
		assert.ErrorContains(t, err, "in timer")
	})
}
