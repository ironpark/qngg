package aot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/rtmod"
	"github.com/stretchr/testify/require"
)

type mirWorkload struct {
	name, file, src string
	stack           int
	limits          CompileLimits
}

func mirMeasureWorkloads(t *testing.T) []mirWorkload {
	t.Helper()

	dir := filepath.Join("..", "benchmarks")

	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(dir, p))
		require.NoError(t, err)

		return string(b)
	}

	const octaneDriver = `
const __suite = BenchmarkSuite.suites[BenchmarkSuite.suites.length - 1];
BenchmarkSuite.ResetRNG();
for (let i = 0; i < __suite.benchmarks.length; i++) __suite.benchmarks[i].Setup();
function run() { for (let i = 0; i < __suite.benchmarks.length; i++) __suite.benchmarks[i].run(); }
function tearDown() { for (let i = 0; i < __suite.benchmarks.length; i++) __suite.benchmarks[i].TearDown(); }
`

	var ws []mirWorkload

	base := read("octane/base.js")
	for _, s := range []string{"richards", "deltablue", "crypto", "raytrace", "earley-boyer", "regexp", "splay", "navier-stokes"} {
		ws = append(ws, mirWorkload{name: s, file: s + ".js", src: base + "\n" + read("octane/"+s+".js") + "\n" + octaneDriver})
	}

	var expected map[string]string
	require.NoError(t, json.Unmarshal([]byte(read("webtooling/expected.json")), &expected))

	driver := read("webtooling/driver.js")

	for _, s := range []string{"acorn", "babylon", "esprima", "espree", "source-map", "chai", "postcss", "uglify-js"} {
		b, err := os.ReadFile(filepath.Join(dir, "webtooling", "dist", s+".js"))
		if err != nil {
			t.Logf("web tooling %s: %v", s, err)

			continue
		}

		ws = append(ws, mirWorkload{
			name: "wt/" + s, file: s + ".js",
			src:   string(b) + "\nvar __wtbExpected = " + strconv.Quote(expected[s]) + ";\n" + driver,
			stack: 256 << 10,
			limits: CompileLimits{
				MaxBytecodeBytes: 256 << 20, MaxAtoms: 8_000_000, MaxObjects: 1_000_000, MaxInstructions: 32_000_000,
			},
		})
	}

	// QNGG_MIR_MEASURE_FILE adds a workload of one's own: a script
	// defining run().
	if p := os.Getenv("QNGG_MIR_MEASURE_FILE"); p != "" {
		b, err := os.ReadFile(p)
		require.NoError(t, err)

		ws = append(ws, mirWorkload{name: "file", file: filepath.Base(p), src: string(b)})
	}

	return ws
}

// BenchmarkMIRO0Compile measures Tier 1 module generation from decoded
// bytecode. Set QNGG_MIR_NO_VERIFY=1 to skip test-only verification.
func BenchmarkMIRO0Compile(b *testing.B) {
	corpus := mirtest.LoadCorpus(b)
	abi := rtabi.DefaultABI()
	opt := rtmod.Options{EnableArrayFastPath: true, EnableICFastPath: true, EnableSpeculate: true}
	enableMIRO0(&abi, &opt)
	for _, group := range []string{"webtooling", "octane"} {
		var files []*qjsbc.File
		for _, cf := range corpus {
			if cf.Group == group {
				files = append(files, cf.File)
			}
		}
		b.Run(group, func(b *testing.B) {
			if len(files) == 0 {
				b.Skip("no corpus files for " + group)
			}
			b.ReportAllocs()
			for b.Loop() {
				for _, file := range files {
					if _, err := rtmod.Compile(file, abi, opt); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
