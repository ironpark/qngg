package aot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/rtmod"
	"github.com/ironpark/qngg/aot/internal/wasmmod"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain checks each MIR function with rc.VerifyOwnership (unless
// QNGG_MIR_NO_VERIFY is set, for measurements), reports what MIR O0
// compiled, and fails the run on unexpected MIR
// errors.
func TestMain(m *testing.M) {
	mirCounters = &mirStats{Rejects: map[string]int{}}
	mirVerifyOwnership = os.Getenv("QNGG_MIR_NO_VERIFY") == ""

	code := m.Run()

	{
		s := mirCounters
		s.mu.Lock()
		fmt.Fprintf(os.Stderr, "MIR O0: %d/%d functions, %d/%d bytecode instructions; build %v, passes %v, codegen %v\n",
			s.MIRFuncs, s.Funcs, s.MIRInsts, s.Insts, s.Build, s.Passes, s.Codegen)

		if st := s.Stress; st.States > 0 {
			fmt.Fprintf(os.Stderr, "  deopt stress: %d/%d states guarded; not resumable %d, landing pad %d, "+
				"entry after var_refs %d, checkpoint %d, filtered %d\n", st.Guards, st.States, st.NotResumable, st.Pad,
				st.EntryAfterInit, st.Checkpoint, st.Filtered)
		}

		keys := slices.Sorted(maps.Keys(s.Rejects))
		for _, k := range keys {
			fmt.Fprintf(os.Stderr, "  reject %-40s %d\n", k, s.Rejects[k])
		}

		for i, e := range s.Errors {
			if i == 10 {
				break
			}

			fmt.Fprintf(os.Stderr, "  error: %s\n", e)
		}

		if len(s.Errors) > 0 && code == 0 {
			code = 1
		}
		s.mu.Unlock()

		if o2Report() && code == 0 {
			code = 1
		}
	}

	os.Exit(code)
}

// mirSmokeCases are small programs that exercise each lowering of MIR O0;
// each returns a string the interpreter must reproduce.
var mirSmokeCases = map[string]string{
	"arith": `
function f(a, b) { let s = 0; for (let i = 0; i < a; i++) { s = s + i * b - (i % 3); } return s; }
String(f(10, 3)) + "," + String(f(100, 0.5))`,
	"strings": `
function g(n) { let s = ""; for (let i = 0; i < n; i++) s += String.fromCharCode(97 + i % 26); return s + s.length; }
g(30)`,
	"objects": `
function P(x, y) { this.x = x; this.y = y; }
P.prototype.sum = function() { return this.x + this.y; };
function h() { const o = { a: 1, b: "two", c: [1, 2, 3] }; const p = new P(3, 4);
  o.d = p.sum(); delete o.a; return JSON.stringify(o) + (p instanceof P) + ("b" in o) + typeof o.c; }
h()`,
	"closures": `
function mk(n) { let c = n; const inc = () => { c++; return c; }; const get = function() { return c; }; return [inc, get]; }
function run() { const [inc, get] = mk(5); inc(); inc(); let x = 0; for (let i = 0; i < 3; i++) { x += inc(); } return x + ":" + get(); }
run()`,
	"exceptions": `
function thrower(x) { if (x > 2) throw new Error("big " + x); return x; }
function t() {
  let out = [];
  for (let i = 0; i < 5; i++) {
    try { out.push(thrower(i)); } catch (e) { out.push(e.message); } finally { out.push("f"); }
  }
  try { null.x; } catch (e) { out.push(e instanceof TypeError); }
  return out.join(",");
}
t()`,
	"iterators": `
function it() {
  let s = 0;
  for (const v of [1, 2, 3, 4]) { if (v === 3) continue; s += v; }
  const m = new Map([["a", 1], ["b", 2]]);
  for (const [k, v] of m) s += k.length * v;
  for (const k in { p: 1, q: 2, r: 3 }) s += k.charCodeAt(0);
  try { for (const v of [1, 2, 3]) { if (v === 2) throw "x"; } } catch (e) { s += 1000; }
  label: for (const a of [1, 2]) { for (const b of [3, 4]) { if (b === 4) break label; s += a * b; } }
  return s;
}
String(it())`,
	"classes": `
class A { #p = 1; constructor(x) { this.x = x; } get px() { return this.#p + this.x; } static make() { return new A(7); }
  static has(o) { return #p in o; } }
class B extends A { constructor() { super(2); this.y = 3; } m() { return super.px + this.y; } }
function cls() { const b = new B(); return [A.make().px, b.m(), b instanceof A, A.has(b), A.has({})].join(); }
cls()`,
	"misc": `
function misc(a, ...rest) {
  const args = arguments.length;
  let u; let v = a ?? 9; let w = u?.x;
  const t = typeof undefinedGlobal;
  const arr = [...rest, ...[a, a]];
  let r = /a(b+)/.exec("xabbby");
  let n = 0; n++; n--; ++n;
  let big = 10n ** 3n;
  return [args, v, w, t, arr.length, r[1], n, String(big), void 0, !a, -a, ~a, a << 2, a >>> 1].join("|");
}
misc(5, 6, 7)`,
	"switch": `
function sw(x) { switch (x) { case 1: return "one"; case "a": return "A"; default: return "d" + x; } }
function sw2() { let r = ""; for (let i = 0; i < 4; i++) { r += sw(i); } return r + sw("a"); }
sw2()`,
	"borrowed-call": `
function first(x, y) { return x; }
function fail(x, y) { throw y; }
function invoke(f, a) {
  try { const result = f(a, a); return result === a || result === String(a); }
  catch (e) { return e === a; }
}
const arg = { toString() { return "argument"; } };
[invoke(first, arg), invoke(String, arg), invoke(fail, arg), arg.toString()].join()`,
	"globals": `
var gx = 1; globalThis.gy = 2;
function gl() { gx = gx + 1; gy += gx; return gx + gy; }
String(gl() + gl())`,
}

func TestMIRO0Smoke(t *testing.T) {

	ctx := context.Background()

	if dir := os.Getenv("QNGG_MIR_TRACE_DIR"); dir != "" {
		mirTrace = func(name string, f *mir.Func) {
			_ = os.WriteFile(filepath.Join(dir, name+".mir"), []byte(mir.Format(f)), 0o600)
		}

		defer func() { mirTrace = nil }()
	}

	for name, src := range mirSmokeCases {
		if only := os.Getenv("QNGG_MIR_SMOKE"); only != "" && only != name {
			continue
		}

		t.Run(name, func(t *testing.T) {
			want := func() string {
				rt, err := qngg.New()
				require.NoError(t, err)

				defer func() { require.NoError(t, rt.Close()) }()

				v, err := rt.Eval(ctx, src)
				require.NoError(t, err)

				defer v.Free()

				return v.String()
			}()

			rt, err := qngg.New(qngg.WithLeakCheck())
			require.NoError(t, err)

			before := mirCounters.MIRFuncs

			v, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{NonStrict: true})
			require.NoError(t, err)

			got := v.String()
			v.Free()
			require.NoError(t, b.Close())
			require.NoError(t, rt.Close())

			assert.Equal(t, want, got)

			mirCounters.mu.Lock()
			errs := mirCounters.Errors
			mirCounters.Errors = nil
			compiled := mirCounters.MIRFuncs - before
			rejects := mirCounters.Rejects
			mirCounters.mu.Unlock()

			assert.Empty(t, errs)
			assert.Positive(t, compiled, "rejects: %v", rejects)
		})
	}
}

// TestMIRVersionMatchesCodegenFingerprint pairs codegen.Version with the
// Wasm MIR O0 emits for a fixed corpus (compare
// TestCompilerVersionMatchesCodegenFingerprint): a change to the digest
// needs a new codegen.Version, since MIR modules are cached under it. The
// RC pass is part of what is fingerprinted.
func TestMIRVersionMatchesCodegenFingerprint(t *testing.T) {
	const corpus = `
function Pair(a, b) { this.a = a; this.b = b; }
function loop(arr, n) { let acc = 0; for (let i = 0; i < n; i++) acc = (acc + arr[i]) | 0; return acc; }
function objs(x, s) { const lit = { left: x, right: s.length }; return (x instanceof Pair ? lit.left.a : lit.right) + typeof s; }
function clo(base) { return function(v) { return base + v; }; }
function exc(f) { try { return f(); } catch (e) { return String(e); } finally { base = 1; } }
function iter(xs) { let s = ""; for (const x of xs) { if (x === 3) break; s += x; } return s; }
`

	rt, err := qngg.New()
	require.NoError(t, err)

	defer func() { _ = rt.Close() }()

	prog, err := rt.Compile(corpus, qngg.WithFilename("fingerprint.js"))
	require.NoError(t, err)

	file, err := qjsbc.Decode(prog.Bytes(), qjsbc.Limits{})
	require.NoError(t, err)

	abi := rtabi.DefaultABI()
	opt := rtmod.Options{EnableArrayFastPath: true, EnableICFastPath: true, EnableSpeculate: true}

	var compiled int

	alt := mirAlt(&abi, opt)
	opt.Alt = func(m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, exportName, name string) (wasmmod.Func, uint32, bool) {
		wf, ic, ok := alt(m, file, fn, exportName, name)
		if ok {
			compiled++
		}

		return wf, ic, ok
	}

	out, err := rtmod.Compile(file, abi, opt)
	require.NoError(t, err)
	assert.Equal(t, len(out.Funcs), compiled, "MIR should compile the whole corpus")

	sum := sha256.Sum256(out.Wasm)

	const (
		wantVersion = "mir-v19"
		wantDigest  = "d66a640576223ca1b5c43b486f53bdfa51b64baee3573884f0c62fab8f4d4e89"
	)

	assert.Equal(t, wantVersion, codegen.Version, "codegen.Version changed; update wantVersion and wantDigest together")
	assert.Equal(t, wantDigest, hex.EncodeToString(sum[:]),
		"MIR O0 code changed: bump codegen.Version and update wantVersion and wantDigest")
}

// TestMIRCacheKey checks that MIR O0 modules have their own cache keys and
// that the legacy key does not change.
func TestMIRCacheKey(t *testing.T) {
	p := baselineKeyParams{
		abiVersion: 1, compilerVer: rtmod.CompilerVersion, manifestHash: rtmod.RuntimeManifestHash(),
		opt: rtmod.Options{EnableICFastPath: true}, bcBytes: []byte{1, 2, 3},
	}
	base := baselineCacheKey(&p)

	p.mirVersion = ""
	assert.Equal(t, base, baselineCacheKey(&p))

	p.mirVersion = codegen.Version
	current := baselineCacheKey(&p)
	assert.NotEqual(t, base, current)
	p.mirVersion += "-next"
	assert.NotEqual(t, current, baselineCacheKey(&p))
}

// TestMIRUncatchableThroughHandlerPad interrupts a callee inside a
// try/catch around a for-of: the exception reaches the handler's landing
// pad, which closes the iterator, finds the exception uncatchable and
// leaves by its exit (padExit). The catch must not run (it would return
// normally) and the runtime must close without leaks.
func TestMIRUncatchableThroughHandlerPad(t *testing.T) {

	const src = `
function spin() { for (;;) {} }
function* gen() { try { yield 1; yield 2; } finally { globalThis.closed = true; } }
function run(xs) {
	const keep = { a: [1, 2, 3] }, s = "x" + xs.length;
	try {
		for (const x of gen()) { if (x === 2) spin(); }
	} catch (e) { return keep.a.length + s; }
	return s;
}
`

	var labels []string

	mirCompiled = func(l string) { labels = append(labels, l) }
	defer func() { mirCompiled = nil }()

	{

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)

		v, b, err := EvalBaseline(context.Background(), rt, src, BaselineConfig{NonStrict: true, DisableSpeculate: true})
		require.NoError(t, err)
		v.Free()

		{
			assert.Contains(t, labels, "run <eval>:4", "run must be compiled by MIR")
			assert.Contains(t, labels, "spin <eval>:2")
		}

		run, err := rt.Get("run")
		require.NoError(t, err)

		arr, err := rt.Eval(context.Background(), "[1, 2]")
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		res, err := run.Call(ctx, nil, arr)

		cancel()

		if err == nil {
			t.Errorf("the catch ran: %s", res.String())
			res.Free()
		}

		require.ErrorIs(t, err, qngg.ErrInterrupted)

		arr.Free()
		run.Free()
		require.NoError(t, b.Close())
		require.NoError(t, rt.Close())
	}
}

// o2Report reports what MIR O2 compiled, if it is on, and returns whether
// it met errors.
func o2Report() bool {
	return o2Counters.report(os.Stderr)
}
