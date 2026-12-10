// Package profile symbolizes and summarizes sampling profiles taken with
// qngg.Runtime.StartProfile.
//
// A profile comes out of the runtime in the Firefox Profiler format with the
// functions of qjs.wasm and of AOT modules named "<wasm function N>". Symbolize
// names them, from the qjs.symbols file that the QuickJS build writes next to
// qjs.wasm (internal/qjswasm/qjs.symbols) and from the AOT compiler's
// metadata in qngg.Profile.Modules, and Analyze computes per-function and
// per-category sample counts.
//
// # Sampling bias
//
// The guest profiler samples when compiled wasm next checks the engine epoch,
// which Cranelift does only at function entries and loop headers. A sample
// therefore lands on the next such check after the timer fires, and is
// credited to the function owning it: time spent in a function without loops
// is mostly credited to whatever is entered or loops next (typically its
// caller's loop header, or the next function its caller calls). Self counts
// of small loop-free functions (many runtime helpers) are understated and
// those of their callers' loops overstated; totals, and Report.JSFuncs (which
// charges every sample to the innermost compiled JavaScript function), are
// much less affected. Time spent in the host (Go functions called from
// JavaScript, the Wasmtime runtime) is not visible at all: it is credited to
// the next check after wasm resumes.
//
// # Native samples
//
// Native profilers have no such bias and see the host. ParseMacSample and
// ParsePerfScript read the output of macOS's sample and Linux's perf script
// for a process whose runtime writes a perf map (qngg.WithPerfMap);
// ParsePerfMap and PerfMap.Bind resolve their addresses to the runtime's
// modules (qngg.Runtime.ProfileModules), and AnalyzeNative categorizes them
// with the same rules. docs/profiling.md shows how scripts/profile-report.sh
// puts it together.
package profile

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// ParseSymbols reads a symbol map: one "<index>:<name>" line per function,
// where index is N in "<wasm function N>" (the index among the functions the
// module defines, imports excluded). Blank lines and lines starting with '#'
// are ignored.
func ParseSymbols(r io.Reader) (map[uint32]string, error) {
	syms := map[uint32]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)

	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" || text[0] == '#' {
			continue
		}

		idx, name, ok := strings.Cut(text, ":")
		if !ok || name == "" {
			return nil, fmt.Errorf("profile: symbols line %d: want <index>:<name>, got %q", line, text)
		}

		n, err := strconv.ParseUint(idx, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("profile: symbols line %d: bad index %q", line, idx)
		}

		syms[uint32(n)] = name
	}

	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("profile: read symbols: %w", err)
	}

	return syms, nil
}

// LoadSymbols reads the symbol map in the file at path; see ParseSymbols.
func LoadSymbols(path string) (map[uint32]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("profile: %w", err)
	}
	defer f.Close()

	return ParseSymbols(f)
}

// CleanName strips the suffixes the toolchain adds to local symbols, such as
// ".llvm.1234" for functions LLVM made internal during LTO.
func CleanName(name string) string {
	if i := strings.Index(name, ".llvm."); i > 0 {
		return name[:i]
	}

	return name
}
