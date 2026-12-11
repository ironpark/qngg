package build

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// A strict decoder of the Wasm modules baseline emits, for the frame-state
// cross-check: it fails on any opcode it has no immediate rule for.

type wasmInst struct {
	op   byte
	sub  uint32 // 0xfc sub-opcode
	imm  uint64 // first immediate (index, const, depth); memarg offset for loads/stores
	simm int64  // i32/i64 const value
}

type wasmModule struct {
	funcImports int
	importIdx   map[string]int // function imports by field name
	bodies      [][]wasmInst   // by defined function index
}

type wasmReader struct {
	b   []byte
	pos int
	err error
}

func (r *wasmReader) fail(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf("wasm offset %d: %s", r.pos, fmt.Sprintf(format, args...))
	}

	r.pos = len(r.b)
}

func (r *wasmReader) byte() byte {
	if r.pos >= len(r.b) {
		r.fail("unexpected end")

		return 0
	}

	c := r.b[r.pos]
	r.pos++

	return c
}

func (r *wasmReader) u32() uint64 {
	var v uint64

	for shift := 0; shift < 64; shift += 7 {
		c := r.byte()
		v |= uint64(c&0x7f) << shift

		if c&0x80 == 0 {
			return v
		}
	}

	r.fail("bad leb")

	return 0
}

func (r *wasmReader) sleb() int64 {
	var (
		v     int64
		shift uint
		c     byte
	)

	for {
		c = r.byte()
		v |= int64(c&0x7f) << shift
		shift += 7

		if c&0x80 == 0 || shift >= 70 {
			break
		}
	}

	if shift < 64 && c&0x40 != 0 {
		v |= -1 << shift
	}

	return v
}

func (r *wasmReader) bytes(n int) []byte {
	if n < 0 || r.pos+n > len(r.b) {
		r.fail("bad length %d", n)

		return nil
	}

	s := r.b[r.pos : r.pos+n]
	r.pos += n

	return s
}

func (r *wasmReader) name() string { return string(r.bytes(int(r.u32()))) }

func parseWasm(b []byte) (*wasmModule, error) {
	if len(b) < 8 || binary.LittleEndian.Uint32(b) != 0x6d736100 {
		return nil, errors.New("not a wasm module")
	}

	m := &wasmModule{importIdx: map[string]int{}}
	r := &wasmReader{b: b, pos: 8}

	for r.pos < len(r.b) && r.err == nil {
		id := r.byte()
		size := int(r.u32())
		sec := &wasmReader{b: r.bytes(size)}

		switch id {
		case 2:
			m.parseImports(sec)
		case 10:
			m.parseCode(sec)
		}

		if sec.err != nil {
			return nil, sec.err
		}
	}

	return m, r.err
}

func (m *wasmModule) parseImports(r *wasmReader) {
	for n := r.u32(); n > 0 && r.err == nil; n-- {
		r.name()
		field := r.name()

		switch kind := r.byte(); kind {
		case 0: // func
			r.u32()
			m.importIdx[field] = m.funcImports
			m.funcImports++
		case 1: // table
			r.byte()
			readLimits(r)
		case 2: // memory
			readLimits(r)
		case 3: // global
			r.byte()
			r.byte()
		default:
			r.fail("import kind %d", kind)
		}
	}
}

func readLimits(r *wasmReader) {
	if flags := r.byte(); flags&1 != 0 {
		r.u32()
		r.u32()
	} else {
		r.u32()
	}
}

func (m *wasmModule) parseCode(r *wasmReader) {
	for n := r.u32(); n > 0 && r.err == nil; n-- {
		body := &wasmReader{b: r.bytes(int(r.u32()))}

		for g := body.u32(); g > 0 && body.err == nil; g-- {
			body.u32()
			body.byte()
		}

		var insts []wasmInst

		for body.pos < len(body.b) && body.err == nil {
			insts = append(insts, readInst(body))
		}

		if body.err != nil {
			r.err = body.err

			return
		}

		m.bodies = append(m.bodies, insts)
	}
}

func readInst(r *wasmReader) wasmInst {
	in := wasmInst{op: r.byte()}

	switch op := in.op; {
	case op == 0x00 || op == 0x01 || op == 0x05 || op == 0x0b || op == 0x0f || op == 0x1a || op == 0x1b ||
		op == 0xd1 || op >= 0x45 && op <= 0xc4:
	case op >= 0x02 && op <= 0x04: // block type
		if c := r.b[min(r.pos, len(r.b)-1)]; c == 0x40 || c >= 0x6f && c <= 0x7f {
			r.byte()
		} else {
			r.sleb()
		}
	case op == 0x0c || op == 0x0d || op == 0x10 || op == 0x12 || op >= 0x20 && op <= 0x26 || op == 0xd2:
		in.imm = r.u32()
	case op == 0x0e:
		for n := r.u32(); n > 0 && r.err == nil; n-- {
			r.u32()
		}

		r.u32()
	case op == 0x11 || op == 0x13:
		in.imm = r.u32()
		r.u32()
	case op == 0x1c:
		for n := r.u32(); n > 0 && r.err == nil; n-- {
			r.byte()
		}
	case op >= 0x28 && op <= 0x3e: // memarg
		r.u32()
		in.imm = r.u32()
	case op == 0x3f || op == 0x40:
		r.byte()
	case op == 0x41 || op == 0x42:
		in.simm = r.sleb()
		in.imm = uint64(in.simm)
	case op == 0x43:
		in.imm = uint64(binary.LittleEndian.Uint32(r.bytes(4)))
	case op == 0x44:
		in.imm = math.Float64bits(math.Float64frombits(binary.LittleEndian.Uint64(r.bytes(8))))
	case op == 0xd0:
		r.byte()
	case op == 0xfc:
		in.sub = uint32(r.u32())
		readFC(r, in.sub)
	default:
		r.fail("unknown opcode 0x%02x", op)
	}

	return in
}

func readFC(r *wasmReader, sub uint32) {
	switch {
	case sub <= 7:
	case sub == 8:
		r.u32()
		r.byte()
	case sub == 9 || sub == 13 || sub >= 15 && sub <= 17:
		r.u32()
	case sub == 10:
		r.byte()
		r.byte()
	case sub == 11:
		r.byte()
	case sub == 12 || sub == 14:
		r.u32()
		r.u32()
	default:
		r.fail("unknown 0xfc sub-opcode %d", sub)
	}
}
