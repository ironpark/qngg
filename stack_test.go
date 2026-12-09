package qngg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
