package libm_test

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/ironpark/qngg/aot/internal/libm"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// libmFuncs instantiates libm.wasm and returns a caller of each export of
// wasmgen.Hosts that returns its result as a float64.
func libmFuncs(t testing.TB) map[string]func(x, y float64) float64 {
	t.Helper()

	if err := wasmtime.LoadError(); err != nil {
		t.Skip("wasmtime unavailable:", err)
	}

	engine := wasmengine.NewEngine()
	t.Cleanup(engine.Close)

	mod, err := wasmtime.NewModule(engine, libm.Wasm)
	if err != nil {
		t.Fatal(err)
	}

	if n := len(mod.Imports()); n != 0 {
		t.Fatalf("libm.wasm imports %d items, want none", n)
	}

	store := wasmtime.NewStore(engine)
	t.Cleanup(store.Close)

	inst, err := wasmtime.NewInstance(store, mod, nil)
	if err != nil {
		t.Fatal(err)
	}

	out := map[string]func(x, y float64) float64{}

	for _, h := range wasmgen.Hosts {
		f := inst.GetFunc(store, h.Name)
		if f == nil {
			t.Fatalf("libm.wasm does not export %s", h.Name)
		}

		vals := make([]wasmtime.ValRaw, 2)
		f64 := func(x float64) wasmtime.ValRaw { return wasmtime.ValRawI64(int64(math.Float64bits(x))) }
		call := func(x, y float64) {
			vals[0], vals[1] = f64(x), f64(y)
			if err := f.CallUnchecked(store, vals); err != nil {
				t.Fatalf("%s(%v, %v): %v", h.Name, x, y, err)
			}
		}

		switch {
		case h.F1 != nil:
			out[h.Name] = func(x, _ float64) float64 { call(x, 0); return math.Float64frombits(uint64(vals[0].I64())) }
		case h.F2 != nil:
			out[h.Name] = func(x, y float64) float64 { call(x, y); return math.Float64frombits(uint64(vals[0].I64())) }
		case h.I1 != nil:
			out[h.Name] = func(x, _ float64) float64 { call(x, 0); return float64(vals[0].I32()) }
		}
	}

	return out
}

// reference computes h in Go, as a float64.
func reference(h wasmgen.Host, x, y float64) float64 {
	switch {
	case h.F1 != nil:
		return h.F1(x)
	case h.F2 != nil:
		return h.F2(x, y)
	default:
		return float64(h.I1(x))
	}
}

// same reports whether a and b are the same float64, any NaN matching any
// NaN: JavaScript cannot tell NaN payloads apart.
func same(a, b float64) bool {
	return math.Float64bits(a) == math.Float64bits(b) || math.IsNaN(a) && math.IsNaN(b)
}

// inputs returns values that exercise every path of the functions: special
// values and their neighbours, multiples of π/4 (argument reduction),
// huge values (its large-argument path), integers and halves (pow, fmod),
// values near 1 (log, pow), and random bit patterns.
func inputs(r *rand.Rand, random int) []float64 {
	base := []float64{
		0, math.Inf(1), math.NaN(), math.Float64frombits(1), math.Float64frombits(0x000fffffffffffff),
		math.Float64frombits(0x0010000000000000), math.MaxFloat64, 1, 0.5, 2, 3, 10, 0.1,
		math.Pi, math.Pi / 2, math.Pi / 4, math.E, 0x1p-54, 0x1p-27, 0x1p-26, 0x1p20, 0x1p52, 0x1p53,
		0x1p63, 0x1p64, 0x1p1023, 1e-300, 1e300, 709.782712893384, 745.1332191019411, 1e22, 0x1p31, 0x1p32,
	}

	var out []float64

	for _, v := range base {
		for _, s := range []float64{v, -v} {
			out = append(out, s)
			up, down := s, s
			for range 3 {
				up, down = math.Nextafter(up, math.Inf(1)), math.Nextafter(down, math.Inf(-1))
				out = append(out, up, down)
			}
		}
	}

	for k := -64; k <= 64; k++ {
		out = append(out, float64(k)*math.Pi/4, float64(k)/2)
	}

	for range random {
		out = append(out,
			math.Float64frombits(r.Uint64()),
			(r.Float64()*2-1)*math.Pow(2, float64(r.IntN(2100)-1075)),
			1+(r.Float64()-0.5)*0x1p-20,
			(r.Float64()*2-1)*1e6,
		)
	}

	return out
}

func TestLibmMatchesHosts(t *testing.T) {
	fns := libmFuncs(t)
	r := rand.New(rand.NewPCG(1, 2))
	xs := inputs(r, 20000)

	for _, h := range wasmgen.Hosts {
		f := fns[h.Name]
		binary := h.F2 != nil
		mismatches := 0

		check := func(x, y float64) {
			if got, want := f(x, y), reference(h, x, y); !same(got, want) {
				if mismatches++; mismatches <= 10 {
					t.Errorf("%s(%v, %v) = %v (%#x), want %v (%#x)", h.Name, x, y,
						got, math.Float64bits(got), want, math.Float64bits(want))
				}
			}
		}

		for i, x := range xs {
			if !binary {
				check(x, 0)

				continue
			}

			// Every special value against a few others, and random pairs.
			check(x, xs[(i*7919)%len(xs)])
			check(xs[(i*104729)%len(xs)], x)
		}

		if binary {
			specials := xs[:200]
			for _, x := range specials {
				for _, y := range specials {
					check(x, y)
				}
			}
		}
	}
}

func FuzzLibm(f *testing.F) {
	f.Add(uint8(0), 1.0, 2.0)
	f.Add(uint8(1), math.Pi*1e300, 0.5)
	f.Add(uint8(3), -1.0, math.Inf(1))

	fns := libmFuncs(f)

	f.Fuzz(func(t *testing.T, which uint8, x, y float64) {
		h := wasmgen.Hosts[int(which)%len(wasmgen.Hosts)]
		if got, want := fns[h.Name](x, y), reference(h, x, y); !same(got, want) {
			t.Fatalf("%s(%v, %v) = %v (%#x), want %v (%#x)", h.Name, x, y,
				got, math.Float64bits(got), want, math.Float64bits(want))
		}
	})
}
