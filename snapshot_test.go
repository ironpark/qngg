package qngg_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotBasicAndIsolation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer base.Close()

	v, err := base.Eval(ctx, "init.js", `
		globalThis.counter = 10;
		globalThis.items = ["a", "b"];
		globalThis.add = (x) => {
			globalThis.counter += x;
			return globalThis.counter;
		};
	`)
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)
	assert.Positive(t, snap.Size())

	// Original runtime remains usable and independent from restored runtimes.
	vOrig, err := base.EvalAs[int](ctx, "orig.js", `add(5)`)
	require.NoError(t, err)
	assert.Equal(t, 15, vOrig)

	// Restore two runtimes (one via snap.New, one via qngg.New with Config.Snapshot).
	rt1, err := snap.New(qngg.Config{})
	require.NoError(t, err)
	defer rt1.Close()

	rt2, err := qngg.New(qngg.Config{Snapshot: snap})
	require.NoError(t, err)
	defer rt2.Close()

	// Mutate rt1 heavily and confirm rt2 is completely isolated.
	v1, err := rt1.EvalAs[int](ctx, "rt1.js", `items.push("c"); add(100)`)
	require.NoError(t, err)
	assert.Equal(t, 110, v1)

	len1, err := rt1.EvalAs[int](ctx, "rt1len.js", `items.length`)
	require.NoError(t, err)
	assert.Equal(t, 3, len1)

	v2, err := rt2.EvalAs[int](ctx, "rt2.js", `add(1)`)
	require.NoError(t, err)
	assert.Equal(t, 11, v2)

	len2, err := rt2.EvalAs[int](ctx, "rt2len.js", `items.length`)
	require.NoError(t, err)
	assert.Equal(t, 2, len2)
}

func TestSnapshotModulesAndGoBindings(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer base.Close()

	require.NoError(t, base.LoadModule(ctx, "math.js", `
		export function square(n) { return n * n; }
		export const VERSION = "1.0";
	`))

	v, err := base.Eval(ctx, "boot.js", `
		import { square, VERSION } from "math.js";
		globalThis.compute = (x) => ({ version: VERSION, sq: square(x), tag: hostTag(x) });
	`, qngg.AsModule())
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)

	rt, err := snap.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	// Register Go functions and ProxyValues on the restored runtime.
	require.NoError(t, rt.Set("hostTag", func(n int) string {
		return fmt.Sprintf("tag-%d", n)
	}))

	type out struct {
		Version string `json:"version"`
		Sq      int    `json:"sq"`
		Tag     string `json:"tag"`
	}

	got, err := rt.EvalAs[out](ctx, "run.js", `compute(7)`)
	require.NoError(t, err)
	assert.Equal(t, out{Version: "1.0", Sq: 49, Tag: "tag-7"}, got)

	// Modules loaded before snapshot remain importable in restored runtimes.
	got2, err := rt.EvalAs[int](ctx, "import.js", `import { square } from "math.js"; export default square(9);`, qngg.AsModule())
	require.NoError(t, err)
	assert.Equal(t, 81, got2)
}

func TestSnapshotHostCapabilitiesAndLimits(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "data.txt"), []byte("from-A"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dirB, "data.txt"), []byte("from-B"), 0o600))

	// Snapshot taken from a runtime with CWD=dirA and buffered stdout output.
	var baseOut bytes.Buffer

	base, err := qngg.New(qngg.Config{
		CWD:                 dirA,
		Stdout:              &baseOut,
		DisableInterruption: true,
	})
	require.NoError(t, err)
	defer base.Close()

	// Exercise preopen + un-newlined buffered stdout before snapshotting.
	vA, err := base.EvalAs[string](ctx, "pre.js", `
		import * as std from "qjs:std";
		globalThis.readData = () => std.loadFile("/data.txt");
		std.out.puts("boot-no-newline");
		export default globalThis.readData();
	`, qngg.AsModule())
	require.NoError(t, err)
	assert.Equal(t, "from-A", vA)

	snap, err := base.Snapshot()
	require.NoError(t, err)
	assert.Equal(t, "boot-no-newline", baseOut.String())

	// Restore into a runtime with CWD=dirB, its own Stdout, and interruption enabled.
	var outB bytes.Buffer

	rtB, err := snap.New(qngg.Config{
		CWD:                 dirB,
		Stdout:              &outB,
		DisableInterruption: false,
	})
	require.NoError(t, err)
	defer rtB.Close()

	gotB, err := rtB.EvalAs[string](ctx, "readB.js", `console.log("hello-B"); readData()`)
	require.NoError(t, err)
	assert.Equal(t, "from-B", gotB)
	assert.Equal(t, "hello-B\n", outB.String())

	// Verify interruption works even when snapshot was taken with DisableInterruption: true.
	timeoutCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()

	_, err = rtB.Eval(timeoutCtx, "loop.js", `for (;;) {}`)
	require.ErrorIs(t, err, qngg.ErrInterrupted)

	// Restore with no filesystem: file read must fail cleanly (sandboxed).
	rtNoFS, err := snap.New(qngg.Config{})
	require.NoError(t, err)
	defer rtNoFS.Close()

	gotNil, err := rtNoFS.Eval(ctx, "nofs.js", `readData()`)
	require.NoError(t, err)
	assert.True(t, gotNil.IsNull())
	gotNil.Free()

	// Restore with a tight MemoryLimit applied after restore.
	rtSmall, err := snap.New(qngg.Config{MemoryLimit: 2 << 20})
	require.NoError(t, err)
	defer rtSmall.Close()

	_, err = rtSmall.Eval(ctx, "oom.js", `const a = []; for (let i = 0; i < 1000000; i++) a.push("x".repeat(64));`)
	require.Error(t, err)
}

func TestSnapshotLargeHeapAndMemoryGrowth(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer base.Close()

	// Allocate several megabytes so wasm memory grows well past initial pages.
	v, err := base.Eval(ctx, "big.js", `
		globalThis.bigBuf = new Uint8Array(4 * 1024 * 1024);
		for (let i = 0; i < globalThis.bigBuf.length; i += 4096) {
			globalThis.bigBuf[i] = (i / 4096) & 255;
		}
		globalThis.checksum = () => {
			let s = 0;
			for (let i = 0; i < globalThis.bigBuf.length; i += 4096) s += globalThis.bigBuf[i];
			return s;
		};
	`)
	require.NoError(t, err)
	v.Free()

	want, err := base.EvalAs[int](ctx, "want.js", `checksum()`)
	require.NoError(t, err)

	snap, err := base.Snapshot()
	require.NoError(t, err)
	assert.Greater(t, snap.Size(), 4<<20)

	rt, err := snap.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	got, err := rt.EvalAs[int](ctx, "check.js", `checksum()`)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	// Grow memory further after restore.
	extra, err := rt.EvalAs[int](ctx, "grow.js", `const b = new Uint8Array(2 * 1024 * 1024); b[b.length - 1] = 42; b[b.length - 1]`)
	require.NoError(t, err)
	assert.Equal(t, 42, extra)
}

func TestSnapshotConcurrentRestoreAndPool(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer base.Close()

	v, err := base.Eval(ctx, "lib.js", `
		globalThis.fib = (n) => n <= 1 ? n : fib(n - 1) + fib(n - 2);
	`)
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)

	// Concurrent direct restores from the same Snapshot.
	const workers = 8

	var wg sync.WaitGroup

	errs := make(chan error, workers)

	for i := range workers {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			rt, err := snap.New(qngg.Config{})
			if err != nil {
				errs <- err

				return
			}
			defer rt.Close()

			got, err := rt.EvalAs[int](ctx, "run.js", fmt.Sprintf(`fib(12) + %d`, id))
			if err != nil {
				errs <- err

				return
			}

			if got != 144+id {
				errs <- fmt.Errorf("worker %d: got %d, want %d", id, got, 144+id)
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	// Pool backed by Config.Snapshot with per-worker Go binding setup.
	pool, err := qngg.NewPool(4, qngg.Config{Snapshot: snap}, func(rt *qngg.Runtime) error {
		return rt.Set("scale", func(n int) int { return n * 2 })
	})
	require.NoError(t, err)
	defer pool.Close()

	got, err := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
		return rt.EvalAs[int](ctx, "pool.js", `scale(fib(10))`)
	})
	require.NoError(t, err)
	assert.Equal(t, 110, got)
}

func TestSnapshotErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("NilAndEmptySnapshot", func(t *testing.T) {
		t.Parallel()

		var nilSnap *qngg.Snapshot
		assert.Equal(t, 0, nilSnap.Size())

		_, err := nilSnap.New(qngg.Config{})
		require.Error(t, err)

		empty := &qngg.Snapshot{}
		assert.Equal(t, 0, empty.Size())

		_, err = qngg.New(qngg.Config{Snapshot: empty})
		require.Error(t, err)
	})

	t.Run("ClosedRuntime", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		require.NoError(t, rt.Close())

		_, err = rt.Snapshot()
		require.ErrorIs(t, err, qngg.ErrRuntimeClosed)
	})

	t.Run("InterruptedRuntime", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt.Close()

		tctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()

		_, err = rt.Eval(tctx, "inf.js", `for (;;) {}`)
		require.ErrorIs(t, err, qngg.ErrInterrupted)

		_, err = rt.Snapshot()
		require.ErrorIs(t, err, qngg.ErrInterrupted)
	})

	t.Run("WhileExecuting", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt.Close()

		var snapErr error

		require.NoError(t, rt.Set("takeSnap", func() {
			_, snapErr = rt.Snapshot()
		}))

		v, err := rt.Eval(ctx, "reenter.js", `takeSnap()`)
		require.NoError(t, err)
		v.Free()
		require.Error(t, snapErr)
		assert.Contains(t, snapErr.Error(), "executing")
	})

	t.Run("WithRegisteredGoFunction", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt.Close()

		require.NoError(t, rt.Set("fn", func() int { return 1 }))

		_, err = rt.Snapshot()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Go functions")

		// Removing the reference lets Snapshot's GC collect it and succeed.
		v, err := rt.Eval(ctx, "clear.js", `delete globalThis.fn;`)
		require.NoError(t, err)
		v.Free()

		snap, err := rt.Snapshot()
		require.NoError(t, err)
		assert.Positive(t, snap.Size())
	})

	t.Run("WithPendingAsyncPromise", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt.Close()

		p, res := rt.NewPromise()
		defer p.Free()
		defer res.Reject(errors.New("cleanup"))

		_, err = rt.Snapshot()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pending async")
	})
}

func TestSnapshotRestoreInPlace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer base.Close()

	v, err := base.Eval(ctx, "init.js", `
		globalThis.counter = 10;
		globalThis.bump = (n) => { globalThis.counter += n; return globalThis.counter; };
	`)
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)

	var out bytes.Buffer

	rt, err := snap.New(qngg.Config{Stdout: &out})
	require.NoError(t, err)

	// Grow memory beyond snapshot pages and leave buffered stdout before Restore.
	v, err = rt.Eval(ctx, "dirty.js", `
		import * as std from "qjs:std";
		globalThis.big = new Uint8Array(3 * 1024 * 1024);
		globalThis.big.fill(0xAB);
		std.out.puts("before-restore;");
		export default bump(90);
	`, qngg.AsModule())
	require.NoError(t, err)
	assert.Equal(t, int32(100), v.Int32())
	v.Free()

	require.NoError(t, rt.Set("hostFn", func() int { return 99 }))

	// Restore in place: state, globals, and Go bindings reset cleanly; stdout flushed.
	require.NoError(t, rt.Restore(snap))
	assert.Equal(t, "before-restore;", out.String())

	got, err := rt.EvalAs[int](ctx, "clean.js", `typeof hostFn === "undefined" && typeof big === "undefined" ? bump(5) : -1`)
	require.NoError(t, err)
	assert.Equal(t, 15, got)

	// Verify further large allocation works after restoring into a previously grown memory.
	extra, err := rt.EvalAs[int](ctx, "alloc.js", `const b = new Uint8Array(4 * 1024 * 1024); b[b.length - 1] = 77; b[b.length - 1]`)
	require.NoError(t, err)
	assert.Equal(t, 77, extra)

	// Buffered stdout written before Close must be flushed by fast Close.
	v, err = rt.Eval(ctx, "flush.js", `
		import * as std from "qjs:std";
		std.out.puts("before-close");
	`, qngg.AsModule())
	require.NoError(t, err)
	v.Free()

	require.NoError(t, rt.Close())
	assert.Equal(t, "before-restore;before-close", out.String())

	// Restore on a closed runtime returns ErrRuntimeClosed.
	require.ErrorIs(t, rt.Restore(snap), qngg.ErrRuntimeClosed)
}

func TestPoolWithSnapshotReset(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// WithSnapshotReset requires Config.Snapshot.
	_, err := qngg.NewPool(2, qngg.Config{}, nil, qngg.WithSnapshotReset())
	require.Error(t, err)

	base, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer base.Close()

	v, err := base.Eval(ctx, "init.js", `globalThis.visits = 0;`)
	require.NoError(t, err)
	v.Free()

	snap, err := base.Snapshot()
	require.NoError(t, err)

	// Pool of size 1 forces reuse of the exact same Runtime across all calls.
	pool, err := qngg.NewPool(1, qngg.Config{Snapshot: snap}, func(rt *qngg.Runtime) error {
		return rt.Set("bonus", 10)
	}, qngg.WithSnapshotReset())
	require.NoError(t, err)
	defer pool.Close()

	for i := range 5 {
		got, err := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
			return rt.EvalAs[int](ctx, "req.js", fmt.Sprintf(`
				if (globalThis.leaked) throw new Error("state leaked!");
				globalThis.leaked = "req-%d";
				globalThis.visits += 1;
				globalThis.visits + bonus;
			`, i))
		})
		require.NoError(t, err)
		assert.Equal(t, 11, got)
	}
}

func BenchmarkSnapshotRestore(b *testing.B) {
	ctx := context.Background()

	// Build a ~250 KB JS library that defines lookup tables and helper functions.
	var sb strings.Builder
	sb.WriteString("globalThis.LIB = {};\n")

	for i := range 2000 {
		fmt.Fprintf(&sb, "globalThis.LIB.fn%d = function(x) { return x * %d + %d; };\n", i, i+1, i*7)
	}

	bundle := sb.String()

	b.Run("FreshEval", func(b *testing.B) {
		for b.Loop() {
			rt, err := qngg.New(qngg.Config{})
			if err != nil {
				b.Fatal(err)
			}

			v, err := rt.Eval(ctx, "bundle.js", bundle)
			if err != nil {
				b.Fatal(err)
			}

			v.Free()

			got, err := rt.EvalAs[int](ctx, "call.js", `LIB.fn1234(10)`)
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}

			rt.Close()
		}
	})

	// Precompile bytecode once.
	bcRT, err := qngg.New(qngg.Config{})
	if err != nil {
		b.Fatal(err)
	}

	bc, err := bcRT.Compile("bundle.js", bundle)
	if err != nil {
		b.Fatal(err)
	}

	bcRT.Close()

	b.Run("BytecodeEval", func(b *testing.B) {
		for b.Loop() {
			rt, err := qngg.New(qngg.Config{})
			if err != nil {
				b.Fatal(err)
			}

			v, err := rt.EvalBytecode(ctx, bc)
			if err != nil {
				b.Fatal(err)
			}

			v.Free()

			got, err := rt.EvalAs[int](ctx, "call.js", `LIB.fn1234(10)`)
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}

			rt.Close()
		}
	})

	// Capture snapshot once.
	snapRT, err := qngg.New(qngg.Config{})
	if err != nil {
		b.Fatal(err)
	}

	v, err := snapRT.Eval(ctx, "bundle.js", bundle)
	if err != nil {
		b.Fatal(err)
	}

	v.Free()

	snap, err := snapRT.Snapshot()
	if err != nil {
		b.Fatal(err)
	}

	snapRT.Close()
	b.Logf("bundle=%d KB, bytecode=%d KB, snapshot=%d KB", len(bundle)>>10, len(bc)>>10, snap.Size()>>10)

	b.Run("SnapshotRestore", func(b *testing.B) {
		for b.Loop() {
			rt, err := snap.New(qngg.Config{})
			if err != nil {
				b.Fatal(err)
			}

			got, err := rt.EvalAs[int](ctx, "call.js", `LIB.fn1234(10)`)
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}

			rt.Close()
		}
	})

	b.Run("InPlaceRestore", func(b *testing.B) {
		rt, err := snap.New(qngg.Config{})
		if err != nil {
			b.Fatal(err)
		}
		defer rt.Close()

		for b.Loop() {
			if err := rt.Restore(snap); err != nil {
				b.Fatal(err)
			}

			got, err := rt.EvalAs[int](ctx, "call.js", `LIB.fn1234(10)`)
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}
		}
	})

	b.Run("PoolSnapshotReset", func(b *testing.B) {
		pool, err := qngg.NewPool(1, qngg.Config{Snapshot: snap}, nil, qngg.WithSnapshotReset())
		if err != nil {
			b.Fatal(err)
		}
		defer pool.Close()

		for b.Loop() {
			got, err := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
				return rt.EvalAs[int](ctx, "call.js", `LIB.fn1234(10)`)
			})
			if err != nil || got != 10*1235+1234*7 {
				b.Fatalf("got %d, err %v", got, err)
			}
		}
	})
}
