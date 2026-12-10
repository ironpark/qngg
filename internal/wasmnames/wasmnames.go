// Package wasmnames recovers readable names for the functions a WebAssembly
// module defines, from its export section and its "name" custom section,
// without changing the module.
//
// Functions are numbered as Wasmtime's guest profiler numbers them in
// "<wasm function N>": N is the index among the functions the module defines,
// not counting imported functions.
package wasmnames

import (
	"errors"
	"fmt"
)

const (
	sectionCustom   = 0
	sectionImport   = 2
	sectionFunction = 3
	sectionExport   = 7

	externFunc   = 0
	externTable  = 1
	externMemory = 2
	externGlobal = 3
	externTag    = 4

	nameSubsectionFunctions = 1
)

var errTruncated = errors.New("wasmnames: truncated module")

// Module describes the functions of a WebAssembly module.
type Module struct {
	// Names names the functions the module defines, by defined function index
	// (imports excluded). A function named in the name section keeps that
	// name; otherwise it takes the name of its first export. Functions with
	// neither are absent.
	Names map[uint32]string
	// Imported is the number of functions the module imports: the index of
	// its first defined function in the function index space.
	Imported uint32
	// Defined is the number of functions the module defines.
	Defined uint32
}

// Parse reads the functions of wasm.
func Parse(wasm []byte) (Module, error) {
	names, imported, defined, err := parse(wasm)
	if err != nil {
		return Module{}, err
	}

	return Module{Names: names, Imported: imported, Defined: defined}, nil
}

func parse(wasm []byte) (names map[uint32]string, imported, defined uint32, err error) {
	if len(wasm) < 8 || string(wasm[:4]) != "\x00asm" {
		return nil, 0, 0, errors.New("wasmnames: not a WebAssembly module")
	}

	r := reader{buf: wasm, pos: 8}
	exports := map[uint32]string{}
	debug := map[uint32]string{}

	for r.pos < len(r.buf) {
		id, err := r.byte()
		if err != nil {
			return nil, 0, 0, err
		}

		size, err := r.u32()
		if err != nil {
			return nil, 0, 0, err
		}

		end := r.pos + int(size)
		if end > len(r.buf) || end < r.pos {
			return nil, 0, 0, errTruncated
		}

		sec := reader{buf: r.buf[:end], pos: r.pos}

		switch id {
		case sectionImport:
			if imported, err = countFuncImports(&sec); err != nil {
				return nil, 0, 0, err
			}
		case sectionFunction:
			if defined, err = sec.u32(); err != nil {
				return nil, 0, 0, err
			}
		case sectionExport:
			if err := readExports(&sec, exports); err != nil {
				return nil, 0, 0, err
			}
		case sectionCustom:
			// A malformed name section only loses names; the module is valid.
			_ = readNameSection(&sec, debug)
		}

		r.pos = end
	}

	names = make(map[uint32]string, len(exports)+len(debug))

	for idx, name := range exports {
		if idx >= imported {
			names[idx-imported] = name
		}
	}

	for idx, name := range debug {
		if idx >= imported {
			names[idx-imported] = name
		}
	}

	return names, imported, defined, nil
}

func countFuncImports(r *reader) (uint32, error) {
	count, err := r.u32()
	if err != nil {
		return 0, err
	}

	var funcs uint32

	for range count {
		if _, err := r.name(); err != nil {
			return 0, err
		}

		if _, err := r.name(); err != nil {
			return 0, err
		}

		kind, err := r.byte()
		if err != nil {
			return 0, err
		}

		if err := skipImportDesc(r, kind); err != nil {
			return 0, err
		}

		if kind == externFunc {
			funcs++
		}
	}

	return funcs, nil
}

func skipImportDesc(r *reader, kind byte) error {
	switch kind {
	case externFunc:
		_, err := r.u32()

		return err
	case externTable:
		if _, err := r.byte(); err != nil { // reference type
			return err
		}

		return r.skipLimits()
	case externMemory:
		return r.skipLimits()
	case externGlobal:
		if _, err := r.byte(); err != nil { // value type
			return err
		}

		_, err := r.byte() // mutability

		return err
	case externTag:
		if _, err := r.byte(); err != nil { // attribute
			return err
		}

		_, err := r.u32()

		return err
	default:
		return fmt.Errorf("wasmnames: unknown import kind %#x", kind)
	}
}

func readExports(r *reader, out map[uint32]string) error {
	count, err := r.u32()
	if err != nil {
		return err
	}

	for range count {
		name, err := r.name()
		if err != nil {
			return err
		}

		kind, err := r.byte()
		if err != nil {
			return err
		}

		idx, err := r.u32()
		if err != nil {
			return err
		}

		if _, dup := out[idx]; kind == externFunc && !dup {
			out[idx] = name
		}
	}

	return nil
}

func readNameSection(r *reader, out map[uint32]string) error {
	name, err := r.name()
	if err != nil || name != "name" {
		return err
	}

	for r.pos < len(r.buf) {
		id, err := r.byte()
		if err != nil {
			return err
		}

		size, err := r.u32()
		if err != nil {
			return err
		}

		end := r.pos + int(size)
		if end > len(r.buf) || end < r.pos {
			return errTruncated
		}

		if id == nameSubsectionFunctions {
			sub := reader{buf: r.buf[:end], pos: r.pos}

			count, err := sub.u32()
			if err != nil {
				return err
			}

			for range count {
				idx, err := sub.u32()
				if err != nil {
					return err
				}

				fn, err := sub.name()
				if err != nil {
					return err
				}

				out[idx] = fn
			}
		}

		r.pos = end
	}

	return nil
}

type reader struct {
	buf []byte
	pos int
}

func (r *reader) byte() (byte, error) {
	if r.pos >= len(r.buf) {
		return 0, errTruncated
	}

	b := r.buf[r.pos]
	r.pos++

	return b, nil
}

func (r *reader) u32() (uint32, error) {
	var (
		v     uint32
		shift uint
	)

	for {
		b, err := r.byte()
		if err != nil {
			return 0, err
		}

		if shift == 28 && b > 0x0f {
			return 0, errors.New("wasmnames: malformed LEB128")
		}

		v |= uint32(b&0x7f) << shift
		if b < 0x80 {
			return v, nil
		}

		shift += 7
	}
}

func (r *reader) name() (string, error) {
	n, err := r.u32()
	if err != nil {
		return "", err
	}

	if int(n) > len(r.buf)-r.pos {
		return "", errTruncated
	}

	s := string(r.buf[r.pos : r.pos+int(n)])
	r.pos += int(n)

	return s, nil
}

func (r *reader) skipLimits() error {
	flags, err := r.byte()
	if err != nil {
		return err
	}

	if err := r.skipLEB(); err != nil { // minimum
		return err
	}

	if flags&1 != 0 {
		return r.skipLEB() // maximum
	}

	return nil
}

// skipLEB skips an unsigned LEB128 number of any width (memory64 limits are
// 64-bit).
func (r *reader) skipLEB() error {
	for {
		b, err := r.byte()
		if err != nil {
			return err
		}

		if b < 0x80 {
			return nil
		}
	}
}
