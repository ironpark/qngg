package aot

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// Sentinel errors. Compare with errors.Is; the typed errors below unwrap to
// them where noted.
var (
	ErrClosed            = errors.New("aot: closed")
	ErrNotCompiled       = errors.New("aot: function was not AOT-compiled")
	ErrSignatureMismatch = errors.New("aot: argument or return signature mismatch")
	ErrConcurrentUse     = errors.New("aot: concurrent use of instance")
	ErrESModuleBind      = errors.New("aot: ES module cannot be bound to global scope")
	ErrAlreadyBound      = errors.New("aot: runtime already has an active AOT binding")

	ErrBytecodeVersion   = errors.New("aot: unsupported QuickJS bytecode version")
	ErrBytecodeChecksum  = errors.New("aot: QuickJS bytecode checksum mismatch")
	ErrBytecodeMalformed = errors.New("aot: malformed QuickJS bytecode")
	ErrBytecodeLimit     = errors.New("aot: QuickJS bytecode exceeds compile limit")
)

// TrapKind classifies a deliberate trap raised by compiled code.
type TrapKind uint8

// Trap kinds.
const (
	TrapStackOverflow TrapKind = iota + 1
	TrapMemoryLimit
	TrapRangeError
	TrapOutOfBounds
	TrapUninitialized // TDZ ReferenceError
)

// String returns a short description of the trap kind.
func (k TrapKind) String() string {
	switch k {
	case TrapStackOverflow:
		return "stack overflow"
	case TrapMemoryLimit:
		return "memory limit exceeded"
	case TrapRangeError:
		return "range error"
	case TrapOutOfBounds:
		return "out of bounds access"
	case TrapUninitialized:
		return "uninitialized variable"
	default:
		return "TrapKind(" + strconv.Itoa(int(k)) + ")"
	}
}

// TrapError reports that a compiled function stopped with a trap. Cause, when
// set, is the underlying error (for example the Wasmtime trap).
type TrapError struct {
	Func  string
	Kind  TrapKind
	Cause error
}

func (e *TrapError) Error() string {
	msg := "aot: " + e.Kind.String()
	if e.Func != "" {
		msg += " in " + strconv.Quote(e.Func)
	}

	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}

	return msg
}

// Unwrap returns Cause.
func (e *TrapError) Unwrap() error { return e.Cause }

// BytecodeError reports that a QuickJS bytecode image was rejected. Kind is
// one of ErrBytecodeVersion, ErrBytecodeChecksum, ErrBytecodeMalformed or
// ErrBytecodeLimit, so errors.Is(err, ErrBytecodeChecksum) works on it.
type BytecodeError struct {
	Offset int // byte offset in the input where decoding failed
	Kind   error
	Detail string
}

func (e *BytecodeError) Error() string {
	kind := e.Kind
	if kind == nil {
		kind = ErrBytecodeMalformed
	}

	msg := fmt.Sprintf("%v at offset %d", kind, e.Offset)
	if e.Detail != "" {
		msg += ": " + e.Detail
	}

	return msg
}

// Unwrap returns Kind.
func (e *BytecodeError) Unwrap() error { return e.Kind }

// BindError reports that a compiled function could not be bound to a
// runtime's global scope.
type BindError struct {
	Name   string
	Detail string
}

func (e *BindError) Error() string {
	return fmt.Sprintf("aot: cannot bind %q: %s", e.Name, e.Detail)
}

// InternalError reports a violated compiler invariant (a bug). No input,
// valid or hostile, should ever produce one.
type InternalError struct {
	Func  string
	Stage string
	Cause error
}

func (e *InternalError) Error() string {
	msg := "aot: internal error"
	if e.Stage != "" {
		msg += " in stage " + e.Stage
	}

	if e.Func != "" {
		msg += " for " + strconv.Quote(e.Func)
	}

	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}

	return msg
}

// Unwrap returns Cause.
func (e *InternalError) Unwrap() error { return e.Cause }

// newBytecodeError converts a decoder error to the public *BytecodeError.
func newBytecodeError(e *qjsbc.Error) *BytecodeError {
	var kind error

	switch e.Kind {
	case qjsbc.ErrVersion:
		kind = ErrBytecodeVersion
	case qjsbc.ErrChecksum:
		kind = ErrBytecodeChecksum
	case qjsbc.ErrLimit:
		kind = ErrBytecodeLimit
	default: // qjsbc.ErrMalformed and anything unknown
		kind = ErrBytecodeMalformed
	}

	return &BytecodeError{Offset: e.Offset, Kind: kind, Detail: e.Detail}
}

// decodeError maps an error returned by qjsbc.Decode to the public error
// API: a *qjsbc.Error anywhere in the chain becomes a *BytecodeError, and
// anything else (which the decoder contract rules out) an *InternalError.
func decodeError(err error) error {
	if err == nil {
		return nil
	}

	if qe, ok := errors.AsType[*qjsbc.Error](err); ok {
		return newBytecodeError(qe)
	}

	return &InternalError{Stage: "decode", Cause: err}
}
