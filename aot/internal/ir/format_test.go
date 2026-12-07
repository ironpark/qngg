package ir_test

import (
	"math"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
)

func TestFormat(t *testing.T) {
	t.Parallel()

	fx := newFixture(t)
	got := ir.Format(fx.kernel)

	want := `func f1 kernel(p0 number, p1 Float64Array, p2 ignored) number  ; 26 values
b0:
  v0 = param 0 : number
  v1 = param 1 : Float64Array
  v2 = constnum 0 : number
  v3 = constnum 1 : number
  v4 = constbool true : bool
  v5 = undef : undef
  v6 = uninit : uninit
  v7 = arraylen v1 : number
  v8 = newarray v0 : Int32Array
  jump b1
b1:  ; preds: b0 b4
  v9 = phi [b0: v2, b4: v17] : number
  v10 = phi [b0: v2, b4: v16] : number
  v11 = lt v9, v7 : bool
  branch v11 -> b2, b5
b2:  ; preds: b1
  v12 = arrayload v1, v9 oob=nan : number
  v13 = add v10, v12 : number
  v14 = lt v13, v2 : bool
  branch v14 -> b3, b4
b3:  ; preds: b2
  v15 = neg v13 : number
  jump b4
b4:  ; preds: b2 b3
  v16 = phi [b2: v13, b3: v15] : number
  v17 = add v9, v3 : number
  v18 = arraystore v1, v9, v16 : novalue
  v19 = arraystore v8, v9, v16 : novalue
  jump b1
`
	if !strings.HasPrefix(got, want) {
		t.Fatalf("Format:\n%s\nwant prefix:\n%s", got, want)
	}

	for _, line := range []string{
		"v20 = arrayload v1, v2 oob=bail : number",
		"v21 = call f0(v20, _) : number",
		"v22 = math.min v21, v0, v10 : number",
		"tailcall f0(v0, _)",
		"bail range-error",
		"return v22",
	} {
		if !strings.Contains(got, line) {
			t.Errorf("Format lacks %q:\n%s", line, got)
		}
	}
}

func TestFormatNumbers(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "nums", nil, ir.Undef)
	e := b.Block()

	for _, x := range []float64{math.Copysign(0, -1), math.NaN(), math.Float64frombits(0x7ff8000000000000), math.Float64frombits(0xfff8000000000000), math.Inf(-1), 1e21, 0.1} {
		b.Num(e, x)
	}

	irtest.Return(e, nil)

	got := ir.Format(b.F)
	for _, s := range []string{"constnum -0 ", "constnum NaN ", "v2 = constnum NaN ", "constnum NaN(0xfff8000000000000)", "constnum -Inf", "constnum 1e+21", "constnum 0.1"} {
		if !strings.Contains(got, s) {
			t.Errorf("Format lacks %q:\n%s", s, got)
		}
	}
}

// TestFormatMalformed: Format is for broken IR too.
func TestFormatMalformed(t *testing.T) {
	t.Parallel()

	if got := ir.Format(nil); got != "<nil func>\n" {
		t.Fatalf("Format(nil) = %q", got)
	}

	blk := &ir.Block{Term: ir.Term{Kind: 42}}
	blk.Insts = []*ir.Value{
		nil,
		{Op: 200, Args: []*ir.Value{nil}},
		{Op: ir.OpMath, Aux: -3},
		{Op: ir.OpConstBool, Aux: 7},
		{Op: ir.OpPhi, Args: []*ir.Value{nil, nil}},
		{Op: ir.OpArrayLoad, OOB: 9, Type: ir.Type{Kind: 99, Elem: 3}},
		{Op: ir.OpAdd, Type: ir.Type{Kind: ir.KindNumber, Elem: ir.ElemInt8}},
	}
	f := &ir.Func{Blocks: []*ir.Block{nil, blk, {Term: ir.Term{Kind: ir.TermBranch}}, {Term: ir.Term{Kind: ir.TermBail, Bail: 9}}}}

	got := ir.Format(f)
	for _, s := range []string{
		"<nil block", "<nil value>", "op(200) _", "math.fn(-3)", "constbool <aux 7>", "phi [?: _, ?: _]",
		"oob=mode(9)", "kind(99)", "number(elem 1)", "<terminator kind 42>", "branch _ -> ?, ?", "bail code(9)",
	} {
		if !strings.Contains(got, s) {
			t.Errorf("Format lacks %q:\n%s", s, got)
		}
	}
}
