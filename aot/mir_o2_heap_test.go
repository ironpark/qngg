package aot

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// o2HeapCalleeCases inline calls (M4b) of functions read from closure
// variables (loadclosure: a heap borrow of the var_ref) whose bodies run
// past the borrow (another block, a generic op that may run JS): the
// callee function stays in the caller's state, which every state of the
// inlined body shares (FrameState.Outer), so it must stay valid at each.
// rc.Insert promoted only the borrows that a state's own carriers used
// past the window: with O2 taking every function, Web Tooling's
// source-map (base64VLQ.encode inlining toVLQSigned) and uglify failed
// rc.VerifyOwnership and fell back to Tier 1.5.
var o2HeapCalleeCases = map[string]string{
	"vlq": `
var enc = (function () {
  function toVLQ(a) { return a < 0 ? ((-a) << 1) + 1 : (a << 1) + 0; }
  return function encode(v) {
    let s = "", q = toVLQ(v), d;
    do { d = q & 31; q >>>= 5; if (q > 0) d |= 32; s += String.fromCharCode(48 + d); } while (q > 0);
    return s;
  };
})();
function t() {
  const r = [];
  for (let k = 0; k < 60; k++) r.push(enc(k * 37 - 900));
  r.push(enc(2.5), enc("7"), enc(-0), enc(-2147483648));
  return r.join();
}
t()`,

	// The inlined body runs JS (valueOf) that reassigns the closure
	// variable the callee came from: the caller's state must hold the
	// function, not borrow it from the var_ref.
	"reassign": `
var m = (function () {
  var h = function (x) { return x * 2 + 1; };
  function f(x) { var r = h(x); return r - 1; }
  return { f: f, set: function (nh) { h = nh; } };
})();
function t() {
  var r = [];
  for (var k = 0; k < 60; k++) r.push(m.f(k));
  r.push(m.f({ valueOf: function () { m.set(function (x) { return -x; }); return 5; } }), m.f(3), m.f(2.5), m.f("4"));
  return r.join();
}
t()`,
}

// TestMIRO2InlinedHeapCallee checks the cases against the interpreter,
// with every function verified (rc.VerifyOwnership, on in tests): O2
// compiles them with no error, inlines the callee and deopts in its body.
func TestMIRO2InlinedHeapCallee(t *testing.T) {
	require.True(t, mirVerifyOwnership, "the test needs rc.VerifyOwnership on (QNGG_MIR_NO_VERIFY unset)")

	withO2(func() {
		for _, name := range []string{"vlq", "reassign"} {
			src := o2HeapCalleeCases[name]
			t.Run(name, func(t *testing.T) {
				o2Counters.mu.Lock()
				errs := len(o2Counters.Errors)
				o2Counters.mu.Unlock()

				before := o2Snapshot()
				got, st := runO2CaseDeopts(t, src)
				assert.Equal(t, interpCase(t, src), got)

				o2Counters.mu.Lock()
				newErrs := slices.Clone(o2Counters.Errors[errs:])
				o2Counters.mu.Unlock()

				assert.Empty(t, newErrs, "O2 errors")
				assert.Positive(t, o2Snapshot().Inlined-before.Inlined, "nothing inlined")
				assert.Positive(t, st["mir_inlined"], "no deopt in an inlined body")
			})
		}
	})
}
