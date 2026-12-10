// Package webtooling loads the V8 Web Tooling Benchmark
// (https://github.com/v8/web-tooling-benchmark) workloads for the QNGG
// benchmarks.
//
// The workloads are bundled by scripts/fetch-web-tooling.sh into one
// standalone script per workload (dist/<name>.js, 0.5–11 MB each, ~80 MB in
// total, so they are not committed). Script returns such a bundle followed by
// a small driver that defines two global functions:
//
//   - run() executes one iteration of the workload (one call of the upstream
//     benchmark's fn, i.e. what Benchmark.js times as one "run").
//   - tearDown() throws unless run() was called, a summary of the first
//     result (token counts, AST node counts, hashes of generated code, ...)
//     matches the reference recorded from Node.js in expected.json, and the
//     last result summarizes the same (see driver.js for the babel exception).
//
// summary() returns the first result's summary. The script is classic (sloppy-mode) code
// that only needs ES2015+ built-ins; it needs no host functions (no console,
// timers, require or file system).
package webtooling

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/ironpark/qngg/aot"
)

// Version is the pinned upstream web-tooling-benchmark commit (v0.5.3 plus the
// final "Update dependencies" commit) that scripts/fetch-web-tooling.sh builds.
const Version = "4a12828c6a1eed02a70c011bd080445dd319a05f"

// DirEnv names the environment variable that overrides the bundle directory
// returned by Dir.
const DirEnv = "QNGG_WEBTOOLING_DIR"

// Workloads lists the 18 workloads in upstream order.
var Workloads = []string{
	"acorn",
	"babel",
	"babel-minify",
	"babylon",
	"buble",
	"chai",
	"coffeescript",
	"espree",
	"esprima",
	"jshint",
	"lebab",
	"postcss",
	"prepack",
	"prettier",
	"source-map",
	"terser",
	"typescript",
	"uglify-js",
}

// ErrBundleMissing reports that dist/<name>.js has not been built yet; run
// scripts/fetch-web-tooling.sh.
var ErrBundleMissing = errors.New("web tooling benchmark bundle not found; run scripts/fetch-web-tooling.sh")

var (
	//go:embed driver.js
	driverJS string
	//go:embed expected.json
	expectedJSON []byte

	expected = func() map[string]string {
		m := map[string]string{}
		if err := json.Unmarshal(expectedJSON, &m); err != nil {
			panic(fmt.Sprintf("webtooling: expected.json: %v", err))
		}
		return m
	}()
)

// Dir returns the directory holding the built bundles: $QNGG_WEBTOOLING_DIR
// if set, else the dist directory next to this source file.
func Dir() string {
	if d := os.Getenv(DirEnv); d != "" {
		return d
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "dist"
	}
	return filepath.Join(filepath.Dir(file), "dist")
}

// Expected returns the reference summary of one run of the named workload.
func Expected(name string) (string, bool) {
	s, ok := expected[name]
	return s, ok
}

// Driver returns the driver script for the named workload, to be evaluated
// after its bundle.
func Driver(name string) (string, error) {
	want, ok := Expected(name)
	if !ok {
		return "", fmt.Errorf("webtooling: unknown workload %q", name)
	}
	return "var __wtbExpected = " + strconv.Quote(want) + ";\n" + driverJS, nil
}

// Script returns the bundle of the named workload from Dir followed by its
// driver. The error wraps ErrBundleMissing if the bundle has not been built.
func Script(name string) (string, error) {
	driver, err := Driver(name)
	if err != nil {
		return "", err
	}
	path := filepath.Join(Dir(), name+".js")
	bundle, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%w: %s", ErrBundleMissing, path)
	}
	if err != nil {
		return "", err
	}
	return string(bundle) + "\n" + driver, nil
}

// StackSize is the QuickJS stack limit (qngg.WithMaxStackSize) the workloads
// need: esprima's recursive-descent parser overflows the 96 KiB default
// (RangeError: Maximum call stack size exceeded on jquery/mootools); V8 and
// goja have far larger default stacks.
const StackSize = 256 << 10

// AOTLimits raises the aot decoding limits, which are sized for untrusted
// bytecode, for the trusted multi-megabyte bundles: babel, prepack, prettier
// and typescript compile to more than the default 16 MiB of QuickJS bytecode.
var AOTLimits = aot.CompileLimits{
	MaxBytecodeBytes: 256 << 20,
	MaxAtoms:         8_000_000,
	MaxObjects:       1_000_000,
	MaxInstructions:  32_000_000,
}
