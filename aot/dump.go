package aot

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	wasmtime "github.com/ironpark/wasmtime-pure-go"

	"github.com/ironpark/qngg/internal/aotbridge"
)

// DumpEnv names an environment variable holding a directory. When it is set,
// every Wasm module the AOT compiler compiles into a runtime (Tier 1
// baseline, Tier 1.5 speculative batches, automatic and shared Tier 2) is
// written there for inspection, as
//
//	<pid>-<seq>.wasm   the emitted Wasm (wasm-tools print, wasm-dis, wasm2wat)
//	<pid>-<seq>.cwasm  Wasmtime's compiled form (wasmtime objdump)
//	<pid>-<seq>.txt    the module's kind and, by function, its index in the
//	                   Wasm function space, Wasmtime's symbol
//	                   (wasm[0]::function[N]) and its name and label
//
// seq counts modules in the order they are compiled, from 1. Dumping is a
// debugging aid: it is best effort, ignores write errors, and costs a
// serialization per module. The directory must exist.
const DumpEnv = "QNGG_AOT_DUMP"

var (
	dumpSeq  atomic.Uint64
	dumpMods sync.Map // *wasmtime.Module -> path prefix of its dump
)

// dumpModule writes wasm, which mod was compiled from, and mod's compiled
// form to the dump directory, when DumpEnv names one.
func dumpModule(wasm []byte, mod *wasmtime.Module) {
	dir := os.Getenv(DumpEnv)
	if dir == "" || mod == nil {
		return
	}

	prefix := filepath.Join(dir, fmt.Sprintf("%d-%d", os.Getpid(), dumpSeq.Add(1)))
	dumpMods.Store(mod, prefix)

	// The directory is the one the user named in DumpEnv.
	_ = os.WriteFile(prefix+".wasm", wasm, 0o600) //nolint:gosec // G703: path chosen by the user via DumpEnv

	if native, err := mod.Serialize(); err == nil {
		_ = os.WriteFile(prefix+".cwasm", native, 0o600) //nolint:gosec // G703: path chosen by the user via DumpEnv
	}
}

// dumpDescription writes what info says about mod next to mod's dump, if
// mod was dumped.
func dumpDescription(mod *wasmtime.Module, info aotbridge.ModuleInfo) {
	v, ok := dumpMods.LoadAndDelete(mod)
	if !ok {
		return
	}

	prefix, ok := v.(string)
	if !ok {
		return
	}

	var labels map[string]string
	if info.Labels != nil {
		labels = info.Labels()
	}

	imports := 0

	for _, imp := range mod.Imports() {
		if imp.Type().FuncType() != nil {
			imports++
		}
	}

	var b strings.Builder

	fmt.Fprintf(&b, "kind %s\nimported functions %d\n", info.Kind, imports)

	named := make(map[string]bool, len(info.FuncNames))

	for i, name := range info.FuncNames {
		named[name] = true
		fmt.Fprintf(&b, "%d\twasm[0]::function[%d]\t%s\t%s\n", i, i+imports, name, labels[name])
	}

	// Labels of exports that FuncNames does not name (Tier 2 modules).
	rest := make([]string, 0, len(labels))

	for name := range labels {
		if !named[name] {
			rest = append(rest, name)
		}
	}

	sort.Strings(rest)

	for _, name := range rest {
		fmt.Fprintf(&b, "-\t-\t%s\t%s\n", name, labels[name])
	}

	_ = os.WriteFile(prefix+".txt", []byte(b.String()), 0o600)
}
