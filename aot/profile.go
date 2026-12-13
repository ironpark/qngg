package aot

import (
	"path"
	"strconv"
	"strings"

	wasmtime "github.com/ironpark/wasmtime-pure-go"

	"github.com/ironpark/qngg/aot/internal/libm"
	"github.com/ironpark/qngg/aot/internal/mir/spec"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtmod"
	"github.com/ironpark/qngg/internal/aotbridge"
)

// Module kinds reported to profiles (see qngg.ProfileModule).
const (
	profileKindBaseline = "aot"
	profileKindSpec     = "spec"
	profileKindTier2    = "tier2"
	profileKindShared   = "shared"
	profileKindRegExp   = "regexp"
)

// fastSuffix marks the fast-ABI body of a function in rtmod.Output.FuncNames.
const fastSuffix = ".fast"

// describeModule tells a profiling runtime what mod holds before it is
// instantiated. It does nothing unless the runtime was created with
// qngg.WithProfiling; info.Labels is only called when a profile reads
// symbols.
func describeModule(host aotbridge.Host, mod *wasmtime.Module, info aotbridge.ModuleInfo) {
	dumpDescription(mod, info)

	p, ok := host.(aotbridge.ModuleProfiler)
	if !ok || !p.ProfilingEnabled() || mod == nil {
		return
	}

	p.DescribeModule(mod, info)
}

// describeLibm tells a profiling runtime that lm is libm.wasm.
func describeLibm(host aotbridge.Host, lm *wasmtime.Module) {
	describeModule(host, lm, aotbridge.ModuleInfo{Kind: "libm", Wasm: libm.Wasm})
}

// exportLabels returns Labels naming each export by its label.
func exportLabels(n int, at func(i int) (export, label string)) func() map[string]string {
	return func() map[string]string {
		labels := make(map[string]string, n)

		for i := range n {
			export, label := at(i)
			labels[export] = label
		}

		return labels
	}
}

// jsFuncLabel names a JavaScript function in profiles: its name and, when the
// bytecode has debug information, its file and line.
func jsFuncLabel(file *qjsbc.File, fn *qjsbc.Func, name string) string {
	if fn == nil || fn.Line == 0 {
		return name
	}

	loc := path.Base(file.AtomString(fn.FileName)) + ":" + strconv.Itoa(fn.Line)
	if name == "" {
		return loc
	}

	return name + " " + loc
}

// baselineFileLabels labels the exports of a baseline module compiled from
// file, and their fast-ABI bodies.
func baselineFileLabels(file *qjsbc.File, funcs []rtmod.CompiledFunc) map[string]string {
	labels := make(map[string]string, 2*len(funcs))

	for _, cf := range funcs {
		var fn *qjsbc.Func
		if file != nil && cf.PreorderIndex >= 0 && cf.PreorderIndex < len(file.Funcs()) {
			fn = file.Funcs()[cf.PreorderIndex]
		}

		label := jsFuncLabel(file, fn, cf.Name)
		labels[cf.ExportName] = label
		labels[cf.ExportName+fastSuffix] = label + " [fast ABI]"
	}

	return labels
}

// baselineLabels labels the exports of a baseline module compiled from
// bcBytes, decoding it again when called.
func baselineLabels(
	bcBytes []byte, limits CompileLimits, detached bool, funcs []rtmod.CompiledFunc,
) func() map[string]string {
	return func() map[string]string {
		var (
			file *qjsbc.File
			err  error
		)

		if detached {
			file, err = qjsbc.DecodeFunction(bcBytes, qjsbc.Limits(limits))
		} else {
			file, err = qjsbc.Decode(bcBytes, qjsbc.Limits(limits))
		}

		if err != nil {
			file = nil
		}

		return baselineFileLabels(file, funcs)
	}
}

// specEntryLabel names the function of a speculation entry. Call it on the
// runtime's goroutine.
func specEntryLabel(e *specEntry) string {
	if e == nil {
		return ""
	}

	anon := "<anon#" + strconv.Itoa(e.preIdx) + ">"

	fn := e.fn()
	if fn == nil {
		return anon
	}

	file := e.script.decoded

	name := ""
	if fn.Name != qjsbc.AtomNull {
		name = file.AtomString(fn.Name)
	}

	if name == "" {
		name = anon
	}

	return jsFuncLabel(file, fn, name)
}

// specBatchLabels labels the functions of a speculative batch module: its
// exports, and the fast-ABI bodies "itemN.fast" of the items whose Tier 1
// slots are itemSlots. Call the result on the runtime's goroutine.
func (m *specManager) specBatchLabels(
	funcNames []string, exports map[string]*specEntry, itemSlots []uint32,
) func() map[string]string {
	return func() map[string]string {
		labels := make(map[string]string, len(funcNames))

		for export, e := range exports {
			labels[export] = specEntryLabel(e)
		}

		for _, name := range funcNames {
			item, ok := strings.CutSuffix(name, fastSuffix)
			if !ok {
				continue
			}

			i, err := strconv.Atoi(strings.TrimPrefix(item, "item"))
			if err != nil || i < 0 || i >= len(itemSlots) {
				continue
			}

			if e := m.bySlot[itemSlots[i]]; e != nil {
				labels[name] = specEntryLabel(e) + " [fast ABI]"
			}
		}

		return labels
	}
}

// batchItemSlots returns the Tier 1 slots of items.
func batchItemSlots(items []spec.BatchItem) []uint32 {
	slots := make([]uint32, len(items))
	for i, it := range items {
		slots[i] = it.Tier1Slot
	}

	return slots
}
