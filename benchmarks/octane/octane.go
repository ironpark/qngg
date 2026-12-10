// Package octane embeds the Octane 2.0 core benchmark scripts from
// https://github.com/chromium/octane (see LICENSE) and the driver that runs
// one suite: the same sources and driver as BenchmarkOctane in
// octane_test.go, for programs that cannot build that test package.
package octane

import _ "embed"

var (
	//go:embed base.js
	baseJS string
	//go:embed richards.js
	richardsJS string
	//go:embed deltablue.js
	deltaBlueJS string
	//go:embed crypto.js
	cryptoJS string
	//go:embed raytrace.js
	rayTraceJS string
	//go:embed earley-boyer.js
	earleyBoyerJS string
	//go:embed regexp.js
	regExpJS string
	//go:embed splay.js
	splayJS string
	//go:embed navier-stokes.js
	navierStokesJS string
)

// Suite is one Octane benchmark suite.
type Suite struct {
	Name string
	// Source is base.js, the suite and Driver: a classic (sloppy mode)
	// script defining run() (one iteration of every benchmark of the suite)
	// and tearDown() (which verifies the suite's results and throws if they
	// are wrong).
	Source string
}

// Driver initializes the single registered BenchmarkSuite with its
// deterministic PRNG and Setup hooks, and defines run() and tearDown().
const Driver = `
const __suite = BenchmarkSuite.suites[BenchmarkSuite.suites.length - 1];
BenchmarkSuite.ResetRNG();
for (let i = 0; i < __suite.benchmarks.length; i++) {
	__suite.benchmarks[i].Setup();
}
function run() {
	for (let i = 0; i < __suite.benchmarks.length; i++) {
		__suite.benchmarks[i].run();
	}
}
function tearDown() {
	for (let i = 0; i < __suite.benchmarks.length; i++) {
		__suite.benchmarks[i].TearDown();
	}
}
`

// Suites returns the 8 core suites.
func Suites() []Suite {
	suites := []Suite{
		{Name: "Richards", Source: richardsJS},
		{Name: "DeltaBlue", Source: deltaBlueJS},
		{Name: "Crypto", Source: cryptoJS},
		{Name: "RayTrace", Source: rayTraceJS},
		{Name: "EarleyBoyer", Source: earleyBoyerJS},
		{Name: "RegExp", Source: regExpJS},
		{Name: "Splay", Source: splayJS},
		{Name: "NavierStokes", Source: navierStokesJS},
	}

	for i := range suites {
		suites[i].Source = baseJS + "\n" + suites[i].Source + "\n" + Driver
	}

	return suites
}
