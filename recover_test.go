package qngg

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failures are the ways a call can leave a runtime dead, each with the
// config that makes it possible.
var failures = []struct {
	name string
	opts []Option
	run  func(t *testing.T, rt *Runtime) error
	want error
}{
	{"Interrupt", nil, runForever, ErrInterrupted},
	{"StrictInterrupt", []Option{WithInterruption(InterruptStrict)}, runForever, ErrInterrupted},
	{"Trap", []Option{WithMaxStackSize(64 << 20)}, func(_ *testing.T, rt *Runtime) error {
		_, err := rt.Eval(context.Background(), "JSON.parse('['.repeat(1e6) + ']'.repeat(1e6))", WithFilename("trap.js"))

		return err
	}, ErrWasmTrap},
	{"NestedTrap", []Option{WithMaxStackSize(64 << 20)}, func(t *testing.T, rt *Runtime) error {
		t.Helper()
		require.NoError(t, rt.SetFunc("parseInGo", func(c *FunctionCall) (*Value, error) {
			v, err := rt.Eval(c.Context(), "JSON.parse('['.repeat(1e6) + ']'.repeat(1e6))", WithFilename("inner.js"))

			return v, err
		}))

		_, err := rt.Eval(context.Background(), "parseInGo(); 1", WithFilename("outer.js"))

		return err
	}, ErrWasmTrap},
}

func runForever(_ *testing.T, rt *Runtime) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := rt.Eval(ctx, "for (;;) {}", WithFilename("loop.js"))

	return err
}

// recursionDepth is a recursion every runtime must reach: the default
// depth test's, which fails if the stack pointer is left lowered.
var recursionDepth = int32(defaultMaxStackSize / 400)

const recurse = "function f(n){ return n === 0 ? 0 : 1 + f(n - 1); } f(%d)"

func TestRestoreRecoversDeadRuntime(t *testing.T) {
	base := must(New())
	defer base.Close()

	_, err := base.Eval(context.Background(), "globalThis.answer = 42", WithFilename("lib.js"))
	require.NoError(t, err)

	snap := must(base.Snapshot())

	for _, f := range failures {
		t.Run(f.name, func(t *testing.T) {
			rt := must(snap.New(f.opts...))
			defer rt.Close()

			require.ErrorIs(t, f.run(t, rt), f.want)

			_, err := rt.Eval(context.Background(), "1", WithFilename("after.js"))
			require.ErrorIs(t, err, f.want, "the runtime is dead until restored")

			require.ErrorIs(t, rt.Restore(&Snapshot{}), f.want, "an empty snapshot cannot recover it")
			_, err = rt.Eval(context.Background(), "1", WithFilename("after.js"))
			require.ErrorIs(t, err, f.want, "a failed Restore leaves it dead")

			require.NoError(t, rt.Restore(snap))
			assert.Equal(t, int32(42), evalInt(t, rt, "answer"))
			assert.Equal(t, recursionDepth, evalInt(t, rt, fmt.Sprintf(recurse, recursionDepth)),
				"the whole stack is available again")

			// A deadline still interrupts the restored runtime, which a
			// further Restore recovers again.
			require.ErrorIs(t, runForever(t, rt), ErrInterrupted)
			require.NoError(t, rt.Restore(snap))
			assert.Equal(t, int32(42), evalInt(t, rt, "answer"))
		})
	}

	t.Run("Repeated", func(t *testing.T) {
		rt := must(snap.New(WithMaxStackSize(64 << 20)))
		defer rt.Close()

		for i := range 100 {
			_, err := rt.Eval(context.Background(), "JSON.parse('['.repeat(1e6) + ']'.repeat(1e6))", WithFilename("trap.js"))
			require.ErrorIs(t, err, ErrWasmTrap, "cycle %d", i)
			require.NoError(t, rt.Restore(snap), "cycle %d", i)
		}

		assert.Equal(t, recursionDepth, evalInt(t, rt, fmt.Sprintf(recurse, recursionDepth)))
	})
}

func TestPoolReusesDeadRuntimes(t *testing.T) {
	base := must(New())
	defer base.Close()

	snap := must(base.Snapshot())

	for _, reset := range []bool{true, false} {
		t.Run(fmt.Sprint("SnapshotReset=", reset), func(t *testing.T) {
			opts := []PoolOption{WithRuntimeOptions(WithSnapshot(snap))}
			if reset {
				opts = append(opts, WithSnapshotReset())
			}

			pool := must(NewPool(1, opts...))
			defer pool.Close()

			var first, second *Runtime

			err := pool.Do(context.Background(), func(_ context.Context, rt *Runtime) error {
				first = rt

				return runForever(t, rt)
			})
			require.ErrorIs(t, err, ErrInterrupted)

			require.NoError(t, pool.Do(context.Background(), func(ctx context.Context, rt *Runtime) error {
				second = rt
				_, err := rt.Eval(ctx, "1", WithFilename("ok.js"))

				return err
			}))

			if reset {
				assert.Same(t, first, second, "a snapshot-reset pool restores the runtime")
			} else {
				assert.NotSame(t, first, second, "a pool without snapshot reset discards it")
			}
		})
	}
}

func TestSnapshotLeavesOutUnusedStack(t *testing.T) {
	rt := must(New())
	defer rt.Close()

	require.NotNil(t, rt.stack.pointer, "qjs.wasm exports its stack")

	snap := must(rt.Snapshot())
	assert.Equal(t, rt.stack.low, snap.holeLow)
	assert.Equal(t, rt.stack.high, snap.holeHigh, "between calls the stack pointer is at the top")
	assert.Equal(t, int(snap.pages*wasmPageSize)-int(snap.holeHigh-snap.holeLow), snap.Size())

	// Restoring in place zeroes the stack a workload used.
	assert.Equal(t, recursionDepth, evalInt(t, rt, fmt.Sprintf(recurse, recursionDepth)))

	stack := func() []byte { return rt.mem.mem.UnsafeData(rt.store)[snap.holeLow:snap.holeHigh] }
	assert.NotEqual(t, make([]byte, len(stack())), stack())

	require.NoError(t, rt.Restore(snap))
	assert.Equal(t, make([]byte, len(stack())), stack())
	assert.Equal(t, recursionDepth, evalInt(t, rt, fmt.Sprintf(recurse, recursionDepth)))
}

// Restore resets the stack pointer and nothing else outside linear memory:
// qjs.wasm must have no other mutable global, which a trap could leave
// changed.
func TestQJSWasmHasOneMutableGlobal(t *testing.T) {
	var mutable []int

	forEachSection(t, wasmBytes, func(id byte, body []byte) {
		if id != 6 { // global section
			return
		}

		n, i := binary.Uvarint(body)
		for g := range n {
			if body[i+1] == 1 {
				mutable = append(mutable, int(g))
			}

			// The init expression: a constant (whose LEB128 operand
			// Uvarint can skip) or global.get, then end.
			i += 3
			_, k := binary.Uvarint(body[i:])
			i += k
			require.Equal(t, byte(0x0b), body[i], "global %d: init expression", g)
			i++
		}
	})

	assert.Len(t, mutable, 1, "mutable globals")
}

func forEachSection(t *testing.T, wasm []byte, fn func(id byte, body []byte)) {
	t.Helper()

	for i := 8; i < len(wasm); {
		id := wasm[i]
		size, n := binary.Uvarint(wasm[i+1:])
		require.Positive(t, n)

		start := i + 1 + n
		fn(id, wasm[start:start+int(size)])
		i = start + int(size)
	}
}
