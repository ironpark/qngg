package aot_test

import (
	"testing"

	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
)

// escapeProtoJS warms up f, whose Pt (from the inlined producer Q.sum) is
// scalar-replaced, then calls f with step(true) between the producer and
// s.probe, with an argument that makes probe's inlined guards miss: s is
// materialized after step ran.
const escapeProtoJS = `
	function Pt(x, y) { this.x = x; this.y = y; }
	// No constructor property: nothing but Pt.prototype and instances keeps
	// this prototype alive.
	Pt.prototype = {
		probe: function (o) { return o.w + this.x * 10 + this.y * 1000; }
	};
	function Q(x, y) { this.x = x; this.y = y; }
	Q.prototype.sum = function (o) { return new Pt(this.x + o.x, this.y + o.y); };
	var NEWP = { probe: function (o) { return -5; } };
	var setterCalls = 0;
	function f(p, q, o, on) {
		var s = p.sum(q);
		step(on);
		return s.probe(o);
	}
	function run() {
		var p = new Q(3, 4), q = new Q(5, 6);
		var warm = { w: 0 }, cold = { pad: 1, w: 0 };
		var out = [];
		var acc = 0;
		for (var i = 0; i < 200; i++) acc += f(p, q, warm, false);
		out.push(acc);
		for (var i = 0; i < 3; i++) {
			try { out.push(f(p, q, i ? warm : cold, true)); } catch (e) { out.push(e.message); }
		}
		out.push(setterCalls);
		return out.join(",");
	}
`

// TestSpeculateEscapeMaterializeKeepsPrototype checks that a virtual object
// materialized after code between its producer and the consumer that bails
// out changed its constructor or prototype gets the prototype it was created
// with and its exact field values, without the constructor or a setter
// running again, and that an exception leaving the function while the object
// is virtual drops its reference to the prototype (the leak check).
func TestSpeculateEscapeMaterializeKeepsPrototype(t *testing.T) {
	steps := map[string]string{
		// The constructor's prototype property is assigned another object.
		"reassign": `function step(on) {
			if (on) { Pt.prototype = NEWP; Object.prototype.zz = 1; }
		}`,
		// The old prototype loses its last reference but the virtual one.
		"drop": `var ref = Pt.prototype;
		function step(on) {
			if (on) { Pt.prototype = NEWP; ref = null; }
		}`,
		// A setter for a field the constructor assigns.
		"setter": `function step(on) {
			if (on && !setterCalls) {
				Object.defineProperty(Pt.prototype, "x", {
					set: function (v) { setterCalls++; },
					get: function () { return 99; },
					configurable: true
				});
			}
		}`,
		// An exception while the object is virtual.
		"throw": `function step(on) {
			if (on) throw new Error("boom");
		}`,
	}

	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			before := aot.SpecEscapeStats()
			got, _ := evalDiffParity(t, escapeProtoJS+step+"\nrun();", "escape_materialize_proto_"+name+".js")
			virt := aot.SpecEscapeStats().VirtualizedObjects - before.VirtualizedObjects
			t.Logf("got=%s Virtualized=%d", got, virt)
			assert.Positive(t, virt, "f's Pt must be scalar-replaced for the test to cover materialization")
		})
	}
}
