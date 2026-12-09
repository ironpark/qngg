package ir_test

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
)

func analyzeFunc(t *testing.T, f *ir.Func) map[int]*ir.VecPlan {
	t.Helper()

	if err := ir.Finalize(f); err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	if err := ir.Verify(f, irtest.NewModule(f)); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	dom := ir.ComputeDominators(f)

	forest, err := ir.FindLoops(f, dom)
	if err != nil {
		t.Fatalf("FindLoops: %v", err)
	}

	return ir.AnalyzeVectorLoops(f, dom, forest)
}

func TestAnalyzeVectorLoopsElementwise(t *testing.T) {
	t.Parallel()

	// saxpy(k, x, y): for (i = 0; i < x.length; i++) y[i] = k * x[i] + y[i]
	b := irtest.New(0, "saxpy", []ir.Type{ir.Number, ir.ArrayOf(ir.ElemFloat64), ir.ArrayOf(ir.ElemFloat64)}, ir.Undef)
	entry := b.Block()
	header := b.Block()
	body := b.Block()
	exit := b.Block()

	k := b.Param(entry, 0)
	x := b.Param(entry, 1)
	y := b.Param(entry, 2)
	zero := b.Num(entry, 0)
	irtest.Jump(entry, header)

	iv := b.Phi(header, ir.Number)
	xLen := b.Len(header, x)
	cond := b.Op(header, ir.OpLt, iv, xLen)
	irtest.Branch(header, cond, body, exit)

	xv := b.Load(body, x, iv, ir.OOBNaN)
	yv := b.Load(body, y, iv, ir.OOBNaN)
	prod := b.Op(body, ir.OpMul, k, xv)
	sum := b.Op(body, ir.OpAdd, prod, yv)
	b.Store(body, y, iv, sum)
	nextIV := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
	irtest.Jump(body, header)
	iv.Args = []*ir.Value{zero, nextIV}
	irtest.Return(exit, nil)

	plans := analyzeFunc(t, b.F)
	if len(plans) != 1 {
		t.Fatalf("got %d plans, want 1", len(plans))
	}

	p := plans[header.ID]
	if p == nil {
		t.Fatalf("missing plan for header b%d", header.ID)
	}

	if p.Kind != ir.VecF64x2 {
		t.Errorf("Kind = %v, want f64x2", p.Kind)
	}

	if len(p.AliasChecks) != 1 || !p.AliasChecks[0].AllowEqual {
		t.Errorf("AliasChecks = %+v, want 1 AllowEqual check", p.AliasChecks)
	}

	if len(p.HeaderExprs) != 1 || p.HeaderExprs[0] != xLen {
		t.Errorf("HeaderExprs = %v, want [arraylen]", p.HeaderExprs)
	}
}

func TestAnalyzeVectorLoopsStencil(t *testing.T) {
	t.Parallel()

	// for (i = 1; i < a.length - 1; i++) b[i] = (a[i-1] + a[i] + a[i+1]) * 0.5
	b := irtest.New(0, "stencil", []ir.Type{ir.ArrayOf(ir.ElemFloat64), ir.ArrayOf(ir.ElemFloat64)}, ir.Undef)
	entry := b.Block()
	header := b.Block()
	body := b.Block()
	exit := b.Block()

	pa := b.Param(entry, 0)
	pb := b.Param(entry, 1)
	one0 := b.Num(entry, 1)
	irtest.Jump(entry, header)

	iv := b.Phi(header, ir.Number)
	aLen := b.Len(header, pa)
	limit := b.Op(header, ir.OpSub, aLen, b.Num(header, 1))
	cond := b.Op(header, ir.OpLt, iv, limit)
	irtest.Branch(header, cond, body, exit)

	im1 := b.Op(body, ir.OpSub, iv, b.Num(body, 1))
	ip1 := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
	l0 := b.Load(body, pa, im1, ir.OOBNaN)
	l1 := b.Load(body, pa, iv, ir.OOBNaN)
	l2 := b.Load(body, pa, ip1, ir.OOBNaN)
	s := b.Op(body, ir.OpMul, b.Op(body, ir.OpAdd, b.Op(body, ir.OpAdd, l0, l1), l2), b.Num(body, 0.5))
	b.Store(body, pb, iv, s)
	nextIV := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
	irtest.Jump(body, header)
	iv.Args = []*ir.Value{one0, nextIV}
	irtest.Return(exit, nil)

	plans := analyzeFunc(t, b.F)
	p := plans[header.ID]
	if p == nil || p.Kind != ir.VecF64x2 {
		t.Fatalf("got %+v, want f64x2", p)
	}

	if len(p.AliasChecks) != 1 || p.AliasChecks[0].AllowEqual {
		t.Errorf("stencil alias check must have AllowEqual=false, got %+v", p.AliasChecks)
	}

	if p.Arrays[0].MinOff != -1 || p.Arrays[0].MaxOff != 1 || p.Arrays[0].SameOff {
		t.Errorf("unexpected source array bounds: %+v", p.Arrays[0])
	}
}

func TestAnalyzeVectorLoopsRejectsFPReduction(t *testing.T) {
	t.Parallel()

	// dot(a, b): let s = 0; for (i = 0; i < a.length; i++) s += a[i] * b[i]; return s;
	// MUST NOT vectorize because FP addition is non-associative (0-ULP parity).
	b := irtest.New(0, "dot", []ir.Type{ir.ArrayOf(ir.ElemFloat64), ir.ArrayOf(ir.ElemFloat64)}, ir.Number)
	entry := b.Block()
	header := b.Block()
	body := b.Block()
	exit := b.Block()

	pa := b.Param(entry, 0)
	pb := b.Param(entry, 1)
	z0 := b.Num(entry, 0)
	z1 := b.Num(entry, 0)
	irtest.Jump(entry, header)

	iv := b.Phi(header, ir.Number)
	acc := b.Phi(header, ir.Number)
	aLen := b.Len(header, pa)
	cond := b.Op(header, ir.OpLt, iv, aLen)
	irtest.Branch(header, cond, body, exit)

	av := b.Load(body, pa, iv, ir.OOBNaN)
	bv := b.Load(body, pb, iv, ir.OOBNaN)
	prod := b.Op(body, ir.OpMul, av, bv)
	accNext := b.Op(body, ir.OpAdd, acc, prod)
	ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
	irtest.Jump(body, header)
	iv.Args = []*ir.Value{z0, ivNext}
	acc.Args = []*ir.Value{z1, accNext}
	irtest.Return(exit, acc)

	plans := analyzeFunc(t, b.F)
	if len(plans) != 0 {
		t.Fatalf("FP reduction must not vectorize, got %+v", plans)
	}
}

func TestAnalyzeVectorLoopsRejectsPrefixSum(t *testing.T) {
	t.Parallel()

	// a[i] = a[i] + a[i-1] (static self-aliasing at different offset)
	b := irtest.New(0, "prefix", []ir.Type{ir.ArrayOf(ir.ElemFloat64)}, ir.Undef)
	entry := b.Block()
	header := b.Block()
	body := b.Block()
	exit := b.Block()

	pa := b.Param(entry, 0)
	one0 := b.Num(entry, 1)
	irtest.Jump(entry, header)

	iv := b.Phi(header, ir.Number)
	aLen := b.Len(header, pa)
	cond := b.Op(header, ir.OpLt, iv, aLen)
	irtest.Branch(header, cond, body, exit)

	im1 := b.Op(body, ir.OpSub, iv, b.Num(body, 1))
	prev := b.Load(body, pa, im1, ir.OOBNaN)
	cur := b.Load(body, pa, iv, ir.OOBNaN)
	sum := b.Op(body, ir.OpAdd, cur, prev)
	b.Store(body, pa, iv, sum)
	ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
	irtest.Jump(body, header)
	iv.Args = []*ir.Value{one0, ivNext}
	irtest.Return(exit, nil)

	plans := analyzeFunc(t, b.F)
	if len(plans) != 0 {
		t.Fatalf("self-aliasing prefix sum must not vectorize, got %+v", plans)
	}
}

func TestAnalyzeVectorLoopsInt32ReductionAndMulSafety(t *testing.T) {
	t.Parallel()

	// Int32 sum with |0 -> VecI32x4 with VecRedAdd.
	t.Run("i32sum", func(t *testing.T) {
		t.Parallel()

		b := irtest.New(0, "i32sum", []ir.Type{ir.ArrayOf(ir.ElemInt32)}, ir.Number)
		entry := b.Block()
		header := b.Block()
		body := b.Block()
		exit := b.Block()

		pa := b.Param(entry, 0)
		z0 := b.Num(entry, 0)
		z1 := b.Num(entry, 0)
		irtest.Jump(entry, header)

		iv := b.Phi(header, ir.Number)
		acc := b.Phi(header, ir.Number)
		aLen := b.Len(header, pa)
		cond := b.Op(header, ir.OpLt, iv, aLen)
		irtest.Branch(header, cond, body, exit)

		av := b.Load(body, pa, iv, ir.OOBNaN)
		add := b.Op(body, ir.OpAdd, acc, av)
		wrapped := b.Op(body, ir.OpOr, add, b.Num(body, 0))
		ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
		irtest.Jump(body, header)
		iv.Args = []*ir.Value{z0, ivNext}
		acc.Args = []*ir.Value{z1, wrapped}
		irtest.Return(exit, acc)

		plans := analyzeFunc(t, b.F)
		p := plans[header.ID]
		if p == nil || p.Kind != ir.VecI32x4 || len(p.Reductions) != 1 || p.Reductions[0].Op != ir.VecRedAdd {
			t.Fatalf("unexpected plan: %+v", p)
		}
	})

	// Plain Int32 * Int32 -> MUST NOT use i32x4.mul (can exceed 2^53).
	t.Run("i32_plain_mul_rejected", func(t *testing.T) {
		t.Parallel()

		b := irtest.New(0, "i32mul", []ir.Type{ir.ArrayOf(ir.ElemInt32), ir.ArrayOf(ir.ElemInt32)}, ir.Undef)
		entry := b.Block()
		header := b.Block()
		body := b.Block()
		exit := b.Block()

		pa := b.Param(entry, 0)
		pb := b.Param(entry, 1)
		z0 := b.Num(entry, 0)
		irtest.Jump(entry, header)

		iv := b.Phi(header, ir.Number)
		aLen := b.Len(header, pa)
		cond := b.Op(header, ir.OpLt, iv, aLen)
		irtest.Branch(header, cond, body, exit)

		av := b.Load(body, pa, iv, ir.OOBNaN)
		bv := b.Load(body, pb, iv, ir.OOBNaN)
		prod := b.Op(body, ir.OpMul, av, bv)
		b.Store(body, pa, iv, prod)
		ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
		irtest.Jump(body, header)
		iv.Args = []*ir.Value{z0, ivNext}
		irtest.Return(exit, nil)

		plans := analyzeFunc(t, b.F)
		if len(plans) != 0 {
			t.Fatalf("plain Int32*Int32 must not vectorize as i32x4, got %+v", plans)
		}
	})

	// Math.imul(Int32, Int32) -> VecI32x4.
	t.Run("i32_imul_accepted", func(t *testing.T) {
		t.Parallel()

		b := irtest.New(0, "i32imul", []ir.Type{ir.ArrayOf(ir.ElemInt32), ir.ArrayOf(ir.ElemInt32)}, ir.Undef)
		entry := b.Block()
		header := b.Block()
		body := b.Block()
		exit := b.Block()

		pa := b.Param(entry, 0)
		pb := b.Param(entry, 1)
		z0 := b.Num(entry, 0)
		irtest.Jump(entry, header)

		iv := b.Phi(header, ir.Number)
		aLen := b.Len(header, pa)
		cond := b.Op(header, ir.OpLt, iv, aLen)
		irtest.Branch(header, cond, body, exit)

		av := b.Load(body, pa, iv, ir.OOBNaN)
		bv := b.Load(body, pb, iv, ir.OOBNaN)
		prod := b.Math(body, ir.MathImul, av, bv)
		b.Store(body, pa, iv, prod)
		ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
		irtest.Jump(body, header)
		iv.Args = []*ir.Value{z0, ivNext}
		irtest.Return(exit, nil)

		plans := analyzeFunc(t, b.F)
		p := plans[header.ID]
		if p == nil || p.Kind != ir.VecI32x4 {
			t.Fatalf("Math.imul on Int32 must vectorize as i32x4, got %+v", p)
		}
	})

	// Float32 single add -> VecF32x4; Float32 compound (a+b)*0.5 -> VecF64x2.
	t.Run("f32_single_vs_compound", func(t *testing.T) {
		t.Parallel()

		buildF32 := func(compound bool) *ir.VecPlan {
			b := irtest.New(0, "f32", []ir.Type{ir.ArrayOf(ir.ElemFloat32), ir.ArrayOf(ir.ElemFloat32)}, ir.Undef)
			entry := b.Block()
			header := b.Block()
			body := b.Block()
			exit := b.Block()

			pa := b.Param(entry, 0)
			pb := b.Param(entry, 1)
			z0 := b.Num(entry, 0)
			irtest.Jump(entry, header)

			iv := b.Phi(header, ir.Number)
			aLen := b.Len(header, pa)
			cond := b.Op(header, ir.OpLt, iv, aLen)
			irtest.Branch(header, cond, body, exit)

			av := b.Load(body, pa, iv, ir.OOBNaN)
			bv := b.Load(body, pb, iv, ir.OOBNaN)
			res := b.Op(body, ir.OpAdd, av, bv)
			if compound {
				res = b.Op(body, ir.OpMul, res, b.Num(body, 0.5))
			}

			b.Store(body, pa, iv, res)
			ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
			irtest.Jump(body, header)
			iv.Args = []*ir.Value{z0, ivNext}
			irtest.Return(exit, nil)

			return analyzeFunc(t, b.F)[header.ID]
		}

		if p := buildF32(false); p == nil || p.Kind != ir.VecF32x4 {
			t.Errorf("single f32 add: got %+v, want f32x4", p)
		}

		if p := buildF32(true); p == nil || p.Kind != ir.VecF64x2 {
			t.Errorf("compound f32 (a+b)*0.5: got %+v, want f64x2", p)
		}
	})

	// Int16 mul -> VecI16x8; Int8 add -> VecI8x16; Uint8Clamped add -> VecI8x16 with ClampedSat.
	t.Run("i16_i8_clamped", func(t *testing.T) {
		t.Parallel()

		buildElem := func(elem ir.Elem, op ir.Op) *ir.VecPlan {
			b := irtest.New(0, "elem", []ir.Type{ir.ArrayOf(elem), ir.ArrayOf(elem)}, ir.Undef)
			entry := b.Block()
			header := b.Block()
			body := b.Block()
			exit := b.Block()

			pa := b.Param(entry, 0)
			pb := b.Param(entry, 1)
			z0 := b.Num(entry, 0)
			irtest.Jump(entry, header)

			iv := b.Phi(header, ir.Number)
			aLen := b.Len(header, pa)
			cond := b.Op(header, ir.OpLt, iv, aLen)
			irtest.Branch(header, cond, body, exit)

			av := b.Load(body, pa, iv, ir.OOBNaN)
			bv := b.Load(body, pb, iv, ir.OOBNaN)
			res := b.Op(body, op, av, bv)
			b.Store(body, pa, iv, res)
			ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
			irtest.Jump(body, header)
			iv.Args = []*ir.Value{z0, ivNext}
			irtest.Return(exit, nil)

			return analyzeFunc(t, b.F)[header.ID]
		}

		if p := buildElem(ir.ElemInt16, ir.OpMul); p == nil || p.Kind != ir.VecI16x8 {
			t.Errorf("i16 mul: got %+v, want i16x8", p)
		}

		if p := buildElem(ir.ElemUint8, ir.OpAdd); p == nil || p.Kind != ir.VecI8x16 || len(p.ClampedSat) != 0 {
			t.Errorf("u8 add: got %+v, want i8x16 non-clamped", p)
		}

		if p := buildElem(ir.ElemUint8Clamped, ir.OpAdd); p == nil || p.Kind != ir.VecI8x16 || len(p.ClampedSat) != 1 {
			t.Errorf("u8clamped add: got %+v, want i8x16 with ClampedSat", p)
		}
	})
}
