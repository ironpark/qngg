package unit

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// TestCaptureReads checks Options.CaptureReads: a function that only reads
// captured variables compiles with one trailing number parameter per
// captured variable, while a write to a captured variable, or a call to a
// function with captures, still skips.
func TestCaptureReads(t *testing.T) {
	t.Parallel()

	const src = `{ const B = 1.5; let E = 4; var cap = function (x) { let s = 0; for (let i = 0; i < x; i++) s += B * E + B; return s } }
	             { let C = 2; var writes = function (x) { C = x; return C } }
	             export function callsCap(x) { return cap(x) }
	             export { cap, writes };`

	off := compileJS(t, src, true, Options{})
	if s, ok := off.skipOf("cap"); !ok || s.Code != SkipClosureCapture {
		t.Fatalf("without CaptureReads: cap skip = %+v, %v; want SkipClosureCapture", s, ok)
	}

	on := compileJS(t, src, true, Options{CaptureReads: true})

	m, ok := on.meta("cap")
	if !ok {
		t.Fatalf("cap not compiled: %+v", on.res.Skipped)
	}

	if len(m.Params) != 1 || len(m.Captures) != 2 || m.Captures[0] >= m.Captures[1] {
		t.Fatalf("cap: Params %+v Captures %v; want 1 param and 2 ascending captures", m.Params, m.Captures)
	}

	f := on.res.Module.Funcs[m.Index]
	if len(f.Params) != 3 || f.Params[1] != ir.Number || f.Params[2] != ir.Number {
		t.Fatalf("cap IR params = %v; want [N N N]", f.Params)
	}

	if s, ok := on.skipOf("writes"); !ok || s.Code != SkipDynamicBinding {
		t.Fatalf("writes skip = %+v, %v; want SkipDynamicBinding", s, ok)
	}

	if s, ok := on.skipOf("callsCap"); !ok || s.Code != SkipClosureCapture {
		t.Fatalf("callsCap skip = %+v, %v; want SkipClosureCapture (callee reads captured variables)", s, ok)
	}
}
