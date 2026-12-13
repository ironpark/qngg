package aot

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/mir/spec"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/rtmod"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/require"
)

// Exercise the private fallback when an O2 member declines its fast
// entry. The reserved index must have the promised signature, but no
// fast-cell export. A companion copy uses the same emitter.
func TestMIRGenericFast(t *testing.T) {
	var src strings.Builder
	for n := 0; n <= 8; n++ {
		var args []string
		for i := range n {
			args = append(args, fmt.Sprintf("a%d", i))
		}
		for _, ic := range []bool{false, true} {
			x := "0"
			if ic {
				x = "this.x"
			}
			fmt.Fprintf(&src, "function f%d%t(%s){'use strict';let s=%s;while(s<0)s++;return %s;}\n",
				n, ic, strings.Join(args, ","), x, strings.Join(append([]string{"s"}, args...), "+"))
		}
	}
	src.WriteString("function nonpacked(x){return g(x)}")
	file := mirtest.CompileSource(t, src.String())
	require.Len(t, file.Funcs(), 20)
	engine := wasmengine.NewEngine()
	defer engine.Close()
	for _, fn := range file.Funcs()[1:] {
		name := file.AtomString(fn.Name)
		t.Run(name, func(t *testing.T) {
			abi := rtabi.DefaultABI()
			if name == "nonpacked" {
				abi.OffStackFrameCurFunc = 4
				require.False(t, abi.HasPackedStackFrameLayout())
			}
			opt := rtmod.Options{EnableArrayFastPath: true, EnableICFastPath: true}
			declined := false
			item := spec.BatchItem{
				BC: 0x2000, Tier1Slot: 1, Func: fn, Opt: opt, AltGenCell: 8, AltFastCell: 16,
				Alt: func(m *wasmmod.Module, export string, _ *spec.BatchCalls) (wasmmod.Func, bool) {
					wf, _, reason := o0Emitter(&abi, opt)(m, file, fn, export, name)
					require.Empty(t, reason)
					return wf, true
				},
				AltFast: func(_ *wasmmod.Module, _ *spec.BatchCalls, e spec.AltFastEntry) (wasmmod.Func, bool) {
					declined = true
					require.Len(t, e.ArgParams, fn.ArgCount)
					for i, p := range e.ArgParams {
						want := 3 + i
						if i >= 2 && strings.HasSuffix(name, "true") {
							want++
						}
						require.Equal(t, uint32(want), p)
					}
					return wasmmod.Func{}, false
				},
			}
			batch, err := spec.CompileSpeculativeBatch([]spec.BatchItem{item}, abi, emitGenericFast)
			require.NoError(t, err)
			require.True(t, declined)
			require.Len(t, batch.Items, 1)
			require.Empty(t, batch.Items[0].FastExport)
			mod, err := wasmtime.NewModule(engine, batch.Wasm)
			require.NoError(t, err)
			mod.Close()
		})
	}
}
