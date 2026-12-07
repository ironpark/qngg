package aot

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/stretchr/testify/require"
)

func TestErrorSentinelsAreDistinct(t *testing.T) {
	all := []error{
		ErrClosed, ErrNotCompiled, ErrSignatureMismatch, ErrConcurrentUse, ErrESModuleBind, ErrAlreadyBound,
		ErrBytecodeVersion, ErrBytecodeChecksum, ErrBytecodeMalformed, ErrBytecodeLimit,
	}

	for i, a := range all {
		require.True(t, strings.HasPrefix(a.Error(), "aot: "), a.Error())

		for j, b := range all {
			require.Equal(t, i == j, errors.Is(a, b), "%v vs %v", a, b)
		}
	}
}

func TestErrorTrapKindString(t *testing.T) {
	seen := map[string]bool{}

	for k := TrapStackOverflow; k <= TrapUninitialized; k++ {
		s := k.String()
		require.NotEmpty(t, s)
		require.NotContains(t, s, "TrapKind(")
		require.False(t, seen[s], "duplicate %q", s)
		seen[s] = true
	}

	require.Equal(t, "TrapKind(0)", TrapKind(0).String())
	require.Equal(t, "TrapKind(42)", TrapKind(42).String())
}

func TestErrorTrapError(t *testing.T) {
	cause := errors.New("wasm trap: unreachable")
	err := fmt.Errorf("call: %w", &TrapError{Func: "sum", Kind: TrapOutOfBounds, Cause: cause})

	var te *TrapError
	require.ErrorAs(t, err, &te)
	require.Equal(t, TrapOutOfBounds, te.Kind)
	require.Equal(t, "sum", te.Func)
	require.ErrorIs(t, err, cause)
	require.Equal(t, `aot: out of bounds access in "sum": wasm trap: unreachable`, te.Error())

	bare := &TrapError{Kind: TrapStackOverflow}
	require.NoError(t, bare.Unwrap())
	require.Equal(t, "aot: stack overflow", bare.Error())
	require.NotErrorIs(t, bare, ErrClosed)
}

func TestErrorBytecodeErrorKinds(t *testing.T) {
	kinds := []error{ErrBytecodeVersion, ErrBytecodeChecksum, ErrBytecodeMalformed, ErrBytecodeLimit}

	for _, kind := range kinds {
		err := fmt.Errorf("compile: %w", &BytecodeError{Offset: 12, Kind: kind, Detail: "bad"})

		for _, other := range kinds {
			require.Equal(t, kind == other, errors.Is(err, other), "%v is %v", kind, other)
		}

		var be *BytecodeError
		require.ErrorAs(t, err, &be)
		require.Equal(t, 12, be.Offset)
		require.Equal(t, kind.Error()+" at offset 12: bad", be.Error())
	}

	// A zero BytecodeError still formats.
	require.Equal(t, ErrBytecodeMalformed.Error()+" at offset 0", (&BytecodeError{}).Error())
}

func TestErrorBindError(t *testing.T) {
	err := fmt.Errorf("bind: %w", &BindError{Name: "add", Detail: "global is not writable"})

	var be *BindError
	require.ErrorAs(t, err, &be)
	require.Equal(t, "add", be.Name)
	require.Equal(t, `aot: cannot bind "add": global is not writable`, be.Error())
	require.NotErrorIs(t, err, ErrAlreadyBound)
}

func TestErrorInternalError(t *testing.T) {
	cause := errors.New("phi arity")
	err := fmt.Errorf("compile: %w", &InternalError{Func: "f", Stage: "verify", Cause: cause})

	var ie *InternalError
	require.ErrorAs(t, err, &ie)
	require.Equal(t, "verify", ie.Stage)
	require.ErrorIs(t, err, cause)
	require.Equal(t, `aot: internal error in stage verify for "f": phi arity`, ie.Error())
	require.Equal(t, "aot: internal error", (&InternalError{}).Error())
}

func TestBytecodeErrorFromQJSBC(t *testing.T) {
	cases := []struct {
		kind qjsbc.ErrorKind
		want error
	}{
		{qjsbc.ErrMalformed, ErrBytecodeMalformed},
		{qjsbc.ErrVersion, ErrBytecodeVersion},
		{qjsbc.ErrChecksum, ErrBytecodeChecksum},
		{qjsbc.ErrLimit, ErrBytecodeLimit},
		{0, ErrBytecodeMalformed},
		{99, ErrBytecodeMalformed},
	}

	for _, tc := range cases {
		qe := &qjsbc.Error{Offset: 77, Kind: tc.kind, Detail: "detail"}

		be := newBytecodeError(qe)
		require.ErrorIs(t, be, tc.want)
		require.Equal(t, 77, be.Offset)
		require.Equal(t, "detail", be.Detail)

		// decodeError finds the decoder error anywhere in the chain.
		err := decodeError(fmt.Errorf("decode: %w", qe))

		var got *BytecodeError
		require.ErrorAs(t, err, &got)
		require.Equal(t, *be, *got)
	}

	require.NoError(t, decodeError(nil))

	other := errors.New("not a decoder error")

	var ie *InternalError
	require.ErrorAs(t, decodeError(other), &ie)
	require.Equal(t, "decode", ie.Stage)
	require.ErrorIs(t, ie, other)
}
