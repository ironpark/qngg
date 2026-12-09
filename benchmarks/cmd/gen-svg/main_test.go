package main

import (
	"encoding/xml"
	"strings"
	"testing"
)

const sampleBenchOutput = `
goos: darwin
goarch: arm64
pkg: github.com/ironpark/qngg/benchmarks
cpu: Apple M5 Ultra
BenchmarkNewRuntime/qngg-30        5000     200000 ns/op
BenchmarkNewRuntime/qngg-30        5000     205000 ns/op
BenchmarkNewRuntime/qngg-30        5000     195000 ns/op
BenchmarkNewRuntime/goja-30      500000       2000 ns/op
BenchmarkNewRuntime/v8go-30        2000     540000 ns/op
BenchmarkGoCall/qngg-30             400    2860000 ns/op
BenchmarkGoCall/v8go-30             100   13200000 ns/op
BenchmarkCompute/Factorial/qngg-aot-30              800    1410000 ns/op
BenchmarkCompute/Factorial/v8go-30                  600    1780000 ns/op
BenchmarkCompute/Fib30/qngg-aot-30                  300    3800000 ns/op
BenchmarkCompute/Fib30/v8go-30                      250    4720000 ns/op
BenchmarkCompute/Sieve100k/qngg-aot-30             2500     420000 ns/op
BenchmarkCompute/Sieve100k/qngg-aot-nointerrupt-30 3500     300000 ns/op
BenchmarkCompute/Sieve100k/v8go-30                 3200     320000 ns/op
BenchmarkCompute/FloatMath100k/qngg-aot-30         5000     230000 ns/op
BenchmarkCompute/FloatMath100k/qngg-aot-nointerrupt-30 9000 110000 ns/op
BenchmarkCompute/FloatMath100k/v8go-30            15000      70000 ns/op
BenchmarkCompute/Trig100k/qngg-aot-30               250    4180000 ns/op
BenchmarkCompute/Trig100k/v8go-30                   700    1580000 ns/op
BenchmarkOctane/Richards/qngg-30                    200    2660000 ns/op
BenchmarkOctane/Richards/qngg-aot-30                800     599000 ns/op
BenchmarkOctane/Richards/goja-30                    100    7290000 ns/op
BenchmarkOctane/Richards/v8go-30                  10000      52200 ns/op
BenchmarkOctane/DeltaBlue/qngg-30                   100    4720000 ns/op
BenchmarkOctane/DeltaBlue/qngg-aot-30               400    1240000 ns/op
BenchmarkOctane/DeltaBlue/goja-30                    50   11600000 ns/op
BenchmarkOctane/DeltaBlue/v8go-30                 15000      29800 ns/op
BenchmarkOctane/Crypto/qngg-30                       10   78100000 ns/op
BenchmarkOctane/Crypto/qngg-aot-30                   15   45500000 ns/op
BenchmarkOctane/Crypto/goja-30                        2  398000000 ns/op
BenchmarkOctane/Crypto/v8go-30                      500    1030000 ns/op
BenchmarkOctane/RayTrace/qngg-30                     20   31600000 ns/op
BenchmarkOctane/RayTrace/qngg-aot-30                 60    8850000 ns/op
BenchmarkOctane/RayTrace/goja-30                      5  128000000 ns/op
BenchmarkOctane/RayTrace/v8go-30                   2000     296000 ns/op
BenchmarkOctane/EarleyBoyer/qngg-30                  10   86700000 ns/op
BenchmarkOctane/EarleyBoyer/qngg-aot-30              15   44000000 ns/op
BenchmarkOctane/EarleyBoyer/goja-30                   3  233000000 ns/op
BenchmarkOctane/EarleyBoyer/v8go-30                 300    1690000 ns/op
BenchmarkOctane/RegExp/qngg-30                        5  137000000 ns/op
BenchmarkOctane/RegExp/qngg-aot-30                   10   65700000 ns/op
BenchmarkOctane/RegExp/goja-30                        3  201000000 ns/op
BenchmarkOctane/RegExp/v8go-30                      150    3660000 ns/op
BenchmarkOctane/Splay/qngg-30                       300    1530000 ns/op
BenchmarkOctane/Splay/qngg-aot-30                   400    1200000 ns/op
BenchmarkOctane/Splay/goja-30                       150    3590000 ns/op
BenchmarkOctane/Splay/v8go-30                      4000     115000 ns/op
BenchmarkOctane/NavierStokes/qngg-30                 15   37200000 ns/op
BenchmarkOctane/NavierStokes/qngg-aot-30            120    4120000 ns/op
BenchmarkOctane/NavierStokes/goja-30                  2  281000000 ns/op
BenchmarkOctane/NavierStokes/v8go-30                250    1890000 ns/op
BenchmarkSIMDKernels/DirectAOT/u8_xor-30          25000      21200 ns/op   49400.00 MB/s
BenchmarkSIMDKernels/DirectAOT/i32_sum-30          4000     128200 ns/op   32700.00 MB/s
BenchmarkSIMDKernels/DirectAOT/i32_add-30          5000     105300 ns/op   39800.00 MB/s
BenchmarkSIMDKernels/SharedMemory/F64_SAXPY-30     3000     173100 ns/op   48500.00 MB/s
`

func TestParseAndRenderSVG(t *testing.T) {
	data, err := parseBenchOutput(strings.NewReader(sampleBenchOutput))
	if err != nil {
		t.Fatalf("parseBenchOutput: %v", err)
	}
	if data.CPU != "Apple M5 Ultra" {
		t.Fatalf("CPU = %q, want Apple M5 Ultra", data.CPU)
	}
	if ns, ok := data.ns("BenchmarkNewRuntime/qngg"); !ok || ns != 200000 {
		t.Fatalf("median BenchmarkNewRuntime/qngg = %v (%v), want 200000", ns, ok)
	}

	svg, err := renderSVG(data)
	if err != nil {
		t.Fatalf("renderSVG: %v", err)
	}

	// Verify well-formed XML.
	var doc any
	if err := xml.Unmarshal([]byte(svg), &doc); err != nil {
		t.Fatalf("generated SVG is not valid XML: %v", err)
	}

	// Verify key sections and computed ratios appear cleanly.
	for _, want := range []string{
		`viewBox="0 0 914 598"`,
		"Apple M5 Ultra (darwin/arm64)",
		"JS → Go (10k)",
		"4.6×",
		"2.7×",
		"9.1×",
		"2.89× QJS",
		"68.2×",
		"49.4 GB/s",
		"U8 XOR (i8x16)",
		"No cgo",
		"cgo + V8",
		"Pure Go",
		"31µs",
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("generated SVG missing expected content %q", want)
		}
	}
}

func TestRenderSIMDTypedArrayFallback(t *testing.T) {
	const input = `
BenchmarkNewRuntime/qngg-8       5000    200000 ns/op
BenchmarkNewRuntime/v8go-8       2000    540000 ns/op
BenchmarkSIMDTypedArray/F64Saxpy16k/qngg-8               10   42000000 ns/op
BenchmarkSIMDTypedArray/F64Saxpy16k/qngg-aot-nointerrupt-8 3000 180000 ns/op
BenchmarkSIMDTypedArray/I32Sum16k/qngg-8                 10   35000000 ns/op
BenchmarkSIMDTypedArray/I32Sum16k/qngg-aot-nointerrupt-8 4000   130000 ns/op
`
	data, err := parseBenchOutput(strings.NewReader(input))
	if err != nil {
		t.Fatalf("parseBenchOutput: %v", err)
	}
	svg, err := renderSVG(data)
	if err != nil {
		t.Fatalf("renderSVG: %v", err)
	}
	var doc any
	if err := xml.Unmarshal([]byte(svg), &doc); err != nil {
		t.Fatalf("invalid XML: %v", err)
	}
	if !strings.Contains(svg, "vs. QuickJS-NG · 0-ULP") {
		t.Errorf("expected QuickJS-NG SIMD fallback subtitle")
	}
	if !strings.Contains(svg, "I32 Sum (i32x4)") || !strings.Contains(svg, "F64 SAXPY (f64x2)") {
		t.Errorf("expected typed array SIMD rows in SVG")
	}
}
