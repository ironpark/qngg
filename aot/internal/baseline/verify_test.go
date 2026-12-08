package baseline

import (
	"math"
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

func TestNaNBoxingConstants(t *testing.T) {
	t.Parallel()

	// Verify RefCountThreshold matches JS_VALUE_HAS_REF_COUNT for every tag and float64.
	rcValues := []uint64{
		uint64(uint32(0xfffffff7))<<32 | 0x1000, // JS_TAG_BIG_INT (-9)
		uint64(uint32(0xfffffff8))<<32 | 0x1000, // JS_TAG_SYMBOL (-8)
		uint64(uint32(0xfffffff9))<<32 | 0x1000, // JS_TAG_STRING (-7)
		uint64(uint32(0xfffffffa))<<32 | 0x1000, // JS_TAG_STRING_ROPE (-6)
		uint64(uint32(0xffffffff))<<32 | 0x1000, // JS_TAG_OBJECT (-1)
	}
	for _, v := range rcValues {
		if v < RefCountThreshold {
			t.Fatalf("refcounted value %#x below RefCountThreshold %#x", v, RefCountThreshold)
		}
	}

	nonRCValues := []uint64{
		BoxInt32(0),
		BoxInt32(-1),
		BoxInt32(0x7fffffff),
		JSFalse,
		JSTrue,
		JSNull,
		JSUndefined,
		JSUninitialized,
		JSException,
		BoxShortBigInt(42),
		BoxFloat64(0.0),
		JSNegZero,
		BoxFloat64(1.5),
		BoxFloat64(-1.5),
		BoxFloat64(math.Inf(1)),
		BoxFloat64(math.Inf(-1)),
		BoxFloat64(math.NaN()),
		JSNaN,
	}
	for _, v := range nonRCValues {
		if v >= RefCountThreshold {
			t.Fatalf("non-RC value %#x >= RefCountThreshold %#x", v, RefCountThreshold)
		}
	}

	// Verify JSNegZero unboxes to IEEE-754 negative zero.
	negZeroUnboxed := math.Float64frombits(JSNegZero + (Float64TagAddend << 32))
	if negZeroUnboxed != 0 || !math.Signbit(negZeroUnboxed) {
		t.Fatalf("JSNegZero (%#x) did not unbox to -0.0: got %v (bits %#x)",
			JSNegZero, negZeroUnboxed, math.Float64bits(negZeroUnboxed))
	}

	// Verify Float64AddShift/Float64Threshold detect all float64 values and reject all non-float tags.
	for _, f := range []float64{0, math.Copysign(0, -1), 1.5, -1.5, math.Inf(1), math.Inf(-1), math.NaN()} {
		v := BoxFloat64(f)
		if v+Float64AddShift < Float64Threshold {
			t.Fatalf("float %v (%#x) failed Float64 tag check", f, v)
		}

		// Round-trip unboxing for non-NaN floats.
		if !math.IsNaN(f) {
			unboxed := math.Float64frombits(v + (Float64TagAddend << 32))
			if math.Float64bits(unboxed) != math.Float64bits(f) {
				t.Fatalf("float %v round-trip mismatch: got %x, want %x", f, math.Float64bits(unboxed), math.Float64bits(f))
			}
		}
	}

	for _, v := range []uint64{BoxInt32(0), JSFalse, JSTrue, JSNull, JSUndefined, JSUninitialized, JSException, BoxShortBigInt(1), rcValues[0], rcValues[4]} {
		if v+Float64AddShift >= Float64Threshold {
			t.Fatalf("non-float value %#x falsely matched Float64 tag check", v)
		}
	}

	// Verify ObjectTagThreshold matches JS_TAG_OBJECT (-1) and rejects every other tag and float64.
	if rcValues[4] < ObjectTagThreshold {
		t.Fatalf("JS_TAG_OBJECT value %#x below ObjectTagThreshold %#x", rcValues[4], ObjectTagThreshold)
	}

	for _, v := range append(nonRCValues, rcValues[0], rcValues[1], rcValues[2], rcValues[3]) {
		if v >= ObjectTagThreshold {
			t.Fatalf("non-object value %#x >= ObjectTagThreshold %#x", v, ObjectTagThreshold)
		}
	}
}

func TestVerifyRefcountRejectsMalformedCFG(t *testing.T) {
	t.Parallel()

	t.Run("nil_cfg", func(t *testing.T) {
		t.Parallel()

		if err := VerifyRefcount(nil); err == nil {
			t.Fatal("expected error for nil CFG")
		}
	})

	t.Run("depth_mismatch_at_merge", func(t *testing.T) {
		t.Parallel()

		fn := &qjsbc.Func{
			VarCount:  1,
			StackSize: 2,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpPushI32, PC: 0, A: 1, Target: -1},
				{Op: qjsbc.OpIfFalse, PC: 1, Target: 3},
				{Op: qjsbc.OpPushI32, PC: 6, A: 2, Target: -1},
				{Op: qjsbc.OpReturn, PC: 7, Target: -1},
			},
		}

		if _, err := buildCFG(fn); err == nil {
			t.Fatal("expected buildCFG to reject stack depth mismatch at merge")
		}
	})

	t.Run("corrupted_cfg_after_depth", func(t *testing.T) {
		t.Parallel()

		fn := &qjsbc.Func{
			StackSize: 2,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpPushI32, PC: 0, A: 42, Target: -1},
				{Op: qjsbc.OpReturn, PC: 5, Target: -1},
			},
		}

		cfg, err := buildCFG(fn)
		if err != nil {
			t.Fatalf("unexpected buildCFG error: %v", err)
		}

		if err := VerifyRefcount(cfg); err != nil {
			t.Fatalf("expected valid CFG to pass VerifyRefcount: %v", err)
		}

		// Corrupt post-instruction depth to ensure VerifyRefcount catches invariant breaks.
		cfg.insts[0].afterDepth = 2
		if err := VerifyRefcount(cfg); err == nil {
			t.Fatal("expected VerifyRefcount to reject corrupted afterDepth")
		}
	})
}

func TestParseABI(t *testing.T) {
	t.Parallel()

	if _, err := ParseABI(make([]uint32, 10)); err == nil {
		t.Fatal("expected error on truncated ABI slice")
	}

	raw := make([]uint32, MinABIFields)
	raw[0] = 1
	raw[1] = MinABIFields
	raw[2] = 0x12345678
	raw[3] = 0x9abcdef0
	raw[4] = 8
	raw[5] = uint32(0xfffffff7) // TagFirst (-9)
	raw[6] = uint32(0xfffffff8) // TagSymbol (-8)
	raw[7] = uint32(0xfffffff9) // TagString (-7)
	raw[8] = uint32(0xfffffffa) // TagStringRope (-6)
	raw[9] = uint32(0xffffffff) // TagObject (-1)
	raw[10] = 0                 // TagInt
	raw[11] = 1                 // TagBool
	raw[12] = 2                 // TagNull
	raw[13] = 3                 // TagUndefined
	raw[14] = 4                 // TagUninitialized
	raw[15] = 5                 // TagCatchOffset
	raw[16] = 6                 // TagException
	raw[17] = 7                 // TagShortBigInt
	raw[18] = 8                 // TagFloat64
	raw[19] = uint32(Float64TagAddend)
	raw[35] = 24 // OffObjFuncBytecode
	raw[38] = 8  // SizeofJSProperty
	raw[44] = 12 // OffFuncBCByteCodeBuf
	raw[60] = 16 // SizeofPropIC

	abi, err := ParseABI(raw)
	if err != nil {
		t.Fatalf("ParseABI failed: %v", err)
	}

	if abi.Hash != 0x9abcdef012345678 {
		t.Fatalf("unexpected Hash %#x", abi.Hash)
	}

	// Verify 79-field Phase 1 ABI parses cur_stack_frame and cur_pc offsets.
	raw79 := append(raw, 40, 20)
	raw79[1] = 79

	abi79, err := ParseABI(raw79)
	if err != nil {
		t.Fatalf("ParseABI(79) failed: %v", err)
	}

	if abi79.OffRTCurStackFrame != 40 || abi79.OffStackFrameCurPC != 20 {
		t.Fatalf("unexpected stack frame offsets: (%d, %d)", abi79.OffRTCurStackFrame, abi79.OffStackFrameCurPC)
	}
}
