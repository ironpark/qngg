// Package mirtest holds the test corpus of the MIR packages: the sources
// the builder, the RC pass and the code generator are checked against,
// and the bytecode mutations their fuzz tests apply. It is test support
// only; no production code imports it.
package mirtest

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// CorpusFile is one compiled source of the test corpus.
type CorpusFile struct {
	// Name is the source's path relative to the repository root.
	Name string
	// Group is quickjs, testdata, octane or webtooling.
	Group string
	File  *qjsbc.File
}

// Limits decodes the largest bundles (typescript, prettier).
var Limits = qjsbc.Limits{
	MaxBytecodeBytes: 1 << 30,
	MaxAtoms:         1 << 24,
	MaxObjects:       1 << 24,
	MaxFunctions:     1 << 20,
	MaxInstructions:  1 << 28,
}

var (
	corpusOnce  sync.Once
	corpusFiles []CorpusFile
	errCorpus   error
)

// RepoRoot is the module root.
func RepoRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return filepath.Join("..", "..", "..", "..")
	}

	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..")
}

const groupQuickJS = "quickjs"

// corpusSource is one source of the corpus and how to compile it.
type corpusSource struct {
	group  string
	path   string
	module bool
}

// corpusSources lists the corpus: the QuickJS suites of
// TestBaselineQuickJSSuites, the scripts and modules of tests/testdata,
// Octane (base.js and its 8 suites) and the 18 Web Tooling bundles.
func corpusSources(tb testing.TB) []corpusSource {
	tb.Helper()

	root := RepoRoot()
	qjs := filepath.Join(root, "internal", "qjswasm", "quickjs", "tests")
	srcs := []corpusSource{
		{group: groupQuickJS, path: filepath.Join(qjs, "test_language.js")},
		{group: groupQuickJS, path: filepath.Join(qjs, "test_builtin.js"), module: true},
		{group: groupQuickJS, path: filepath.Join(qjs, "test_closure.js")},
	}

	glob := func(group, pattern string, module bool) {
		paths, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			tb.Fatal(err)
		}

		slices.Sort(paths)

		for _, p := range paths {
			srcs = append(srcs, corpusSource{group: group, path: p, module: module})
		}
	}

	glob("testdata", "tests/testdata/*/*.js", false)
	glob("testdata", "tests/testdata/*/*/*.js", true)
	glob("octane", "benchmarks/octane/*.js", false)
	glob("webtooling", "benchmarks/webtooling/dist/*.js", false)

	return srcs
}

// LoadCorpus compiles and decodes every corpus source once per test
// binary. Only tests/testdata may hold sources that do not compile (its
// invalid-syntax fixtures); the Web Tooling bundles may be missing as a
// whole (benchmarks/webtooling/dist is built, not checked in). It skips
// the test when the QuickJS submodule is not initialized.
func LoadCorpus(tb testing.TB) []CorpusFile {
	tb.Helper()

	qjs := filepath.Join(RepoRoot(), "internal", "qjswasm", "quickjs", "tests", "test_language.js")
	if _, err := os.Stat(qjs); err != nil {
		tb.Skip("quickjs submodule tests not present; initialize the submodule")
	}

	srcs := corpusSources(tb)

	corpusOnce.Do(func() {
		rt, err := qngg.New()
		if err != nil {
			errCorpus = err

			return
		}
		defer rt.Close()

		for _, s := range srcs {
			src, err := os.ReadFile(s.path)
			if err != nil {
				errCorpus = err

				return
			}

			prog, err := compileCorpusSource(rt, s, string(src))
			if err != nil {
				if s.group == "testdata" {
					continue // the invalid-syntax fixtures
				}

				errCorpus = fmt.Errorf("%s: %w", s.path, err)

				return
			}

			file, err := qjsbc.Decode(prog.Bytes(), Limits)
			if err != nil {
				errCorpus = err

				return
			}

			name, _ := filepath.Rel(RepoRoot(), s.path)
			corpusFiles = append(corpusFiles, CorpusFile{Name: name, Group: s.group, File: file})
		}
	})

	if errCorpus != nil {
		tb.Fatal(errCorpus)
	}

	groups := map[string]int{}
	for _, cf := range corpusFiles {
		groups[cf.Group]++
	}

	if groups[groupQuickJS] != 3 || groups["octane"] != 9 || groups["testdata"] == 0 ||
		groups["webtooling"] != 18 && groups["webtooling"] != 0 {
		tb.Fatalf("corpus files by group: %v", groups)
	}

	if groups["webtooling"] == 0 {
		// benchmarks/webtooling/dist is built, not checked in (see
		// benchmarks/README.md).
		tb.Log("Web Tooling bundles missing (benchmarks/webtooling/dist): corpus without them")
	}

	return corpusFiles
}

// compileCorpusSource compiles a script non-strict, or a module in a
// runtime rooted at its directory so that its relative imports resolve.
func compileCorpusSource(rt *qngg.Runtime, s corpusSource, src string) (*qngg.Program, error) {
	var (
		prog *qngg.Program
		err  error
	)

	if s.module {
		mrt, nerr := qngg.New(qngg.WithDir(filepath.Dir(s.path)))
		if nerr != nil {
			return nil, fmt.Errorf("runtime for %s: %w", s.path, nerr)
		}
		defer mrt.Close()

		prog, err = mrt.CompileFile(filepath.Base(s.path), qngg.WithModule())
	} else {
		prog, err = rt.Compile(src, qngg.WithNonStrict())
	}

	if err != nil {
		return nil, fmt.Errorf("compile: %w", err)
	}

	return prog, nil
}

// CompileSource compiles a non-strict script and decodes its bytecode.
func CompileSource(tb testing.TB, src string) *qjsbc.File {
	tb.Helper()

	rt, err := qngg.New()
	if err != nil {
		tb.Fatal(err)
	}
	defer rt.Close()

	prog, err := rt.Compile(src, qngg.WithNonStrict())
	if err != nil {
		tb.Fatal(err)
	}

	file, err := qjsbc.Decode(prog.Bytes(), Limits)
	if err != nil {
		tb.Fatal(err)
	}

	return file
}

// FindFunc returns the function of file named name, or with name
// "derived" the derived class constructor (whose bytecode has no name).
func FindFunc(file *qjsbc.File, name string) *qjsbc.Func {
	for _, fn := range file.Funcs() {
		if name == "derived" && fn.IsDerivedCtor ||
			name != "derived" && fn.Name != qjsbc.AtomNull && file.AtomString(fn.Name) == name {
			return fn
		}
	}

	return nil
}
