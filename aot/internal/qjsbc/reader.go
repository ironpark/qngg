package qjsbc

import (
	"encoding/binary"
	"fmt"
)

// maxDeclared caps the wire fields QuickJS stores in uint16 and that are not
// followed by per-item wire data (arg_count, var_count, defined_arg_count,
// stack_size, var_ref_count, closure_var_count, var_ref_idx, var_idx).
const maxDeclared = 0xFFFF

// reader is the cursor and resource accounting of one Decode call. Every
// count read from the wire goes through count, so nothing is allocated
// before the claimed size has been checked against the remaining input and
// the Limits budgets.
type reader struct {
	buf []byte
	pos int
	lim Limits

	depth   int // current object/function nesting
	objects int // decoded values, constant-pool entries and module entries
	nfuncs  int // decoded function bytecode objects
	ninsts  int // decoded (normalized) instructions

	file *File
	// atomIDs maps an atom-table index to its canonical AtomID (see
	// readAtomTable): aliases of predefined atoms and duplicate entries
	// resolve to one ID so that AtomIDs stay injective on property keys.
	atomIDs []AtomID
}

func (r *reader) errAt(off int, kind ErrorKind, format string, args ...any) *Error {
	return &Error{Offset: off, Kind: kind, Detail: fmt.Sprintf(format, args...)}
}

func (r *reader) malformed(format string, args ...any) *Error {
	return r.errAt(r.pos, ErrMalformed, format, args...)
}

func (r *reader) remaining() int { return len(r.buf) - r.pos }

func (r *reader) truncated(what string) *Error {
	return r.malformed("truncated %s", what)
}

func (r *reader) u8(what string) (byte, error) {
	if r.remaining() < 1 {
		return 0, r.truncated(what)
	}

	b := r.buf[r.pos]
	r.pos++

	return b, nil
}

func (r *reader) u16(what string) (uint16, error) {
	if r.remaining() < 2 {
		return 0, r.truncated(what)
	}

	v := binary.LittleEndian.Uint16(r.buf[r.pos:])
	r.pos += 2

	return v, nil
}

func (r *reader) u64(what string) (uint64, error) {
	if r.remaining() < 8 {
		return 0, r.truncated(what)
	}

	v := binary.LittleEndian.Uint64(r.buf[r.pos:])
	r.pos += 8

	return v, nil
}

// bytes returns the next n input bytes without copying them.
func (r *reader) bytes(n uint32, what string) ([]byte, error) {
	if uint64(n) > uint64(r.remaining()) {
		return nil, r.truncated(what)
	}

	b := r.buf[r.pos : r.pos+int(n)]
	r.pos += int(n)

	return b, nil
}

// uleb32 reads an unsigned LEB128 value of at most 32 bits. Unlike QuickJS's
// get_leb128, which silently drops the high bits of a fifth byte, it rejects
// a fifth byte that carries more than the four remaining value bits.
func (r *reader) uleb32(what string) (uint32, error) {
	start := r.pos

	var v uint32

	for i := range 5 {
		if r.pos >= len(r.buf) {
			return 0, r.truncated(what)
		}

		b := r.buf[r.pos]
		r.pos++

		if i == 4 && b >= 0x10 {
			return 0, r.errAt(start, ErrMalformed, "%s: LEB128 value overflows 32 bits", what)
		}

		v |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return v, nil
		}
	}

	// Unreachable: the fifth byte is < 0x10 and so ends the value.
	return 0, r.errAt(start, ErrMalformed, "%s: LEB128 value overflows 32 bits", what)
}

// leb16 reads a LEB128 field that QuickJS stores in a uint16
// (bc_get_leb128_u16 truncates; values above 65535 are rejected here).
func (r *reader) leb16(what string) (int, error) {
	start := r.pos

	v, err := r.uleb32(what)
	if err != nil {
		return 0, err
	}

	if v > maxDeclared {
		return 0, r.errAt(start, ErrMalformed, "%s %d exceeds %d", what, v, maxDeclared)
	}

	return int(v), nil
}

// lebInt reads a field QuickJS decodes with bc_get_leb128_int (a uint32
// reinterpreted as a signed int).
func (r *reader) lebInt(what string) (int32, error) {
	v, err := r.uleb32(what)

	return int32(v), err
}

// lebNonNeg reads a bc_get_leb128_int field that must be non-negative.
func (r *reader) lebNonNeg(what string) (int, error) {
	start := r.pos

	v, err := r.lebInt(what)
	if err != nil {
		return 0, err
	}

	if v < 0 {
		return 0, r.errAt(start, ErrMalformed, "%s %d is negative", what, v)
	}

	return int(v), nil
}

// count reads an untrusted item count. Each item occupies at least
// minWire input bytes, so a count the remaining input cannot hold is
// rejected (ErrMalformed) before anything is allocated; max is the budget
// left for this kind of item (ErrLimit).
func (r *reader) count(minWire, maxItems int, what string) (int, error) {
	start := r.pos

	n, err := r.uleb32(what)
	if err != nil {
		return 0, err
	}

	if err := r.checkCount(start, uint64(n), minWire, maxItems, what); err != nil {
		return 0, err
	}

	return int(n), nil
}

// checkCount is count for a value that has already been read.
func (r *reader) checkCount(start int, n uint64, minWire, maxItems int, what string) error {
	if n > uint64(max(maxItems, 0)) {
		return r.errAt(start, ErrLimit, "%s %d exceeds the limit of %d", what, n, max(maxItems, 0))
	}

	if n*uint64(minWire) > uint64(r.remaining()) {
		return r.errAt(start, ErrMalformed, "%s %d exceeds the remaining %d input bytes", what, n, r.remaining())
	}

	return nil
}

// objectBudget returns how many more objects may be decoded.
func (r *reader) objectBudget() int { return r.lim.MaxObjects - r.objects }

// addObjects charges n decoded objects to the MaxObjects budget.
func (r *reader) addObjects(n int) error {
	if n > r.objectBudget() {
		return r.malformedLimit("object count exceeds the limit of %d", r.lim.MaxObjects)
	}

	r.objects += n

	return nil
}

func (r *reader) malformedLimit(format string, args ...any) *Error {
	return r.errAt(r.pos, ErrLimit, format, args...)
}

// enter descends one nesting level; every recursive decoding step calls it
// (and leave on return) so hostile nesting cannot exhaust the Go stack.
func (r *reader) enter() error {
	if r.depth >= r.lim.MaxNesting {
		return r.malformedLimit("nesting depth exceeds the limit of %d", r.lim.MaxNesting)
	}

	r.depth++

	return nil
}

func (r *reader) leave() { r.depth-- }
