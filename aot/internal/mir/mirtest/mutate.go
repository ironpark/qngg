package mirtest

import (
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// MutationSources cover the constructs whose translation is the most
// intricate: try/catch/finally (nested, with returns), for-of with break
// and inside try, for-in, closures and TDZ checks, classes, derived
// constructors, calls and stack shuffles.
var MutationSources = []string{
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
	errMutation   error
)

// MutationBytecode compiles MutationSources once per test binary.
func MutationBytecode(tb testing.TB) [][]byte {
	tb.Helper()

	mutationOnce.Do(func() {
		rt, err := qngg.New()
		if err != nil {
			errMutation = err

			return
		}
		defer rt.Close()

		for _, src := range MutationSources {
			prog, err := rt.Compile(src, qngg.WithNonStrict())
			if err != nil {
				errMutation = err

				return
			}

			mutationBytes = append(mutationBytes, prog.Bytes())
		}
	})

	if errMutation != nil {
		tb.Fatal(errMutation)
	}

	return mutationBytes
}

// Mutate applies one random structure-preserving mutation to fn (unit's
// mutate_test.go): the result still satisfies what qjsbc.Decode
// guarantees (operands in range, targets at instructions), so arbitrary
// control flow, stack depths and opcode orders are possible.
func Mutate(rng *rand.Rand, fn *qjsbc.Func) string {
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
