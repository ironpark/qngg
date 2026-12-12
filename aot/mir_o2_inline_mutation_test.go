package aot

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestMIRO2InlineMutations proves that the inline tests catch broken
// guards: with each mutation, O2 code computes something else than the
// interpreter (and, unmutated, the same).
func TestMIRO2InlineMutations(t *testing.T) {
	// Array-likes whose first property is not their length.
	const arrayLike = `
function C(a) { this.a = a; }
C.prototype.size = function () { return this.a.length; };
C.prototype.at = function (i) { return this.a[i]; };
function t(c, n) { let s = 0; for (let i = 0; i < n; i++) s += c.size() + c.at(i % 3); return s; }
const r = [], c = new C([1, 2, 3]);
for (let k = 0; k < 30; k++) r[0] = t(c, 20);
r.push(t(new C({ 0: 4, 1: 5, 2: 6, length: 3 }), 10));
r.join()`

	// Callees whose bodies speculate nothing: only the function check
	// tells them apart.
	const poly = `
function A() {} A.prototype.v = function () { return 1; };
function B() {} B.prototype.v = function () { return 20; };
function C() {} C.prototype.v = function () { return 300; };
function D() {} D.prototype.v = function () { return 4000; };
function t(a, n) { let s = 0; for (let i = 0; i < n; i++) s += a[i % a.length].v(); return s; }
const r = [], xs = [new A(), new B(), new C()];
for (let k = 0; k < 30; k++) r[0] = t(xs, 21);
r.push(t([new A(), new D()], 10));
r.join()`

	cases := []struct {
		name string
		knob *bool
		src  string
	}{
		{"poly-miss-last-arm", &o2PolyMissLastArm, poly},
		{"no-array-check", &o2BodyNoArrayCheck, arrayLike},
	}

	withO2(func() {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				want := interpCase(t, tc.src)
				assert.Equal(t, want, runO2Case(t, tc.src), "unmutated")

				*tc.knob = true
				defer func() { *tc.knob = false }()

				assert.NotEqual(t, want, runO2Case(t, tc.src), "the mutation went unnoticed")
			})
		}
	})
}
