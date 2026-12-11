package aot_test

import (
	"testing"

	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
)

// nestedEscapeVectorJS is RayTrace's Prototype.js-style Vector, whose
// normalize() consumes `this` both directly and through the nested inlined
// `this.magnitude()` call (which itself lowers Math.sqrt to an intrinsic).
const nestedEscapeVectorJS = `
	var Class = {
		create: function () {
			return function () {
				this.initialize.apply(this, arguments);
			};
		}
	};

	var Flog = {};
	Flog.RayTracer = {};
	Flog.RayTracer.Vector = Class.create();
	Flog.RayTracer.Vector.prototype = {
		x: 0.0,
		y: 0.0,
		z: 0.0,
		initialize: function (x, y, z) {
			this.x = (x ? x : 0);
			this.y = (y ? y : 0);
			this.z = (z ? z : 0);
		},
		normalize: function () {
			var m = this.magnitude();
			return new Flog.RayTracer.Vector(this.x / m, this.y / m, this.z / m);
		},
		magnitude: function () {
			return Math.sqrt((this.x * this.x) + (this.y * this.y) + (this.z * this.z));
		},
		dot: function (w) {
			return this.x * w.x + this.y * w.y + this.z * w.z;
		},
		add: function (v, w) {
			return new Flog.RayTracer.Vector(w.x + v.x, w.y + v.y, w.z + v.z);
		},
		subtract: function (v, w) {
			if (!w || !v) throw 'Vectors must be defined [' + v + ',' + w + ']';
			return new Flog.RayTracer.Vector(v.x - w.x, v.y - w.y, v.z - w.z);
		}
	};
	var Vector = Flog.RayTracer.Vector;
`

// TestSpeculateEscapeNestedConsumerParity covers RayTrace's
// `Vector.prototype.subtract(a, b).normalize()` (stack-chained producer) and
// `var dir = subtract(a, b); dir.normalize()` (local-held producer), where the
// consumer normalize() reads the virtual receiver through the nested inlined
// `this.magnitude()`.
func TestSpeculateEscapeNestedConsumerParity(t *testing.T) {
	const script = nestedEscapeVectorJS + `
		function chained(light, info) {
			return Vector.prototype.subtract(light.position, info.position).normalize();
		}
		function viaLocal(a, b) {
			var dir = Vector.prototype.subtract(a, b);
			var n = dir.normalize();
			return n.x + n.y + n.z;
		}
		function run() {
			var light = { position: new Vector(1.5, -2.25, 3.0) };
			var info = { position: new Vector(-0.5, 0.75, 2.0) };
			var acc = 0;
			for (var i = 0; i < 64; i++) {
				var n = chained(light, info);
				acc += n.x * 3 + n.y * 5 + n.z * 7 + viaLocal(info.position, light.position);
				light.position.x += 0.125;
			}
			// Zero-length vector: 0/0 -> NaN fields -> initialize maps NaN to 0.
			var z = chained(info, info);
			return acc.toFixed(9) + "|" + z.x + "," + z.y + "," + z.z;
		}
		run();
	`

	before := aot.SpecEscapeStats()
	_, st := evalDiffParity(t, script, "escape_nested.js")
	virt := aot.SpecEscapeStats().VirtualizedObjects - before.VirtualizedObjects
	t.Logf("NestedConsumer: Speculated=%d Inlined=%d Virtualized=%d", st.SpeculatedFunctions, st.InlinedCallSites, virt)
	assert.Positive(t, st.SpeculatedFunctions)
	pendingO2(t, o2Escape).GreaterOrEqual(virt, int64(2),
		"subtract() results consumed by normalize() + nested magnitude() must be scalar-replaced")
}

// TestSpeculateEscapeNestedConsumerBailoutParity forces bailouts in the
// middle of a nested consumer after warm-up and checks the materialized
// receiver has exactly the right field values, shape, and prototype.
func TestSpeculateEscapeNestedConsumerBailoutParity(t *testing.T) {
	const script = nestedEscapeVectorJS + `
		function chained(a, b) {
			return Vector.prototype.subtract(a, b).normalize();
		}
		function viaAdd(a, b) {
			return Vector.prototype.add(a, b).normalize();
		}
		function fmt(v) {
			return v.x.toFixed(6) + "," + v.y.toFixed(6) + "," + v.z.toFixed(6);
		}
		function run() {
			var a = new Vector(3, -4, 12);
			var b = new Vector(1, 1, 1);
			var out = [];
			var acc = 0;
			for (var i = 0; i < 48; i++) {
				var n = chained(a, b);
				acc += n.x + n.y + n.z + viaAdd(a, b).x;
			}
			out.push(acc.toFixed(9));

			// 1. Nested magnitude() guard miss: the virtual receiver must be
			// materialized with its exact field values before the real call.
			var origMag = Vector.prototype.magnitude;
			var seen = [];
			Vector.prototype.magnitude = function () {
				seen.push(this.x + ":" + this.y + ":" + this.z + ":" +
					Object.keys(this).join("") + ":" +
					(Object.getPrototypeOf(this) === Vector.prototype) + ":" +
					(this instanceof Vector));
				return 2;
			};
			out.push(fmt(chained(a, b)));
			Vector.prototype.magnitude = origMag;
			out.push(seen.join("|"));
			out.push(fmt(chained(a, b)));

			// 2. Non-numeric field reaching the nested consumer: string
			// concatenation in add() yields RC string fields and magnitude()
			// must bail out to the generic path mid-way.
			var s = new Vector(1, 2, 3);
			s.x = "4";
			out.push(fmt(viaAdd(s, b)));

			// 3. Getter / Proxy arguments: the producer itself must decline.
			var getterHits = 0;
			var g = { get x() { getterHits++; return 7; }, y: 1, z: 2 };
			out.push(fmt(chained(g, b)));
			var trapHits = 0;
			var p = new Proxy(a, { get: function (t, k) { trapHits++; return t[k]; } });
			out.push(fmt(chained(p, b)));
			out.push(getterHits + "/" + (trapHits > 0));

			// 4. Shadowing the method with an own-property proto setter on x.
			Object.defineProperty(Vector.prototype, "x", {
				get: function () { return 100; },
				set: function (v) { this._x = v; },
				configurable: true
			});
			out.push(fmt(chained(a, b)));
			delete Vector.prototype.x;
			Vector.prototype.x = 0.0;
			out.push(fmt(chained(a, b)));

			// 5. Missing operand throws through the cold path with exact message.
			try {
				chained(a, null);
			} catch (e) {
				out.push(String(e));
			}
			return out.join("\n");
		}
		run();
	`

	before := aot.SpecEscapeStats()
	_, st := evalDiffParity(t, script, "escape_nested_bailout.js")
	virt := aot.SpecEscapeStats().VirtualizedObjects - before.VirtualizedObjects
	t.Logf("NestedBailout: Speculated=%d Inlined=%d Virtualized=%d", st.SpeculatedFunctions, st.InlinedCallSites, virt)
	assert.Positive(t, st.SpeculatedFunctions)
	pendingO2(t, o2Escape).Positive(virt, "warm-up must run the virtualized nested consumer before forcing bailouts")
}

// TestSpeculateEscapeNestedConsumerEscapesThis checks a nested consumer that
// lets `this` escape (stores it in a global) is never virtualized and that the
// stored object is the real, fully initialized receiver.
func TestSpeculateEscapeNestedConsumerEscapesThis(t *testing.T) {
	const script = nestedEscapeVectorJS + `
		var sink = { last: null, count: 0 };
		Vector.prototype.leakyMagnitude = function () {
			sink.last = this;
			sink.count++;
			return 1;
		};
		Vector.prototype.leakyNormalize = function () {
			var m = this.leakyMagnitude();
			return new Vector(this.x / m, this.y / m, this.z / m);
		};
		function leak(a, b) {
			return Vector.prototype.subtract(a, b).leakyNormalize();
		}
		function run() {
			var a = new Vector(5, 6, 7);
			var b = new Vector(1, 2, 3);
			var acc = 0;
			var prev = null;
			var distinct = 0;
			for (var i = 0; i < 48; i++) {
				var n = leak(a, b);
				acc += n.x + n.y + n.z;
				if (sink.last !== prev) distinct++;
				prev = sink.last;
			}
			return acc + "|" + sink.count + "|" + distinct + "|" +
				sink.last.x + "," + sink.last.y + "," + sink.last.z + "|" +
				(sink.last instanceof Vector) + "|" + Object.keys(sink.last).join("");
		}
		run();
	`

	_, st := evalDiffParity(t, script, "escape_nested_leak.js")
	assert.Positive(t, st.SpeculatedFunctions)
}

// TestSpeculateDeadCtorElisionParity covers RayTrace's Color.prototype.blend,
// whose `var result = new Color(0,0,0);` is overwritten before any read, plus
// guard misses that must run the real (now observable) constructor.
func TestSpeculateDeadCtorElisionParity(t *testing.T) {
	const script = `
		var Class = {
			create: function () {
				return function () {
					this.initialize.apply(this, arguments);
				};
			}
		};
		var Flog = { RayTracer: {} };
		Flog.RayTracer.Color = Class.create();
		Flog.RayTracer.Color.prototype = {
			red: 0.0,
			green: 0.0,
			blue: 0.0,
			initialize: function (red, green, blue) {
				if (!red) red = 0.0;
				if (!green) green = 0.0;
				if (!blue) blue = 0.0;
				this.red = red;
				this.green = green;
				this.blue = blue;
			},
			add: function (c1, c2) {
				var result = new Flog.RayTracer.Color(0, 0, 0);
				result.red = c1.red + c2.red;
				result.green = c1.green + c2.green;
				result.blue = c1.blue + c2.blue;
				return result;
			},
			multiplyScalar: function (c1, f) {
				var result = new Flog.RayTracer.Color(0, 0, 0);
				result.red = c1.red * f;
				result.green = c1.green * f;
				result.blue = c1.blue * f;
				return result;
			},
			blend: function (c1, c2, w) {
				var result = new Flog.RayTracer.Color(0, 0, 0);
				result = Flog.RayTracer.Color.prototype.add(
					Flog.RayTracer.Color.prototype.multiplyScalar(c1, 1 - w),
					Flog.RayTracer.Color.prototype.multiplyScalar(c2, w)
				);
				return result;
			}
		};
		var Color = Flog.RayTracer.Color;

		function dropped(c, k) {
			new Color(k, c.green, k);
			return c.red + k;
		}

		function fmt(c) {
			return c.red.toFixed(6) + "," + c.green.toFixed(6) + "," + c.blue.toFixed(6);
		}

		function run() {
			var c1 = new Color(0.2, 0.4, 0.6);
			var c2 = new Color(0.9, 0.1, 0.5);
			var out = [];
			var acc = 0;
			for (var i = 0; i < 64; i++) {
				var r = Color.prototype.blend(c1, c2, (i % 7) / 7);
				acc += r.red + r.green + r.blue + dropped(c1, i);
			}
			out.push(acc.toFixed(9));

			// 1. Side-effecting initialize: the dead allocation is no longer
			// elidable and its side effect must be observed exactly once per call.
			var origInit = Color.prototype.initialize;
			var inits = 0;
			Color.prototype.initialize = function (r, g, b) {
				inits++;
				origInit.call(this, r, g, b);
			};
			out.push(fmt(Color.prototype.blend(c1, c2, 0.25)) + "|" + inits);
			out.push(dropped(c1, 3) + "|" + inits);
			Color.prototype.initialize = origInit;
			out.push(fmt(Color.prototype.blend(c1, c2, 0.5)));

			// 2. Prototype setter for a template field must run.
			var sets = 0;
			Object.defineProperty(Color.prototype, "blue", {
				set: function (v) { sets++; },
				get: function () { return -1; },
				configurable: true
			});
			out.push(dropped(c2, 5) + "|" + sets);
			delete Color.prototype.blue;
			Color.prototype.blue = 0.0;

			// 3. Throwing constructor replacement keeps the exact exception.
			var saved = Flog.RayTracer.Color;
			Flog.RayTracer.Color = function () { throw new RangeError("boom-ctor"); };
			try {
				saved.prototype.blend(c1, c2, 0.5);
				out.push("no-throw");
			} catch (e) {
				out.push(e.name + ":" + e.message);
			}
			Flog.RayTracer.Color = saved;
			out.push(fmt(Color.prototype.blend(c1, c2, 0.75)));
			return out.join("\n");
		}
		run();
	`

	before := aot.SpecEscapeStats()
	_, st := evalDiffParity(t, script, "dead_ctor.js")
	elided := aot.SpecEscapeStats().DeadCtorsElided - before.DeadCtorsElided
	t.Logf("DeadCtor: Speculated=%d Inlined=%d Elided=%d", st.SpeculatedFunctions, st.InlinedCallSites, elided)
	assert.Positive(t, st.SpeculatedFunctions)
	pendingO2(t, o2Escape).GreaterOrEqual(elided, int64(2),
		"blend's overwritten `new Color(0,0,0)` and the dropped `new Color(...)` must be elided")
}
