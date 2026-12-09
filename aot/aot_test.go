package aot

import (
	"context"
	"errors"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/unit"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const srcLifecycle = `
function add(a, b) { return a + b; }
function isPos(x) { return x > 0; }
function first(a, b, c) { return a; }
function rec(n) { return n <= 0 ? 0 : 1 + rec(n - 1); }
function recAlloc(a, n) { const t = new Float64Array(8); t[0] = n; return n <= 0 ? a[0] : t[0] + recAlloc(a, n - 1); }
function spin(n) { let s = 0; for (;;) { s += 1; if (s < 0) break; } return n; }
function spinAlloc(a) { const t = new Float64Array(64); for (;;) { t[0] += 1; a[0] = t[0]; if (t[0] < 0) break; } return 0; }
function busyLoop(n) { let s = 0; for (let i = 0; i < n; i++) s += i & 7; return s; }
function fill(a, v) { for (let i = 0; i < a.length; i++) a[i] = v; }
function sum(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s; }
function scale(a, k) { let s = 0; for (let i = 0; i < a.length; i++) { a[i] *= k; s += a[i]; } return s; }
function two(a, b) { a[0] = 7; return b[0]; }
function big(n) { const a = new Float64Array(n); return a.length; }
function sieve(n) {
	const a = new Uint8Array(n + 1); let count = 0;
	for (let i = 2; i <= n; i++) { if (a[i] === 0) { count++; for (let j = i * i; j <= n; j += i) a[j] = 1; } }
	return count;
}
function hasPrime(n) { return sieve(n) > 0; }
function tdzFill(a, x) { a[0] = 99; if (x > 0) { return y + 1; } let y = x; return y; }
`

// smallStack makes rec(20000) overflow deterministically while leaving room
// for ordinary calls.
const smallStack = 256 << 10

// arenaState reads $heap and $bail of an idle instance.
func arenaState(t *testing.T, in *Instance) (heap, bail int32) {
	t.Helper()
	require.False(t, in.busy.Load())

	return in.heap.Get(in.store).I32(), in.bail.Get(in.store).I32()
}

func requireCleanArena(t *testing.T, in *Instance) {
	t.Helper()

	heap, bail := arenaState(t, in)
	require.Equal(t, int32(wasmgen.HeapBase), heap, "$heap")
	require.Equal(t, int32(0), bail, "$bail")
}

func requireTrap(t *testing.T, err error, kind TrapKind, fn string) {
	t.Helper()

	trap, ok := errors.AsType[*TrapError](err)
	require.True(t, ok, "want a *TrapError, got %v", err)
	require.Equal(t, kind, trap.Kind)
	require.Equal(t, fn, trap.Func)
}

// P1-5: a trap must not leak arena memory or a stale bail code.
func TestStackOverflowLeavesInstanceClean(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{MaxWasmStackBytes: smallStack})
	in := instantiate(t, mod)
	ctx := context.Background()

	rec := mustFunc(t, in, "rec")
	recAlloc := mustFunc(t, in, "recAlloc")
	arg := []float64{1}

	for i := range 100 {
		_, err := rec.CallFloat64(ctx, 20000)
		requireTrap(t, err, TrapStackOverflow, "rec")
		requireCleanArena(t, in)

		// The same with every frame holding arena memory and a staged slice.
		_, err = recAlloc.Call(ctx, Float64s(arg), Num(20000))
		requireTrap(t, err, TrapStackOverflow, "recAlloc")
		requireCleanArena(t, in)

		if i%25 == 0 {
			got, err := rec.CallFloat64(ctx, 100)
			require.NoError(t, err)
			require.Equal(t, 100.0, got) //nolint:testifylint // exact integer
		}
	}

	res, err := recAlloc.Call(ctx, Float64s(arg), Num(10))
	require.NoError(t, err)
	require.Equal(t, NumberResult(56), res)
}

// P1-5: a bail leaves its code in $bail; the next call must not see it.
func TestBailCodeDoesNotLeak(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{MaxWasmStackBytes: smallStack})
	in := instantiate(t, mod)
	ctx := context.Background()

	_, err := mustFunc(t, in, "big").CallFloat64(ctx, -1)
	requireTrap(t, err, TrapRangeError, "big")
	requireCleanArena(t, in)

	// A stack overflow right after a bail is still a stack overflow.
	_, err = mustFunc(t, in, "rec").CallFloat64(ctx, 20000)
	requireTrap(t, err, TrapStackOverflow, "rec")

	a := []float64{1, 2}
	_, err = mustFunc(t, in, "tdzFill").Call(ctx, Float64s(a), Num(1))
	requireTrap(t, err, TrapUninitialized, "tdzFill")
	require.Equal(t, []float64{1, 2}, a, "a trapped call must not write back")
	requireCleanArena(t, in)
}

// P1-6: an interrupted instance stays usable.
func TestInterruptThenReuse(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})
	in := instantiate(t, mod)

	spin := mustFunc(t, in, "spin")
	spinAlloc := mustFunc(t, in, "spinAlloc")
	add := mustFunc(t, in, "add")

	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, err := spin.CallFloat64(ctx, 1)

		cancel()
		require.ErrorIs(t, err, qngg.ErrInterrupted)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		requireCleanArena(t, in)

		got, err := add.CallFloat64(context.Background(), 1, 2)
		require.NoError(t, err)
		require.Equal(t, 3.0, got) //nolint:testifylint // exact integer

		// Interrupted with staged, mutated memory: nothing is written back.
		cause := errors.New("stop it")
		ctx2, cancel2 := context.WithCancelCause(context.Background())
		timer := time.AfterFunc(20*time.Millisecond, func() { cancel2(cause) })
		a := []float64{-1}
		_, err = spinAlloc.Call(ctx2, Float64s(a))

		timer.Stop()
		cancel2(nil)
		require.ErrorIs(t, err, qngg.ErrInterrupted)
		require.ErrorIs(t, err, cause)
		require.Equal(t, []float64{-1}, a)
		requireCleanArena(t, in)

		// A live, cancellable context still works afterwards.
		ctx3, cancel3 := context.WithCancel(context.Background())
		got, err = add.CallFloat64(ctx3, 2, 2)

		cancel3()
		require.NoError(t, err)
		require.Equal(t, 4.0, got) //nolint:testifylint // exact integer
	}
}

func TestContextDoneBeforeCall(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})
	in := instantiate(t, mod)

	cause := errors.New("too late")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)

	_, err := mustFunc(t, in, "add").CallFloat64(ctx, 1, 2)
	require.ErrorIs(t, err, cause)

	_, err = in.Call(ctx, "add", Num(1), Num(2))
	require.ErrorIs(t, err, cause)
	require.False(t, in.busy.Load())
}

// P1-6: the cancellation of contexts whose calls already returned must not
// reach an instance that is running on the same engine.
func TestLateCancelDoesNotWakeOtherInstances(t *testing.T) {
	// A stack size no other test uses gives this test its own engine, so
	// its epoch only moves when this test moves it.
	mod := compileSource(t, srcLifecycle, Config{MaxWasmStackBytes: 777 << 10})
	runner := instantiate(t, mod)
	other := instantiate(t, mod)

	cancels := make([]context.CancelFunc, 1000)
	add := mustFunc(t, other, "add")

	for i := range cancels {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel

		got, err := add.CallFloat64(ctx, float64(i), 1)
		require.NoError(t, err)
		require.Equal(t, float64(i+1), got) //nolint:testifylint // exact integer
	}

	// The long call has its own cancellable context, so it is interruptible.
	ctx := t.Context()

	var (
		wg   sync.WaitGroup
		got  float64
		cerr error
	)

	wg.Go(func() { got, cerr = mustFunc(t, runner, "busyLoop").CallFloat64(ctx, 4e8) })

	for !runner.busy.Load() {
		time.Sleep(time.Millisecond)
	}

	for _, c := range cancels {
		c()
	}

	stillRunning := runner.busy.Load()

	wg.Wait()
	require.NoError(t, cerr)
	require.Equal(t, 1.4e9, got) //nolint:testifylint // exact integer
	require.True(t, stillRunning, "the long call finished before the cancellations; make it longer")
	require.Zero(t, runner.epochCalls, "a foreign cancellation reached the running instance")
	require.Zero(t, other.epochCalls)
}

// sliceCtx is a context whose dynamic type is not comparable: comparing two
// of them with == panics.
type sliceCtx struct {
	context.Context

	tags []string
}

// P1-6: contexts are never compared.
func TestNonComparableContext(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})
	in := instantiate(t, mod)
	add := mustFunc(t, in, "add")

	parent := t.Context()

	for _, ctx := range []context.Context{
		sliceCtx{Context: context.Background(), tags: []string{"a"}},
		sliceCtx{Context: parent, tags: []string{"b"}},
	} {
		for range 3 {
			got, err := add.CallFloat64(ctx, 1, 2)
			require.NoError(t, err)
			require.Equal(t, 3.0, got) //nolint:testifylint // exact integer

			res, err := in.Call(ctx, "sum", Float64s([]float64{1, 2}))
			require.NoError(t, err)
			require.Equal(t, NumberResult(3), res)
		}
	}

	ctx, cancel2 := context.WithTimeout(sliceCtx{Context: context.Background(), tags: []string{"c"}}, 10*time.Millisecond)
	defer cancel2()

	_, err := mustFunc(t, in, "spin").CallFloat64(sliceCtx{Context: ctx, tags: []string{"d"}}, 1)
	require.ErrorIs(t, err, qngg.ErrInterrupted)
}

// One Module shared by many goroutines, each with its own Instance. Run
// with -race.
func TestModuleSharedAcrossGoroutines(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})

	var wg sync.WaitGroup

	for g := range 16 {
		wg.Go(func() {
			in, err := mod.Instantiate()
			if !assert.NoError(t, err) {
				return
			}

			defer func() { assert.NoError(t, in.Close()) }()

			scale, err := in.Func("scale")
			if !assert.NoError(t, err) {
				return
			}

			info, ok := mod.Lookup("scale")
			assert.True(t, ok)
			assert.True(t, info.Params[0].Mutated)
			assert.Len(t, mod.Functions(), len(mod.public))

			for i := range 100 {
				a := []float64{1, 2, float64(g)}
				ctx, cancel := context.WithCancel(context.Background())
				res, err := scale.Call(ctx, Float64s(a), Num(float64(i)))

				cancel()

				if !assert.NoError(t, err) {
					return
				}

				assert.Equal(t, NumberResult(float64(i)*float64(3+g)), res)
				assert.Equal(t, []float64{float64(i), 2 * float64(i), float64(g) * float64(i)}, a)
			}
		})
	}

	wg.Wait()
}

func TestConcurrentUseOfOneInstance(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})
	in := instantiate(t, mod)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		wg   sync.WaitGroup
		serr error
	)

	wg.Go(func() { _, serr = mustFunc(t, in, "spin").CallFloat64(ctx, 1) })

	for !in.busy.Load() {
		time.Sleep(time.Millisecond)
	}

	add := mustFunc(t, in, "add")

	_, err := add.CallFloat64(context.Background(), 1, 2)
	require.ErrorIs(t, err, ErrConcurrentUse)

	_, err = add.Call(context.Background(), Num(1), Num(2))
	require.ErrorIs(t, err, ErrConcurrentUse)

	_, err = mustFunc(t, in, "isPos").CallBool(context.Background(), 1)
	require.ErrorIs(t, err, ErrConcurrentUse)

	_, err = add.exec(context.Background(), []float64{1, 2}, nil, nil, nil, nil)
	require.ErrorIs(t, err, ErrConcurrentUse)

	require.ErrorIs(t, in.Close(), ErrConcurrentUse)

	cancel()
	wg.Wait()
	require.ErrorIs(t, serr, qngg.ErrInterrupted)

	// The losing calls left no trace.
	got, err := add.CallFloat64(context.Background(), 1, 2)
	require.NoError(t, err)
	require.Equal(t, 3.0, got) //nolint:testifylint // exact integer
}

// countCtx reports itself done from the n-th call of Err on. Done returns
// nil, so nothing watches it: the calls of Err are exactly those the
// runtime makes, which makes cancellation timing deterministic. It is also
// not comparable.
type countCtx struct {
	context.Context

	calls   *atomic.Int64
	doneAt  int64
	_       []struct{}
	errDone error
}

func newCountCtx(doneAt int64) countCtx {
	return countCtx{Context: context.Background(), calls: &atomic.Int64{}, doneAt: doneAt, errDone: context.Canceled}
}

func (c countCtx) Done() <-chan struct{} { return nil }

func (c countCtx) Err() error {
	// The count stops at doneAt, so that it tells which check saw the
	// cancellation however often the context is consulted afterwards.
	if c.calls.Load() >= c.doneAt || c.calls.Add(1) >= c.doneAt {
		return c.errDone
	}

	return nil
}

// NEW-5: a call that is cancelled anywhere before its commit point leaves
// every input slice untouched.
func TestCancellationIsAllOrNothing(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{DisableInterruption: true})
	in := instantiate(t, mod)
	fill := mustFunc(t, in, "fill")

	t.Run("while staging a large slice", func(t *testing.T) {
		// 40 MiB: three chunks, so Err is called on entry (1), before the
		// second chunk (2), before the third (3) and at the commit point.
		big := make([]float64, 5<<20)
		for i := range big {
			big[i] = float64(i)
		}

		for doneAt := int64(2); doneAt <= 3; doneAt++ {
			ctx := newCountCtx(doneAt)
			_, err := fill.Call(ctx, Float64s(big), Num(7))
			require.ErrorIs(t, err, qngg.ErrInterrupted)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, doneAt, ctx.calls.Load(), "staging stopped at the chunk that saw the cancellation")
			requireCleanArena(t, in)

			for i := range big {
				if big[i] != float64(i) {
					t.Fatalf("element %d changed to %v", i, big[i])
				}
			}
		}

		// Not cancelled: Err is called four times and the fill lands.
		ctx := newCountCtx(100)
		res, err := fill.Call(ctx, Float64s(big), Num(7))
		require.NoError(t, err)
		require.True(t, res.IsUndefined())
		require.Equal(t, int64(4), ctx.calls.Load())
		require.False(t, slices.ContainsFunc(big, func(x float64) bool { return x != 7 }))
	})

	t.Run("at the commit point", func(t *testing.T) {
		// Err is called on entry (1) and at the commit point (2): the
		// function ran to completion in the instance, but nothing of it
		// may be visible.
		a := []float64{1, 2, 3}
		b := []float64{4, 5}
		ctx := newCountCtx(2)

		_, err := fill.Call(ctx, Float64s(a), Num(7))
		require.ErrorIs(t, err, qngg.ErrInterrupted)
		require.Equal(t, []float64{1, 2, 3}, a)

		_, err = mustFunc(t, in, "two").Call(newCountCtx(2), Float64s(a), Float64s(b))
		require.ErrorIs(t, err, qngg.ErrInterrupted)
		require.Equal(t, []float64{1, 2, 3}, a)
		requireCleanArena(t, in)

		_, err = mustFunc(t, in, "add").CallFloat64(newCountCtx(2), 1, 2)
		require.ErrorIs(t, err, qngg.ErrInterrupted)

		_, err = fill.Call(newCountCtx(3), Float64s(a), Num(7))
		require.NoError(t, err)
		require.Equal(t, []float64{7, 7, 7}, a)
	})
}

func TestModuleClose(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})

	before, err := mod.Instantiate(InstanceConfig{TrimAboveBytes: 1 << 20})
	require.NoError(t, err)

	require.NoError(t, mod.Close())
	require.NoError(t, mod.Close(), "Close is idempotent")

	_, err = mod.Instantiate()
	require.ErrorIs(t, err, ErrClosed)

	// Metadata stays readable.
	_, ok := mod.Lookup("add")
	require.True(t, ok)
	require.NotEmpty(t, mod.WasmBytes())

	// An instance created before Close keeps working, including the
	// re-instantiation TrimAboveBytes triggers.
	big := mustFunc(t, before, "big")

	for range 3 {
		got, err := big.CallFloat64(context.Background(), 1<<20)
		require.NoError(t, err)
		require.Equal(t, float64(1<<20), got) //nolint:testifylint // exact integer
	}

	require.NoError(t, before.Close())
	require.NoError(t, before.Close(), "Close is idempotent")

	mod.mu.Lock()
	defer mod.mu.Unlock()

	require.Zero(t, mod.refs)
	require.Nil(t, mod.native, "the native module is released with its last instance")
}

func TestInstanceClose(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})

	in, err := mod.Instantiate()
	require.NoError(t, err)

	add := mustFunc(t, in, "add")
	require.NoError(t, in.Close())
	require.NoError(t, in.Close())

	_, err = in.Func("add")
	require.ErrorIs(t, err, ErrClosed)

	_, err = in.Call(context.Background(), "add", Num(1), Num(2))
	require.ErrorIs(t, err, ErrClosed)

	_, err = add.CallFloat64(context.Background(), 1, 2)
	require.ErrorIs(t, err, ErrClosed)

	_, err = add.Call(context.Background(), Num(1), Num(2))
	require.ErrorIs(t, err, ErrClosed)
}

// P3-3: a module without compiled functions is empty, not closed.
func TestEmptyModule(t *testing.T) {
	mod := compileSource(t, `function s(x) { return "a" + x; }`, Config{})

	require.Empty(t, mod.Functions())
	require.Nil(t, mod.WasmBytes())
	require.False(t, mod.CacheHit())
	require.Len(t, mod.Skipped(), 1)
	require.Equal(t, "s", mod.Skipped()[0].Name)
	require.Equal(t, SkipUnsupportedOpcode, mod.Skipped()[0].Code)

	in, err := mod.Instantiate()
	require.NoError(t, err)

	_, err = in.Func("s")
	require.ErrorIs(t, err, ErrNotCompiled)
	require.NotErrorIs(t, err, ErrClosed)

	_, err = in.Call(context.Background(), "s", Num(1))
	require.ErrorIs(t, err, ErrNotCompiled)

	require.NoError(t, in.Close())

	_, err = in.Func("s")
	require.ErrorIs(t, err, ErrClosed)

	require.NoError(t, mod.Close())

	_, err = mod.Instantiate()
	require.ErrorIs(t, err, ErrClosed)
}

// P1-4: the instance memory budget.
func TestMaxMemoryBytes(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})

	for _, bad := range []InstanceConfig{
		{MaxMemoryBytes: MaxAllowedMemoryBytes + 1},
		{MaxMemoryBytes: -1},
		{MaxMemoryBytes: wasmgen.PageBytes - 1},
		{TrimAboveBytes: -1},
	} {
		_, err := mod.Instantiate(bad)
		require.Error(t, err, "%+v", bad)
	}

	_, err := mod.Instantiate(InstanceConfig{}, InstanceConfig{})
	require.Error(t, err)

	in := instantiate(t, mod, InstanceConfig{MaxMemoryBytes: 1 << 20})
	ctx := context.Background()
	big := mustFunc(t, in, "big")

	// 100,000 float64s fit in 1 MiB; 200,000 do not.
	got, err := big.CallFloat64(ctx, 100_000)
	require.NoError(t, err)
	require.Equal(t, 100_000.0, got) //nolint:testifylint // exact integer

	_, err = big.CallFloat64(ctx, 200_000)
	requireTrap(t, err, TrapMemoryLimit, "big")
	requireCleanArena(t, in)
	require.LessOrEqual(t, int64(in.mem.DataSize(in.store)), int64(1<<20))

	// The same budget covers the slices passed in.
	tooBig := make([]float64, 200_000)
	tooBig[0] = 5
	_, err = mustFunc(t, in, "fill").Call(ctx, Float64s(tooBig), Num(1))
	requireTrap(t, err, TrapMemoryLimit, "fill")
	require.Equal(t, 5.0, tooBig[0]) //nolint:testifylint // exact
	requireCleanArena(t, in)

	// A slice and an allocation that fit together.
	half := make([]float64, 100_000)
	_, err = mustFunc(t, in, "recAlloc").Call(ctx, Float64s(half), Num(1))
	require.NoError(t, err)

	// The default budget is 64 MiB.
	def := instantiate(t, mod)
	_, err = mustFunc(t, def, "big").CallFloat64(ctx, 16<<20)
	requireTrap(t, err, TrapMemoryLimit, "big")

	got, err = mustFunc(t, def, "big").CallFloat64(ctx, 4<<20)
	require.NoError(t, err)
	require.Equal(t, float64(4<<20), got) //nolint:testifylint // exact integer

	// The largest budget is accepted (and reserves nothing up front).
	_ = instantiate(t, mod, InstanceConfig{MaxMemoryBytes: MaxAllowedMemoryBytes})
}

// P1-4: short-lived arrays allocated in a loop do not accumulate.
func TestLoopAllocationDoesNotAccumulate(t *testing.T) {
	mod := compileSource(t, srcLoopAlloc, Config{})
	in := instantiate(t, mod)

	got, err := mustFunc(t, in, "loopAlloc").CallFloat64(context.Background(), 20000)
	require.NoError(t, err)
	require.Equal(t, 20000.0, got) //nolint:testifylint // exact integer

	// 20,000 arrays of 8 KiB would be 156 MiB; one of them fits in a page.
	require.LessOrEqual(t, int64(in.mem.DataSize(in.store)), int64(2*wasmgen.PageBytes))
}

func TestTrimAboveBytes(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})
	in := instantiate(t, mod, InstanceConfig{TrimAboveBytes: 1 << 20})
	ctx := context.Background()

	big := mustFunc(t, in, "big")
	add := mustFunc(t, in, "add")

	got, err := big.CallFloat64(ctx, 1<<20) // 8 MiB
	require.NoError(t, err)
	require.Equal(t, float64(1<<20), got) //nolint:testifylint // exact integer
	require.True(t, in.needTrim)
	require.Greater(t, int64(in.mem.DataSize(in.store)), int64(8<<20))

	// The handles resolved before the trim keep working after it.
	sum, err := add.CallFloat64(ctx, 1, 2)
	require.NoError(t, err)
	require.Equal(t, 3.0, sum) //nolint:testifylint // exact integer
	require.False(t, in.needTrim)
	require.Equal(t, int64(wasmgen.PageBytes), int64(in.mem.DataSize(in.store)))

	// A large slice argument triggers it as well.
	a := make([]float64, 1<<18) // 2 MiB
	_, err = mustFunc(t, in, "fill").Call(ctx, Float64s(a), Num(3))
	require.NoError(t, err)
	require.Equal(t, 3.0, a[len(a)-1]) //nolint:testifylint // exact
	require.True(t, in.needTrim)

	// Below the threshold nothing happens.
	_, err = big.CallFloat64(ctx, 10)
	require.NoError(t, err)
	require.False(t, in.needTrim)
}

func TestSignatureMismatch(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})
	in := instantiate(t, mod)
	ctx := context.Background()

	add := mustFunc(t, in, "add")
	isPos := mustFunc(t, in, "isPos")
	sum := mustFunc(t, in, "sum")
	first := mustFunc(t, in, "first")
	fill := mustFunc(t, in, "fill")

	mismatch := func(_ any, err error) {
		t.Helper()
		require.ErrorIs(t, err, ErrSignatureMismatch)
		require.False(t, in.busy.Load())
	}

	mismatch(add.Call(ctx, Num(1)))
	mismatch(add.Call(ctx, Num(1), Num(2), Num(3)))
	mismatch(add.Call(ctx, Num(1), Float64s(nil)))
	mismatch(sum.Call(ctx, Num(1)))
	mismatch(sum.Call(ctx))
	mismatch(add.CallFloat64(ctx, 1))
	mismatch(add.CallBool(ctx, 1, 2))
	mismatch(isPos.CallFloat64(ctx, 1))
	mismatch(isPos.CallBool(ctx))
	mismatch(sum.CallFloat64(ctx, 1))
	mismatch(fill.CallFloat64(ctx, 1, 2))

	// The internal entry validates what it is handed.
	mismatch(add.exec(ctx, []float64{1}, nil, nil, nil, nil))
	mismatch(sum.exec(ctx, nil, []arrayRef{{span: 0, n: 2}}, []uint64{8}, func(int, []byte) error { return nil }, nil))
	mismatch(sum.exec(ctx, nil, []arrayRef{{span: 1, n: 1}}, []uint64{8}, func(int, []byte) error { return nil }, nil))
	mismatch(sum.exec(ctx, nil, []arrayRef{{span: 0, off: 4, n: 0}}, []uint64{8}, func(int, []byte) error { return nil }, nil))

	// An ignored parameter accepts any argument, but still needs one.
	info := first.Info()
	require.Equal(t, []ParamInfo{{Kind: ParamNumber}, {Kind: ParamIgnored}, {Kind: ParamIgnored}}, info.Params)
	require.Equal(t, 3, info.DefinedArgCount)

	res, err := first.Call(ctx, Num(5), Float64s([]float64{1}), Num(9))
	require.NoError(t, err)
	require.Equal(t, NumberResult(5), res)

	got, err := first.CallFloat64(ctx, 5, 6, 7)
	require.NoError(t, err)
	require.Equal(t, 5.0, got) //nolint:testifylint // exact integer

	mismatch(first.Call(ctx, Num(5)))
	mismatch(first.CallFloat64(ctx, 5))

	// The fast paths and Call agree.
	b, err := isPos.CallBool(ctx, 2)
	require.NoError(t, err)
	require.True(t, b)

	res, err = isPos.Call(ctx, Num(-2))
	require.NoError(t, err)
	require.Equal(t, BoolResult(false), res)

	res, err = fill.Call(ctx, Float64s(nil), Num(1))
	require.NoError(t, err)
	require.Equal(t, UndefinedResult(), res)
}

func TestResult(t *testing.T) {
	n := NumberResult(1.5)
	x, ok := n.Float64()
	require.True(t, ok)
	require.Equal(t, 1.5, x) //nolint:testifylint // exact
	require.Equal(t, KindNumber, n.Kind())
	require.False(t, n.IsUndefined())

	_, ok = n.Bool()
	require.False(t, ok)

	b := BoolResult(true)
	v, ok := b.Bool()
	require.True(t, ok)
	require.True(t, v)

	_, ok = b.Float64()
	require.False(t, ok)

	u := UndefinedResult()
	require.True(t, u.IsUndefined())
	require.Equal(t, Result{}, u)

	_, ok = u.Float64()
	require.False(t, ok)

	require.Equal(t, "number", KindNumber.String())
	require.Equal(t, "boolean", KindBool.String())
	require.Equal(t, "undefined", KindUndefined.String())
}

// The numeric fast paths must not allocate when the context can never be
// done, or when the module is not interruptible.
func TestNumericCallsDoNotAllocate(t *testing.T) {
	for _, cfg := range []Config{{}, {DisableInterruption: true}} {
		mod := compileSource(t, srcLifecycle, cfg)
		in := instantiate(t, mod)

		add := mustFunc(t, in, "add")
		isPos := mustFunc(t, in, "isPos")
		first := mustFunc(t, in, "first")

		sieve := mustFunc(t, in, "sieve")
		big := mustFunc(t, in, "big")
		hasPrime := mustFunc(t, in, "hasPrime")

		require.True(t, sieve.Info().UsesMemory)
		require.True(t, hasPrime.Info().UsesMemory)

		ctxs := []context.Context{context.Background()}

		if cfg.DisableInterruption {
			ctx := t.Context()

			ctxs = append(ctxs, ctx)
		}

		for _, ctx := range ctxs {
			errs := 0

			// One call per measurement; see steadyAllocsPerRun.
			number := func(f *Func, want float64, args ...float64) {
				t.Helper()

				allocs := steadyAllocsPerRun(func() {
					if got, err := f.CallFloat64(ctx, args...); err != nil || got != want {
						errs++
					}
				})

				require.Zero(t, errs, f.name())
				require.Zero(t, allocs, "%s, config %+v", f.name(), cfg)
			}
			boolean := func(f *Func, arg float64) {
				t.Helper()

				allocs := steadyAllocsPerRun(func() {
					if got, err := f.CallBool(ctx, arg); err != nil || !got {
						errs++
					}
				})

				require.Zero(t, errs, f.name())
				require.Zero(t, allocs, "%s, config %+v", f.name(), cfg)
			}

			number(add, 3, 1, 2)
			number(first, 5, 5, 0, 0)
			boolean(isPos, 1)

			// Functions that use linear memory: $heap and $bail are reset
			// around every one of these calls.
			number(sieve, 1229, 10000)
			number(big, 1000, 1000)
			boolean(hasPrime, 100)
			requireCleanArena(t, in)
		}
	}
}

// steadyAllocsPerRun is testing.AllocsPerRun without the noise of the rest
// of the process. AllocsPerRun counts the allocations of every goroutine,
// and the finalizers of Wasmtime objects left behind by earlier tests
// allocate when a collection runs them during the measurement: so it
// collects first and reports the quietest of a few measurements.
//
// Under the race detector one more source remains: sync.Pool then drops a
// quarter of what is put back, on purpose, so the argument pool of
// purego.SyscallN allocates on about every fourth foreign call. A call of a
// compiled function is one or two of those (the function and $enter), so
// measuring one call at a time keeps the mean below one, which AllocsPerRun
// reports as zero. Without -race the count is exactly zero.
func steadyAllocsPerRun(f func()) float64 {
	best := math.Inf(1)

	for range 5 {
		runtime.GC()
		runtime.GC()

		if best = min(best, testing.AllocsPerRun(200, f)); best == 0 {
			break
		}
	}

	return best
}

// The staged call is the entry Bind uses. This drives it the way Bind
// will: array arguments are views of one foreign byte buffer.
func TestExecWithForeignMemory(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})
	in := instantiate(t, mod)
	ctx := context.Background()

	// The "QuickJS memory": float64s at byte addresses 64.. .
	foreign := make([]byte, 256)
	put := func(addr int, xs ...float64) { copy(foreign[addr:], floatsToBytes(xs)) }
	get := func(addr, n int) []float64 { return bytesToFloats(foreign[addr : addr+n*8]) }

	type call struct {
		sizes  []uint64
		bases  []uint64
		filled []int
		commit []int
	}

	stage := func(ranges ...addrRange) (*call, []arrayRef, func(int, []byte) error, func(int, []byte) error) {
		var co coalescer

		refs := make([]arrayRef, len(ranges))
		for i, r := range ranges {
			refs[i].n = uint32(r.size / 8)
		}

		c := &call{sizes: co.coalesce(ranges, refs, nil)}
		c.bases = make([]uint64, len(c.sizes))

		for i, ref := range refs {
			if ref.span >= 0 {
				c.bases[ref.span] = ranges[i].addr - ref.off
			}
		}

		fill := func(span int, dst []byte) error {
			c.filled = append(c.filled, span)
			require.Len(t, dst, int(c.sizes[span]))
			copy(dst, foreign[c.bases[span]:])

			return nil
		}
		commit := func(span int, src []byte) error {
			c.commit = append(c.commit, span)
			copy(foreign[c.bases[span]:], src)

			return nil
		}

		return c, refs, fill, commit
	}

	two := mustFunc(t, in, "two") // a[0] = 7; return b[0]: a is Mutated, b is not

	// Two separate views: only the span of the mutated one is committed.
	put(64, 1, 2)
	put(128, 3, 4)
	c, refs, fill, commit := stage(addrRange{addr: 128, size: 16}, addrRange{addr: 64, size: 16})
	res, err := two.exec(ctx, nil, refs, c.sizes, fill, commit)
	require.NoError(t, err)
	require.Equal(t, NumberResult(1), res)
	require.Equal(t, []uint64{16, 16}, c.sizes)
	require.Equal(t, []int{0, 1}, c.filled)
	require.Equal(t, []int{1}, c.commit, "only the span holding the Mutated parameter")
	require.Equal(t, []float64{7, 4}, get(128, 2))
	require.Equal(t, []float64{1, 2}, get(64, 2))
	requireCleanArena(t, in)

	// Overlapping views share one span, and alias.
	put(64, 1, 2, 3)
	c, refs, fill, commit = stage(addrRange{addr: 72, size: 16}, addrRange{addr: 64, size: 16})
	res, err = two.exec(ctx, nil, refs, c.sizes, fill, commit)
	require.NoError(t, err)
	require.Equal(t, []uint64{24}, c.sizes)
	require.Equal(t, NumberResult(1), res)
	require.Equal(t, []float64{1, 7, 3}, get(64, 3))

	// Identical views: the write is visible through the other one.
	c, refs, fill, commit = stage(addrRange{addr: 64, size: 16}, addrRange{addr: 64, size: 16})
	res, err = two.exec(ctx, nil, refs, c.sizes, fill, commit)
	require.NoError(t, err)
	require.Equal(t, NumberResult(7), res)
	require.Equal(t, []int{0}, c.commit)

	// A trap commits nothing.
	put(64, 1, 2)
	c, refs, fill, commit = stage(addrRange{addr: 64, size: 16})
	_, err = mustFunc(t, in, "tdzFill").exec(ctx, []float64{1}, refs, c.sizes, fill, commit)
	requireTrap(t, err, TrapUninitialized, "tdzFill")
	require.Empty(t, c.commit)
	require.Equal(t, []float64{1, 2}, get(64, 2))
	requireCleanArena(t, in)

	// An error from fill aborts the call before it starts.
	boom := errors.New("fill failed")
	c, refs, _, commit = stage(addrRange{addr: 64, size: 16}, addrRange{addr: 128, size: 16})
	_, err = two.exec(ctx, nil, refs, c.sizes, func(span int, _ []byte) error {
		if span == 1 {
			return boom
		}

		return nil
	}, commit)
	require.ErrorIs(t, err, boom)
	require.Empty(t, c.commit)
	requireCleanArena(t, in)

	// An error from commit is returned as is.
	c, refs, fill, _ = stage(addrRange{addr: 64, size: 16}, addrRange{addr: 128, size: 16})
	_, err = two.exec(ctx, nil, refs, c.sizes, fill, func(int, []byte) error { return boom })
	require.ErrorIs(t, err, boom)

	// An empty view has no span; a nil commit means no write-back.
	put(64, 5, 6)
	c, refs, fill, _ = stage(addrRange{addr: 64, size: 16}, addrRange{addr: 999, size: 0})
	require.Equal(t, -1, refs[1].span)

	res, err = mustFunc(t, in, "fill").exec(ctx, []float64{9}, refs[:1], c.sizes, fill, nil)
	require.NoError(t, err)
	require.True(t, res.IsUndefined())
	require.Equal(t, []float64{5, 6}, get(64, 2))

	res, err = mustFunc(t, in, "sum").exec(ctx, nil, refs[1:], nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, NumberResult(0), res)

	// Spans without a fill function are a caller bug.
	_, err = mustFunc(t, in, "sum").exec(ctx, nil, refs[:1], c.sizes, nil, nil)
	_, internal := errors.AsType[*InternalError](err)
	require.True(t, internal, "%v", err)
}

func TestCoalesce(t *testing.T) {
	type ref struct {
		span int
		off  uint64
	}

	for _, tc := range []struct {
		name   string
		ranges []addrRange
		sizes  []uint64
		refs   []ref
	}{
		{name: "none"},
		{name: "one", ranges: []addrRange{{100, 16}}, sizes: []uint64{16}, refs: []ref{{0, 0}}},
		{name: "identical", ranges: []addrRange{{100, 16}, {100, 16}}, sizes: []uint64{16}, refs: []ref{{0, 0}, {0, 0}}},
		{name: "disjoint, unsorted", ranges: []addrRange{{300, 8}, {100, 16}}, sizes: []uint64{16, 8}, refs: []ref{{1, 0}, {0, 0}}},
		{name: "touching stay apart", ranges: []addrRange{{100, 16}, {116, 16}}, sizes: []uint64{16, 16}, refs: []ref{{0, 0}, {1, 0}}},
		{name: "overlapping", ranges: []addrRange{{116, 32}, {100, 24}}, sizes: []uint64{48}, refs: []ref{{0, 16}, {0, 0}}},
		{name: "nested", ranges: []addrRange{{100, 64}, {108, 8}, {156, 8}}, sizes: []uint64{64}, refs: []ref{{0, 0}, {0, 8}, {0, 56}}},
		{name: "chain", ranges: []addrRange{{100, 16}, {124, 16}, {108, 24}}, sizes: []uint64{40}, refs: []ref{{0, 0}, {0, 24}, {0, 8}}},
		{name: "empty ranges", ranges: []addrRange{{0, 0}, {100, 8}, {104, 0}}, sizes: []uint64{8}, refs: []ref{{-1, 0}, {0, 0}, {-1, 0}}},
		{name: "same start, different length", ranges: []addrRange{{100, 8}, {100, 32}}, sizes: []uint64{32}, refs: []ref{{0, 0}, {0, 0}}},
		{name: "two groups", ranges: []addrRange{{200, 16}, {100, 16}, {208, 16}, {108, 16}}, sizes: []uint64{24, 24},
			refs: []ref{{1, 0}, {0, 0}, {1, 8}, {0, 8}}},
		{name: "end of the address space", ranges: []addrRange{{^uint64(0) - 8, 8}, {^uint64(0) - 16, 8}}, sizes: []uint64{8, 8},
			refs: []ref{{1, 0}, {0, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var co coalescer

			// Stale scratch from an earlier call must not matter.
			_ = co.coalesce([]addrRange{{1, 8}, {5, 8}, {40, 8}}, make([]arrayRef, 3), nil)

			refs := make([]arrayRef, len(tc.ranges))
			sizes := co.coalesce(tc.ranges, refs, []uint64{99, 98, 97})

			require.Equal(t, len(tc.sizes), len(sizes))

			for i := range sizes {
				require.Equal(t, tc.sizes[i], sizes[i], "size of span %d", i)
			}

			for i, r := range refs {
				require.Equal(t, tc.refs[i], ref{r.span, r.off}, "range %d", i)
			}
		})
	}
}

// The public enumerations mirror the middle end's one to one.
func TestEnumsMirrorTheMiddleEnd(t *testing.T) {
	skips := map[unit.SkipCode]SkipCode{
		unit.SkipUnsupportedOpcode:    SkipUnsupportedOpcode,
		unit.SkipNotNormalFunc:        SkipNotNormalFunc,
		unit.SkipNonSimpleParams:      SkipNonSimpleParams,
		unit.SkipClosureCapture:       SkipClosureCapture,
		unit.SkipDynamicBinding:       SkipDynamicBinding,
		unit.SkipTypeConflict:         SkipTypeConflict,
		unit.SkipMixedReturn:          SkipMixedReturn,
		unit.SkipCalleeSkipped:        SkipCalleeSkipped,
		unit.SkipIrreducibleCFG:       SkipIrreducibleCFG,
		unit.SkipTranscendentalStrict: SkipTranscendentalStrict,
		unit.SkipTooLarge:             SkipTooLarge,
	}

	seen := map[string]bool{}

	for u, a := range skips {
		require.Equal(t, uint8(u), uint8(a))
		require.Equal(t, a, convertSkipCode(u))
		require.NotContains(t, a.String(), "SkipCode(")
		require.False(t, seen[a.String()], "duplicate description %q", a.String())
		seen[a.String()] = true
	}

	require.Len(t, skips, int(unit.SkipTooLarge), "the middle end's last skip code")
	require.Equal(t, uint8(unit.ParamNumber), uint8(ParamNumber))
	require.Equal(t, uint8(unit.ParamFloat64Array), uint8(ParamFloat64Array))
	require.Equal(t, uint8(unit.ParamIgnored), uint8(ParamIgnored))
	require.Equal(t, SkipCode(200), convertSkipCode(unit.SkipCode(200)))
	require.Equal(t, "SkipCode(200)", SkipCode(200).String())
}

func TestCompileBytecodeErrors(t *testing.T) {
	rt, err := qngg.New()
	require.NoError(t, err)

	defer func() { require.NoError(t, rt.Close()) }()

	prog, err := rt.Compile(srcLifecycle, qngg.WithFilename("ok.js"))
	require.NoError(t, err)
	bc := prog.Bytes()

	mod, err := CompileBytecode(bc, Config{})
	require.NoError(t, err)
	require.NoError(t, mod.Close())

	check := func(data []byte, cfg Config, kind error) {
		t.Helper()

		mod, err := CompileBytecode(data, cfg)
		require.Nil(t, mod)

		be, ok := errors.AsType[*BytecodeError](err)
		require.True(t, ok, "want a *BytecodeError, got %T: %v", err, err)
		require.ErrorIs(t, err, kind)
		require.Equal(t, kind, be.Kind)
	}

	check(nil, Config{}, ErrBytecodeMalformed)
	check(bc[:len(bc)/2], Config{}, ErrBytecodeChecksum)
	check(bc, Config{Limits: CompileLimits{MaxBytecodeBytes: 16}}, ErrBytecodeLimit)
	check(bc, Config{Limits: CompileLimits{MaxInstructions: 3}}, ErrBytecodeLimit)

	version := slices.Clone(bc)
	version[0] ^= 0x40
	check(version, Config{}, ErrBytecodeVersion)

	// A corrupted byte is rejected by the checksum. (QuickJS's checksum
	// does not cover the last four bytes of a payload whose length is a
	// multiple of four; those are left to the structural checks.) Whatever
	// the decoder makes of an image, it is never an internal error.
	for i := 1; i < len(bc); i++ {
		bad := slices.Clone(bc)
		bad[i] ^= 0x21

		mod, err := CompileBytecode(bad, Config{})
		if err == nil {
			require.GreaterOrEqual(t, i, len(bc)-4, "byte %d: the corruption went unnoticed", i)
			require.NoError(t, mod.Close())

			continue
		}

		_, ok := errors.AsType[*BytecodeError](err)
		require.True(t, ok, "byte %d: want a *BytecodeError, got %T: %v", i, err, err)
	}

	_, err = CompileBytecode(bc, Config{MaxWasmStackBytes: -1})
	require.Error(t, err)

	_, err = Compile(nil, "x.js", "1", Config{})
	require.Error(t, err)

	_, err = Compile(rt, "bad.js", "function (", Config{})
	require.Error(t, err)

	_, isBytecode := errors.AsType[*BytecodeError](err)
	require.False(t, isBytecode, "a JavaScript syntax error is not a bytecode error")
}

func TestModuleMetadata(t *testing.T) {
	mod := compileSource(t, srcLifecycle, Config{})

	require.False(t, mod.IsESModule())
	require.False(t, mod.CacheHit())

	wasm := mod.WasmBytes()
	require.Equal(t, []byte("\x00asm"), wasm[:4])

	wasm[0] = 'X'
	require.Equal(t, byte(0), mod.WasmBytes()[0], "WasmBytes returns a copy")

	fns := mod.Functions()
	require.Equal(t, "add", fns[0].Name, "source order")

	info, ok := mod.Lookup("scale")
	require.True(t, ok)
	require.Equal(t, FuncInfo{
		Name:            "scale",
		DefinedArgCount: 2,
		Params:          []ParamInfo{{Kind: ParamFloat64Array, Mutated: true}, {Kind: ParamNumber}},
		ReturnKind:      KindNumber,
		UsesMemory:      true,
	}, info)

	// Callers cannot change the module through what it returns.
	info.Params[0].Mutated = false
	again, _ := mod.Lookup("scale")
	require.True(t, again.Params[0].Mutated)

	_, ok = mod.Lookup("nope")
	require.False(t, ok)

	// No user name appears in the binary.
	for _, f := range fns {
		if len(f.Name) > 3 {
			require.NotContains(t, string(wasm), f.Name)
		}
	}

	// Modules with the same engine profile share one engine and linker.
	other := compileSource(t, srcTail, Config{})
	require.Same(t, mod.eng, other.eng)

	noInt := compileSource(t, srcTail, Config{DisableInterruption: true})
	require.NotSame(t, mod.eng, noInt.eng)
	require.NotEqual(t, mod.eng.profile, noInt.eng.profile)

	stack := compileSource(t, srcTail, Config{MaxWasmStackBytes: smallStack})
	require.NotEqual(t, mod.eng.profile, stack.eng.profile)
}

func TestDirCacheIntegration(t *testing.T) {
	rec, cache := newCacheTestCache(t)

	first := compileSource(t, srcLifecycle, Config{Cache: cache})
	require.False(t, first.CacheHit())

	second := compileSource(t, srcLifecycle, Config{Cache: cache})
	require.True(t, second.CacheHit(), "the second compilation must come from the cache")
	require.Empty(t, rec.take())

	// The cached code runs, and behaves like the fresh one.
	for _, mod := range []*Module{first, second} {
		in := instantiate(t, mod)

		a := []float64{1, 2, 3}
		res, err := in.Call(context.Background(), "scale", Float64s(a), Num(2))
		require.NoError(t, err)
		require.Equal(t, NumberResult(12), res)
		require.Equal(t, []float64{2, 4, 6}, a)
	}

	// Another engine profile or another program is another artifact.
	require.False(t, compileSource(t, srcLifecycle, Config{Cache: cache, DisableInterruption: true}).CacheHit())
	require.False(t, compileSource(t, srcTail, Config{Cache: cache}).CacheHit())
	require.True(t, compileSource(t, srcTail, Config{Cache: cache}).CacheHit())
}

func TestFastMathAndCacheSeparation(t *testing.T) {
	ctx := context.Background()

	const mathSrc = `
function fSin(x) { return Math.sin(x); }
function fCos(x) { return Math.cos(x); }
function fTan(x) { return Math.tan(x); }
function fExp(x) { return Math.exp(x); }
function fLog(x) { return Math.log(x); }
function fPow(x, y) { return Math.pow(x, y); }
function fPow15(x) { return Math.pow(x, 1.5); }
function trigLoop(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) {
		s += Math.sin(i * 0.001) * Math.cos(i * 0.002) + Math.pow(i * 0.001, 1.5) + Math.log(i);
	}
	return s;
}
`

	rt, err := qngg.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	// Evaluate in QuickJS as the 0-ULP reference oracle.
	_, err = rt.Eval(ctx, mathSrc, qngg.WithFilename("fastmath.js"))
	require.NoError(t, err)

	callQJS := func(name string, args ...any) float64 {
		t.Helper()

		v, evalErr := rt.Eval(ctx, name)
		require.NoError(t, evalErr)
		defer v.Free()

		res, callErr := v.Call(ctx, nil, args...)
		require.NoError(t, callErr)
		defer res.Free()

		return res.Float64()
	}

	cache := NewMemoryCache()

	// Compile exact (default FastMath: false) and fast (FastMath: true) against the same cache.
	exactMod, err := Compile(rt, "fastmath.js", mathSrc, Config{Cache: cache})
	require.NoError(t, err)
	t.Cleanup(func() { _ = exactMod.Close() })
	require.False(t, exactMod.CacheHit())

	fastMod, err := Compile(rt, "fastmath.js", mathSrc, Config{Cache: cache, FastMath: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fastMod.Close() })
	require.False(t, fastMod.CacheHit(), "FastMath artifact must not collide with exact-math cache entry")

	// Subsequent compilations must hit their respective cache entries.
	exactMod2, err := Compile(rt, "fastmath.js", mathSrc, Config{Cache: cache})
	require.NoError(t, err)
	t.Cleanup(func() { _ = exactMod2.Close() })
	require.True(t, exactMod2.CacheHit())

	fastMod2, err := Compile(rt, "fastmath.js", mathSrc, Config{Cache: cache, FastMath: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fastMod2.Close() })
	require.True(t, fastMod2.CacheHit())

	// Even a module without transcendentals must not collide across FastMath settings.
	noTransExact := compileSource(t, srcTail, Config{Cache: cache})
	require.False(t, noTransExact.CacheHit())
	noTransFast := compileSource(t, srcTail, Config{Cache: cache, FastMath: true})
	require.False(t, noTransFast.CacheHit(), "FastMath profile key must separate non-transcendental modules too")
	require.True(t, compileSource(t, srcTail, Config{Cache: cache, FastMath: true}).CacheHit())

	exactInst := instantiate(t, exactMod)
	fastInst := instantiate(t, fastMod)

	negZero := math.Copysign(0, -1)
	unaryInputs := []float64{
		0, negZero, 1, -1, 0.5, -0.5, 2.5, -2.5, 100.123, -100.123,
		1e10, -1e10, 709.0, -745.0, 1e-308, math.Inf(1), math.Inf(-1), math.NaN(),
	}

	assertExact := func(label string, got, want float64) {
		t.Helper()

		if math.IsNaN(want) {
			require.True(t, math.IsNaN(got), "%s: got %v, want NaN", label, got)

			return
		}

		require.Equal(t, math.Float64bits(want), math.Float64bits(got),
			"%s: got %.17g want %.17g", label, got, want)
	}

	assertApprox := func(label string, got, want float64, maxULP uint64) {
		t.Helper()

		if math.IsNaN(want) {
			require.True(t, math.IsNaN(got), "%s: got %v, want NaN", label, got)

			return
		}

		if math.IsInf(want, 0) || want == 0 {
			assertExact(label, got, want)

			return
		}

		ia := int64(math.Float64bits(got))
		if ia < 0 {
			ia = math.MinInt64 - ia
		}

		ib := int64(math.Float64bits(want))
		if ib < 0 {
			ib = math.MinInt64 - ib
		}

		var diff uint64
		if ia > ib {
			diff = uint64(ia - ib)
		} else {
			diff = uint64(ib - ia)
		}

		require.LessOrEqual(t, diff, maxULP, "%s: got %.17g want %.17g (ULP %d)", label, got, want, diff)
	}

	for _, name := range []string{"fSin", "fCos", "fTan", "fExp", "fLog", "fPow15"} {
		eFn := mustFunc(t, exactInst, name)
		fFn := mustFunc(t, fastInst, name)

		for _, x := range unaryInputs {
			want := callQJS(name, x)

			gotExact, callErr := eFn.CallFloat64(ctx, x)
			require.NoError(t, callErr)
			assertExact(name+" exact", gotExact, want)

			gotFast, callErr := fFn.CallFloat64(ctx, x)
			require.NoError(t, callErr)
			assertApprox(name+" fast", gotFast, want, 4)
		}
	}

	// Verify general Math.pow edge cases and accuracy.
	powPairs := [][2]float64{
		{2, 10}, {3.14, 2.71}, {0.5, -3.5}, {-2, 3}, {-2, 1.5},
		{0, 0}, {negZero, -3}, {negZero, 2}, {math.NaN(), 0}, {1, math.Inf(1)},
		{-1, math.Inf(1)}, {math.Inf(-1), 1.5}, {math.Inf(-1), 3},
	}
	ePow := mustFunc(t, exactInst, "fPow")
	fPow := mustFunc(t, fastInst, "fPow")

	for _, p := range powPairs {
		want := callQJS("fPow", p[0], p[1])

		gotExact, callErr := ePow.CallFloat64(ctx, p[0], p[1])
		require.NoError(t, callErr)
		assertExact("fPow exact", gotExact, want)

		gotFast, callErr := fPow.CallFloat64(ctx, p[0], p[1])
		require.NoError(t, callErr)
		assertApprox("fPow fast", gotFast, want, 4)
	}

	// Verify trigLoop(10000): exact matches QuickJS bit-for-bit, FastMath stays within 1e-8.
	wantLoop := callQJS("trigLoop", float64(10000))
	gotExactLoop, err := mustFunc(t, exactInst, "trigLoop").CallFloat64(ctx, 10000)
	require.NoError(t, err)
	assertExact("trigLoop exact", gotExactLoop, wantLoop)

	gotFastLoop, err := mustFunc(t, fastInst, "trigLoop").CallFloat64(ctx, 10000)
	require.NoError(t, err)
	require.InDelta(t, wantLoop, gotFastLoop, 1e-8)
}
