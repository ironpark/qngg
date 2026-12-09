package unit

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// mutationSources are programs whose bytecode covers every construct the
// builder handles: stack shuffles, branches, loops, calls, tail calls,
// typed arrays, constants and module bindings.
var mutationSources = []struct {
	src    string
	module bool
}{
	{src: `const K = 3;
	       function add(a, b) { return a + b * K }
	       function loop(a, n) { let s = 0; for (let i = 0; i < n; i++) { s += a[i]; a[i] = s } return s }
	       function rec(n) { return n <= 0 ? 0 : rec(n - 1) + add(n, 1) }
	       function tail(n, acc) { if (!(n > 0)) return acc; return tail(n - 1, acc + n) }
	       function cmp(x) { if (x === undefined) return false; return x > 0 && !Number.isNaN(x) }`},
	{src: `function upd(a, i, v) { a[i] += v; a[i]++; return a[i] = v * 2 }
	       function mk(n) { const t = new Int32Array(n); let i = 0; do { t[i] = i; i++ } while (i < n); return t.length }
	       function m(x, y) { return Math.max(x, y, 1) + Math.hypot(x, y) + (typeof x === "number" ? x ** y : 0) }
	       function sw(x) { switch (x | 0) { case 0: return 1; case 1: return 2; default: return x ? 3 : 4 } }
	       const lex = (x) => { let y; { let z = x; y = z ?? 1 } return y };`},
	{module: true, src: `const K = 2; function h(x) { return x * K }
	       export function f(a, x) { let s = 0; for (let i = 0; i < a.length; i++) s += h(a[i]) + x; return s }
	       export const g = (x) => x > 0 ? f : h;
	       export default function (x) { return h(x) + 1 }`},
}

// mutate applies one random structure-preserving mutation to fn. Every
// result still satisfies the guarantees of qjsbc.Decode (operands in range,
// branch targets at instructions), which is the input domain of Compile:
// arbitrary control flow, stack depths and opcode orders are all possible.
func mutate(rng *rand.Rand, fn *qjsbc.Func) string {
	n := len(fn.Insts)
	i := rng.IntN(n)

	switch rng.IntN(7) {
	case 0: // retarget a branch (or any instruction with a target)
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
		}
		fn.Insts[i].Op, fn.Insts[i].Target = ops[rng.IntN(len(ops))], -1

		return "opcode"
	default: // turn an instruction into a branch: irreducible loops, merges of unequal stacks
		ops := []qjsbc.Op{qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue}
		fn.Insts[i].Op, fn.Insts[i].Target = ops[rng.IntN(len(ops))], rng.IntN(n)

		return "branch"
	}
}

// TestMutatedBytecode is the P1-2 regression: no bytecode that qjsbc
// accepts may make Compile panic or fail. Every function is either skipped
// with a code or compiled to IR that ir.Verify accepts.
func TestMutatedBytecode(t *testing.T) {
	t.Parallel()

	rounds := 4000
	if testing.Short() {
		rounds = 500
	}

	rt, err := qngg.New()
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}

	t.Cleanup(func() { _ = rt.Close() })

	var compiled, skipped int

	kinds := make(map[string]int)
	codes := make(map[SkipCode]int)

	for si, s := range mutationSources {
		evalOpts := []qngg.EvalOption{qngg.WithFilename("mutated.js")}
		if s.module {
			evalOpts = append(evalOpts, qngg.WithModule())
		}

		prog, err := rt.Compile(s.src, evalOpts...)
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		bc := prog.Bytes()

		rng := rand.New(rand.NewPCG(uint64(si), 0x9e3779b97f4a7c15))

		for round := range rounds {
			f, err := qjsbc.Decode(bc, qjsbc.Limits{})
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}

			funcs := f.Funcs()

			var applied []string

			for range 1 + rng.IntN(3) {
				fn := funcs[rng.IntN(len(funcs))]
				if len(fn.Insts) > 0 {
					applied = append(applied, mutate(rng, fn))
				}
			}

			res, err := Compile(f, Options{StrictTranscendentals: round%7 == 0})
			if err != nil {
				var dump strings.Builder

				dumpFunc(&dump, f, f.Root, "")

				t.Fatalf("source %d round %d (%v): Compile failed: %v\n%s", si, round, applied, err, dump.String())
			}

			for _, fn := range res.Module.Funcs {
				if err := ir.Verify(fn, res.Module); err != nil {
					t.Fatalf("source %d round %d (%v): %s does not verify: %v", si, round, applied, fn.Name, err)
				}
			}

			if len(res.Funcs) != len(res.Module.Funcs) {
				t.Fatalf("source %d round %d: %d metas for %d functions", si, round, len(res.Funcs), len(res.Module.Funcs))
			}

			compiled += len(res.Funcs)
			skipped += len(res.Skipped)

			for _, k := range applied {
				kinds[k]++
			}

			for _, sk := range res.Skipped {
				codes[sk.Code]++
			}
		}
	}

	t.Logf("%d functions compiled, %d skipped; mutations %v; skip codes %v", compiled, skipped, kinds, codes)

	if codes[SkipIrreducibleCFG] == 0 || codes[SkipTypeConflict] == 0 || codes[SkipUnsupportedOpcode] == 0 {
		t.Errorf("the mutations no longer reach the irreducible, type-conflict and unsupported paths: %v", codes)
	}
}

// TestCompileNil checks the degenerate inputs.
func TestCompileNil(t *testing.T) {
	t.Parallel()

	if _, err := Compile(nil, Options{}); err == nil {
		t.Error("Compile(nil) returned no error")
	}

	if _, err := Compile(&qjsbc.File{}, Options{}); err == nil {
		t.Error("Compile of a file without a root returned no error")
	}
}

// TestP12Reproductions holds the concrete P1-2 defects: dead blocks must
// not be built, operand-stack misuse and falling off the end must be
// skips with a PC, and nothing may panic or fail the whole compile.
func TestP12Reproductions(t *testing.T) {
	t.Parallel()

	const src = `function f(x) { if (x > 0) { return x + 1 } return x - 1 }
	             function healthy(x) { return x * 2 }`

	find := func(fn *qjsbc.Func, op qjsbc.Op, nth int) int {
		for i, in := range fn.Insts {
			if in.Op == op {
				if nth == 0 {
					return i
				}

				nth--
			}
		}

		return -1
	}

	cases := []struct {
		name   string
		mutate func(t *testing.T, fn *qjsbc.Func)
		skip   SkipCode // 0: f must still compile
	}{
		{
			name: "unreachable block with a stack underflow and an unsupported opcode",
			mutate: func(t *testing.T, fn *qjsbc.Func) {
				t.Helper()

				// The branch is made unconditional over its fall-through
				// block, which is then filled with garbage.
				br := find(fn, qjsbc.OpIfFalse, 0)
				if br < 0 || fn.Insts[br].Target <= br+2 {
					t.Fatalf("unexpected bytecode shape")
				}

				// Keep the stack balanced: drop the condition, then jump.
				target := fn.Insts[br].Target
				fn.Insts[br].Op, fn.Insts[br].Target = qjsbc.OpDrop, -1
				fn.Insts[br+1].Op, fn.Insts[br+1].Target = qjsbc.OpGoto, target

				for i := br + 2; i < target; i++ {
					fn.Insts[i].Op, fn.Insts[i].Target = qjsbc.OpAdd, -1
				}

				fn.Insts[target-1].Op = qjsbc.OpRegexp
			},
		},
		{
			name: "stack underflow in reachable code",
			mutate: func(_ *testing.T, fn *qjsbc.Func) {
				fn.Insts[0].Op, fn.Insts[0].Target = qjsbc.OpAdd, -1
			},
			skip: SkipUnsupportedOpcode,
		},
		{
			name: "operand stack deeper than the declared stack size",
			mutate: func(_ *testing.T, fn *qjsbc.Func) {
				fn.StackSize = 1
			},
			skip: SkipUnsupportedOpcode,
		},
		{
			name: "control falls off the end of the function",
			mutate: func(t *testing.T, fn *qjsbc.Func) {
				t.Helper()

				last := len(fn.Insts) - 1
				if fn.Insts[last].Op != qjsbc.OpReturn {
					t.Fatalf("unexpected bytecode shape")
				}

				fn.Insts[last].Op = qjsbc.OpDrop
			},
			skip: SkipUnsupportedOpcode,
		},
		{
			name: "merge with different stack depths",
			mutate: func(t *testing.T, fn *qjsbc.Func) {
				t.Helper()

				br := find(fn, qjsbc.OpIfFalse, 0)
				if br < 0 {
					t.Fatalf("unexpected bytecode shape")
				}

				// Both arms now reach the join, one with an extra value.
				ret := find(fn, qjsbc.OpReturn, 0)
				fn.Insts[ret].Op = qjsbc.OpDup
			},
			skip: SkipUnsupportedOpcode,
		},
		{
			name: "empty function body",
			mutate: func(_ *testing.T, fn *qjsbc.Func) {
				fn.Insts = nil
			},
			skip: SkipUnsupportedOpcode,
		},
	}

	rt, err := qngg.New()
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}

	t.Cleanup(func() { _ = rt.Close() })

	prog, err := rt.Compile(src, qngg.WithFilename("p12.js"))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	bc := prog.Bytes()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f, err := qjsbc.Decode(bc, qjsbc.Limits{})
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}

			var target *qjsbc.Func

			for _, fn := range f.Funcs() {
				if f.AtomString(fn.Name) == "f" {
					target = fn
				}
			}

			if target == nil {
				t.Fatal("f not found")
			}

			tc.mutate(t, target)

			res, err := Compile(f, Options{})
			if err != nil {
				t.Fatalf("Compile failed instead of skipping: %v", err)
			}

			var compiled, healthy bool

			for _, m := range res.Funcs {
				compiled = compiled || m.Name == "f"
				healthy = healthy || m.Name == "healthy"
			}

			if !healthy {
				t.Errorf("the untouched function was not compiled: %+v", res.Skipped)
			}

			switch {
			case tc.skip == 0 && !compiled:
				t.Errorf("f was skipped: %+v", res.Skipped)
			case tc.skip != 0 && compiled:
				t.Errorf("f was compiled, want skip code %d", tc.skip)
			case tc.skip != 0:
				if len(res.Skipped) != 1 || res.Skipped[0].Name != "f" || res.Skipped[0].Code != tc.skip {
					t.Errorf("Skipped = %+v, want f with code %d", res.Skipped, tc.skip)
				}
			}
		})
	}
}
