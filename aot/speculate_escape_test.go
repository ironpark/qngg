package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func evalDiffParity(t *testing.T, script string, filename string) (string, aot.BaselineStats) {
	t.Helper()

	ctx := context.Background()

	// Reference QuickJS interpreter.
	rtInterp, err := qngg.New()
	require.NoError(t, err)
	defer rtInterp.Close()

	vi, err := rtInterp.Eval(ctx, script, qngg.WithFilename(filename))
	require.NoError(t, err)

	want := vi.String()
	vi.Free()

	// Baseline AOT + Tier 1.5 Speculative.
	rtAOT, err := qngg.New()
	require.NoError(t, err)
	defer rtAOT.Close()

	va, binding, err := aot.EvalBaseline(ctx, rtAOT, script, aot.BaselineConfig{
		Filename:           filename,
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)

	got := va.String()
	va.Free()

	st := binding.Stats()

	require.NoError(t, binding.Close())
	assert.Equal(t, want, got, "Tier 1.5 AOT must match QuickJS interpreter bit-for-bit")

	return got, st
}

func TestSpeculateEscapeColorAndVectorRayTraceParity(t *testing.T) {
	const script = `
		var Class = {
			create: function () {
				return function () {
					this.initialize.apply(this, arguments);
				};
			}
		};

		var Vector = Class.create();
		Vector.prototype = {
			x: 0.0,
			y: 0.0,
			z: 0.0,
			initialize: function (x, y, z) {
				this.x = (x ? x : 0);
				this.y = (y ? y : 0);
				this.z = (z ? z : 0);
			},
			dot: function (w) {
				return this.x * w.x + this.y * w.y + this.z * w.z;
			},
			cross: function (w) {
				return new Vector(
					-this.z * w.y + this.y * w.z,
					 this.z * w.x - this.x * w.z,
					-this.y * w.x + this.x * w.y
				);
			},
			add: function (v, w) {
				return new Vector(w.x + v.x, w.y + v.y, w.z + v.z);
			},
			subtract: function (v, w) {
				if (!w || !v) throw new TypeError("missing vector");
				return new Vector(v.x - w.x, v.y - w.y, v.z - w.z);
			},
			multiplyScalar: function (v, w) {
				return new Vector(v.x * w, v.y * w, v.z * w);
			}
		};

		var Color = Class.create();
		Color.prototype = {
			red: 0.0,
			green: 0.0,
			blue: 0.0,
			initialize: function (r, g, b) {
				if (!r) r = 0.0;
				if (!g) g = 0.0;
				if (!b) b = 0.0;
				this.red = r;
				this.green = g;
				this.blue = b;
			},
			add: function (c1, c2) {
				var result = new Color(0, 0, 0);
				result.red = c1.red + c2.red;
				result.green = c1.green + c2.green;
				result.blue = c1.blue + c2.blue;
				return result;
			},
			subtract: function (c1, c2) {
				var result = new Color(0, 0, 0);
				result.red = c1.red - c2.red;
				result.green = c1.green - c2.green;
				result.blue = c1.blue - c2.blue;
				return result;
			},
			multiply: function (c1, c2) {
				var result = new Color(0, 0, 0);
				result.red = c1.red * c2.red;
				result.green = c1.green * c2.green;
				result.blue = c1.blue * c2.blue;
				return result;
			},
			multiplyScalar: function (c1, f) {
				var result = new Color(0, 0, 0);
				result.red = c1.red * f;
				result.green = c1.green * f;
				result.blue = c1.blue * f;
				return result;
			},
			addScalar: function (c1, s) {
				var result = new Color(0, 0, 0);
				result.red = c1.red + s;
				result.green = c1.green + s;
				result.blue = c1.blue + s;
				result.limit();
				return result;
			},
			limit: function () {
				this.red = (this.red > 0.0) ? ((this.red > 1.0) ? 1.0 : this.red) : 0.0;
				this.green = (this.green > 0.0) ? ((this.green > 1.0) ? 1.0 : this.green) : 0.0;
				this.blue = (this.blue > 0.0) ? ((this.blue > 1.0) ? 1.0 : this.blue) : 0.0;
			}
		};

		function shadeStep(rayPos, rayDir, center, c1, c2, scale) {
			// Sphere.intersect-style multi-use dst + chained Vector math.
			var dst = Vector.prototype.subtract(rayPos, center);
			var B = dst.dot(rayDir);
			var C = dst.dot(dst);
			var moved = Vector.prototype.add(
				rayPos,
				Vector.prototype.multiplyScalar(rayDir, B * 0.25)
			);
			var cr = moved.cross(rayDir);

			// Engine.rayTrace-style chained Color math + addScalar + limit.
			var col = Color.prototype.add(
				c1,
				Color.prototype.multiply(
					c2,
					Color.prototype.multiplyScalar(c1, scale)
				)
			);
			var clamped = Color.prototype.addScalar(col, 0.35);
			var diff = Color.prototype.subtract(clamped, c2);
			diff.limit();

			return B + C + cr.x + cr.y + cr.z + clamped.red + clamped.green + clamped.blue +
				diff.red + diff.green + diff.blue;
		}

		function run() {
			var p = new Vector(1.25, -2.5, 3.75);
			var dir = new Vector(0.5, 0.25, -0.75);
			var center = new Vector(-0.5, 1.0, 2.0);
			var c1 = new Color(0.2, 0.6, 0.9);
			var c2 = new Color(0.5, 0.4, 0.1);
			var acc = 0;
			for (var i = 0; i < 40; i++) {
				acc += shadeStep(p, dir, center, c1, c2, 0.5 + (i % 5) * 0.1);
			}
			// Edge case: Color.limit() with NaN, -0.0, negative, >1.0, and non-numeric bailout.
			var edge = new Color(-0.5, 2.5, 0.5);
			edge.red = NaN;
			edge.limit();
			var strColor = new Color(0.2, 0.3, 0.4);
			strColor.green = "0.75";
			strColor.limit();
			return acc.toFixed(6) + "|" + edge.red + "," + edge.green + "," + edge.blue +
				"|" + strColor.red + "," + strColor.green + "," + strColor.blue;
		}
		run();
	`

	_, st := evalDiffParity(t, script, "escape_raytrace.js")
	assert.Positive(t, st.SpeculatedFunctions, "hot shadeStep must upgrade to Tier 1.5")
	assert.GreaterOrEqual(t, st.InlinedCallSites, 8,
		"Vector (subtract/dot/add/multiplyScalar/cross) AND Color (add/multiply/multiplyScalar/addScalar/subtract/limit) must inline")
}

func TestSpeculateEscapeBailoutAndInvalidationParity(t *testing.T) {
	const script = `
		var Class = {
			create: function () {
				return function () {
					this.initialize.apply(this, arguments);
				};
			}
		};

		var Vec = Class.create();
		Vec.prototype = {
			x: 0.0,
			y: 0.0,
			z: 0.0,
			initialize: function (x, y, z) {
				this.x = (x ? x : 0);
				this.y = (y ? y : 0);
				this.z = (z ? z : 0);
			},
			add: function (v, w) {
				return new Vec(v.x + w.x, v.y + w.y, v.z + w.z);
			},
			dot: function (w) {
				return this.x * w.x + this.y * w.y + this.z * w.z;
			}
		};

		var Color = Class.create();
		Color.prototype = {
			red: 0.0,
			green: 0.0,
			initialize: function (r, g) {
				if (!r) r = 0.0;
				if (!g) g = 0.0;
				this.red = r;
				this.green = g;
			},
			add: function (c1, c2) {
				var r = new Color(0, 0);
				r.red = c1.red + c2.red;
				r.green = c1.green + c2.green;
				return r;
			}
		};

		function stepVec(a, b, c) {
			var d = Vec.prototype.add(a, b);
			return d.dot(c);
		}

		function stepColor(c1, c2) {
			var r = Color.prototype.add(c1, c2);
			return r.red + r.green;
		}

		function run() {
			var a = new Vec(1, 2, 3);
			var b = new Vec(4, 5, 6);
			var c = new Vec(0.5, 1.5, 2.5);
			var c1 = new Color(0.25, 0.5);
			var c2 = new Color(0.5, 0.25);

			var warm = 0;
			for (var i = 0; i < 30; i++) {
				warm += stepVec(a, b, c) + stepColor(c1, c2);
			}

			// 1. Proxy argument must cleanly bail out and invoke traps.
			var trapHits = 0;
			var pProxy = new Proxy(b, {
				get: function (target, prop) {
					trapHits++;
					return target[prop];
				}
			});
			var proxyRes = stepVec(a, pProxy, c);

			// 2. Non-numeric string field in Color.add must cleanly bail out to string concat.
			var strRes = stepColor({ red: "R:", green: "G:" }, { red: 1, green: 2 });

			// 3. In-place Vec.prototype.initialize overwrite must take effect immediately.
			var origInit = Vec.prototype.initialize;
			Vec.prototype.initialize = function (x, y, z) {
				this.x = x * 10;
				this.y = y * 10;
				this.z = z * 10;
			};
			var afterInit = stepVec(a, b, c);
			Vec.prototype.initialize = origInit;

			// 4. Prototype setter on Color.prototype.red must be invoked.
			var setterSum = 0;
			Object.defineProperty(Color.prototype, "red", {
				set: function (v) { setterSum += v * 100; },
				get: function () { return 0; },
				configurable: true
			});
			stepColor(c1, c2);

			// 5. Monkey-patched Vec constructor throwing must preserve exact Error.stack.
			var origVec = Vec;
			Vec = function boomVec() {
				throw new RangeError("patched-ctor");
			};
			Vec.prototype = origVec.prototype;
			var errOut = "";
			try {
				stepVec(a, b, c);
			} catch (e) {
				errOut = e.name + "|" + e.message + "|" + String(e.stack).trim();
			}
			Vec = origVec;

			// 6. Dynamic eval mutation of prototype method.
			eval("Vec.prototype.dot = function (w) { return this.x + w.x; };");
			var afterEval = stepVec(a, b, c);

			return warm + "|" + trapHits + "|" + proxyRes + "|" + strRes + "|" +
				afterInit + "|" + setterSum + "|" + errOut + "|" + afterEval;
		}
		run();
	`

	got, st := evalDiffParity(t, script, "escape_invalidation.js")
	assert.Positive(t, st.SpeculatedFunctions)
	assert.Contains(t, got, "RangeError|patched-ctor|")
	assert.Contains(t, got, "boomVec")
}

func TestSpeculateEscapeRefcountedFieldsEscapingAndGCParity(t *testing.T) {
	ctx := context.Background()

	const script = `
		function Pair(a, b) {
			this.a = a;
			this.b = b;
		}
		Pair.prototype = {
			make: function (x, y) {
				var r = new Pair(null, null);
				r.a = x;
				r.b = y;
				return r;
			},
			first: function () {
				return this.a;
			}
		};

		function nonEscapingRC(prefix, idx) {
			var p = Pair.prototype.make(prefix + ":" + idx, { nested: idx * 2 });
			return p.first();
		}

		function escapingRC(prefix, idx, sink) {
			var p = Pair.prototype.make(prefix + ":" + idx, { nested: idx * 3 });
			sink.push(p);
			return p;
		}

		function run() {
			var out = [];
			var sink = [];
			for (var i = 0; i < 30; i++) {
				out.push(nonEscapingRC("k", i));
				var e = escapingRC("e", i, sink);
				if (!(e instanceof Pair)) throw new Error("instanceof failed");
			}
			// Verify distinct object identities on escaping path.
			if (sink[0] === sink[1]) throw new Error("alias bug");
			return out[0] + "|" + out[29] + "|" + sink[29].a + "|" + sink[29].b.nested + "|" + sink.length;
		}
		run();
	`

	_, _ = evalDiffParity(t, script, "escape_rc.js")

	// Also verify GC + Snapshot/Restore stability after running AOT workload.
	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "escape_rc_gc.js",
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	assert.Equal(t, "k:0|k:29|e:29|87|30", v.String())
	v.Free()

	rt.GC()
	snap, err := rt.Snapshot()
	require.NoError(t, err)
	require.NotEmpty(t, snap)
	require.NoError(t, binding.Close())

	rt2, err := qngg.New()
	require.NoError(t, err)
	defer rt2.Close()
	require.NoError(t, rt2.Restore(snap))

	v2, err := rt2.Eval(ctx, `run();`, qngg.WithFilename("post_restore.js"))
	require.NoError(t, err)
	assert.Equal(t, "k:0|k:29|e:29|87|30", v2.String())
	v2.Free()
}
