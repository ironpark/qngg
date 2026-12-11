package build

import (
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// mutationSources cover the constructs whose translation is the most
// intricate: try/catch/finally (nested, with returns), for-of with break
// and inside try, for-in, closures and TDZ checks, classes, derived
// constructors, calls and stack shuffles.
var mutationSources = []string{
	`function f(o) {
		let r = 0;
		try { r = o.x; } catch (e) { r = e; } finally { o.done = r; }
		try { try { return o.y } finally { o.z = 1 } } finally { o.w = 2 }
	}
	function g(a) {
		let s = 0;
		for (const x of a) { if (x < 0) break; try { s += x } catch { continue } }
		for (const k in a) s += k.length;
		return s;
	}`,
	`function mk(n) {
		let c = 0;
		const inc = () => { c += n; return c };
		for (let i = 0; i < n; i++) { const j = i; inc(); if (j > 3) return () => j; }
		return inc;
	}
	class A { #p = 1; constructor(x) { this.x = x } get p() { return this.#p } static s() { return new this(1) } }
	class B extends A { constructor(x) { super(x); this.y = [...arguments, x?.z ?? 1] } m() { return super.p } }`,
	`function sw(x, y) {
		switch (x | 0) { case 0: return y ? x : -x; case 1: x++; break; default: x = typeof y }
		const o = { a: x, b: y, [x]: 1, ...y };
		o.a += o.b ** 2;
		delete o[x];
		return x in o && o instanceof Object ? o : [x, y];
	}`,
}

var (
	mutationOnce  sync.Once
	mutationBytes [][]byte
	mutationErr   error
)

func mutationBytecode(t testing.TB) [][]byte {
	t.Helper()

	mutationOnce.Do(func() {
		rt, err := qngg.New()
		if err != nil {
			mutationErr = err

			return
		}
		defer rt.Close()

		for _, src := range mutationSources {
			prog, err := rt.Compile(src, qngg.WithNonStrict())
			if err != nil {
				mutationErr = err

				return
			}

			mutationBytes = append(mutationBytes, prog.Bytes())
		}
	})

	if mutationErr != nil {
		t.Fatal(mutationErr)
	}

	return mutationBytes
}

// mutate applies one random structure-preserving mutation to fn (unit's
// mutate_test.go): the result still satisfies what qjsbc.Decode
// guarantees (operands in range, targets at instructions), so arbitrary
// control flow, stack depths and opcode orders are possible.
func mutate(rng *rand.Rand, fn *qjsbc.Func) string {
	n := len(fn.Insts)
	i := rng.IntN(n)

	switch rng.IntN(8) {
	case 0: // retarget a branch, catch or gosub
		for k := range n {
			in := &fn.Insts[(i+k)%n]
			if in.Target >= 0 {
				in.Target = rng.IntN(n)

				return "retarget"
			}
		}

		return "none"
	case 1: // overwrite with another instruction of the same function
		pc := fn.Insts[i].PC
		fn.Insts[i] = fn.Insts[rng.IntN(n)]
		fn.Insts[i].PC = pc

		return "overwrite"
	case 2: // delete
		fn.Insts[i].Op, fn.Insts[i].Target = qjsbc.OpNop, -1

		return "delete"
	case 3: // swap two instructions
		j := rng.IntN(n)
		fn.Insts[i], fn.Insts[j] = fn.Insts[j], fn.Insts[i]

		return "swap"
	case 4: // truncate: execution can fall off the end
		if i == 0 {
			return "none"
		}

		fn.Insts = fn.Insts[:i]
		for k := range fn.Insts {
			if fn.Insts[k].Target >= i {
				fn.Insts[k].Target = rng.IntN(i)
			}
		}

		return "truncate"
	case 5: // replace the opcode by a stack shuffle, a pop or a terminator
		ops := []qjsbc.Op{
			qjsbc.OpDup, qjsbc.OpDrop, qjsbc.OpSwap, qjsbc.OpNip, qjsbc.OpDup2, qjsbc.OpInsert3, qjsbc.OpRot3l,
			qjsbc.OpPerm4, qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpAdd,
			qjsbc.OpLt, qjsbc.OpStrictEq, qjsbc.OpGetArrayEl, qjsbc.OpPutArrayEl, qjsbc.OpGetLength, qjsbc.OpNeg,
			qjsbc.OpLnot, qjsbc.OpTypeof, qjsbc.OpPushTrue, qjsbc.OpToPropkey2, qjsbc.OpIsUndefinedOrNull,
			qjsbc.OpNipCatch, qjsbc.OpIteratorClose, qjsbc.OpThrow, qjsbc.OpNip1, qjsbc.OpRot5l,
		}
		fn.Insts[i].Op, fn.Insts[i].Target = ops[rng.IntN(len(ops))], -1

		return "opcode"
	case 6: // a catch, gosub or ret: markers and return addresses in odd places
		ops := []qjsbc.Op{qjsbc.OpCatch, qjsbc.OpGosub, qjsbc.OpRet, qjsbc.OpForOfStart}

		op := ops[rng.IntN(len(ops))]
		fn.Insts[i].Op, fn.Insts[i].Target = op, -1

		if op == qjsbc.OpCatch || op == qjsbc.OpGosub {
			fn.Insts[i].Target = rng.IntN(n)
		}

		return "marker"
	default: // turn an instruction into a branch: irreducible loops, merges of unequal stacks
		ops := []qjsbc.Op{qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue}
		fn.Insts[i].Op, fn.Insts[i].Target = ops[rng.IntN(len(ops))], rng.IntN(n)

		return "branch"
	}
}

// buildMutated decodes bc, applies a few mutations and builds every
// function: Build must not panic or fail internally, and what it accepts
// must verify.
func buildMutated(t testing.TB, bc []byte, rng *rand.Rand, reasons map[Reason]int) {
	t.Helper()

	file, err := qjsbc.Decode(bc, qjsbc.Limits{})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	funcs := file.Funcs()

	var applied []string

	for range 1 + rng.IntN(3) {
		if fn := funcs[rng.IntN(len(funcs))]; len(fn.Insts) > 0 {
			applied = append(applied, mutate(rng, fn))
		}
	}

	for fi, fn := range funcs {
		f, rej := Build(fn, Options{File: file})
		if rej != nil {
			reasons[rej.Reason]++

			if rej.Reason == ReasonInternal {
				t.Fatalf("func %d after %v: %v", fi, applied, rej)
			}

			continue
		}

		reasons[ReasonNone]++

		if err := mir.Verify(f); err != nil {
			t.Fatalf("func %d after %v: %v\n%s", fi, applied, err, mir.Format(f))
		}
	}
}

// TestMutatedBytecode builds mutated bytecode: no input qjsbc accepts may
// make Build panic or fail internally, and every function it accepts must
// verify.
func TestMutatedBytecode(t *testing.T) {
	t.Parallel()

	rounds := 3000
	if testing.Short() {
		rounds = 300
	}

	reasons := map[Reason]int{}

	for si, bc := range mutationBytecode(t) {
		rng := rand.New(rand.NewPCG(uint64(si), 0x9e3779b97f4a7c15))

		for range rounds {
			buildMutated(t, bc, rng, reasons)
		}
	}

	t.Logf("results by reason (none = built): %v", reasons)

	for _, r := range []Reason{ReasonNone, ReasonCFG, ReasonBadBytecode, ReasonMarkerAsValue} {
		if reasons[r] == 0 {
			t.Errorf("the mutations no longer reach %v: %v", r, reasons)
		}
	}
}

// FuzzMutatedBytecode is TestMutatedBytecode driven by the fuzzer's seeds.
func FuzzMutatedBytecode(f *testing.F) {
	for i := range 8 {
		f.Add(uint64(i), uint8(i))
	}

	f.Fuzz(func(t *testing.T, seed uint64, src uint8) {
		srcs := mutationBytecode(t)
		bc := srcs[int(src)%len(srcs)]
		buildMutated(t, bc, rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15)), map[Reason]int{})
	})
}
