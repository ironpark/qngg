package jsmath_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/jsmath"
)

// The oracle is QuickJS-NG itself: a qngg runtime evaluates each operation
// over a batch of inputs held in Float64Arrays, so that the comparison is
// against the very qjs.wasm whose results the package must reproduce.

// batchSize is the number of elements in each oracle Float64Array.
const batchSize = 1 << 15

// op is an operation compared against the oracle: js is its JavaScript
// expression of x, y and z, and f computes it in Go.
type op struct {
	name  string
	js    string
	arity int // number of the arguments x, y, z used: 1, 2 or 3
	f     func(x, y, z float64) float64
}

func unaryOp(name string, f func(float64) float64) op {
	return op{
		name: name, js: "Math." + name + "(x)", arity: 1,
		f: func(x, _, _ float64) float64 { return f(x) },
	}
}

func binaryOp(name, js string, f func(float64, float64) float64) op {
	return op{name: name, js: js, arity: 2, f: func(x, y, _ float64) float64 { return f(x, y) }}
}

// Unary, binary and variadic operations of the package.
var (
	unaryOps = []op{
		unaryOp("sin", jsmath.Sin), unaryOp("cos", jsmath.Cos), unaryOp("tan", jsmath.Tan),
		unaryOp("asin", jsmath.Asin), unaryOp("acos", jsmath.Acos), unaryOp("atan", jsmath.Atan),
		unaryOp("exp", jsmath.Exp), unaryOp("log", jsmath.Log), unaryOp("log2", jsmath.Log2),
		unaryOp("log10", jsmath.Log10), unaryOp("cbrt", jsmath.Cbrt),
	}
	atan2Op   = binaryOp("atan2", "Math.atan2(x, y)", jsmath.Atan2)
	powOps    = []op{binaryOp("pow", "Math.pow(x, y)", jsmath.Pow), binaryOp("**", "x ** y", jsmath.Pow)}
	modOp     = binaryOp("%", "x % y", jsmath.Mod)
	hypotOp   = binaryOp("hypot", "Math.hypot(x, y)", jsmath.Hypot)
	hypotNOps = []op{
		{name: "hypot()", js: "Math.hypot()", arity: 1, f: func(_, _, _ float64) float64 { return jsmath.HypotN() }},
		{name: "hypot(x)", js: "Math.hypot(x)", arity: 1, f: func(x, _, _ float64) float64 { return jsmath.HypotN(x) }},
		{
			name: "hypot(x,y,z)", js: "Math.hypot(x, y, z)", arity: 3,
			f: func(x, y, z float64) float64 { return jsmath.HypotN(x, y, z) },
		},
		{
			name: "hypot(x,y,z,x)", js: "Math.hypot(x, y, z, x)", arity: 3,
			f: func(x, y, z float64) float64 { return jsmath.HypotN(x, y, z, x) },
		},
	}
	binaryOps = append(append([]op{atan2Op}, powOps...), modOp, hypotOp)
	allOps    = append(append(append([]op(nil), unaryOps...), binaryOps...), hypotNOps...)
)

// oracleJS returns the oracle's script. run(k, n) applies allOps[k] to the
// first n elements of xs, ys and zs into out; all() applies every operation,
// in the order of allOps, to x1[0], y1[0] and z1[0] into out1.
func oracleJS() string {
	var ops strings.Builder
	for _, o := range allOps {
		fmt.Fprintf(&ops, "\t\t(n, X, Y, Z, O, o) => { for (let i = 0; i < n; i++) "+
			"{ const x = X[i], y = Y[i], z = Z[i]; O[o + i] = %s; } },\n", o.js)
	}

	return fmt.Sprintf(`(() => {
	const B = %d, K = %d;
	const xs = new Float64Array(B), ys = new Float64Array(B), zs = new Float64Array(B), out = new Float64Array(B);
	const x1 = new Float64Array(1), y1 = new Float64Array(1), z1 = new Float64Array(1), out1 = new Float64Array(K);
	const ops = [
%s	];
	return {
		xs, ys, zs, out, x1, y1, z1, out1,
		run: (k, n) => { ops[k](n, xs, ys, zs, out, 0); },
		all: () => { for (let k = 0; k < K; k++) ops[k](1, x1, y1, z1, out1, k); },
	};
})()`, batchSize, len(allOps), ops.String())
}

// oracle evaluates operations in QuickJS-NG.
type oracle struct {
	rt                 *qngg.Runtime
	xs, ys, zs, out    *qngg.Value
	x1, y1, z1, out1   *qngg.Value
	run, all           *qngg.Value
	buf, buf1, outBuf1 []byte
	opIndex            map[string]int
}

var (
	sharedOracle    *oracle
	sharedOracleErr error
	sharedOracleMu  sync.Mutex
)

// getOracle returns the process-wide oracle, creating it on first use. The
// tests of this package do not run in parallel; callers hold no lock, so
// they must not use the oracle concurrently.
func getOracle(tb testing.TB) *oracle {
	tb.Helper()

	sharedOracleMu.Lock()
	defer sharedOracleMu.Unlock()

	if sharedOracle == nil && sharedOracleErr == nil {
		sharedOracle, sharedOracleErr = newOracle()
	}

	if sharedOracleErr != nil {
		tb.Fatalf("creating QuickJS oracle: %v", sharedOracleErr)
	}

	return sharedOracle
}

func newOracle() (*oracle, error) {
	rt, err := qngg.New()
	if err != nil {
		return nil, err
	}

	obj, err := rt.Eval(context.Background(), oracleJS(), qngg.WithFilename("jsmath_oracle.js"))
	if err != nil {
		_ = rt.Close()

		return nil, err
	}

	o := &oracle{
		rt:      rt,
		buf:     make([]byte, 8*batchSize),
		buf1:    make([]byte, 8),
		outBuf1: make([]byte, 8*len(allOps)),
		opIndex: map[string]int{},
	}

	for k, op := range allOps {
		o.opIndex[op.name] = k
	}

	for _, f := range []struct {
		dst  **qngg.Value
		name string
	}{
		{&o.xs, "xs"}, {&o.ys, "ys"}, {&o.zs, "zs"}, {&o.out, "out"},
		{&o.x1, "x1"}, {&o.y1, "y1"}, {&o.z1, "z1"}, {&o.out1, "out1"},
		{&o.run, "run"}, {&o.all, "all"},
	} {
		if *f.dst, err = obj.Get(f.name); err != nil {
			_ = rt.Close()

			return nil, err
		}
	}

	return o, nil
}

// write stores vals, zero-padded to the length of buf, into the
// Float64Array arr, whose byte length is len(buf).
func write(arr *qngg.Value, buf []byte, vals []float64) error {
	clear(buf)

	for i, v := range vals {
		binary.LittleEndian.PutUint64(buf[8*i:], math.Float64bits(v))
	}

	return arr.WriteTypedArrayBytes(buf)
}

func decode(buf []byte) []float64 {
	out := make([]float64, len(buf)/8)
	for i := range out {
		out[i] = math.Float64frombits(binary.LittleEndian.Uint64(buf[8*i:]))
	}

	return out
}

// eval returns QuickJS-NG's results of the operation o over the inputs, of
// which the first o.arity slices are used; each holds at most batchSize
// values, and all have the length of xs.
func (orc *oracle) eval(o op, xs, ys, zs []float64) ([]float64, error) {
	n := len(xs)
	if n > batchSize {
		return nil, fmt.Errorf("batch of %d exceeds %d", n, batchSize)
	}

	for i, a := range []struct {
		arr  *qngg.Value
		vals []float64
	}{{orc.xs, xs}, {orc.ys, ys}, {orc.zs, zs}} {
		if i >= o.arity {
			break
		}

		if err := write(a.arr, orc.buf, a.vals); err != nil {
			return nil, err
		}
	}

	res, err := orc.run.Call(context.Background(), nil, orc.opIndex[o.name], n)
	if err != nil {
		return nil, err
	}

	res.Free()

	got, err := orc.out.ReadTypedArrayBytes(orc.buf[:8*n])
	if err != nil {
		return nil, err
	}

	if got != 8*n {
		return nil, fmt.Errorf("read %d bytes, want %d", got, 8*n)
	}

	return decode(orc.buf[:8*n]), nil
}

// evalAll returns QuickJS-NG's results of every operation of allOps, in
// order, on x, y and z.
func (orc *oracle) evalAll(x, y, z float64) ([]float64, error) {
	for _, a := range []struct {
		arr *qngg.Value
		v   float64
	}{{orc.x1, x}, {orc.y1, y}, {orc.z1, z}} {
		if err := write(a.arr, orc.buf1, []float64{a.v}); err != nil {
			return nil, err
		}
	}

	res, err := orc.all.Call(context.Background(), nil)
	if err != nil {
		return nil, err
	}

	res.Free()

	if _, err := orc.out1.ReadTypedArrayBytes(orc.outBuf1); err != nil {
		return nil, err
	}

	return decode(orc.outBuf1), nil
}

// sameBits reports whether a and b are the same float64, counting every NaN
// as the same and distinguishing +0 from -0.
func sameBits(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}

	return math.Float64bits(a) == math.Float64bits(b)
}

// mismatch is an input for which Go and QuickJS-NG disagree.
type mismatch struct {
	opName  string
	x, y, z float64
	got, js float64
}

func (m mismatch) String() string {
	return fmt.Sprintf("%s with x=%#016x (%v) y=%#016x (%v) z=%#016x (%v): Go %#016x (%v), QuickJS %#016x (%v)",
		m.opName, math.Float64bits(m.x), m.x, math.Float64bits(m.y), m.y, math.Float64bits(m.z), m.z,
		math.Float64bits(m.got), m.got, math.Float64bits(m.js), m.js)
}

// tally counts, per operation, the inputs compared and the mismatches found
// over the whole test run, for the summary TestMain prints.
var tally = struct {
	sync.Mutex
	inputs, mismatches map[string]int
}{inputs: map[string]int{}, mismatches: map[string]int{}}

func count(name string, inputs, mismatches int) {
	tally.Lock()
	defer tally.Unlock()

	tally.inputs[name] += inputs
	tally.mismatches[name] += mismatches
}

// summary returns the tally, one line per operation.
func summary() string {
	tally.Lock()
	defer tally.Unlock()

	names := make([]string, 0, len(tally.inputs))
	for name := range tally.inputs {
		names = append(names, name)
	}

	sort.Strings(names)

	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%-16s %10d inputs %6d mismatches\n", name, tally.inputs[name], tally.mismatches[name])
	}

	return b.String()
}

// compareOp evaluates o over all inputs (xs, and ys, zs as its arity needs;
// they must be at least as long as xs) in batches, and returns the inputs on
// which o.f disagrees with QuickJS-NG.
func compareOp(tb testing.TB, o op, xs, ys, zs []float64) []mismatch {
	tb.Helper()

	orc := getOracle(tb)

	var bad []mismatch

	for start := 0; start < len(xs); start += batchSize {
		end := min(start+batchSize, len(xs))

		var bys, bzs []float64
		if o.arity >= 2 {
			bys = ys[start:end]
		}

		if o.arity >= 3 {
			bzs = zs[start:end]
		}

		js, err := orc.eval(o, xs[start:end], bys, bzs)
		if err != nil {
			tb.Fatalf("oracle %s: %v", o.name, err)
		}

		for i, want := range js {
			x := xs[start+i]

			var y, z float64
			if bys != nil {
				y = bys[i]
			}

			if bzs != nil {
				z = bzs[i]
			}

			if got := o.f(x, y, z); !sameBits(got, want) {
				bad = append(bad, mismatch{opName: o.name, x: x, y: y, z: z, got: got, js: want})
			}
		}
	}

	count(o.name, len(xs), len(bad))

	return bad
}

// requireNoMismatch fails tb, listing a few examples, if o disagrees with
// QuickJS-NG on any input, and logs the number of inputs compared.
func requireNoMismatch(tb testing.TB, label string, o op, xs, ys, zs []float64) {
	tb.Helper()

	bad := compareOp(tb, o, xs, ys, zs)
	tb.Logf("%s: %s: %d inputs, %d mismatches", label, o.name, len(xs), len(bad))

	for i, m := range bad {
		if i == 10 {
			tb.Errorf("... and %d more", len(bad)-i)

			break
		}

		tb.Errorf("%s: %v", label, m)
	}
}
