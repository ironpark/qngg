package irinterp_test

import (
	"errors"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/irinterp"
)

var trickyNumbers = []float64{
	0, negZero, 1, -1, 0.5, -0.5, almost, 1.5, 2.5, nan, inf, -inf,
	p31, p31 - 1, p32, p32 + 1, p52p1, p63, 1e20, 5e-324, 3, 7, 255.5,
}

// progGen builds random, Verify-clean functions. Values available
// everywhere live in the entry block; other blocks only use entry values,
// their own phis and earlier values of the same block.
type progGen struct {
	rng *rand.Rand
	b   *irtest.Builder

	nums, bools, arrs []*ir.Value // usable anywhere (entry) or in the current block
	nanLoads          map[*ir.Value]bool
}

func (g *progGen) pick(vs []*ir.Value) *ir.Value { return vs[g.rng.IntN(len(vs))] }

// num picks a number operand; numericOnly allows OOBNaN loads.
func (g *progGen) num(numericOnly bool) *ir.Value {
	for {
		v := g.pick(g.nums)
		if numericOnly || !g.nanLoads[v] {
			return v
		}
	}
}

var genBinary = []ir.Op{
	ir.OpAdd, ir.OpSub, ir.OpMul, ir.OpDiv, ir.OpMod, ir.OpPow,
	ir.OpAnd, ir.OpOr, ir.OpXor, ir.OpShl, ir.OpSar, ir.OpShr,
}

var genCompare = []ir.Op{ir.OpLt, ir.OpLe, ir.OpGt, ir.OpGe, ir.OpEq, ir.OpNe}

// inst appends one random instruction to blk.
func (g *progGen) inst(blk *ir.Block, callee *ir.Func) {
	b := g.b

	switch k := g.rng.IntN(12); {
	case k < 4:
		g.nums = append(g.nums, b.Op(blk, genBinary[g.rng.IntN(len(genBinary))], g.num(true), g.num(true)))
	case k < 5:
		op := []ir.Op{ir.OpNeg, ir.OpBitNot}[g.rng.IntN(2)]
		g.nums = append(g.nums, b.Op(blk, op, g.num(true)))
	case k < 6:
		op := genCompare[g.rng.IntN(len(genCompare))]
		numeric := op != ir.OpEq && op != ir.OpNe
		g.bools = append(g.bools, b.Op(blk, op, g.num(numeric), g.num(numeric)))
	case k < 7:
		switch g.rng.IntN(4) {
		case 0:
			g.bools = append(g.bools, b.Op(blk, ir.OpToBool, g.num(true)))
		case 1:
			g.bools = append(g.bools, b.Op(blk, ir.OpNot, g.pick(g.bools)))
		case 2:
			g.bools = append(g.bools, b.Op(blk, ir.OpBoolNe, g.pick(g.bools), g.pick(g.bools)))
		default:
			g.nums = append(g.nums, b.Op(blk, ir.OpBoolToNum, g.pick(g.bools)))
		}
	case k < 8:
		fn := ir.MathFn(1 + g.rng.IntN(ir.NumMathFns-1))
		info := ir.MathFns[fn]
		n := info.Arity
		if n < 0 {
			n = 2 + g.rng.IntN(3)
		}

		args := make([]*ir.Value, n)
		for i := range args {
			args[i] = g.num(!info.ReturnsBool)
		}

		if v := b.Math(blk, fn, args...); info.ReturnsBool {
			g.bools = append(g.bools, v)
		} else {
			g.nums = append(g.nums, v)
		}
	case k < 10:
		a := g.pick(g.arrs)
		if g.rng.IntN(2) == 0 {
			b.Store(blk, a, g.num(false), g.num(true))

			return
		}

		oob := ir.OOBBail
		if g.rng.IntN(2) == 0 {
			oob = ir.OOBNaN
		}

		v := b.Load(blk, a, g.num(false), oob)
		g.nums = append(g.nums, v)
		g.nanLoads[v] = oob == ir.OOBNaN
	case k < 11 || callee == nil:
		g.nums = append(g.nums, b.Len(blk, g.pick(g.arrs)))
	default:
		g.nums = append(g.nums, b.Call(blk, callee, g.num(false), g.arrs[0])) // the Float64Array parameter
	}
}

// genFunc builds f(x number, a Float64Array) number over a random CFG.
func genFunc(rng *rand.Rand, index int, callee *ir.Func) *ir.Func {
	b := irtest.New(index, "gen", []ir.Type{ir.Number, f64}, ir.Number)
	g := &progGen{rng: rng, b: b, nanLoads: map[*ir.Value]bool{}}

	nblocks := 1 + rng.IntN(7)
	blocks := make([]*ir.Block, nblocks)

	for i := range blocks {
		blocks[i] = b.Block()
	}

	e := blocks[0]
	g.nums = []*ir.Value{b.Param(e, 0), b.Num(e, trickyNumbers[rng.IntN(len(trickyNumbers))]), b.Num(e, 1)}
	g.arrs = []*ir.Value{b.Param(e, 1)}
	g.bools = []*ir.Value{b.Bool(e, rng.IntN(2) == 0)}

	for range 1 + rng.IntN(2) {
		el := ir.Elem(1 + rng.IntN(int(ir.ElemFloat64)))
		g.arrs = append(g.arrs, b.NewArray(e, el, b.Num(e, float64(rng.IntN(5)))))
	}

	// Successors: 0 (return), 1 (jump) or 2 distinct (branch) non-entry blocks.
	succs := make([][]int, nblocks)

	for i := range nblocks {
		switch k := rng.IntN(5); {
		case nblocks == 1 || k == 0:
		case k <= 2 || nblocks == 2:
			succs[i] = []int{1 + rng.IntN(nblocks-1)}
		default:
			x := 1 + rng.IntN(nblocks-1)
			y := 1 + rng.IntN(nblocks-2)

			if y >= x {
				y++
			}

			succs[i] = []int{x, y}
		}
	}

	entryNums, entryBools := len(g.nums), len(g.bools)
	condFor := make([]*ir.Value, nblocks)

	for i, blk := range blocks {
		// Body: phis, then instructions.
		g.nums, g.bools = g.nums[:entryNums], g.bools[:entryBools]

		if i == 0 {
			for range rng.IntN(6) {
				g.inst(blk, callee)
			}

			entryNums, entryBools = len(g.nums), len(g.bools)
		} else {
			// One number phi; operands are filled in once Preds are known.
			phi := b.Phi(blk, ir.Number)
			g.nums = append(g.nums, phi)

			for range rng.IntN(6) {
				g.inst(blk, callee)
			}
		}

		condFor[i] = g.pick(g.bools)

		if len(succs[i]) == 0 {
			irtest.Return(blk, g.num(false))
		}
	}

	// Wire the edges, then give each phi an entry value per predecessor.
	for i, blk := range blocks {
		switch s := succs[i]; len(s) {
		case 1:
			irtest.Jump(blk, blocks[s[0]])
		case 2:
			irtest.Branch(blk, condFor[i], blocks[s[0]], blocks[s[1]])
		}
	}

	entryValues := b.F.Blocks[0].Insts

	var entryNumbers []*ir.Value

	for _, v := range entryValues {
		if v.Type == ir.Number && !g.nanLoads[v] {
			entryNumbers = append(entryNumbers, v)
		}
	}

	for _, blk := range blocks[1:] {
		phi := blk.Phis[0]
		for range blk.Preds {
			phi.Args = append(phi.Args, entryNumbers[rng.IntN(len(entryNumbers))])
		}
	}

	return b.F
}

// TestRandomProgramsNeverPanic runs random Verify-clean modules with tricky
// arguments: every outcome must be a result, a bail or a limit, and
// repeated runs must agree bit for bit.
func TestRandomProgramsNeverPanic(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(13, 14))
	ran, bails, limits := 0, 0, 0
	shapes := map[string]int{}

	for range 1500 {
		callee := genFunc(rng, 0, nil)
		caller := genFunc(rng, 1, callee)

		// Unreachable blocks (and their phis without predecessors) are
		// dropped by Finalize.
		mod := irtest.NewModule(callee, caller)

		for _, f := range mod.Funcs {
			if err := ir.Finalize(f); err != nil {
				t.Fatalf("Finalize: %v\n%s", err, ir.Format(f))
			}

			if err := ir.Verify(f, mod); err != nil {
				t.Fatalf("generator produced invalid IR: %v\n%s", err, ir.Format(f))
			}
		}

		countShapes(caller, shapes)

		for range 3 {
			x := trickyNumbers[rng.IntN(len(trickyNumbers))]
			data := make([]float64, rng.IntN(4))

			for i := range data {
				data[i] = trickyNumbers[rng.IntN(len(trickyNumbers))]
			}

			lim := irinterp.Limits{MaxSteps: 2000, MaxDepth: 50, MaxArenaBytes: 1 << 12}
			res1, err1 := irinterp.Run(mod, 1, []irinterp.Arg{irinterp.Num(x), irinterp.Array(append([]float64(nil), data...))}, lim)
			res2, err2 := irinterp.Run(mod, 1, []irinterp.Arg{irinterp.Num(x), irinterp.Array(append([]float64(nil), data...))}, lim)

			var be *irinterp.BailError

			switch {
			case err1 == nil:
				ran++
			case errors.As(err1, &be):
				bails++
			case errors.Is(err1, irinterp.ErrStepLimit), errors.Is(err1, irinterp.ErrDepthLimit):
				limits++
			default:
				t.Fatalf("unexpected error %v\n%s", err1, ir.Format(caller))
			}

			if (err1 == nil) != (err2 == nil) || (err1 != nil && err1.Error() != err2.Error()) ||
				math.Float64bits(res1.Num) != math.Float64bits(res2.Num) {
				t.Fatalf("nondeterministic: %v %v vs %v %v", res1, err1, res2, err2)
			}
		}
	}

	if ran == 0 || bails == 0 || limits == 0 || shapes["loop"] == 0 || shapes["call"] == 0 || shapes["phi"] == 0 {
		t.Fatalf("vacuous: %d results, %d bails, %d limits, shapes %v", ran, bails, limits, shapes)
	}

	t.Logf("%d results, %d bails, %d limits; programs with %v", ran, bails, limits, shapes)
}

func countShapes(f *ir.Func, shapes map[string]int) {
	seen := map[string]bool{}

	for _, b := range f.Blocks {
		if len(b.Phis) > 0 {
			seen["phi"] = true
		}

		for _, sc := range b.Succs {
			if sc.ID <= b.ID {
				seen["loop"] = true
			}
		}

		for _, v := range b.Insts {
			switch {
			case v.Op == ir.OpCall:
				seen["call"] = true
			case v.Op == ir.OpArrayLoad && v.OOB == ir.OOBNaN:
				seen["nanload"] = true
			}
		}
	}

	for k := range seen {
		shapes[k]++
	}
}
