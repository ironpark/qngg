package baseline

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/internal/wasmengine"
	"github.com/ironpark/qngg/internal/wasmnames"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

func compileAndValidate(t *testing.T, rt *qngg.Runtime, eng *wasmtime.Engine, name, src string) *Output {
	t.Helper()

	bc, err := rt.Compile(src, qngg.WithFilename(name))
	if err != nil {
		t.Fatalf("rt.Compile(%s): %v", name, err)
	}

	file, err := qjsbc.Decode(bc.Bytes(), qjsbc.Limits{})
	if err != nil {
		t.Fatalf("qjsbc.Decode(%s): %v", name, err)
	}

	out, err := Compile(file, rtabi.DefaultABI(), Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	})
	if err != nil {
		t.Fatalf("baseline.Compile(%s): %v", name, err)
	}

	if len(out.Wasm) == 0 {
		return out
	}

	checkFuncNames(t, name, file, out)

	mod, err := wasmtime.NewModule(eng, out.Wasm)
	if err != nil {
		t.Fatalf("wasmtime.NewModule(%s) validation failed (%d funcs, %d bytes): %v",
			name, len(out.Funcs), len(out.Wasm), err)
	}
	defer mod.Close()

	// Verify every exported function matches JSAOTFunc signature.
	exports := mod.Exports()
	if len(exports) != len(out.Funcs) {
		t.Fatalf("%s: got %d exports, want %d", name, len(exports), len(out.Funcs))
	}

	wantParams := []wasmtime.ValKind{
		wasmtime.KindI32, wasmtime.KindI64, wasmtime.KindI64,
		wasmtime.KindI32, wasmtime.KindI32, wasmtime.KindI32,
	}

	for i, ex := range exports {
		if ex.Name() != out.Funcs[i].ExportName {
			t.Fatalf("%s: export %d name %q, want %q", name, i, ex.Name(), out.Funcs[i].ExportName)
		}

		ft := ex.Type().FuncType()
		if ft == nil {
			t.Fatalf("%s: export %q is not a function", name, ex.Name())
		}

		params := ft.Params()
		results := ft.Results()

		if len(params) != len(wantParams) || len(results) != 1 || results[0].Kind() != wasmtime.KindI64 {
			t.Fatalf("%s: export %q wrong signature", name, ex.Name())
		}

		for j, wk := range wantParams {
			if params[j].Kind() != wk {
				t.Fatalf("%s: export %q param %d wrong kind", name, ex.Name(), j)
			}
		}
	}

	return out
}

// checkFuncNames checks that Output.FuncNames names the exports at their
// defined function indices, and that the bytecode's source locations decode.
func checkFuncNames(t *testing.T, name string, file *qjsbc.File, out *Output) {
	t.Helper()

	parsed, err := wasmnames.Parse(out.Wasm)
	if err != nil {
		t.Fatalf("%s: wasmnames.Parse: %v", name, err)
	}

	exports := parsed.Names

	if int(parsed.Defined) != len(out.FuncNames) {
		t.Fatalf("%s: %d defined functions, %d FuncNames", name, parsed.Defined, len(out.FuncNames))
	}

	if len(exports) != len(out.Funcs) {
		t.Fatalf("%s: %d named functions, want %d exports", name, len(exports), len(out.Funcs))
	}

	for idx, export := range exports {
		if int(idx) >= len(out.FuncNames) || out.FuncNames[idx] != export {
			t.Fatalf("%s: FuncNames does not name export %q at defined index %d: %q", name, export, idx, out.FuncNames)
		}
	}

	for i, n := range out.FuncNames {
		if n == "" {
			t.Fatalf("%s: FuncNames[%d] is empty", name, i)
		}
	}

	// Synthetic functions (such as class field initializers) may have no
	// location; the others are in the compiled file.
	located := 0

	for _, cf := range out.Funcs {
		fn := file.Funcs()[cf.PreorderIndex]
		if fn.Line == 0 {
			continue
		}

		located++

		if got := file.AtomString(fn.FileName); got != name {
			t.Fatalf("%s: func %s in file %q", name, cf.Name, got)
		}
	}

	if located == 0 {
		t.Fatalf("%s: no compiled function has a source location", name)
	}
}

func TestCompileAndValidateJSFeatures(t *testing.T) {
	rt, err := qngg.New()
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}
	defer rt.Close()

	eng := wasmengine.NewEngine()
	defer eng.Close()

	cases := []struct {
		name     string
		src      string
		wantSkip int
	}{
		{
			name: "arith_and_loops",
			src: `
				function sum(n) {
					let s = 0;
					for (let i = 0; i < n; i++) {
						s += (i * 3 - (i >> 1)) % 7;
						s = (s ^ i) | ((i & 3) << 1);
						s = (s >>> 1) + 1.5 / (i + 1);
					}
					return -s + (~n) + (n ** 2);
				}
			`,
		},
		{
			name: "comparisons_and_typeof",
			src: `
				function cmp(a, b) {
					if (a === undefined || b === null || a == null) return typeof a;
					if (typeof b === "function") return b(a);
					return (a < b) && (a <= b) || (a > b) && (a >= b) && (a != b) && (a !== b) && ("x" in a) && (a instanceof Object);
				}
			`,
		},
		{
			name: "closures_and_close_loc",
			src: `
				function makeClosures(base) {
					let fns = [];
					for (let i = 0; i < 5; i++) {
						let x = base + i;
						fns.push(function(y) {
							x += y;
							return x + base;
						});
					}
					return fns;
				}
			`,
		},
		{
			name: "arguments_and_rest",
			src: `
				function sloppyArgs(a, b) {
					arguments[0] = 10;
					return a + b + arguments.length;
				}
				function strictRest(a, ...rest) {
					return [a, ...rest, rest.length];
				}
			`,
		},
		{
			name: "try_catch_finally",
			src: `
				function tcf(x) {
					let log = 0;
					try {
						if (x === 1) throw new Error("one");
						if (x === 2) return 20;
						log += 1;
					} catch (e) {
						log += 10;
						if (x === 1) return log;
					} finally {
						log += 100;
					}
					return log;
				}
				function deadCatchRethrow() {
					let e;
					try {
						throw new Error("x");
					} catch (_e) {
						e = _e;
					}
					try {
						const v = 1;
						return e ? v : 0;
					} catch (err) {
						return err;
					}
				}
			`,
		},
		{
			name: "try_finally_in_loop_continue",
			src: `
				function loopFinally(n) {
					let s = 0;
					for (let i = 0; i < n; i++) {
						try {
							if (i % 2 === 0) continue;
							s += i;
						} finally {
							s += 1;
						}
					}
					return s;
				}
				function continueInsideFinally(n) {
					let s = 0;
					for (let i = 0; i < n; i++) {
						try {
							s += i;
						} finally {
							if (i % 2 === 0) continue;
							s += 10;
						}
					}
					return s;
				}
			`,
		},
		{
			name: "objects_arrays_classes_private",
			src: `
				class Base {
					constructor(v) { this.v = v; }
					get val() { return this.v; }
				}
				class Sub extends Base {
					#secret = 42;
					constructor(v) {
						super(v);
						this.#secret += v;
					}
					getSecret() { return this.#secret + super.val; }
					static make(x) { return new Sub(x); }
				}
				function literals(a, b) {
					const k = "dyn";
					const o = { a, [k]: b, get g() { return this.a; }, ...{ c: 3 } };
					const arr = [1, ...[2, 3], o.a, o[k]];
					delete o.c;
					return { o, arr, re: /abc/gi, bi: 123n };
				}
			`,
		},
		{
			name: "for_in_and_for_of",
			src: `
				function iters(obj, arr) {
					let out = 0;
					for (const k in obj) {
						out += obj[k];
					}
					try {
						for (const v of arr) {
							if (v < 0) throw new Error("neg");
							out += v;
						}
					} catch (e) {
						out -= 1;
					}
					return out;
				}
			`,
		},
		{
			name: "calls_many_args_and_methods",
			src: `
				function caller(obj, fn) {
					let r = fn() + fn(1) + fn(1, 2) + fn(1, 2, 3) + fn(1, 2, 3, 4, 5, 6);
					r += obj.m0() + obj.m1(1) + obj.m4(1, 2, 3, 4);
					r += new obj.Ctor(1, 2, 3, 4).x;
					return fn.apply(obj, [1, 2]);
				}
			`,
		},
		{
			name: "skip_unsupported_keep_siblings",
			src: `
				function good(x) { return x + 1; }
				async function asyncFn(x) { return await x; }
				function* genFn() { yield 1; }
				function evalFn(s) { return eval(s); }
			`,
			wantSkip: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := compileAndValidate(t, rt, eng, tc.name+".js", tc.src)
			if len(out.Skipped) != tc.wantSkip {
				t.Fatalf("%s: got %d skipped (%+v), want %d", tc.name, len(out.Skipped), out.Skipped, tc.wantSkip)
			}

			if len(out.Funcs) == 0 {
				t.Fatalf("%s: expected at least 1 compiled function", tc.name)
			}
		})
	}
}

func TestCompileAndValidateOctane2(t *testing.T) {
	octaneDir := filepath.Join("..", "..", "..", "benchmarks", "octane")
	suites := []string{
		"base.js",
		"richards.js",
		"deltablue.js",
		"crypto.js",
		"raytrace.js",
		"regexp.js",
		"splay.js",
		"navier-stokes.js",
	}

	rt, err := qngg.New()
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}
	defer rt.Close()

	eng := wasmengine.NewEngine()
	defer eng.Close()

	totalCompiled := 0
	totalSkipped := 0

	for _, suite := range suites {
		data, err := os.ReadFile(filepath.Join(octaneDir, suite))
		if err != nil {
			t.Fatalf("read %s: %v", suite, err)
		}

		out := compileAndValidate(t, rt, eng, suite, string(data))
		totalCompiled += len(out.Funcs)
		totalSkipped += len(out.Skipped)

		t.Logf("%-18s compiled=%3d skipped=%2d wasm=%6d bytes imports=%d",
			suite, len(out.Funcs), len(out.Skipped), len(out.Wasm), len(out.Imports))

		for _, sk := range out.Skipped {
			t.Logf("  skipped %s (pc=%d): %s", sk.Name, sk.PC, sk.Reason)
		}
	}

	if totalCompiled == 0 {
		t.Fatal("expected Octane 2.0 functions to compile")
	}

	t.Logf("Octane 2.0 total: compiled=%d skipped=%d", totalCompiled, totalSkipped)
}

func TestCompileIrreducibleCFG(t *testing.T) {
	t.Parallel()

	// Synthesize a minimal irreducible two-entry loop:
	//   B0: arg0 -> if_false B2 (else B1)
	//   B1: arg0 -> if_false B2 (else B3)
	//   B2: arg0 -> if_true  B1 (else B3)
	//   B3: push_i32 7; return
	fn := &qjsbc.Func{
		Kind:      qjsbc.FuncNormal,
		ArgCount:  1,
		StackSize: 2,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, PC: 0, A: 0, Target: -1},   // 0: B0
			{Op: qjsbc.OpIfFalse, PC: 1, Target: 4},         // 1 -> B2(4) or B1(2)
			{Op: qjsbc.OpGetArg, PC: 6, A: 0, Target: -1},   // 2: B1
			{Op: qjsbc.OpIfFalse, PC: 7, Target: 6},         // 3 -> B3(6) or B2(4)
			{Op: qjsbc.OpGetArg, PC: 12, A: 0, Target: -1},  // 4: B2
			{Op: qjsbc.OpIfTrue, PC: 13, Target: 2},         // 5 -> B1(2) or B3(6)
			{Op: qjsbc.OpPushI32, PC: 18, A: 7, Target: -1}, // 6: B3
			{Op: qjsbc.OpReturn, PC: 19, Target: -1},        // 7
		},
	}

	cfg, err := buildCFG(fn)
	if err != nil {
		t.Fatalf("buildCFG: %v", err)
	}

	if cfg.reducible {
		t.Fatal("expected synthetic two-entry loop CFG to be irreducible")
	}

	if err := VerifyRefcount(cfg); err != nil {
		t.Fatalf("VerifyRefcount: %v", err)
	}

	abi := rtabi.DefaultABI()
	mod := &wasmModule{}

	wf, err := compileFunc(mod, cfg, &abi, Options{}, "f0")
	if err != nil {
		t.Fatalf("compileFunc: %v", err)
	}

	mod.Funcs = append(mod.Funcs, wf)
	wasmBytes, _, _ := mod.Encode()

	eng := wasmengine.NewEngine()
	defer eng.Close()

	wm, err := wasmtime.NewModule(eng, wasmBytes)
	if err != nil {
		t.Fatalf("wasmtime.NewModule(irreducible) failed: %v", err)
	}
	defer wm.Close()
}
