package ir_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
)

func TestVerifyFixture(t *testing.T) {
	t.Parallel()

	fx := newFixture(t)
	for _, f := range fx.mod.Funcs {
		mustVerify(t, f, fx.mod)
	}
}

func TestVerifyAcceptsWellFormed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		build func() (*ir.Func, *ir.Module)
	}{
		{"straight line", func() (*ir.Func, *ir.Module) {
			b := irtest.New(0, "line", []ir.Type{ir.Number, ir.Number}, ir.Number)
			e := b.Block()
			x, y := b.Param(e, 0), b.Param(e, 1)
			z := b.Op(e, ir.OpMul, b.Op(e, ir.OpAdd, x, y), b.Op(e, ir.OpBoolToNum, b.Op(e, ir.OpGe, x, y)))
			irtest.Return(e, b.Op(e, ir.OpShr, z, b.Num(e, -0.0)))

			return b.F, nil
		}},
		{"diamond with phis of each type", func() (*ir.Func, *ir.Module) {
			b := irtest.New(0, "diamond", []ir.Type{ir.Number, f64, f64}, ir.Bool)
			e, th, el, j := b.Block(), b.Block(), b.Block(), b.Block()
			x, p, q := b.Param(e, 0), b.Param(e, 1), b.Param(e, 2)
			irtest.Branch(e, b.Op(e, ir.OpToBool, x), th, el)
			t1, t2 := b.Num(th, 1), b.Bool(th, true)
			irtest.Jump(th, j)
			e1, e2 := b.Op(el, ir.OpNeg, x), b.Bool(el, false)
			irtest.Jump(el, j)
			n := b.Phi(j, ir.Number, t1, e1)
			bl := b.Phi(j, ir.Bool, t2, e2)
			arr := b.Phi(j, f64, p, q)
			b.Store(j, arr, n, n)
			irtest.Return(j, b.Op(j, ir.OpBoolNe, bl, b.Op(j, ir.OpNot, bl)))

			return b.F, nil
		}},
		{"loop with swapping phis", func() (*ir.Func, *ir.Module) {
			// for (a = 0, b = 1; a < n; [a, b] = [b, a + b]) {} return a
			b := irtest.New(0, "fib", []ir.Type{ir.Number}, ir.Number)
			e, h, body, exit := b.Block(), b.Block(), b.Block(), b.Block()
			n, zero, one := b.Param(e, 0), b.Num(e, 0), b.Num(e, 1)
			irtest.Jump(e, h)
			pa, pb := b.Phi(h, ir.Number), b.Phi(h, ir.Number)
			irtest.Branch(h, b.Op(h, ir.OpLt, pa, n), body, exit)
			sum := b.Op(body, ir.OpAdd, pa, pb)
			irtest.Jump(body, h)
			pa.Args = []*ir.Value{zero, pb}
			pb.Args = []*ir.Value{one, sum}
			irtest.Return(exit, pa)

			return b.F, nil
		}},
		{"self loop", func() (*ir.Func, *ir.Module) {
			b := irtest.New(0, "spin", []ir.Type{ir.Number}, ir.Undef)
			e, l, x := b.Block(), b.Block(), b.Block()
			n := b.Param(e, 0)
			irtest.Jump(e, l)
			i := b.Phi(l, ir.Number)
			i2 := b.Op(l, ir.OpSub, i, b.Num(l, 1))
			irtest.Branch(l, b.Op(l, ir.OpGt, i2, b.Num(l, 0)), l, x)
			i.Args = []*ir.Value{n, i2}
			irtest.Return(x, nil)

			return b.F, nil
		}},
		{"irreducible two-entry loop", func() (*ir.Func, *ir.Module) {
			f, _ := irreducibleFunc()

			return f, nil
		}},
		{"calls, tail calls and ignored arguments", func() (*ir.Func, *ir.Module) {
			cb := irtest.New(0, "callee", []ir.Type{ir.Ignored, f64, ir.Number}, ir.Undef)
			ce := cb.Block()
			cb.Store(ce, cb.Param(ce, 1), cb.Param(ce, 2), cb.Num(ce, 7))
			irtest.Return(ce, nil)

			b := irtest.New(1, "caller", []ir.Type{f64}, ir.Undef)
			e := b.Block()
			a := b.Param(e, 0)
			u := b.Call(e, cb.F, nil, a, b.Num(e, 0))
			_ = u // an Undef-typed call result is never an operand
			irtest.TailCall(e, cb.F, nil, a, b.Num(e, 1))

			mod := irtest.NewModule(cb.F, b.F)
			if err := cb.Finalize(); err != nil {
				panic(err)
			}

			return b.F, mod
		}},
		{"self recursion", func() (*ir.Func, *ir.Module) {
			b := irtest.New(0, "fact", []ir.Type{ir.Number}, ir.Number)
			e, base, rec := b.Block(), b.Block(), b.Block()
			n := b.Param(e, 0)
			one := b.Num(e, 1)
			irtest.Branch(e, b.Op(e, ir.OpLe, n, one), base, rec)
			irtest.Return(base, one)
			r := b.Call(rec, b.F, b.Op(rec, ir.OpSub, n, one))
			irtest.Return(rec, b.Op(rec, ir.OpMul, n, r))

			return b.F, irtest.NewModule(b.F)
		}},
		{"array ops of every element type", func() (*ir.Func, *ir.Module) {
			b := irtest.New(0, "arrays", []ir.Type{ir.Number}, ir.Number)
			e := b.Block()
			n := b.Param(e, 0)
			sum := b.Num(e, 0)

			for el := ir.ElemInt8; el <= ir.ElemFloat64; el++ {
				arr := b.NewArray(e, el, n)
				b.Store(e, arr, n, n)
				x := b.Load(e, arr, n, ir.OOBNaN)
				sum = b.Op(e, ir.OpAdd, sum, b.Op(e, ir.OpAdd, x, b.Len(e, arr)))
			}

			irtest.Return(e, sum)

			return b.F, nil
		}},
		{"every math function", func() (*ir.Func, *ir.Module) {
			b := irtest.New(0, "maths", []ir.Type{ir.Number}, ir.Number)
			e := b.Block()
			x := b.Param(e, 0)
			acc := x

			for fn := ir.MathFn(1); int(fn) < ir.NumMathFns; fn++ {
				arity := max(ir.MathFns[fn].Arity, 3)
				if ir.MathFns[fn].Arity >= 0 {
					arity = ir.MathFns[fn].Arity
				}

				args := make([]*ir.Value, arity)
				for i := range args {
					args[i] = acc
				}

				r := b.Math(e, fn, args...)
				if ir.MathFns[fn].ReturnsBool {
					r = b.Op(e, ir.OpBoolToNum, r)
				}

				acc = b.Op(e, ir.OpAdd, acc, r)
			}

			irtest.Return(e, acc)

			return b.F, nil
		}},
		{"bail and uninit", func() (*ir.Func, *ir.Module) {
			b := irtest.New(0, "tdz", nil, ir.Number)
			e := b.Block()
			b.Uninit(e)
			b.Undef(e)
			irtest.Bail(e, ir.BailTDZ)

			return b.F, nil
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f, mod := tc.build()
			mustFinalize(t, f)
			mustVerify(t, f, mod)
		})
	}
}

// irreducibleFunc builds entry → {A, B}, A → B, B → {A, exit}: a loop with
// two entries. It is valid IR; only FindLoops rejects it.
func irreducibleFunc() (*ir.Func, [4]*ir.Block) {
	b := irtest.New(0, "irreducible", []ir.Type{ir.Number}, ir.Undef)
	e, x, y, exit := b.Block(), b.Block(), b.Block(), b.Block()
	c := b.Op(e, ir.OpToBool, b.Param(e, 0))
	irtest.Branch(e, c, x, y)
	irtest.Jump(x, y)
	irtest.Branch(y, c, x, exit)
	irtest.Return(exit, nil)

	if err := b.Finalize(); err != nil {
		panic(err)
	}

	return b.F, [4]*ir.Block{e, x, y, exit}
}

// verifyCase mutates a fresh, valid fixture so that exactly one invariant
// is broken; Verify must reject it with a message naming that invariant.
type verifyCase struct {
	name   string
	mutate func(fx *fixture)
	want   string
}

var verifyCases = []verifyCase{
	// Signature.
	{"param kind", func(fx *fixture) { fx.kernel.Params[2] = ir.Undef }, "parameter 2 has type undef"},
	{"array param without elem", func(fx *fixture) { fx.kernel.Params[1] = ir.Type{Kind: ir.KindArray} }, "parameter 1"},
	{"number param with elem", func(fx *fixture) {
		fx.kernel.Params[0] = ir.Type{Kind: ir.KindNumber, Elem: ir.ElemInt8}
	}, "parameter 0"},
	{"result kind", func(fx *fixture) { fx.kernel.Result = f64 }, "result type Float64Array"},
	{"module slot", func(fx *fixture) { fx.kernel.Index = 0 }, "Module.Funcs[0] (Func.Index) is a different function"},

	// Blocks and terminators.
	{"no blocks", func(fx *fixture) { fx.kernel.Blocks = nil }, "no blocks"},
	{"nil block", func(fx *fixture) { fx.kernel.Blocks[3] = nil }, "Blocks[3] is nil"},
	{"block ID", func(fx *fixture) { fx.kernel.Blocks[2].ID = 7 }, "Blocks[2] has ID 7"},
	{"no terminator", func(fx *fixture) { fx.done.Term.Kind = ir.TermInvalid }, "invalid terminator kind 0"},
	{"jump with two successors", func(fx *fixture) {
		fx.neg.Succs = append(fx.neg.Succs, fx.head)
	}, "jump terminator has 2 successors, want 1"},
	{"return with a successor", func(fx *fixture) {
		fx.done.Succs = []*ir.Block{fx.head}
	}, "return terminator has 1 successors, want 0"},
	{"foreign successor", func(fx *fixture) {
		fx.neg.Succs[0] = &ir.Block{ID: fx.join.ID}
	}, "successor 0 is not a block of this function"},
	{"branch to the same block twice", func(fx *fixture) {
		fx.body.Succs[1] = fx.body.Succs[0]
	}, "both branch targets are"},

	// Edges.
	{"foreign predecessor", func(fx *fixture) { fx.join.Preds[0] = &ir.Block{} }, "Preds[0] is not a block of this function"},
	{"duplicate predecessor", func(fx *fixture) {
		fx.join.Preds = append(fx.join.Preds, fx.body)
	}, "is listed twice"},
	{"predecessor without an edge", func(fx *fixture) {
		fx.exit.Preds = append(fx.exit.Preds, fx.neg)
	}, "has no edge to this block"},
	{"edge missing from Preds", func(fx *fixture) {
		fx.join.Preds = fx.join.Preds[:1]
		fx.s3.Args = fx.s3.Args[:1]
	}, "is missing from Preds"},
	{"entry with a predecessor", func(fx *fixture) {
		irtest.Jump(fx.fail, fx.entry)
	}, "the entry block has predecessors"},

	// Order.
	{"unreachable block", func(fx *fixture) {
		dead := &ir.Block{ID: len(fx.kernel.Blocks), Term: ir.Term{Kind: ir.TermBail, Bail: ir.BailTDZ}}
		fx.kernel.Blocks = append(fx.kernel.Blocks, dead)
	}, "unreachable from the entry"},
	{"not reverse postorder", func(fx *fixture) {
		// Swap neg and join: the edge neg → join then points backwards to
		// a block that is not an ancestor.
		bs := fx.kernel.Blocks
		bs[fx.neg.ID], bs[fx.join.ID] = bs[fx.join.ID], bs[fx.neg.ID]
		fx.neg.ID, fx.join.ID = fx.join.ID, fx.neg.ID
	}, "not in reverse postorder"},

	// Value lists.
	{"NumValues", func(fx *fixture) { fx.kernel.NumValues++ }, "NumValues is"},
	{"nil value", func(fx *fixture) { fx.entry.Insts[3] = nil }, "nil value at position 3"},
	{"phi in Insts", func(fx *fixture) {
		fx.head.Insts = append([]*ir.Value{fx.head.Phis[1]}, fx.head.Insts...)
		fx.head.Phis = fx.head.Phis[:1]
	}, "phi in Insts"},
	{"non-phi in Phis", func(fx *fixture) {
		fx.join.Phis = append(fx.join.Phis, fx.i2)
		fx.join.Insts = slices.DeleteFunc(fx.join.Insts, func(v *ir.Value) bool { return v == fx.i2 })
	}, "non-phi value in Phis"},
	{"invalid op", func(fx *fixture) { fx.c.Op = ir.OpInvalid }, "invalid op 0"},
	{"op out of range", func(fx *fixture) { fx.c.Op = ir.Op(200) }, "invalid op 200"},
	{"wrong Value.Block", func(fx *fixture) { fx.s2.Block = fx.neg }, "Value.Block is b"},
	{"ID out of range", func(fx *fixture) { fx.s2.ID = fx.kernel.NumValues }, "ID out of range"},
	{"duplicate ID", func(fx *fixture) { fx.s2.ID = fx.x.ID }, "ID is also used by another value"},
	{"value listed twice", func(fx *fixture) {
		fx.entry.Insts = append(fx.entry.Insts, fx.entry.Insts[0])
		fx.kernel.NumValues++
	}, "value is listed twice"},

	// Operands.
	{"arity", func(fx *fixture) { fx.i2.Args = fx.i2.Args[:1] }, "1 operands, want 2"},
	{"nil operand", func(fx *fixture) { fx.i2.Args[1] = nil }, "operand 1 of v"},
	{"foreign operand", func(fx *fixture) {
		fx.i2.Args[1] = fx.helper.Blocks[0].Insts[0]
	}, "is not a value of this function"},
	{"dropped value as operand", func(fx *fixture) {
		fx.i2.Args[1] = &ir.Value{ID: fx.one.ID, Op: ir.OpConstNum, Type: ir.Number, Block: fx.entry}
	}, "is not a value of this function"},
	{"undef operand", func(fx *fixture) { fx.s2n.Args[0] = fx.undef }, "has type undef; operands must be"},
	{"uninit operand", func(fx *fixture) { fx.s2n.Args[0] = fx.uninit }, "has type uninit; operands must be"},
	{"novalue operand", func(fx *fixture) { fx.s2n.Args[0] = fx.st }, "has type novalue; operands must be"},
	{"operand type", func(fx *fixture) { fx.s2.Args[1] = fx.c }, "has type bool, want number"},
	{"array operand where a number is wanted", func(fx *fixture) { fx.s2.Args[1] = fx.a }, "has type Float64Array, want number"},
	{"number operand where an array is wanted", func(fx *fixture) { fx.ln.Args[0] = fx.n }, "has type number, want an array"},
	{"result type", func(fx *fixture) { fx.c.Type = ir.Number }, "result type number, want bool"},
	{"use before def in the same block", func(fx *fixture) { fx.y.Args[1] = fx.m }, "does not dominate the use"},
	{"use not dominated", func(fx *fixture) { fx.i2.Args[1] = fx.s2n }, "does not dominate the use"},
	{"phi operand not dominating its predecessor", func(fx *fixture) {
		fx.s3.Args[0] = fx.s2n // join.Preds[0] is body, which neg does not dominate
	}, "does not dominate the use"},

	// Params, constants, undef, uninit.
	{"param outside the entry", func(fx *fixture) {
		fx.addValue(fx.body, &ir.Value{Op: ir.OpParam, Type: ir.Number})
	}, "param outside the entry block"},
	{"param index", func(fx *fixture) { fx.n.Aux = 5 }, "parameter index 5 out of range"},
	{"param of an ignored parameter", func(fx *fixture) { fx.n.Aux = 2; fx.n.Type = ir.Ignored }, "parameter 2 is ignored"},
	{"param type", func(fx *fixture) { fx.a.Type = ir.ArrayOf(ir.ElemInt8) }, "type Int8Array, parameter 1 has type Float64Array"},
	{"param read twice", func(fx *fixture) {
		fx.addValue(fx.entry, &ir.Value{Op: ir.OpParam, Type: ir.Number})
	}, "parameter 0 is read by more than one param"},
	{"constbool aux", func(fx *fixture) { fx.tr.Aux = 2 }, "Aux is 2, want 0 or 1"},
	{"second undef", func(fx *fixture) {
		fx.addValue(fx.entry, &ir.Value{Op: ir.OpUndef, Type: ir.Undef})
	}, "at most one undef"},
	{"undef outside the entry", func(fx *fixture) {
		fx.entry.Insts = slices.DeleteFunc(fx.entry.Insts, func(v *ir.Value) bool { return v == fx.undef })
		fx.undef.Block = fx.exit
		fx.exit.Insts = append(fx.exit.Insts, fx.undef)
	}, "at most one undef, in the entry block"},
	{"second uninit", func(fx *fixture) {
		fx.addValue(fx.entry, &ir.Value{Op: ir.OpUninit, Type: ir.Uninit})
	}, "at most one uninit"},
	{"uninit outside the entry", func(fx *fixture) {
		fx.entry.Insts = slices.DeleteFunc(fx.entry.Insts, func(v *ir.Value) bool { return v == fx.uninit })
		fx.uninit.Block = fx.done
		fx.done.Insts = append(fx.done.Insts, fx.uninit)
	}, "at most one uninit, in the entry block"},
	{"undef typed number", func(fx *fixture) { fx.undef.Type = ir.Number }, "result type number, want undef"},

	// Phis.
	{"phi type", func(fx *fixture) { fx.i.Type = ir.Undef }, "phi type undef"},
	{"phi arity", func(fx *fixture) { fx.i.Args = fx.i.Args[:1] }, "1 operands for 2 predecessors"},
	{"phi operand type", func(fx *fixture) {
		fx.s3.Args[1] = fx.isNeg // bool, defined in body, which dominates neg
	}, "has type bool, the phi has number"},
	{"phi in a block without predecessors", func(fx *fixture) {
		fx.addValue(fx.entry, &ir.Value{Op: ir.OpPhi, Type: ir.Number})
	}, "phi in a block without predecessors"},
	{"phi of undef", func(fx *fixture) {
		fx.i.Args[0] = fx.undef
		fx.i.Type = ir.Undef
	}, "phi type undef"},

	// Math.
	{"math fn invalid", func(fx *fixture) { fx.m.Aux = 0 }, "invalid MathFn 0"},
	{"math fn out of range", func(fx *fixture) { fx.m.Aux = 99 }, "invalid MathFn 99"},
	{"math fn negative", func(fx *fixture) { fx.m.Aux = -1 }, "invalid MathFn -1"},
	{"variadic min with one argument", func(fx *fixture) { fx.m.Args = fx.m.Args[:1] }, "want at least 2"},
	{"fixed arity", func(fx *fixture) { fx.m.Aux = int64(ir.MathSqrt) }, "math.sqrt has 3 arguments, want 1"},
	{"math argument type", func(fx *fixture) { fx.m.Args[1] = fx.c }, "has type bool, want number"},
	{"math result type", func(fx *fixture) { fx.m.Type = ir.Bool }, "math.min result type bool, want number"},
	{"isNaN result type", func(fx *fixture) {
		fx.m.Aux = int64(ir.MathIsNaN)
		fx.m.Args = fx.m.Args[:1]
	}, "math.isNaN result type number, want bool"},

	// Arrays.
	{"newarray result", func(fx *fixture) { fx.tmp.Type = ir.Number }, "result type number, want an array type"},
	{"newarray without elem", func(fx *fixture) { fx.tmp.Type = ir.Type{Kind: ir.KindArray} }, "result type array(elem 0)"},
	{"load OOB unset", func(fx *fixture) { fx.x.OOB = ir.OOBUnset }, "OOB mode 0"},
	{"load OOB invalid", func(fx *fixture) { fx.x.OOB = 9 }, "OOB mode 9"},
	{"OOBNaN load passed to a call", func(fx *fixture) { fx.y.OOB = ir.OOBNaN }, "needs OOBBail"},
	{"store result", func(fx *fixture) { fx.st.Type = ir.Number }, "result type number, want novalue"},
	{"store into a number", func(fx *fixture) { fx.st.Args[0] = fx.n }, "has type number, want an array"},

	// Calls.
	{"call without module", nil, "without a module"},
	{"callee out of range", func(fx *fixture) { fx.r.Aux = 3 }, "callee index 3 out of range"},
	{"callee negative", func(fx *fixture) { fx.r.Aux = -1 }, "callee index -1 out of range"},
	{"callee nil", func(fx *fixture) { fx.mod.Funcs[0] = nil }, "callee Module.Funcs[0] is nil"},
	{"callee index mismatch", func(fx *fixture) { fx.helper.Index = 2 }, "callee Module.Funcs[0] has Index 2"},
	{"call argument count", func(fx *fixture) { fx.r.Args = fx.r.Args[:1] }, "1 arguments, callee f0 (helper) has 2"},
	{"argument for an ignored parameter", func(fx *fixture) { fx.r.Args[1] = fx.n }, "must be nil"},
	{"nil argument for a used parameter", func(fx *fixture) { fx.r.Args[0] = nil }, "nil operand"},
	{"call argument type", func(fx *fixture) { fx.r.Args[0] = fx.a }, "the callee parameter has number"},
	{"call result type", func(fx *fixture) { fx.r.Type = ir.Bool }, "result type bool, callee f0 returns number"},

	// Terminators.
	{"branch on a number", func(fx *fixture) { fx.body.Term.Cond = fx.s2 }, "branch condition: v"},
	{"branch on nil", func(fx *fixture) { fx.body.Term.Cond = nil }, "branch condition: nil operand"},
	{"branch on a later value", func(fx *fixture) { fx.head.Term.Cond = fx.isNeg }, "does not dominate the use"},
	{"return without value", func(fx *fixture) { fx.done.Term.Value = nil }, "return without a value"},
	{"return type", func(fx *fixture) { fx.done.Term.Value = fx.eq }, "the function returns number"},
	{"return of uninit", func(fx *fixture) { fx.done.Term.Value = fx.uninit }, "has type uninit"},
	{"return value from undef function", func(fx *fixture) {
		fx.kernel.Result = ir.Undef
		fx.helper.Result = ir.Undef
		fx.r.Type = ir.Undef
		fx.m.Args[0] = fx.n
	}, "return of a value from a function returning undef"},
	{"OOBNaN load returned", func(fx *fixture) {
		fx.done.Term.Value = fx.y
		fx.r.Args[0] = fx.n
		fx.y.OOB = ir.OOBNaN
	}, "needs OOBBail"},
	{"tail call result", func(fx *fixture) { fx.tc.Term.Callee = 2 }, "tail call to f2 returning bool"},
	{"tail call arity", func(fx *fixture) { fx.tc.Term.Args = fx.tc.Term.Args[:1] }, "1 arguments, callee f0"},
	{"tail call nil argument", func(fx *fixture) { fx.tc.Term.Args[0] = nil }, "tail-call argument 0: nil operand"},
	{"tail call argument type", func(fx *fixture) { fx.tc.Term.Args[0] = fx.a }, "tail-call argument 0: v"},
	{"tail call callee out of range", func(fx *fixture) { fx.tc.Term.Callee = 7 }, "callee index 7 out of range"},
	{"bail code zero", func(fx *fixture) { fx.fail.Term.Bail = ir.BailNone }, "bail code 0"},
	{"bail code too large", func(fx *fixture) { fx.fail.Term.Bail = 5 }, "bail code 5"},
}

func TestVerifyRejects(t *testing.T) {
	t.Parallel()

	for _, tc := range verifyCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fx := newFixture(t)
			mustVerify(t, fx.kernel, fx.mod)

			mod := fx.mod
			if tc.mutate == nil {
				mod = nil
			} else {
				tc.mutate(fx)
			}

			err := ir.Verify(fx.kernel, mod)
			if err == nil {
				t.Fatalf("Verify accepted the mutated function\n%s", ir.Format(fx.kernel))
			}

			var ve *ir.VerifyError
			if !errors.As(err, &ve) {
				t.Fatalf("error %T is not a *VerifyError: %v", err, err)
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}

			if ve.Func != "kernel" {
				t.Fatalf("VerifyError.Func = %q", ve.Func)
			}
		})
	}
}

func TestVerifyNil(t *testing.T) {
	t.Parallel()

	var ve *ir.VerifyError
	if err := ir.Verify(nil, nil); !errors.As(err, &ve) {
		t.Fatalf("Verify(nil) = %v", err)
	}
}

// TestVerifyErrorLocation checks that Block and Value point at the culprit.
func TestVerifyErrorLocation(t *testing.T) {
	t.Parallel()

	fx := newFixture(t)
	fx.s2.Args[1] = fx.c

	var ve *ir.VerifyError
	if err := ir.Verify(fx.kernel, fx.mod); !errors.As(err, &ve) {
		t.Fatalf("Verify = %v", err)
	}

	if ve.Block != fx.body.ID || ve.Value != fx.s2.ID {
		t.Fatalf("location b%d v%d, want b%d v%d", ve.Block, ve.Value, fx.body.ID, fx.s2.ID)
	}

	fx = newFixture(t)
	fx.kernel.NumValues = 3

	if err := ir.Verify(fx.kernel, fx.mod); !errors.As(err, &ve) || ve.Block != -1 || ve.Value != -1 {
		t.Fatalf("Verify = %v (%+v), want a function-level error", err, ve)
	}
}
