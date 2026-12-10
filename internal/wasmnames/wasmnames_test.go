package wasmnames

import (
	"testing"

	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

func TestParse(t *testing.T) {
	if err := wasmtime.LoadError(); err != nil {
		t.Skip(err)
	}

	wasm, err := wasmtime.Wat2Wasm(`(module
	  (import "env" "mem" (memory 1))
	  (import "env" "f" (func (param i32)))
	  (import "env" "g" (global i32))
	  (import "env" "h" (func))
	  (func $named (export "e0"))
	  (func (export "e1") (export "e1b"))
	  (func)
	  (func (export "e3")))`)
	if err != nil {
		t.Fatal(err)
	}

	mod, err := Parse(wasm)
	if err != nil {
		t.Fatal(err)
	}

	names := mod.Names

	if mod.Imported != 2 || mod.Defined != 4 {
		t.Errorf("imported, defined = %d, %d, want 2, 4", mod.Imported, mod.Defined)
	}

	want := map[uint32]string{0: "named", 1: "e1", 3: "e3"}
	if len(names) != len(want) {
		t.Errorf("names = %v, want %v", names, want)
	}

	for idx, name := range want {
		if names[idx] != name {
			t.Errorf("names[%d] = %q, want %q", idx, names[idx], name)
		}
	}
}

func TestParseMalformed(t *testing.T) {
	for _, wasm := range [][]byte{nil, []byte("\x00asm"), []byte("\x00asm\x01\x00\x00\x00\x07\x05\x01")} {
		if _, err := Parse(wasm); err == nil {
			t.Errorf("Parse(%q) succeeded", wasm)
		}
	}
}
