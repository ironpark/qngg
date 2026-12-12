package kernel_test

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/kernel"
	"github.com/stretchr/testify/require"
)

func TestArrayVersions(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "scale", []ir.Type{ir.ArrayOf(ir.ElemFloat64)}, ir.Number)
	entry, header, body, exit := b.Block(), b.Block(), b.Block(), b.Block()
	a := b.Param(entry, 0)
	n := b.Op(entry, ir.OpArrayLen, a)
	zero, one := b.Num(entry, 0), b.Num(entry, 1)
	irtest.Jump(entry, header)
	i := b.Phi(header, ir.Number, zero, nil)
	irtest.Branch(header, b.Op(header, ir.OpLt, i, n), body, exit)
	x := b.Op(body, ir.OpArrayLoad, a, i)
	x.OOB = ir.OOBNaN
	b.Op(body, ir.OpArrayStore, a, i, b.Op(body, ir.OpMul, x, x))
	i.Args[1] = b.Op(body, ir.OpAdd, i, one)
	irtest.Jump(body, header)
	irtest.Return(exit, n)
	require.NoError(t, b.Finalize())

	typed := kernel.Build(b.F, nil)
	plain := kernel.Build(b.F, []int{1})
	for g, check := range map[*kernel.Graph]mir.Op{typed: mir.OpCheckFloat64Array, plain: mir.OpCheckNumElems} {
		_, loops, err := g.Loops()
		require.NoError(t, err)
		require.Len(t, loops.Loops, 1)
		require.Equal(t, header.ID, loops.Loops[0].Header)
		insts := g.Blocks[body.ID].Insts
		require.Equal(t, mir.OpLoadElemF64, insts[0].Op)
		require.Equal(t, mir.OpF64Arith, insts[1].Op)
		require.Equal(t, mir.OpStoreElemF64, insts[2].Op)
		view := insts[0].Args[0]
		require.Equal(t, check, view.Op)
		require.Same(t, g.Blocks[0], view.Block)
		require.Same(t, view, insts[2].Args[0])
	}
	proof := kernel.Analyze(plain, nil, nil)
	require.True(t, proof.OK)
	require.Len(t, proof.Checks, 2)
	mod := irtest.NewModule(typed.Lower(), plain.Lower())
	for _, f := range mod.Funcs {
		require.NoError(t, ir.Verify(f, mod))
	}
	require.Equal(t, ir.ElemFloat64, mod.Funcs[0].Params[0].Elem)
	require.Equal(t, ir.ElemValue, mod.Funcs[1].Params[0].Elem)

	// The index now depends on data read in the loop. Neither the
	// previous proof nor an assumption that the value is integral applies.
	body.Insts[2].Args[1] = x
	require.False(t, kernel.Analyze(kernel.Build(b.F, []int{1}), nil, nil).OK)
}
