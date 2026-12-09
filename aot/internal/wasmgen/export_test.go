package wasmgen

import "github.com/ironpark/qngg/aot/internal/ir"

// ModLoops returns how many Wasm loops f's % operations add: one per live
// % that is not two constants (the inline fmod's long division).
func ModLoops(f *ir.Func) int {
	e := &funcEmitter{f: f}
	e.computeLiveness()

	n := 0

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.Op == ir.OpMod && e.live[v.ID] &&
				(v.Args[0].Op != ir.OpConstNum || v.Args[1].Op != ir.OpConstNum) {
				n++
			}
		}
	}

	return n
}

// UnrollLoops returns the maximum number of scalar-unrolled Wasm loops emit
// may add for f.
func UnrollLoops(f *ir.Func) int {
	e := &funcEmitter{f: f}
	e.computeLiveness()

	dom := ir.ComputeDominators(f)
	forest, err := ir.FindLoops(f, dom)
	if err != nil {
		return 0
	}

	vecPlans := ir.AnalyzeVectorLoops(f, dom, forest)
	reset := make([]bool, len(f.Blocks))
	plans := analyzeUnrollLoops(f, forest, vecPlans, reset, e.live)

	return len(plans)
}
