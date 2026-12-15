package qngg

import (
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Promises settled from other goroutines. A runtime can only be used from
// one goroutine at a time, so other goroutines do not settle promises
// themselves: they queue the outcome, and the event loop of Eval and Await,
// which waits for queued outcomes as it waits for timers, settles the
// promise on the runtime's goroutine.

// errResolverCollected rejects the promise of a Resolver that was garbage
// collected without being settled.
var errResolverCollected = errors.New("promise resolver was garbage collected without settling the promise")

// asyncQueue holds the outcomes of async Go calls until the event loop
// settles their promises. It does not reference the runtime, so that
// goroutines and Resolvers do not keep an abandoned runtime alive.
type asyncQueue struct {
	// pending counts the promises whose Resolver was created and that are
	// not settled in JavaScript yet. Only the runtime's goroutine uses it.
	pending int

	mu     sync.Mutex
	done   []settlement
	closed bool
	// wake is signaled when an outcome is queued. A stale signal only
	// makes the loop check the queue once more.
	wake chan struct{}
}

func newAsyncQueue() *asyncQueue {
	return &asyncQueue{wake: make(chan struct{}, 1)}
}

// settlement is the outcome of an async Go call: value returns, on the
// runtime's goroutine, the value to resolve the promise with, or to reject
// it with when reject is set. A value error rejects the promise with it.
type settlement struct {
	p      *promiseState
	reject bool
	value  func(*Runtime) (*Value, error)
}

// promiseState holds the resolving functions of a promise settled from Go.
// It is shared by the Resolver and the cleanup that rejects the promise if
// the Resolver is collected first, so it must not reference the Resolver.
type promiseState struct {
	q               *asyncQueue
	resolve, reject uint64 // owned by Go until the promise is settled
	settled         atomic.Bool
}

// queue queues the outcome of the promise, unless it already has one, from
// any goroutine.
func (p *promiseState) queue(reject bool, value func(*Runtime) (*Value, error)) {
	if !p.settled.CompareAndSwap(false, true) {
		return
	}

	q := p.q

	q.mu.Lock()
	if !q.closed {
		q.done = append(q.done, settlement{p: p, reject: reject, value: value})
	}
	q.mu.Unlock()

	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// abandon rejects the promise of a Resolver that was garbage collected.
func (p *promiseState) abandon() {
	p.queue(true, func(*Runtime) (*Value, error) { return nil, errResolverCollected })
}

func (q *asyncQueue) take() []settlement {
	q.mu.Lock()
	done := q.done
	q.done = nil
	q.mu.Unlock()

	return done
}

// close drops the queued outcomes and those queued later.
func (q *asyncQueue) close() {
	q.mu.Lock()
	q.done, q.closed = nil, true
	q.mu.Unlock()
}

// Resolver settles a promise from NewPromise. Unlike the runtime and its
// values, it can be used from any goroutine. Only the first call of
// Resolve or Reject has an effect.
//
// Eval and Await wait for pending promises from NewPromise, as they wait for
// timers, until their context is done: every promise must be settled. A
// Resolver that is garbage collected first rejects its promise.
type Resolver struct {
	p *promiseState
}

// Resolve fulfills the promise with v, which is converted with ToValue
// when the runtime settles the promise, on its own goroutine; a conversion
// error rejects the promise instead. A *Value must not be freed before.
func (res *Resolver) Resolve(v any) {
	res.p.queue(false, func(rt *Runtime) (*Value, error) { return rt.ToValue(v) })
}

// Reject rejects the promise with err, converted with NewError, or with
// undefined if err is nil.
func (res *Resolver) Reject(err error) {
	res.p.queue(true, func(rt *Runtime) (*Value, error) {
		if err == nil {
			return nil, nil
		}

		return rt.NewError(err), nil
	})
}

// NewPromise returns a pending promise and the Resolver that settles it,
// typically from another goroutine. A Go function can return the promise
// to JavaScript and settle it once some work done in the background
// completes; Async does this for typed Go functions.
func (r *Runtime) NewPromise() (*Value, *Resolver) {
	resolvers := r.alloc(16)
	defer r.drop(resolvers)

	raw := r.call(xNewPromiseCapability, r.jsCtx, uint64(resolvers.ptr))
	if tagOf(raw) == tagException {
		panic(r.takeException())
	}

	data := r.view(resolvers.ptr, 16)
	p := &promiseState{
		q:       r.async,
		resolve: binary.LittleEndian.Uint64(data),
		reject:  binary.LittleEndian.Uint64(data[8:]),
	}
	r.async.pending++

	res := &Resolver{p: p}
	runtime.AddCleanup(res, (*promiseState).abandon, p)

	return r.newValue(raw), res
}

// settleQueued settles the promises of the queued outcomes and returns how
// many it settled. An error is only returned when the runtime was
// interrupted.
func (r *Runtime) settleQueued() (int, error) {
	done := r.async.take()
	for i, s := range done {
		r.async.pending--

		if err := r.settleOne(s); err != nil {
			// The runtime cannot run JavaScript anymore: the remaining
			// promises can never be settled.
			r.async.pending -= len(done) - i - 1

			return i, err
		}
	}

	return len(done), nil
}

// settleOne settles the promise of one outcome.
func (r *Runtime) settleOne(s settlement) (err error) {
	defer recoverInterrupt(r, &err)

	p := s.p
	defer r.freeValue(p.resolve)
	defer r.freeValue(p.reject)

	fn := p.resolve
	if s.reject {
		fn = p.reject
	}

	arg, err := convertOutcome(r, s.value)
	if err != nil {
		fn, arg = p.reject, r.NewError(err)
	}

	if arg == nil {
		arg = r.NewUndefined()
	}

	return r.settleWith(fn, arg)
}

// convertOutcome calls value, turning a panic other than an interruption
// into an error.
func convertOutcome(r *Runtime, value func(*Runtime) (*Value, error)) (v *Value, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			if r.interruptErr() != nil {
				panic(rec)
			}

			v, err = nil, newProxyErr(rec)
		}
	}()

	return value(r)
}

// hostWait implements the jsHostWait import: it settles the promises of
// queued outcomes, first waiting up to timeout milliseconds (negative:
// without limit) for one when none is queued. It stops waiting with an
// interruption when the context of the current call is done.
func (r *Runtime) hostWait(timeout int32) (int32, error) {
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	q := r.async

	q.mu.Lock()
	queued := len(q.done) > 0
	q.mu.Unlock()

	// Waiting without limit for no pending promise would never end.
	if !queued && timeout != 0 && (timeout > 0 || q.pending > 0) {
		if err := r.waitAsync(timeout); err != nil {
			return 0, err
		}
	}

	n, err := r.settleQueued()

	return int32(n), err
}

// waitAsync waits until an outcome is queued, timeout milliseconds pass
// (negative: without limit), or the context of the current call is done.
func (r *Runtime) waitAsync(timeout int32) error {
	var expired <-chan time.Time

	if timeout > 0 {
		timer := time.NewTimer(time.Duration(timeout) * time.Millisecond)
		defer timer.Stop()

		expired = timer.C
	}

	var done <-chan struct{}
	if ctx := r.interrupt.ctx; ctx != nil {
		done = ctx.Done()
	}

	select {
	case <-r.async.wake:
	case <-expired:
	case <-done:
		_, err := r.interrupt.check()

		return err
	}

	return nil
}

// AsyncFunc is a Go function wrapped by Async.
type AsyncFunc struct {
	fn any
}

// Type returns the type of the wrapped Go function, or nil for a zero AsyncFunc.
func (a AsyncFunc) Type() reflect.Type { return reflect.TypeOf(a.fn) }

// Async wraps fn, a Go function, so that JavaScript does not wait for it:
// ToValue and Set convert the result to a JavaScript function whose calls
// return a promise and run fn on a goroutine of its own. The promise
// resolves to fn's results, converted as for other Go functions, or rejects
// with its error, or with its panic.
//
// Arguments are converted before fn starts and results after it returns,
// on the runtime's goroutine, and a leading context.Context parameter
// receives the context of the call into JavaScript, as for other Go
// functions. fn itself must not use the runtime or its values, since it
// runs concurrently with JavaScript; parameters of type *Value or of
// function types are rejected.
//
// Eval and Await wait for the pending calls, as they wait for timers.
func Async(fn any) AsyncFunc {
	return AsyncFunc{fn: fn}
}

// asyncFuncToJS converts the function of an AsyncFunc.
func asyncFuncToJS(rt *Runtime, fn any) (_ *Value, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("[Async] %w", err)
		}
	}()

	rval := reflect.ValueOf(fn)
	if !rval.IsValid() || rval.Kind() != reflect.Func {
		return nil, newInvalidGoTypeErr("function", fn)
	}

	if rval.IsNil() {
		return rt.NewNull(), nil
	}

	fnType := rval.Type()
	if err := verifyGoFunc(fnType, fn); err != nil {
		return nil, err
	}

	argsType, takesContext := jsArgsType(fnType)

	for i := range argsType.NumIn() {
		if t := argsType.In(i); t == valuePtrType || t.Kind() == reflect.Func {
			return nil, fmt.Errorf("parameter %d: %s cannot be used outside the runtime's goroutine", i, t)
		}
	}

	return rt.NewFunction(func(call *FunctionCall) (*Value, error) {
		promise, res := rt.NewPromise()

		var goArgs []reflect.Value
		if takesContext {
			goArgs = append(goArgs, reflect.ValueOf(call.Context()))
		}

		goArgs, err := jsFuncArgsToGo(goArgs, call.Args(), argsType)
		if err != nil {
			res.Reject(err)

			return promise, nil
		}

		go runAsync(res, rval, goArgs)

		return promise, nil
	}), nil
}

// jsArgsType returns the type of the parameters of fnType that JavaScript
// arguments fill: all of them, or those after a leading context.Context.
func jsArgsType(fnType reflect.Type) (reflect.Type, bool) {
	if fnType.NumIn() == 0 || fnType.In(0) != contextType {
		return fnType, false
	}

	params := make([]reflect.Type, fnType.NumIn()-1)
	for i := range params {
		params[i] = fnType.In(i + 1)
	}

	return reflect.FuncOf(params, nil, fnType.IsVariadic()), true
}

// runAsync calls fn on its own goroutine and settles the promise of res
// with the outcome. Holding res until then keeps its cleanup from
// rejecting the promise early.
func runAsync(res *Resolver, fn reflect.Value, args []reflect.Value) {
	var results []reflect.Value

	defer func() {
		if rec := recover(); rec != nil {
			res.Reject(newProxyErr(rec))

			return
		}

		res.p.queue(false, func(rt *Runtime) (*Value, error) { return goFuncResultToJs(rt, results) })
	}()

	if fn.Type().IsVariadic() {
		results = fn.CallSlice(args)
	} else {
		results = fn.Call(args)
	}
}

// hostPending implements the jsHostPending import.
func (r *Runtime) hostPending() int32 {
	if r.async.pending > 0 {
		return 1
	}

	return 0
}
