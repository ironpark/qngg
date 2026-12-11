package build

import (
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
// Sources that do not compile (the invalid-syntax fixtures) are skipped.
func loadCorpus(t *testing.T) []corpusFile {
	t.Helper()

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

			opt := qngg.WithNonStrict()
			if s.module {
				opt = qngg.WithModule()
			}

			prog, err := rt.Compile(string(src), opt)
			if err != nil {
				continue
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

	for _, g := range []string{"quickjs", "testdata", "octane"} {
		if groups[g] == 0 {
			t.Fatalf("corpus group %s is empty", g)
		}
	}

	if groups["webtooling"] == 0 {
		// benchmarks/webtooling/dist is built, not checked in (see
		// benchmarks/README.md).
		t.Log("Web Tooling bundles missing (benchmarks/webtooling/dist): corpus without them")
	}

	return corpusFiles
}
