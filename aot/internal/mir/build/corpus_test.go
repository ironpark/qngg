package build

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// corpusFile is one compiled source of the test corpus.
type corpusFile struct {
	name  string
	group string
	file  *qjsbc.File
}

// corpusLimits decodes the largest bundles (typescript, prettier).
var corpusLimits = qjsbc.Limits{
	MaxBytecodeBytes: 1 << 30,
	MaxAtoms:         1 << 24,
	MaxObjects:       1 << 24,
	MaxFunctions:     1 << 20,
	MaxInstructions:  1 << 28,
}

var (
	corpusOnce  sync.Once
	corpusFiles []corpusFile
	corpusErr   error
)

// repoRoot is the module root, four levels above this package.
func repoRoot() string { return filepath.Join("..", "..", "..", "..") }

// corpusSource is one source of the corpus and how to compile it.
type corpusSource struct {
	group  string
	path   string
	module bool
}

// corpusSources lists the corpus: the QuickJS suites of
// TestBaselineQuickJSSuites, the scripts and modules of tests/testdata,
// Octane (base.js and its 8 suites) and the 18 Web Tooling bundles.
func corpusSources(t *testing.T) []corpusSource {
	t.Helper()

	root := repoRoot()
	qjs := filepath.Join(root, "internal", "qjswasm", "quickjs", "tests")
	srcs := []corpusSource{
		{group: "quickjs", path: filepath.Join(qjs, "test_language.js")},
		{group: "quickjs", path: filepath.Join(qjs, "test_builtin.js"), module: true},
		{group: "quickjs", path: filepath.Join(qjs, "test_closure.js")},
	}

	glob := func(group, pattern string, module bool) {
		paths, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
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

// loadCorpus compiles and decodes every corpus source once per test binary.
// Only tests/testdata may hold sources that do not compile (its
// invalid-syntax fixtures); the Web Tooling bundles may be missing as a
// whole (benchmarks/webtooling/dist is built, not checked in).
func loadCorpus(t *testing.T) []corpusFile {
	t.Helper()

	qjs := filepath.Join(repoRoot(), "internal", "qjswasm", "quickjs", "tests", "test_language.js")
	if _, err := os.Stat(qjs); err != nil {
		t.Skip("quickjs submodule tests not present; initialize the submodule")
	}

	srcs := corpusSources(t)

	corpusOnce.Do(func() {
		rt, err := qngg.New()
		if err != nil {
			corpusErr = err

			return
		}
		defer rt.Close()

		for _, s := range srcs {
			src, err := os.ReadFile(s.path)
			if err != nil {
				corpusErr = err

				return
			}

			prog, err := compileCorpusSource(rt, s, string(src))
			if err != nil {
				if s.group == "testdata" {
					continue // the invalid-syntax fixtures
				}

				corpusErr = fmt.Errorf("%s: %w", s.path, err)

				return
			}

			file, err := qjsbc.Decode(prog.Bytes(), corpusLimits)
			if err != nil {
				corpusErr = err

				return
			}

			name, _ := filepath.Rel(repoRoot(), s.path)
			corpusFiles = append(corpusFiles, corpusFile{name: name, group: s.group, file: file})
		}
	})

	if corpusErr != nil {
		t.Fatal(corpusErr)
	}

	groups := map[string]int{}
	for _, cf := range corpusFiles {
		groups[cf.group]++
	}

	if groups["quickjs"] != 3 || groups["octane"] != 9 || groups["testdata"] == 0 ||
		groups["webtooling"] != 18 && groups["webtooling"] != 0 {
		t.Fatalf("corpus files by group: %v", groups)
	}

	if groups["webtooling"] == 0 {
		// benchmarks/webtooling/dist is built, not checked in (see
		// benchmarks/README.md).
		t.Log("Web Tooling bundles missing (benchmarks/webtooling/dist): corpus without them")
	}

	return corpusFiles
}

// compileCorpusSource compiles a script non-strict, or a module in a
// runtime rooted at its directory so that its relative imports resolve.
func compileCorpusSource(rt *qngg.Runtime, s corpusSource, src string) (*qngg.Program, error) {
	if !s.module {
		return rt.Compile(src, qngg.WithNonStrict())
	}

	mrt, err := qngg.New(qngg.WithDir(filepath.Dir(s.path)))
	if err != nil {
		return nil, err
	}
	defer mrt.Close()

	return mrt.CompileFile(filepath.Base(s.path), qngg.WithModule())
}
