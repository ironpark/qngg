package qjsbc

import (
	"encoding/binary"
	"math"
)

// Decode parses and validates a BC_VERSION 29 image. Every error it returns
// is a *Error. It never panics, whatever the input.
func Decode(data []byte, lim Limits) (*File, error) {
	return decodeImage(data, lim, scopeScript)
}

// DecodeFunction parses and validates a BC_VERSION 29 image containing a single
// standalone JSFunctionBytecode serialized by JS_WriteObject (such as a hot
// nested closure or method captured during automatic tier-up). Unlike Decode,
// the root function may declare closure variables captured from an enclosing
// scope not present in the image; nested child functions are still validated
// against their decoded parent.
func DecodeFunction(data []byte, lim Limits) (*File, error) {
	return decodeImage(data, lim, scopeDetached)
}

func decodeImage(data []byte, lim Limits, rootScope funcScope) (*File, error) {
	lim = lim.WithDefaults()

	if len(data) < 6 {
		return nil, &Error{Kind: ErrMalformed, Detail: "input shorter than the 6-byte minimum"}
	}

	if len(data) > lim.MaxBytecodeBytes {
		return nil, &Error{Kind: ErrLimit, Detail: "input exceeds MaxBytecodeBytes"}
	}

	if data[0] != bcVersion {
		return nil, &Error{Kind: ErrVersion, Detail: "version byte is not 29"}
	}

	// QuickJS accepts 0xFFFFFFFF as "skip the check"; Decode does not.
	if want, got := binary.LittleEndian.Uint32(data[1:5]), bcChecksum(data[5:]); want != got {
		return nil, &Error{Offset: 1, Kind: ErrChecksum, Detail: "stored checksum does not match the payload"}
	}

	r := &reader{buf: data, pos: 5, lim: lim, file: &File{}}

	if err := r.readAtomTable(); err != nil {
		return nil, err
	}

	if err := r.readRoot(rootScope); err != nil {
		return nil, err
	}

	if r.pos != len(data) {
		return nil, r.malformed("%d trailing bytes after the root object", r.remaining())
	}

	return r.file, nil
}

// bcChecksum is QuickJS's bc_csum, ported literally: the loop stops while
// more than 4 bytes remain, so when exactly 4 bytes are left they do not
// contribute to the hash (only 1 to 3 trailing bytes are folded in).
func bcChecksum(p []byte) uint32 {
	const k = 0x9e370001

	var h uint32

	i := 0
	for ; i+4 < len(p); i += 4 {
		h += binary.LittleEndian.Uint32(p[i:])
		h *= k
	}

	var a, b, c uint32

	switch len(p) - i {
	case 3:
		c = uint32(p[i+2])

		fallthrough
	case 2:
		b = uint32(p[i+1])

		fallthrough
	case 1:
		a = uint32(p[i])
	}

	h += a | b<<8 | c<<16
	h *= k

	return h
}

// Funcs returns Root followed by every nested function of the file in
// pre-order (each function before the functions in its constant pool).
func (f *File) Funcs() []*Func { return f.funcs }

// readRoot decodes the root object, which must be a function (script or
// detached function bytecode) or a module.
func (r *reader) readRoot(rootScope funcScope) error {
	start := r.pos

	tag, err := r.u8("root tag")
	if err != nil {
		return err
	}

	switch tag {
	case bcTagFunctionBytecode:
		root, err := r.readFunction(nil, rootScope)
		if err != nil {
			return err
		}

		r.file.Root = root

		return nil
	case bcTagModule:
		if rootScope == scopeDetached {
			return r.errAt(start, ErrMalformed, "root object has tag %d, want function bytecode", tag)
		}

		return r.readModule()
	default:
		return r.errAt(start, ErrMalformed, "root object has tag %d, want function bytecode or module", tag)
	}
}

// readConst decodes one constant-pool entry of parent.
func (r *reader) readConst(parent *Func) (Const, error) {
	start := r.pos

	tag, err := r.u8("constant tag")
	if err != nil {
		return Const{}, err
	}

	if tag == bcTagFunctionBytecode {
		fn, err := r.readFunction(parent, scopeNested)
		if err != nil {
			return Const{}, err
		}

		return Const{Kind: ConstFunc, Func: fn}, nil
	}

	if err := r.enter(); err != nil {
		return Const{}, err
	}
	defer r.leave()

	return r.readValue(start, tag)
}

// readNested decodes (and discards) a value nested in an object, array or
// template literal. Functions and modules are rejected there: the compiler
// never emits them and they would not be reachable through Func.CPool.
func (r *reader) readNested() error {
	start := r.pos

	tag, err := r.u8("value tag")
	if err != nil {
		return err
	}

	if err := r.enter(); err != nil {
		return err
	}
	defer r.leave()

	_, err = r.readValue(start, tag)

	return err
}

// readValue decodes a non-function value whose tag has been read.
func (r *reader) readValue(start int, tag byte) (Const, error) {
	switch tag {
	case bcTagNull:
		return Const{Kind: ConstNull}, nil
	case bcTagUndefined:
		return Const{Kind: ConstUndefined}, nil
	case bcTagBoolFalse, bcTagBoolTrue:
		return Const{Kind: ConstBool, Bool: tag == bcTagBoolTrue}, nil
	case bcTagInt32:
		// dbuf_put_sleb128 is ZigZag over an unsigned LEB128.
		u, err := r.uleb32("int32")

		return Const{Kind: ConstInt32, Int: int32(u>>1) ^ -int32(u&1)}, err
	case bcTagFloat64:
		u, err := r.u64("float64")

		return Const{Kind: ConstFloat64, Num: math.Float64frombits(u)}, err
	case bcTagString:
		s, err := r.readString("string")

		return Const{Kind: ConstString, Str: s.text}, err
	case bcTagObject:
		return Const{Kind: ConstOther}, r.skipObject()
	case bcTagArray, bcTagTemplateObject:
		return Const{Kind: ConstOther}, r.skipArray(tag == bcTagTemplateObject)
	case bcTagBigInt:
		return Const{Kind: ConstOther}, r.skipBigInt()
	case bcTagRegExp:
		return Const{Kind: ConstOther}, r.skipRegExp()
	default:
		return Const{}, r.errAt(start, ErrMalformed, "unsupported value tag %d", tag)
	}
}

// skipArray skips BC_TAG_ARRAY / BC_TAG_TEMPLATE_OBJECT. A template object
// is followed by its raw strings object (JS_ReadArray).
func (r *reader) skipArray(template bool) error {
	n, err := r.count(1, r.objectBudget(), "array length")
	if err != nil {
		return err
	}

	if template {
		n++
	}

	if err := r.addObjects(n); err != nil {
		return err
	}

	for range n {
		if err := r.readNested(); err != nil {
			return err
		}
	}

	return nil
}

// skipObject skips BC_TAG_OBJECT: count, then (atom, value) pairs.
func (r *reader) skipObject() error {
	n, err := r.count(2, r.objectBudget(), "object property count")
	if err != nil {
		return err
	}

	if err := r.addObjects(n); err != nil {
		return err
	}

	for range n {
		if _, err := r.atom("property name"); err != nil {
			return err
		}

		if err := r.readNested(); err != nil {
			return err
		}
	}

	return nil
}

// maxBigIntBytes is the largest BigInt JS_ReadBigInt accepts
// (JS_BIGINT_MAX_SIZE limbs of 32 bits).
const maxBigIntBytes = (1024 * 1024 / 32) * 4

func (r *reader) skipBigInt() error {
	start := r.pos

	n, err := r.uleb32("BigInt length")
	if err != nil {
		return err
	}

	if n > maxBigIntBytes {
		return r.errAt(start, ErrMalformed, "BigInt of %d bytes too large", n)
	}

	_, err = r.bytes(n, "BigInt")

	return err
}

// skipRegExp skips BC_TAG_REGEXP: a pattern string and an 8-bit string of
// regexp bytecode that must pass lre_check_bytecode.
func (r *reader) skipRegExp() error {
	if _, err := r.readString("regexp pattern"); err != nil {
		return err
	}

	start := r.pos

	hdr, err := r.uleb32("regexp bytecode")
	if err != nil {
		return err
	}

	if hdr&1 != 0 || hdr>>1 > jsStringLenMax {
		return r.errAt(start, ErrMalformed, "bad regexp bytecode")
	}

	bc, err := r.bytes(hdr>>1, "regexp bytecode")
	if err != nil {
		return err
	}

	const headerLen = 8
	if len(bc) < headerLen || uint64(binary.LittleEndian.Uint32(bc[4:])) > uint64(len(bc)-headerLen) {
		return r.errAt(start, ErrMalformed, "bad regexp bytecode")
	}

	return nil
}
