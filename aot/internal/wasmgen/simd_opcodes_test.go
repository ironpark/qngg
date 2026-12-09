package wasmgen

import (
	"bytes"
	"testing"

	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// TestSIMDOpcodesMatchWat2Wasm verifies every 0xFD sub-opcode constant in
// wasm.go against Wasmtime's authoritative WAT assembler.
func TestSIMDOpcodesMatchWat2Wasm(t *testing.T) {
	t.Parallel()

	if err := wasmtime.LoadError(); err != nil {
		t.Fatalf("wasmtime load: %v", err)
	}

	cases := []struct {
		name string
		wat  string
		sub  uint32
	}{
		{"v128.load", "(func (param i32) (result v128) local.get 0 v128.load)", fdV128Load},
		{"v128.load16x4_s", "(func (param i32) (result v128) local.get 0 v128.load16x4_s)", fdV128Load16x4S},
		{"v128.load16x4_u", "(func (param i32) (result v128) local.get 0 v128.load16x4_u)", fdV128Load16x4U},
		{"v128.store", "(func (param i32 v128) local.get 0 local.get 1 v128.store)", fdV128Store},
		{"v128.const", "(func (result v128) v128.const i32x4 0 0 0 0)", fdV128Const},
		{"i8x16.splat", "(func (param i32) (result v128) local.get 0 i8x16.splat)", fdI8x16Splat},
		{"i16x8.splat", "(func (param i32) (result v128) local.get 0 i16x8.splat)", fdI16x8Splat},
		{"i32x4.splat", "(func (param i32) (result v128) local.get 0 i32x4.splat)", fdI32x4Splat},
		{"f32x4.splat", "(func (param f32) (result v128) local.get 0 f32x4.splat)", fdF32x4Splat},
		{"f64x2.splat", "(func (param f64) (result v128) local.get 0 f64x2.splat)", fdF64x2Splat},
		{"i32x4.extract_lane", "(func (param v128) (result i32) local.get 0 i32x4.extract_lane 0)", fdI32x4ExtractLane},
		{"i32x4.replace_lane", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i32x4.replace_lane 0)", fdI32x4ReplaceLane},
		{"f64x2.replace_lane", "(func (param v128 f64) (result v128) local.get 0 local.get 1 f64x2.replace_lane 0)", fdF64x2ReplaceLane},
		{"v128.not", "(func (param v128) (result v128) local.get 0 v128.not)", fdV128Not},
		{"v128.and", "(func (param v128 v128) (result v128) local.get 0 local.get 1 v128.and)", fdV128And},
		{"v128.or", "(func (param v128 v128) (result v128) local.get 0 local.get 1 v128.or)", fdV128Or},
		{"v128.xor", "(func (param v128 v128) (result v128) local.get 0 local.get 1 v128.xor)", fdV128Xor},
		{"v128.store64_lane", "(func (param i32 v128) local.get 0 local.get 1 v128.store64_lane 0)", fdV128Store64Lane},
		{"v128.load32_zero", "(func (param i32) (result v128) local.get 0 v128.load32_zero)", fdV128Load32Zero},
		{"v128.load64_zero", "(func (param i32) (result v128) local.get 0 v128.load64_zero)", fdV128Load64Zero},
		{"f32x4.demote_f64x2_zero", "(func (param v128) (result v128) local.get 0 f32x4.demote_f64x2_zero)", fdF32x4DemoteF64x2Zero},
		{"f64x2.promote_low_f32x4", "(func (param v128) (result v128) local.get 0 f64x2.promote_low_f32x4)", fdF64x2PromoteLowF32x4},
		{"i8x16.neg", "(func (param v128) (result v128) local.get 0 i8x16.neg)", fdI8x16Neg},
		{"f32x4.ceil", "(func (param v128) (result v128) local.get 0 f32x4.ceil)", fdF32x4Ceil},
		{"f32x4.floor", "(func (param v128) (result v128) local.get 0 f32x4.floor)", fdF32x4Floor},
		{"f32x4.trunc", "(func (param v128) (result v128) local.get 0 f32x4.trunc)", fdF32x4Trunc},
		{"i8x16.shl", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i8x16.shl)", fdI8x16Shl},
		{"i8x16.shr_s", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i8x16.shr_s)", fdI8x16ShrS},
		{"i8x16.shr_u", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i8x16.shr_u)", fdI8x16ShrU},
		{"i8x16.add", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i8x16.add)", fdI8x16Add},
		{"i8x16.add_sat_u", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i8x16.add_sat_u)", fdI8x16AddSatU},
		{"i8x16.sub", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i8x16.sub)", fdI8x16Sub},
		{"i8x16.sub_sat_u", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i8x16.sub_sat_u)", fdI8x16SubSatU},
		{"f64x2.ceil", "(func (param v128) (result v128) local.get 0 f64x2.ceil)", fdF64x2Ceil},
		{"f64x2.floor", "(func (param v128) (result v128) local.get 0 f64x2.floor)", fdF64x2Floor},
		{"f64x2.trunc", "(func (param v128) (result v128) local.get 0 f64x2.trunc)", fdF64x2Trunc},
		{"i16x8.neg", "(func (param v128) (result v128) local.get 0 i16x8.neg)", fdI16x8Neg},
		{"i16x8.extend_low_i8x16_s", "(func (param v128) (result v128) local.get 0 i16x8.extend_low_i8x16_s)", fdI16x8ExtendLowI8x16S},
		{"i16x8.extend_low_i8x16_u", "(func (param v128) (result v128) local.get 0 i16x8.extend_low_i8x16_u)", fdI16x8ExtendLowI8x16U},
		{"i16x8.shl", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i16x8.shl)", fdI16x8Shl},
		{"i16x8.shr_s", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i16x8.shr_s)", fdI16x8ShrS},
		{"i16x8.shr_u", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i16x8.shr_u)", fdI16x8ShrU},
		{"i16x8.add", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i16x8.add)", fdI16x8Add},
		{"i16x8.sub", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i16x8.sub)", fdI16x8Sub},
		{"i16x8.mul", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i16x8.mul)", fdI16x8Mul},
		{"i32x4.abs", "(func (param v128) (result v128) local.get 0 i32x4.abs)", fdI32x4Abs},
		{"i32x4.neg", "(func (param v128) (result v128) local.get 0 i32x4.neg)", fdI32x4Neg},
		{"i32x4.extend_low_i16x8_s", "(func (param v128) (result v128) local.get 0 i32x4.extend_low_i16x8_s)", fdI32x4ExtendLowI16x8S},
		{"i32x4.extend_low_i16x8_u", "(func (param v128) (result v128) local.get 0 i32x4.extend_low_i16x8_u)", fdI32x4ExtendLowI16x8U},
		{"i32x4.shl", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i32x4.shl)", fdI32x4Shl},
		{"i32x4.shr_s", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i32x4.shr_s)", fdI32x4ShrS},
		{"i32x4.shr_u", "(func (param v128 i32) (result v128) local.get 0 local.get 1 i32x4.shr_u)", fdI32x4ShrU},
		{"i32x4.add", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i32x4.add)", fdI32x4Add},
		{"i32x4.sub", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i32x4.sub)", fdI32x4Sub},
		{"i32x4.mul", "(func (param v128 v128) (result v128) local.get 0 local.get 1 i32x4.mul)", fdI32x4Mul},
		{"f32x4.abs", "(func (param v128) (result v128) local.get 0 f32x4.abs)", fdF32x4Abs},
		{"f32x4.neg", "(func (param v128) (result v128) local.get 0 f32x4.neg)", fdF32x4Neg},
		{"f32x4.sqrt", "(func (param v128) (result v128) local.get 0 f32x4.sqrt)", fdF32x4Sqrt},
		{"f32x4.add", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f32x4.add)", fdF32x4Add},
		{"f32x4.sub", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f32x4.sub)", fdF32x4Sub},
		{"f32x4.mul", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f32x4.mul)", fdF32x4Mul},
		{"f32x4.div", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f32x4.div)", fdF32x4Div},
		{"f32x4.min", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f32x4.min)", fdF32x4Min},
		{"f32x4.max", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f32x4.max)", fdF32x4Max},
		{"f64x2.abs", "(func (param v128) (result v128) local.get 0 f64x2.abs)", fdF64x2Abs},
		{"f64x2.neg", "(func (param v128) (result v128) local.get 0 f64x2.neg)", fdF64x2Neg},
		{"f64x2.sqrt", "(func (param v128) (result v128) local.get 0 f64x2.sqrt)", fdF64x2Sqrt},
		{"f64x2.add", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f64x2.add)", fdF64x2Add},
		{"f64x2.sub", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f64x2.sub)", fdF64x2Sub},
		{"f64x2.mul", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f64x2.mul)", fdF64x2Mul},
		{"f64x2.div", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f64x2.div)", fdF64x2Div},
		{"f64x2.min", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f64x2.min)", fdF64x2Min},
		{"f64x2.max", "(func (param v128 v128) (result v128) local.get 0 local.get 1 f64x2.max)", fdF64x2Max},
		{"f64x2.convert_low_i32x4_s", "(func (param v128) (result v128) local.get 0 f64x2.convert_low_i32x4_s)", fdF64x2ConvertLowI32x4S},
		{"f64x2.convert_low_i32x4_u", "(func (param v128) (result v128) local.get 0 f64x2.convert_low_i32x4_u)", fdF64x2ConvertLowI32x4U},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			wasm, err := wasmtime.Wat2Wasm("(module (memory 1) " + tc.wat + ")")
			if err != nil {
				t.Fatalf("Wat2Wasm(%s): %v", tc.name, err)
			}

			var want code
			want.fd(tc.sub)

			if !bytes.Contains(wasm, want.b) {
				t.Fatalf("%s: encoded 0xFD sub-opcode %d (%x) not found in Wat2Wasm output %x",
					tc.name, tc.sub, want.b, wasm)
			}
		})
	}
}
