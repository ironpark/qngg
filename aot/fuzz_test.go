package aot

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/require"
)

// ─────────────────────────────────────────────────────────────────────────
// FuzzNumericFastPath (remediation plan §4.2-5)
//
// The inline Wasm sequences of %, ToInt32/ToUint32 (bitwise operators,
// Math.imul/clz32 and stores into integer TypedArrays) and Math.round must
// agree bit for bit with the QuickJS interpreter on every float64 input.
// Raw fuzz bits almost never land on the interesting inputs, so every pair
// of fuzz words is expanded into a handful of derived inputs that do: small
// non-negative integers (the i32.rem_u path of %), magnitudes below 2^63
// (the i64.trunc_sat path of ToInt32), values a few ULP around the powers
// of two the paths switch at, and halves (Math.round).
// ─────────────────────────────────────────────────────────────────────────

// numericFastPathSrc has one function per fast path. Every function takes
// (a, b) or (x) and returns a number, so the direct side can use
// CallFloat64 and the QuickJS driver can call them all alike.
const numericFastPathSrc = `
function n_mod(a, b) { return a % b; }
function n_modc7(a) { return a % 7; }
function n_modcmax(a) { return a % 4294967295; }
function n_cmod(b) { return 13 % b; }
function n_modhalf(a) { return a % 0.5; }
function n_i32(x) { return x | 0; }
function n_u32(x) { return x >>> 0; }
function n_not(x) { return ~x; }
function n_and(a, b) { return a & b; }
function n_xor(a, b) { return a ^ b; }
function n_shl(x, s) { return x << s; }
function n_sar(x, s) { return x >> s; }
function n_shr(x, s) { return x >>> s; }
function n_round(x) { return Math.round(x); }
function n_fround(x) { return Math.fround(x); }
function n_clz(x) { return Math.clz32(x); }
function n_imul(a, b) { return Math.imul(a, b); }
function n_sign(x) { return Math.sign(x); }
function n_st_i8(x) { const t = new Int8Array(1); t[0] = x; return t[0]; }
function n_st_u8(x) { const t = new Uint8Array(1); t[0] = x; return t[0]; }
function n_st_u8c(x) { const t = new Uint8ClampedArray(1); t[0] = x; return t[0]; }
function n_st_i16(x) { const t = new Int16Array(1); t[0] = x; return t[0]; }
function n_st_u16(x) { const t = new Uint16Array(1); t[0] = x; return t[0]; }
function n_st_i32(x) { const t = new Int32Array(1); t[0] = x; return t[0]; }
function n_st_u32(x) { const t = new Uint32Array(1); t[0] = x; return t[0]; }
function n_st_f32(x) { const t = new Float32Array(1); t[0] = x; return t[0]; }
`

// numericFastPathFuncs lists the functions of numericFastPathSrc in the
// order the QuickJS driver calls them.
var numericFastPathFuncs = func() []string {
	var names []string

	for line := range strings.SplitSeq(numericFastPathSrc, "\n") {
		if rest, ok := strings.CutPrefix(line, "function "); ok {
			names = append(names, rest[:strings.Index(rest, "(")])
		}
	}

	return names
}()

// numericEdges are the inputs the fast paths switch at, or that broke them
// before (P2-1, P2-2, P2-4).
var numericEdges = []float64{
	0, 0.5, 0.49999999999999994, 1, 1.5, 2.5, 3, 7, 13, 255, 256, 65535, 65536,
	1 << 31, 1<<31 - 1, 1<<31 + 1, 1 << 32, 1<<32 - 1, 1<<32 + 1, 1<<32 - 0.5,
	1 << 52, 1<<52 + 1, 1<<52 - 0.5, 1 << 53, 1<<53 + 2, 1 << 63, 1 << 64,
	1e20, 1e22, 1e300, math.MaxFloat64, math.SmallestNonzeroFloat64, 0x1p-1022,
	math.Inf(1), math.NaN(),
}

// numericOracle is the per-process state of FuzzNumericFastPath: the
// compiled functions and a QuickJS runtime holding the same script.
type numericOracle struct {
	mu    sync.Mutex
	funcs []*Func
	rt    *qngg.Runtime
}

const numericMaxInputs = 64

func newNumericOracle(t testing.TB) *numericOracle {
	t.Helper()

	mod := compileSource(t, numericFastPathSrc, Config{})
	in := instantiate(t, mod)

	o := &numericOracle{rt: newBindRuntimeStack(t, deepStackBytes)}

	for _, name := range numericFastPathFuncs {
		f := mustFunc(t, in, name)
		require.Equal(t, KindNumber, f.Info().ReturnKind, name)

		for _, p := range f.Info().Params {
			require.Equal(t, ParamNumber, p.Kind, name)
		}

		o.funcs = append(o.funcs, f)
	}

	evalJS(t, o.rt, numericFastPathSrc)
	evalJS(t, o.rt, fmt.Sprintf(`
globalThis.__nin = new Float64Array(%[1]d);
globalThis.__nout = new Float64Array(%[1]d / 2 * %[2]d);
globalThis.__nrun = function (n) {
	const fns = [%[3]s];
	let k = 0;
	for (let i = 0; i < n; i++) {
		const a = __nin[2 * i], b = __nin[2 * i + 1];
		for (let j = 0; j < fns.length; j++) __nout[k++] = fns[j](a, b);
	}
	return k;
};
`, 2*numericMaxInputs, len(numericFastPathFuncs), strings.Join(numericFastPathFuncs, ", ")))

	return o
}

// quickJS evaluates every function on every input pair in QuickJS and
// returns the results, input-major. Inputs and results cross the boundary
// as raw bits, never as source text.
func (o *numericOracle) quickJS(t *testing.T, pairs [][2]float64) []float64 {
	t.Helper()

	in, err := o.rt.Get("__nin")
	require.NoError(t, err)

	defer in.Free()

	raw := make([]byte, 2*numericMaxInputs*8)
	for i, p := range pairs {
		binary.LittleEndian.PutUint64(raw[16*i:], math.Float64bits(p[0]))
		binary.LittleEndian.PutUint64(raw[16*i+8:], math.Float64bits(p[1]))
	}

	require.NoError(t, in.WriteTypedArrayBytes(raw))

	k, err := o.rt.EvalAs[int](context.Background(), fmt.Sprintf("__nrun(%d)", len(pairs)), qngg.WithFilename("nrun.js"))
	require.NoError(t, err)
	require.Equal(t, len(pairs)*len(o.funcs), k)

	out, err := o.rt.Get("__nout")
	require.NoError(t, err)

	defer out.Free()

	img := make([]byte, len(pairs)*len(o.funcs)*8)

	_, err = out.ReadTypedArrayBytes(img)
	require.NoError(t, err)

	return bytesToFloats(img)
}

// numericInputs expands two fuzz words into input pairs that reach both
// the inline and the host paths of every function.
func numericInputs(ua, ub uint64) [][2]float64 {
	fa, fb := math.Float64frombits(ua), math.Float64frombits(ub)

	// A non-negative integer below 2^32, often small: the i32.rem_u path.
	smallInt := func(u uint64) float64 { return float64(uint32(u) >> (u >> 59)) }
	// |x| < 2^63 with any mantissa: the inline ToInt32 path.
	below63 := func(u uint64) float64 {
		exp := (u >> 52 & 0x7FF) % (1023 + 63)

		return math.Float64frombits(u&(1<<63|(1<<52-1)) | exp<<52)
	}
	// 2^20 <= |x| < 2^66: around every power of two a path switches at.
	nearPow := func(u uint64) float64 {
		exp := 1023 + 20 + (u>>52&0x7FF)%46

		return math.Float64frombits(u&(1<<63|(1<<52-1)) | exp<<52)
	}
	// A few ULP around an edge, either sign.
	edge := func(u uint64) float64 {
		x := numericEdges[u%uint64(len(numericEdges))]
		for k := int(u>>8%9) - 4; k != 0; {
			if k > 0 {
				x, k = math.Nextafter(x, math.Inf(1)), k-1
			} else {
				x, k = math.Nextafter(x, math.Inf(-1)), k+1
			}
		}

		if u>>63 != 0 {
			x = -x
		}

		return x
	}
	// An integer plus one half: the ties of Math.round.
	half := func(u uint64) float64 { return float64(int64(u)>>(u&63)) + 0.5 }
	// A shift count: in range, negative, large or fractional.
	shift := func(u uint64) float64 {
		switch u & 3 {
		case 0:
			return float64(u >> 2 & 31)
		case 1:
			return -float64(u >> 2 & 63)
		case 2:
			return float64(u>>2&0xFF) + 0.75
		default:
			return float64(u >> 2 & 0xFFFFFFFFFF)
		}
	}

	return [][2]float64{
		{fa, fb},
		{smallInt(ua), smallInt(ub)},
		{smallInt(ua), smallInt(ub>>32) + 1},
		{-smallInt(ua), smallInt(ub)},
		{below63(ua), below63(ub)},
		{nearPow(ua), shift(ub)},
		{edge(ua), edge(ub)},
		{edge(ua), smallInt(ub)},
		{half(ua), shift(ub)},
		{fa, shift(ub)},
		{below63(ua), fb},
		{smallInt(ua), fb},
	}
}

func FuzzNumericFastPath(f *testing.F) {
	for _, a := range numericEdges {
		f.Add(math.Float64bits(a), math.Float64bits(-a))
		f.Add(math.Float64bits(-a), math.Float64bits(a*0.5))
	}

	f.Add(math.Float64bits(5.5), math.Float64bits(math.Inf(1)))
	f.Add(math.Float64bits(-4), math.Float64bits(2))
	f.Add(math.Float64bits(math.Copysign(0, -1)), math.Float64bits(5))
	f.Add(uint64(0x7FF8000000000001), uint64(0xFFF0000000000001)) // NaN payloads
	f.Add(uint64(0x000FFFFFFFFFFFFF), uint64(0x8000000000000001)) // subnormals

	o := newNumericOracle(f)

	f.Fuzz(func(t *testing.T, ua, ub uint64) {
		o.mu.Lock()
		defer o.mu.Unlock()

		pairs := numericInputs(ua, ub)
		want := o.quickJS(t, pairs)
		ctx := context.Background()

		var args [2]float64

		for i, p := range pairs {
			args = p

			for j, fn := range o.funcs {
				got, err := fn.CallFloat64(ctx, args[:len(fn.meta.info.Params)]...)
				require.NoError(t, err, "%s(%v, %v)", numericFastPathFuncs[j], p[0], p[1])

				if w := want[i*len(o.funcs)+j]; numBits(w) != numBits(got) {
					t.Fatalf("%s(%v [%#016x], %v [%#016x]): QuickJS %v (%#016x), AOT %v (%#016x)",
						numericFastPathFuncs[j], p[0], math.Float64bits(p[0]), p[1], math.Float64bits(p[1]),
						w, numBits(w), got, numBits(got))
				}
			}
		}
	})
}

// ─────────────────────────────────────────────────────────────────────────
// FuzzCompileMutated (remediation plan §4.2-3)
//
// CompileBytecode takes untrusted bytecode. Real images, mutated by
// bcMutator (fuzzgen_test.go) in their instructions and tables and then
// re-sealed with a correct checksum, must be rejected with a
// *BytecodeError or compiled (unsupported functions skipped), never make
// the compiler panic or fail internally; and whatever got compiled must run
// safely: every call returns a Result, a *TrapError or the interruption of
// its short deadline, leaves its arrays untouched when it fails, and the
// instance keeps working afterwards.
// ─────────────────────────────────────────────────────────────────────────

// mutationCorpus are the programs whose images seed FuzzCompileMutated:
// numeric kernels, typed arrays of every kind, calls, recursion, loops,
// switches, constants and an ES module.
var mutationCorpus = []struct {
	src    string
	module bool
}{
	{src: bindSrc},
	{src: sweepSrc},
	{src: numericFastPathSrc},
	{src: srcPick + srcTemps + srcRetype + srcStackOps},
	{src: srcWriteBack + srcAlloc + srcDead + srcLoopAlloc},
	{src: srcUndef + srcIndex + srcOOB + srcTail + srcRec},
	{src: srcConsts + srcCoverage},
	{src: srcESM, module: true},
	{src: `
const K = 3, H = 0.5;
const half = (x) => x * H;
function sw(x) { switch (x | 0) { case 0: return 1; case 1: return K; case 2: case 3: return half(x); default: return -1; } }
function lab(n, m) {
	let s = 0;
	outer: for (let i = 0; i < 6; i++) {
		inner: for (let j = 0; j < 6; j++) {
			if (j > i) continue outer;
			if (i * j > n) break outer;
			if (j === m) continue inner;
			s += i - j;
		}
	}
	return s;
}
function wh(x) { let i = 0, s = 0; while (i++ < 8) { if (s > x) break; s += i; } do { s -= 1; } while (s > 100); return s; }
function sel(a, b, f) { const c = f > 0 ? a : b; c[0] = f; return c.length + a[0] + b[0]; }
function ta(x) {
	const a = new Int8Array(4), b = new Uint16Array(4), c = new Float32Array(4), d = new Uint8ClampedArray(4);
	for (let i = 0; i < 4; i++) { a[i] = x * i; b[i] = x - i; c[i] = x / (i + 1); d[i] = x + i; }
	return a[1] + b[2] + c[3] + d[0];
}
function mut1(n, x) { if (!(n > 0)) return x; return mut2(n - 1, x + 1); }
function mut2(n, x) { if (!(n > 0)) return x; return mut1(n - 1, x * 2); }
function useMut(x) { return mut1(x & 7, x); }
function tern(x, y) { return x > y ? Math.max(x, y, K) : Math.min(x, -y) ** 2; }
function bools(x) { const p = x > 0, q = Number.isNaN(x); return p && !q || x === 3; }
`},
	{src: `
function g2(x, y) { return x[0] * 10 + y[0]; }
function aliasArgs(a, b) { let c = a; const r = g2(c, (c = b)); c[1] = r; return r + c.length; }
function loopAlloc2(n) { let s = 0; for (let k = 0; k < 8; k++) { const t = new Float64Array(k + 1); t[k] = n; s += t[k] + t.length; } return s; }
function oobMix(a, i) { const v = a[i]; if (v === undefined) return -1; return v + a[i + 1]; }
function uninit(n) { var u; if (n > 2) u = n; return u === undefined ? 0 : u; }
function trans(x) { return Math.sin(x) + Math.cos(x) * Math.atan2(x, 3) + Math.log(Math.abs(x) + 1) + Math.cbrt(x) + Math.hypot(x, 2); }
`},
}

// mutatedCallNums are the numbers FuzzCompileMutated calls with.
var mutatedCallNums = []float64{
	3, 0, math.Copysign(0, -1), -1, 0.5, 7, 1 << 31, 1 << 32, 1<<52 + 1, 1e20, math.Inf(1), math.Inf(-1), math.NaN(),
}

// mutatedConfig derives the compile configuration from a command byte.
// The variants that compile nothing or run nothing are rare.
func mutatedConfig(b byte) Config {
	cfg := Config{StrictTranscendentals: b&1 != 0}

	if b&2 != 0 {
		cfg.MaxWasmStackBytes = 64 << 10
	}

	switch b >> 4 {
	case 0xF: // compiled but never called: a mutated loop could run forever
		cfg.DisableInterruption = true
	case 0xE: // limits that reject most images
		cfg.Limits = CompileLimits{MaxAtoms: 40, MaxObjects: 40, MaxFunctions: 6, MaxInstructions: 300, MaxNesting: 3}
	case 0xD: // limits near the size of the corpus images
		cfg.Limits = CompileLimits{MaxAtoms: 300, MaxObjects: 300, MaxFunctions: 32, MaxInstructions: 3000, MaxNesting: 8}
	}

	return cfg
}

// compileMutant checks the compile-time invariants and returns the module,
// or nil if the image was rejected.
func compileMutant(t *testing.T, img []byte, cfg Config, applied []string) *Module {
	t.Helper()

	mod, err := CompileBytecode(img, cfg)
	if err != nil {
		if _, ok := errors.AsType[*BytecodeError](err); !ok {
			t.Fatalf("CompileBytecode failed with %T, not *BytecodeError (mutations %v): %v", err, applied, err)
		}

		return nil
	}

	t.Cleanup(func() { require.NoError(t, mod.Close()) })

	// Compile only succeeds once Wasmtime has validated and compiled the
	// module, so every listed function has validated code.
	if len(mod.Functions()) > 0 && len(mod.WasmBytes()) == 0 {
		t.Fatalf("%d functions compiled without a Wasm module", len(mod.Functions()))
	}

	return mod
}

// mutatedArgs builds the arguments of one call: benign ones for set 0,
// boundary values (and aliasing arrays) chosen by seed otherwise.
func mutatedArgs(params []ParamInfo, set int, seed uint64) []Arg {
	shared := []float64{1, math.NaN(), math.Copysign(0, -1), 4, 1e20}
	args := make([]Arg, len(params))

	for i, p := range params {
		k := seed >> (4 * (i % 16))

		switch {
		case p.Kind != ParamFloat64Array && set == 0:
			args[i] = Num(3)
		case p.Kind != ParamFloat64Array:
			args[i] = Num(mutatedCallNums[k%uint64(len(mutatedCallNums))])
		case set == 0:
			args[i] = Float64s([]float64{1, 2, 3, 4})
		default:
			switch k % 4 {
			case 0:
				args[i] = Float64s(nil)
			case 1:
				args[i] = Float64s(shared) // the same array again for every such parameter
			case 2:
				args[i] = Float64s(shared[k>>2%3:]) // overlaps the others
			default:
				args[i] = Float64s([]float64{math.Inf(-1), 0.5})
			}
		}
	}

	return args
}

// callMutant calls f once under a short deadline and checks that the
// outcome is one the API allows.
func callMutant(t *testing.T, f *Func, args []Arg, label string) {
	t.Helper()

	before := make([][]float64, 0, len(args))

	for _, a := range args {
		before = append(before, slices.Clone(a.s))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()

	res, err := f.Call(ctx, args...)

	switch {
	case err == nil:
		if res.Kind() != f.Info().ReturnKind {
			t.Fatalf("%s returned a %v, declared %v", label, res.Kind(), f.Info().ReturnKind)
		}

		return
	case errors.Is(err, qngg.ErrInterrupted), errors.Is(err, errContextDone):
	default:
		if trap, ok := errors.AsType[*TrapError](err); !ok || trap.Kind < TrapStackOverflow || trap.Kind > TrapUninitialized {
			t.Fatalf("%s failed with %T: %v", label, err, err)
		}
	}

	for i, a := range args {
		if string(floatsToBytes(a.s)) != string(floatsToBytes(before[i])) {
			t.Fatalf("%s failed (%v) but changed argument %d: %v -> %v", label, err, i, before[i], a.s)
		}
	}
}

// runMutant calls every compiled function of mod with benign and boundary
// arguments, then once more with benign ones, within a time budget.
func runMutant(t *testing.T, mod *Module, seed uint64) {
	t.Helper()

	in, err := mod.Instantiate(InstanceConfig{MaxMemoryBytes: 8 << 20})
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, in.Close()) })

	deadline := time.Now().Add(300 * time.Millisecond)

	for _, info := range mod.Functions() {
		f, err := in.Func(info.Name)
		require.NoError(t, err, info.Name)

		for set := range 3 {
			if time.Now().After(deadline) {
				return
			}

			callMutant(t, f, mutatedArgs(info.Params, set, seed+uint64(set)*0x9e3779b97f4a7c15),
				fmt.Sprintf("%s (set %d)", info.Name, set))
		}

		// The instance survives whatever the calls did.
		callMutant(t, f, mutatedArgs(info.Params, 0, 0), info.Name+" (again)")
	}
}

// mutationSeeds compiles mutationCorpus and teaches pool its opcodes.
func mutationSeeds(t testing.TB, pool bcOpPool) [][]byte {
	t.Helper()

	rt := newBindRuntimeStack(t, deepStackBytes)

	seeds := make([][]byte, 0, len(mutationCorpus))

	for _, s := range mutationCorpus {
		opts := []qngg.EvalOption{qngg.WithFilename("mutated.js")}
		if s.module {
			opts = append(opts, qngg.WithModule())
		}

		prog, err := rt.Compile(s.src, opts...)
		require.NoError(t, err)
		img := prog.Bytes()
		require.NotNil(t, instructionsOf(img), "the walk does not understand a real image")

		pool.learn(img)
		seeds = append(seeds, img)
	}

	return seeds
}

// fuzzCompileMutatedOne is the body of FuzzCompileMutated: ops[0] selects
// the configuration, the rest drives the mutator. An img whose framing the
// fuzzer broke is checked as is (re-sealed), and the commands then mutate
// one of the seeds instead, so that they still reach the compiler.
func fuzzCompileMutatedOne(t *testing.T, pool bcOpPool, seeds [][]byte, img, ops []byte) {
	t.Helper()

	var cfgBits byte
	if len(ops) > 0 {
		cfgBits, ops = ops[0], ops[1:]
	}

	cfg := mutatedConfig(cfgBits)

	h := uint64(14695981039346656037)
	for _, b := range ops {
		h = (h ^ uint64(b)) * 1099511628211
	}

	if _, ok := scanBytecode(img); !ok {
		if mod := compileMutant(t, sealBytecode(slices.Clone(img)), cfg, []string{"raw"}); mod != nil &&
			!cfg.DisableInterruption {
			runMutant(t, mod, h)
		}

		for _, b := range img {
			h = (h ^ uint64(b)) * 1099511628211
		}

		img = seeds[h%uint64(len(seeds))]
	}

	m := &bcMutator{img: slices.Clone(img), pool: pool, ops: ops}
	mutant := m.mutate()

	mod := compileMutant(t, mutant, cfg, m.applied)
	if mod == nil || cfg.DisableInterruption {
		// Without interruption a mutated loop could run forever.
		return
	}

	runMutant(t, mod, h)
}

func FuzzCompileMutated(f *testing.F) {
	pool := bcOpPool{}
	seeds := mutationSeeds(f, pool)

	for i, img := range seeds {
		f.Add(img, []byte{})
		f.Add(img, []byte{byte(i) & 3, 1, 0, 7, 5, 0, 3, 9, 6, 0, 1, 2})
		f.Add(img, []byte{0, 5, 1, 0, 5, 2, 1, 3, 4, 4, 7, 0, 2, 1, 0, 3})
	}

	f.Fuzz(func(t *testing.T, img, ops []byte) {
		fuzzCompileMutatedOne(t, pool, seeds, img, ops)
	})
}

// TestCompileMutatedReach makes sure the mutator is not just FuzzDecode
// again: a real share of its mutants must pass the decoder and get
// functions compiled, the middle end and the code generator being what
// FuzzCompileMutated is after.
func TestCompileMutatedReach(t *testing.T) {
	t.Parallel()

	pool := bcOpPool{}
	seeds := mutationSeeds(t, pool)
	rng := rand.New(rand.NewPCG(1, 2))

	const rounds = 300

	var decoded, compiled int

	kinds := map[string]int{}

	for range rounds {
		ops := make([]byte, 1+3*(1+rng.IntN(4)))
		for i := range ops {
			ops[i] = byte(rng.Uint32())
		}

		if mutatedConfig(ops[0]).DisableInterruption {
			ops[0] &^= 0x10 // keep interruption: the functions are called
		}

		m := &bcMutator{img: slices.Clone(seeds[rng.IntN(len(seeds))]), pool: pool, ops: ops[1:]}
		mutant := m.mutate()

		for _, k := range m.applied {
			kinds[k]++
		}

		mod := compileMutant(t, mutant, mutatedConfig(ops[0]), m.applied)
		if mod == nil {
			continue
		}

		decoded++

		if len(mod.Functions()) > 0 {
			compiled++

			runMutant(t, mod, rng.Uint64())
		}
	}

	t.Logf("%d mutants: %d decoded, %d with compiled functions; mutations %v", rounds, decoded, compiled, kinds)

	if decoded < rounds/4 || compiled < rounds/5 {
		t.Errorf("only %d of %d mutants decode and %d compile a function", decoded, rounds, compiled)
	}
}

// ─────────────────────────────────────────────────────────────────────────
// FuzzDifferential (remediation plan §4.2-4)
//
// A generated program (fuzzgen_test.go) is evaluated on plain QuickJS and
// bound in a second runtime (Load or Compile+Eval+Bind); its entry f is
// also called directly when compiled. For every call:
//
//  1. ObserveBound == ObserveQuickJS, whatever the arguments (invariant 1);
//  2. a direct call whose arguments fit the compiled signature observes
//     what QuickJS does, unless it traps, and then QuickJS threw the
//     matching exception or the trap is the out-of-bounds read whose
//     undefined compiled code cannot represent (invariant 2);
//  3. nothing panics or fails internally (invariant 3).
// ─────────────────────────────────────────────────────────────────────────

// diffOutcome summarizes one differential run for TestGeneratorYield.
type diffOutcome struct {
	compiled     bool      // f was compiled
	stats        BindStats // the Binding's counters after the calls
	skips        []Skip
	inconclusive bool // QuickJS itself could not finish a call in time
}

// Every call has a deadline. Generated loops and calls are bounded, so a
// call QuickJS cannot finish within diffPlainTimeout is a generator
// problem: it ends the program as inconclusive. The bound and direct calls
// then get ten times as long, so only a hang or a pathological slowdown of
// the compiled side can reach their deadline, and it fails the test
// instead of hanging it. QuickJS checks its deadline only between
// operations, so a single long built-in can overrun it.
const (
	diffPlainTimeout = 2 * time.Second
	diffCallTimeout  = 10 * diffPlainTimeout
)

// diffHeapBytes caps the QuickJS heap of the differential runtimes. A
// string argument doubled in nested loops (x += x) then fails within
// milliseconds with InternalError "out of memory" on both sides, which
// escapes try/catch, instead of flattening strings of up to 2^30 characters
// for seconds before RangeError "invalid string length". Both compare by
// name and message.
const diffHeapBytes = 32 << 20

// newDiffRuntime is a QuickJS runtime for the differential oracle.
func newDiffRuntime(t testing.TB) *qngg.Runtime {
	t.Helper()

	rt, err := qngg.New(qngg.WithMaxStackSize(deepStackBytes), qngg.WithMemoryLimit(diffHeapBytes))
	require.NoError(t, err)

	t.Cleanup(func() { _ = rt.Close() })

	return rt
}

// diffConfig derives the variant a run exercises from its input.
func diffConfig(data []byte) (bindVia, Config, BindConfig) {
	var h byte
	for _, b := range data {
		h ^= b
	}

	via := viaLoad
	if h&1 != 0 {
		via = viaBind
	}

	return via, Config{StrictTranscendentals: h&0x0E == 0x0E}, BindConfig{TrustedBindings: h&0x10 != 0}
}

// runDifferential generates the program of data and checks every call of
// its entry three ways. With calls == 1 only the first call runs.
func runDifferential(t *testing.T, data []byte, calls int) diffOutcome {
	t.Helper()

	prog := generateProgram(data)
	via, cfg, bc := diffConfig(data)

	plain := newDiffRuntime(t)
	evalJS(t, plain, prog.src)
	prepareObserve(t, plain)

	bound, mod, b := bindScriptIn(t, newDiffRuntime(t), via, prog.src, cfg, bc)
	prepareObserve(t, bound)

	out := diffOutcome{skips: mod.Skipped()}

	var direct *Func

	if info, ok := mod.Lookup("f"); ok {
		out.compiled = true
		direct = mustFunc(t, instantiate(t, mod), info.Name)
	}

	describe := func(i int, expr string) string {
		return fmt.Sprintf("call %d %s via %s %+v %+v\n--- program ---\n%s--- setup ---\n%s", i, expr, via, cfg, bc,
			prog.src, func() string { s, _, _ := prog.calls[i].setup(); return s }())
	}

	for i := range min(calls, len(prog.calls)) {
		call := &prog.calls[i]
		setup, expr, watch := call.setup()

		evalJS(t, plain, setup)

		ctx, cancel := context.WithTimeout(context.Background(), diffPlainTimeout)
		want, werr := observeCallCtx(ctx, t, plain, expr, watch)

		cancel()

		if errors.Is(werr, qngg.ErrInterrupted) {
			out.inconclusive = true

			break
		}

		evalJS(t, bound, setup)

		ctx, cancel = context.WithTimeout(context.Background(), diffCallTimeout)
		got, gerr := observeCallCtx(ctx, t, bound, expr, watch)

		cancel()

		if werr != nil || gerr != nil {
			// An exception the program did not catch, or one try/catch
			// cannot catch, such as QuickJS's InternalError "out of
			// memory": both sides must end alike.
			requireSameEscape(t, werr, gerr, describe(i, expr))

			break
		}

		requireSameObservation(t, want, got, "bound "+describe(i, expr))

		if direct != nil {
			if args, ok := call.directArgs(direct.Info().Params); ok {
				checkDirect(t, direct, prog.src, args, want, describe(i, expr))
			}
		}
	}

	out.stats = b.Stats()

	return out
}

// requireSameEscape checks that a call escaped JavaScript's try/catch on
// plain QuickJS exactly when it did on the bound runtime, with the same
// exception. The deadline of the test is never such an escape.
func requireSameEscape(t *testing.T, plain, bound error, label string) {
	t.Helper()

	pe, pok := errors.AsType[*qngg.Error](plain)
	be, bok := errors.AsType[*qngg.Error](bound)

	if !pok || !bok || pe.Name != be.Name || pe.Message != be.Message ||
		errors.Is(plain, qngg.ErrInterrupted) || errors.Is(bound, qngg.ErrInterrupted) {
		t.Fatalf("bound %s\nescaped try/catch differently:\n  QuickJS: %v\n  bound:   %v", label, plain, bound)
	}
}

// TestDifferentialEscape pins the oracle's handling of the exceptions of
// doubling a string argument in a loop, which generated programs found. It
// ends either in RangeError "invalid string length" (ropes only), which
// try/catch catches, or, within diffHeapBytes, in InternalError "out of
// memory" (the string is flattened), which escapes try/catch. Plain and
// bound runtimes must end alike either way and keep working.
func TestDifferentialEscape(t *testing.T) {
	t.Parallel()

	// want is the observed type of a caught exception, or else the
	// message of the one that escaped.
	cases := []struct{ name, src, want string }{
		{"rope", `function f(x, n) { let s = x; for (let i = 0; i < 40; i++) s += s; return s + n; }`, "throw:RangeError"},
		{"flat", `function f(x, n) { let s = x; for (let i = 0; i < 40; i++) { s += s; n += Math.max(s); } return s + n; }`,
			"out of memory"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()

			plain := newDiffRuntime(t)
			evalJS(t, plain, tc.src)
			prepareObserve(t, plain)

			bound, _, b := bindScriptIn(t, newDiffRuntime(t), viaLoad, tc.src, Config{}, BindConfig{})
			prepareObserve(t, bound)

			wobs, werr := observeCallCtx(ctx, t, plain, `f("ab", 1)`, nil)
			gobs, gerr := observeCallCtx(ctx, t, bound, `f("ab", 1)`, nil)

			if strings.HasPrefix(tc.want, "throw:") {
				require.NoError(t, werr)
				require.NoError(t, gerr)
				require.Equal(t, tc.want, wobs.Type)
				requireSameObservation(t, wobs, gobs, "string doubling")
			} else {
				require.ErrorContains(t, werr, tc.want)
				requireSameEscape(t, werr, gerr, "string doubling")
			}
			require.Equal(t, decline(1), b.Stats())

			// Both runtimes keep working, and the numbers run natively.
			want, err := observeCallCtx(ctx, t, plain, `f(1, 2)`, nil)
			require.NoError(t, err)

			got, err := observeCallCtx(ctx, t, bound, `f(1, 2)`, nil)
			require.NoError(t, err)
			requireSameObservation(t, want, got, "f(1, 2)")
			require.Equal(t, BindStats{NativeCalls: 1, GuardDeclines: 1}, b.Stats())
		})
	}
}

// checkDirect calls f directly and checks invariant 2 against the QuickJS
// observation of the same call.
func checkDirect(t *testing.T, f *Func, src string, args []Arg, want Observation, label string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), diffCallTimeout)
	defer cancel()

	res, err := f.Call(ctx, args...)
	if err != nil {
		trap, ok := errors.AsType[*TrapError](err)
		if !ok {
			t.Fatalf("direct %s\nfailed with %T: %v", label, err, err)
		}

		var allowed bool

		switch trap.Kind {
		case TrapRangeError:
			allowed = want.Type == "throw:RangeError"
		case TrapUninitialized:
			allowed = want.Type == "throw:ReferenceError"
		case TrapOutOfBounds:
			// An out-of-bounds read whose undefined is observable: compiled
			// code cannot produce it and leaves the call to QuickJS. Which
			// read it was is not checked; there must at least be one.
			allowed = strings.Contains(src, "[")
		case TrapStackOverflow, TrapMemoryLimit:
			// Generated recursion is shallow and allocations are small.
		}

		if !allowed {
			t.Fatalf("direct %s\ntrapped with %v; QuickJS observed %v", label, trap, want)
		}

		return
	}

	got := Observation{Type: res.Kind().String()}

	switch res.Kind() {
	case KindNumber:
		x, _ := res.Float64()
		got.NumBits = numBits(x)
	case KindBool:
		got.Bool, _ = res.Bool()
	case KindUndefined:
	}

	prefix := qngg.TypedArrayFloat64.String() + ":"

	for _, a := range args {
		if a.slice {
			got.ArrayBits = append(got.ArrayBits, append([]byte(prefix), floatsToBytes(a.s)...))
		}
	}

	requireSameObservation(t, want, got, "direct "+label)
}

// diffSeed expands a PRNG seed into generator input.
func diffSeed(seed uint64) []byte {
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	data := make([]byte, 160+rng.IntN(320))

	for i := range data {
		data[i] = byte(rng.Uint32())
	}

	return data
}

func FuzzDifferential(f *testing.F) {
	for seed := range uint64(12) {
		f.Add(diffSeed(seed))
	}

	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		runDifferential(t, data, math.MaxInt)
	})
}

// TestGeneratorYield guards FuzzDifferential against idling: of 1,000
// generated programs, at least 65% must have their entry compiled and run
// natively through Bind on its first, well-typed call. Native calls of
// helpers do not count: f itself must have completed without a guard
// decline or a deoptimization.
func TestGeneratorYield(t *testing.T) {
	t.Parallel()

	const (
		programs = 1000
		minYield = 0.65
	)

	type result struct {
		compiled, native, entryNative, inconclusive bool
		codes                                       []SkipCode
	}

	results := make([]result, programs)

	var (
		wg   sync.WaitGroup
		next atomic.Int64
	)

	for range min(8, runtime.GOMAXPROCS(0)) {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= programs {
					return
				}

				t.Run(fmt.Sprintf("seed%d", i), func(t *testing.T) {
					out := runDifferential(t, diffSeed(uint64(1000+i)), 1)
					st := out.stats
					r := result{
						compiled: out.compiled,
						native:   out.compiled && st.NativeCalls > 0,
						// Neither declined nor re-run: f itself completed natively.
						entryNative:  out.compiled && st.NativeCalls > 0 && st.GuardDeclines == 0 && st.DeoptBailouts == 0,
						inconclusive: out.inconclusive,
					}

					for _, s := range out.skips {
						r.codes = append(r.codes, s.Code)
					}

					results[i] = r
				})
			}
		})
	}

	wg.Wait()

	var compiled, native, entryNative, inconclusive int

	codes := map[SkipCode]int{}

	for _, r := range results {
		if r.compiled {
			compiled++
		}

		if r.native {
			native++
		}

		if r.entryNative {
			entryNative++
		}

		if r.inconclusive {
			inconclusive++
		}

		for _, c := range r.codes {
			codes[c]++
		}
	}

	yield := float64(entryNative) / programs
	t.Logf("generator yield: in %d of %d programs (%.1f%%) f was compiled and its first call completed natively "+
		"(no decline, no deopt); %d compiled f and counted native calls; %d compiled f; %d inconclusive; skip codes %v",
		entryNative, programs, 100*yield, native, compiled, inconclusive, codes)

	if yield < minYield {
		t.Errorf("generator yield %.1f%% is below %.0f%%", 100*yield, 100*minYield)
	}
}
