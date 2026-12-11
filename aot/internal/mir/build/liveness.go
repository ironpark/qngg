package build

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// liveFrameSlots solves which arguments and variables (indexed args
// first) the rest of the function may read before writing them: the
// others are SlotDead in frame states. It is baseline's deoptLiveVars
// (deopt_stress.go, the liveness M0 measured), plus init_ctor, which reads
// the arguments implicitly like the arguments object and rest parameter.
// It returns nil, every slot live, for functions with any of those.
func liveFrameSlots(cfg *funcCFG) *liveVars {
	for i := range cfg.insts {
		if cfg.insts[i].depth < 0 {
			continue
		}

		switch cfg.insts[i].inst.Op {
		case qjsbc.OpSpecialObject, qjsbc.OpRest, qjsbc.OpInitCtor:
			return nil
		}
	}

	lv := &liveVars{cfg: cfg, n: cfg.fn.ArgCount + cfg.fn.VarCount}
	lv.solve()

	return lv
}

// blockLive returns the slots live before each instruction of b (indexed
// from b.start).
func (lv *liveVars) blockLive(b *cfgBlock) [][]bool {
	res := make([][]bool, b.end-b.start)
	catchLive := lv.catchLive(b)

	lv.transfer(b, lv.out(b), func(i int, live []bool) {
		v := slices.Clone(live)
		orInto(v, catchLive)
		res[i-b.start] = v
	})

	return res
}

// liveVars is the backward dataflow of liveFrameSlots.
type liveVars struct {
	cfg *funcCFG
	n   int
	in  [][]bool // per block
}

func orInto(dst, src []bool) {
	for k, l := range src {
		dst[k] = dst[k] || l
	}
}

// useDef returns the argument or variable in reads (use) and the one it
// overwrites (def), -1 if none.
func (lv *liveVars) useDef(in qjsbc.Inst) (use, def int) {
	nargs := lv.cfg.fn.ArgCount
	use, def = -1, -1

	switch in.Op {
	case qjsbc.OpGetArg:
		use = int(in.A)
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		def = int(in.A)
	case qjsbc.OpMakeArgRef:
		use = int(in.B)
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
		qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit, qjsbc.OpCloseLoc:
		use = nargs + int(in.A)
	case qjsbc.OpMakeLocRef:
		use = nargs + int(in.B)
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpSetLocUninitialized:
		def = nargs + int(in.A)
	default:
	}

	if use >= lv.n || use < 0 {
		use = -1
	}

	if def >= lv.n || def < 0 {
		def = -1
	}

	return use, def
}

// transfer runs b backwards from its live-out set, calling each (if non-nil)
// with the set live before each instruction, and returns the live-in set.
func (lv *liveVars) transfer(b *cfgBlock, out []bool, each func(i int, live []bool)) []bool {
	live := slices.Clone(out)

	for i := b.end - 1; i >= b.start; i-- {
		use, def := lv.useDef(lv.cfg.insts[i].inst)
		if def >= 0 {
			live[def] = false
		}

		if use >= 0 {
			live[use] = true
		}

		if each != nil {
			each(i, live)
		}
	}

	return live
}

// catchLive is what b's catch handlers read: an exception can leave b
// anywhere, so it is live throughout b.
func (lv *liveVars) catchLive(b *cfgBlock) []bool {
	live := make([]bool, lv.n)

	for _, s := range b.catchSuccs {
		orInto(live, lv.in[s.id])
	}

	return live
}

func (lv *liveVars) out(b *cfgBlock) []bool {
	out := lv.catchLive(b)

	for _, s := range b.allSuccs {
		orInto(out, lv.in[s.id])
	}

	return out
}

func (lv *liveVars) solve() {
	lv.in = make([][]bool, len(lv.cfg.blocks))
	for i := range lv.in {
		lv.in[i] = make([]bool, lv.n)
	}

	for changed := true; changed; {
		changed = false

		for bi := len(lv.cfg.blocks) - 1; bi >= 0; bi-- {
			b := lv.cfg.blocks[bi]
			in := lv.transfer(b, lv.out(b), nil)
			orInto(in, lv.catchLive(b))

			if !slices.Equal(in, lv.in[bi]) {
				lv.in[bi] = in
				changed = true
			}
		}
	}
}
