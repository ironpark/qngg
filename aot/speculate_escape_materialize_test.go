package aot_test

import (
	"testing"

	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
)

// TestSpeculateEscapeMaterializeFalsyDefaultParity checks that a virtual
// object whose constructor maps falsy arguments to a constant default
// (`x ? x : 0`, `x || 1`) is materialized with its exact current field values
// when an earlier inlined consumer has overwritten a field with a falsy value
// the default would replace (NaN, -0, 0 under `|| 1`, false, null, "", 0n).
// Re-running the constructor with the virtual field values as arguments would
// turn those into the default.
func TestSpeculateEscapeMaterializeFalsyDefaultParity(t *testing.T) {
	const script = nestedEscapeVectorJS + `
		Vector.prototype.scaleX = function (k) {
			this.x = this.x * k;
			return 0;
		};
		Vector.prototype.setX = function (v) {
			this.x = v;
			return 0;
		};
		// probe() classifies this.x; a shape miss on its argument forces an
		// inline bailout and thus materialization of the (already mutated)
		// virtual receiver before the real call.
		Vector.prototype.probe = function (o) {
			var x = this.x;
			return o.w + (x === 0 ? (1 / x > 0 ? 1 : 3) : 2) * 10 + (x !== x ? 1 : 2) +
				this.y * 1000 + this.z * 100000;
		};

		function Pt(x, y) {
			this.x = x || 1;
			this.y = y ? y : 2;
		}
		Pt.prototype.sum = function (o) { return new Pt(this.x + o.x, this.y + o.y); };
		Pt.prototype.setXY = function (a, b) { this.x = a; this.y = b; return 0; };
		Pt.prototype.probe = function (o) {
			var x = this.x;
			return o.w + (x === 0 ? (1 / x > 0 ? 1 : 3) : 2) * 10 + (x !== x ? 1 : 2);
		};

		function scaled(a, b, k, o) {
			var d = Vector.prototype.subtract(a, b);
			d.scaleX(k);
			return d.probe(o);
		}
		function assigned(a, b, v, o) {
			var d = Vector.prototype.subtract(a, b);
			d.setX(v);
			return d.probe(o);
		}
		function ptAssigned(p, q, v, o) {
			var s = p.sum(q);
			s.setXY(v, v);
			return s.probe(o);
		}
		function run() {
			var a = new Vector(3, -4, 12);
			var b = new Vector(1, 1, 1);
			var p = new Pt(3, 4);
			var q = new Pt(5, 6);
			var warm = { w: 0 };
			var acc = 0;
			for (var i = 0; i < 64; i++) {
				acc += scaled(a, b, 2, warm) + assigned(a, b, 7, warm) + ptAssigned(p, q, 1, warm);
			}
			var out = [acc];

			// A differently shaped argument misses probe()'s inline guards:
			// the virtual receiver must be materialized with its exact fields.
			var cold = { pad: 1, w: 0 };
			var ks = [-0, 0, NaN, -1, 2];
			for (var j = 0; j < ks.length; j++) {
				out.push("s" + j + "=" + scaled(a, b, ks[j], cold) + "/" + scaled(a, b, ks[j], warm));
			}
			var vals = [NaN, -0, 0, false, null, undefined, "", 0n, true, "s", 5];
			for (var j = 0; j < vals.length; j++) {
				out.push("a" + j + "=" + assigned(a, b, vals[j], cold) + "/" + assigned(a, b, vals[j], warm));
				out.push("p" + j + "=" + ptAssigned(p, q, vals[j], cold) + "/" +
					ptAssigned(p, q, vals[j], warm));
			}
			return out.join("\n");
		}
		run();
	`

	before := aot.SpecEscapeStats()
	_, st := evalDiffParity(t, script, "escape_materialize_falsy.js")
	virt := aot.SpecEscapeStats().VirtualizedObjects - before.VirtualizedObjects
	t.Logf("MaterializeFalsy: Speculated=%d Inlined=%d Virtualized=%d", st.SpeculatedFunctions, st.InlinedCallSites, virt)
	assert.Positive(t, st.SpeculatedFunctions)
	pendingO2(t, o2Escape).GreaterOrEqual(virt, int64(3),
		"scaled/assigned/ptAssigned producers must be scalar-replaced before the forced bailouts")
}
