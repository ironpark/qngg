package wasmenc

import (
	"bytes"
	"math"
	"testing"

	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

func TestLEB128Encoding(t *testing.T) {
	t.Parallel()

	ulebCases := []struct {
		v    uint64
		want []byte
	}{
		{0, []byte{0x00}},
		{1, []byte{0x01}},
		{127, []byte{0x7f}},
		{128, []byte{0x80, 0x01}},
		{624485, []byte{0xe5, 0x8e, 0x26}},
		{math.MaxUint32, []byte{0xff, 0xff, 0xff, 0xff, 0x0f}},
	}
	for _, tc := range ulebCases {
		got := AppendULEB(nil, tc.v)
		if !bytes.Equal(got, tc.want) {
			t.Fatalf("AppendULEB(%d) = %x, want %x", tc.v, got, tc.want)
		}
	}

	slebCases := []struct {
		v    int64
		want []byte
	}{
		{0, []byte{0x00}},
		{63, []byte{0x3f}},
		{64, []byte{0xc0, 0x00}},
		{-1, []byte{0x7f}},
		{-64, []byte{0x40}},
		{-65, []byte{0xbf, 0x7f}},
		{-123456, []byte{0xc0, 0xbb, 0x78}},
		{math.MinInt32, []byte{0x80, 0x80, 0x80, 0x80, 0x78}},
		{math.MaxInt32, []byte{0xff, 0xff, 0xff, 0xff, 0x07}},
	}
	for _, tc := range slebCases {
		got := AppendSLEB(nil, tc.v)
		if !bytes.Equal(got, tc.want) {
			t.Fatalf("AppendSLEB(%d) = %x, want %x", tc.v, got, tc.want)
		}
	}
}

func TestCompressLocalsAndModuleEncode(t *testing.T) {
	t.Parallel()

	runs := CompressLocals([]byte{TypeI32, TypeI32, TypeI64, TypeF64, TypeF64, TypeF64})
	if len(runs) != 3 ||
		runs[0] != (LocalRun{Count: 2, Type: TypeI32}) ||
		runs[1] != (LocalRun{Count: 1, Type: TypeI64}) ||
		runs[2] != (LocalRun{Count: 3, Type: TypeF64}) {
		t.Fatalf("CompressLocals unexpected: %+v", runs)
	}

	// Build a minimal valid Wasm module exporting add(i32, i32) -> i32 and validate with Wasmtime.
	if err := wasmtime.LoadError(); err != nil {
		t.Fatalf("wasmtime load: %v", err)
	}

	var mod []byte

	mod = AppendHeader(mod)

	typeSec := AppendULEB(nil, 1)
	typeSec = AppendFuncType(typeSec, []byte{TypeI32, TypeI32}, []byte{TypeI32})
	mod = AppendSection(mod, SecType, typeSec)

	mod = AppendSection(mod, SecFunction, AppendFuncTypeIndices(nil, []uint32{0}))

	expSec := AppendULEB(nil, 1)
	expSec = AppendName(expSec, "add")
	expSec = append(expSec, ExternFunc, 0)
	mod = AppendSection(mod, SecExport, expSec)

	body := []byte{OpLocalGet, 0, OpLocalGet, 1, OpI32Add}
	codeSec := AppendULEB(nil, 1)
	codeSec = AppendFuncBody(codeSec, nil, body)
	mod = AppendSection(mod, SecCode, codeSec)

	eng := wasmengine.NewEngine()
	defer eng.Close()

	wm, err := wasmtime.NewModule(eng, mod)
	if err != nil {
		t.Fatalf("NewModule: %v", err)
	}

	wm.Close()
}

func TestRegExpSIMDOpcodesMatchWat2Wasm(t *testing.T) {
	t.Parallel()

	if err := wasmtime.LoadError(); err != nil {
		t.Fatalf("wasmtime load: %v", err)
	}

	cases := []struct {
		name string
		wat  string
		sub  uint32
	}{
		{"i8x16.swizzle", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i8x16.swizzle)", FDI8x16Swizzle},
		{"i8x16.eq", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i8x16.eq)", FDI8x16Eq},
		{"i8x16.ne", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i8x16.ne)", FDI8x16Ne},
		{"i8x16.le_u", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i8x16.le_u)", FDI8x16LeU},
		{"i8x16.ge_u", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i8x16.ge_u)", FDI8x16GeU},
		{"i16x8.eq", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i16x8.eq)", FDI16x8Eq},
		{"i16x8.ne", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i16x8.ne)", FDI16x8Ne},
		{"i16x8.le_u", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i16x8.le_u)", FDI16x8LeU},
		{"i8x16.bitmask", "(func (param v128) (result i32) local.get 0 i8x16.bitmask)", FDI8x16Bitmask},
		{"i16x8.bitmask", "(func (param v128) (result i32) local.get 0 i16x8.bitmask)", FDI16x8Bitmask},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			wasm, err := wasmtime.Wat2Wasm("(module (memory 1) " + tc.wat + ")")
			if err != nil {
				t.Fatalf("Wat2Wasm(%s): %v", tc.name, err)
			}

			want := append([]byte{OpPrefixFD}, AppendULEB(nil, uint64(tc.sub))...)
			if !bytes.Contains(wasm, want) {
				t.Fatalf("%s: encoded 0xFD sub-opcode %d (%x) not found in Wat2Wasm output %x",
					tc.name, tc.sub, want, wasm)
			}
		})
	}
}
