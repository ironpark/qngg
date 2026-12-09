package wasmgen_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
)

// A minimal decoder for the instructions the generator emits, to check
// the shape of the structured control flow: no br_table dispatch, exactly
// one loop per natural loop (plus one for a self tail call and one for
// the long division of each inline %), and traps only as bails.

type bodyShape struct {
	loops        int
	brTables     int
	unreachables int
	bareTraps    int // unreachable not directly after global.set $bail
	heapSets     int // global.set $heap: arena resets
	returnCalls  int
	calls        int
}

type wasmReader struct {
	b   []byte
	pos int
}

var errTruncated = errors.New("truncated")

func (r *wasmReader) byte() (byte, error) {
	if r.pos >= len(r.b) {
		return 0, errTruncated
	}

	r.pos++

	return r.b[r.pos-1], nil
}

func (r *wasmReader) uleb() (uint64, error) {
	var v uint64

	for shift := 0; ; shift += 7 {
		c, err := r.byte()
		if err != nil {
			return 0, err
		}

		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v, nil
		}
	}
}

func (r *wasmReader) skip(n int) error {
	if r.pos+n > len(r.b) {
		return errTruncated
	}

	r.pos += n

	return nil
}

// funcBodies returns the instruction bytes of every defined function.
func funcBodies(wasm []byte) ([][]byte, error) {
	r := &wasmReader{b: wasm, pos: 8}

	for r.pos < len(r.b) {
		id, err := r.byte()
		if err != nil {
			return nil, err
		}

		size, err := r.uleb()
		if err != nil {
			return nil, err
		}

		if id != 10 {
			if err := r.skip(int(size)); err != nil {
				return nil, err
			}

			continue
		}

		n, err := r.uleb()
		if err != nil {
			return nil, err
		}

		bodies := make([][]byte, 0, n)

		for range n {
			sz, err := r.uleb()
			if err != nil {
				return nil, err
			}

			body := &wasmReader{b: r.b[r.pos : r.pos+int(sz)]}
			r.pos += int(sz)

			decls, err := body.uleb()
			if err != nil {
				return nil, err
			}

			for range decls {
				if _, err := body.uleb(); err != nil {
					return nil, err
				}

				if _, err := body.byte(); err != nil {
					return nil, err
				}
			}

			bodies = append(bodies, body.b[body.pos:])
		}

		return bodies, nil
	}

	return nil, errors.New("no code section")
}

// shapeOf walks one body. Unknown opcodes are an error, so the walk stays
// in sync with what the generator emits.
func shapeOf(body []byte) (bodyShape, error) {
	var s bodyShape

	r := &wasmReader{b: body}
	prevBailSet := false

	for r.pos < len(r.b) {
		op, _ := r.byte()
		bailSet := false

		var err error

		switch {
		case op == 0x00:
			s.unreachables++
			if !prevBailSet {
				s.bareTraps++
			}
		case op == 0x02 || op == 0x04:
			_, err = r.byte()
		case op == 0x03:
			s.loops++
			_, err = r.byte()
		case op == 0x0e:
			s.brTables++

			return s, nil
		case op == 0x10:
			s.calls++
			_, err = r.uleb()
		case op == 0x12:
			s.returnCalls++
			_, err = r.uleb()
		case op == 0x0c || op == 0x0d || (op >= 0x20 && op <= 0x23) || op == 0x41 || op == 0x42:
			_, err = r.uleb()
		case op == 0x24:
			var idx uint64

			idx, err = r.uleb()
			bailSet = idx == 1

			if idx == 0 {
				s.heapSets++
			}
		case op >= 0x28 && op <= 0x3e:
			if _, err = r.uleb(); err == nil {
				_, err = r.uleb()
			}
		case op == 0x3f || op == 0x40:
			_, err = r.byte()
		case op == 0x43:
			err = r.skip(4)
		case op == 0x44:
			err = r.skip(8)
		case op == 0xfc:
			var sub uint64
			if sub, err = r.uleb(); err == nil && sub == 11 {
				_, err = r.byte()
			}
		case op == 0xfd:
			err = skipSIMDImm(r)
		case op == 0x05 || op == 0x0b || op == 0x0f || op == 0x1a || op == 0x1b || (op >= 0x45 && op <= 0xbf):
		default:
			return s, fmt.Errorf("unknown opcode %#x at %d", op, r.pos-1)
		}

		if err != nil {
			return s, err
		}

		prevBailSet = bailSet
	}

	return s, nil
}

// skipSIMDImm decodes a 0xfd-prefixed SIMD128 sub-opcode and skips its
// immediate operands according to the WebAssembly SIMD128 binary spec.
func skipSIMDImm(r *wasmReader) error {
	sub, err := r.uleb()
	if err != nil {
		return err
	}

	switch {
	case sub <= 11 || sub == 92 || sub == 93:
		if _, err = r.uleb(); err == nil {
			_, err = r.uleb()
		}
	case sub == 12 || sub == 13:
		err = r.skip(16)
	case sub >= 21 && sub <= 34:
		_, err = r.byte()
	case sub >= 84 && sub <= 91:
		if _, err = r.uleb(); err == nil {
			if _, err = r.uleb(); err == nil {
				_, err = r.byte()
			}
		}
	}

	return err
}

// checkShape verifies every compiled function of mod against its CFG and
// returns the shapes.
func checkShape(t testing.TB, mod *ir.Module, wasm []byte) []bodyShape {
	t.Helper()

	bodies, err := funcBodies(wasm)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	shapes := make([]bodyShape, len(mod.Funcs))

	for i, f := range mod.Funcs {
		s, err := shapeOf(bodies[i])
		if err != nil {
			t.Fatalf("f%d: %v", i, err)
		}

		shapes[i] = s

		dom := ir.ComputeDominators(f)

		forest, err := ir.FindLoops(f, dom)
		if err != nil {
			t.Fatal(err)
		}

		vecPlans := ir.AnalyzeVectorLoops(f, dom, forest)

		want := len(forest.Loops) + wasmgen.ModLoops(f)

		for _, b := range f.Blocks {
			if b.Term.Kind == ir.TermTailCall && b.Term.Callee == f.Index {
				want++

				break
			}
		}

		maxLoops := want + len(vecPlans) + wasmgen.UnrollLoops(f)
		if s.loops < want || s.loops > maxLoops || s.brTables != 0 || s.bareTraps != 0 {
			t.Fatalf("f%d: %d loops (want %d..%d), %d br_table, %d bare unreachable\n%s",
				i, s.loops, want, maxLoops, s.brTables, s.bareTraps, ir.Format(f))
		}
	}

	return shapes
}

func TestStructuredShape(t *testing.T) {
	t.Parallel()

	for _, mod := range []*ir.Module{
		build(t, nestedLoops()),
		build(t, swapLoop(true)),
		build(t, loopAlloc(0, nil)),
	} {
		in := instantiate(t, mod)
		checkShape(t, mod, in.out.Wasm)
	}
}
