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
