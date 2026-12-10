package webassembly

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ironpark/qngg"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const jsExceptionTrapPrefix = "__qngg_js_ex:"

type jsErrorKind uint8

const (
	errNone jsErrorKind = iota
	errTypeError
	errRangeError
	errCompileError
	errLinkError
	errRuntimeError
	errRethrowJS
	errInterrupted
)

type classifiedError struct {
	kind    jsErrorKind
	message string
	exID    int32
}

func (e *Env) initStore() {
	store := wasmtime.NewStore(e.engine)
	store.Limiter(
		e.cfg.maxMemory,
		e.cfg.maxTableElements,
		e.cfg.maxInstances,
		e.cfg.maxTables,
		e.cfg.maxMemories,
	)

	// Register epoch deadline callback once for the lifetime of the Store to
	// avoid per-call Rust Box reallocations and nested re-entrancy hazards.
	store.SetEpochDeadlineCallback(func() (uint64, error) {
		if e.activeCtx != nil {
			if err := e.activeCtx.Err(); err != nil {
				e.interrupted = true

				return 0, fmt.Errorf("webassembly: %w", err)
			}
		}

		// Spurious wake-up from another concurrent Runtime incrementing guestEngine's epoch.
		return 1, nil
	})

	e.store = store
	e.storeStack = []wasmtime.Storelike{store}
}

func (e *Env) activeStore() wasmtime.Storelike {
	return e.storeStack[len(e.storeStack)-1]
}

func (e *Env) pushCaller(caller *wasmtime.Caller) {
	e.storeStack = append(e.storeStack, caller)
}

func (e *Env) popCaller() {
	e.storeStack = e.storeStack[:len(e.storeStack)-1]
}

func (e *Env) pushCallFrame(syncHook, importDispatch *qngg.Value) {
	e.callFrames = append(e.callFrames, activeCallFrame{
		syncHook:       syncHook,
		importDispatch: importDispatch,
	})
}

func (e *Env) popCallFrame() {
	e.callFrames = e.callFrames[:len(e.callFrames)-1]
}

func (e *Env) currentCallFrame() (activeCallFrame, bool) {
	if len(e.callFrames) == 0 {
		return activeCallFrame{}, false
	}

	return e.callFrames[len(e.callFrames)-1], true
}

// enterGuest arms epoch interruption on the outermost guest Wasm entry and
// returns a cleanup function that must be deferred.
func (e *Env) enterGuest(ctx context.Context) (func(), error) {
	if e.closed || e.store == nil {
		return nil, ErrClosed
	}

	if !e.disableInterruption && ctx != nil && ctx.Err() != nil {
		e.interrupted = true
		e.signalHostInterrupt()

		return nil, fmt.Errorf("%w: %w", qngg.ErrInterrupted, context.Cause(ctx))
	}

	var stop func() bool

	outermost := e.guestCallDepth == 0
	if outermost {
		e.interrupted = false

		if !e.disableInterruption && ctx != nil {
			e.activeCtx = ctx
			e.store.SetEpochDeadline(1)
			stop = context.AfterFunc(ctx, e.engine.IncrementEpoch)
		}
	}

	e.guestCallDepth++

	return func() {
		e.guestCallDepth--

		if outermost {
			if stop != nil {
				stop()
			}

			e.activeCtx = nil
		}
	}, nil
}

// signalHostInterrupt nudges the outer QuickJS engine epoch as well so that
// InterruptStrict cannot race with guest Wasm returning an error.
func (e *Env) signalHostInterrupt() {
	if e.hostEngine != nil {
		e.hostEngine.IncrementEpoch()
	}
}

// classifyGuestErr maps a Wasmtime execution/instantiation error in strict
// priority order: interruption > stashed JS exception > Trap (RuntimeError) >
// LinkError / RangeError.
func (e *Env) classifyGuestErr(ctx context.Context, err error, isInstantiate bool) classifiedError {
	if err == nil {
		return classifiedError{}
	}

	if !e.disableInterruption && (e.interrupted || (ctx != nil && ctx.Err() != nil)) {
		e.signalHostInterrupt()

		return classifiedError{kind: errInterrupted, message: qngg.ErrInterrupted.Error()}
	}

	if exID, ok := extractJSExceptionTrap(err); ok {
		return classifiedError{kind: errRethrowJS, exID: exID}
	}

	if strings.Contains(err.Error(), v128CallTrapMsg) {
		return classifiedError{kind: errTypeError, message: "cannot pass or return v128 across JS/WebAssembly boundary"}
	}

	if trap, ok := errors.AsType[*wasmtime.Trap](err); ok {
		msg := trap.Message()
		if msg == "" {
			msg = err.Error()
		}

		return classifiedError{kind: errRuntimeError, message: msg}
	}

	msg := err.Error()
	if isInstantiate {
		if strings.Contains(msg, "memory minimum size") ||
			strings.Contains(msg, "exceeds limit") ||
			strings.Contains(msg, "resource limiter") {
			return classifiedError{kind: errRangeError, message: msg}
		}

		return classifiedError{kind: errLinkError, message: msg}
	}

	return classifiedError{kind: errRuntimeError, message: msg}
}

func extractJSExceptionTrap(err error) (int32, bool) {
	msg := err.Error()

	var trap *wasmtime.Trap
	if errors.As(err, &trap) && trap.Message() != "" {
		msg = trap.Message()
	}

	idx := strings.Index(msg, jsExceptionTrapPrefix)
	if idx < 0 {
		return 0, false
	}

	rest := msg[idx+len(jsExceptionTrapPrefix):]
	if end := strings.IndexAny(rest, "\r\n \t"); end >= 0 {
		rest = rest[:end]
	}

	id, parseErr := strconv.ParseInt(rest, 10, 32)
	if parseErr != nil {
		return 0, false
	}

	return int32(id), true
}

func newJSExceptionTrap(exID int32) *wasmtime.Trap {
	return wasmtime.NewTrap(jsExceptionTrapPrefix + strconv.FormatInt(int64(exID), 10))
}
