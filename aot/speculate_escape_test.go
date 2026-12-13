package aot_test

import (
	"context"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func evalDiffParity(t *testing.T, script string, filename string) (string, aot.BaselineStats) {
	t.Helper()

	return evalDiffParityThreshold(t, script, filename, 8)
}

func evalDiffParityThreshold(
	t *testing.T,
	script string,
	filename string,
	threshold uint32,
) (string, aot.BaselineStats) {
	t.Helper()

	ctx := context.Background()

	// Reference QuickJS interpreter (with leak check).
	rtInterp, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	vi, err := rtInterp.Eval(ctx, script, qngg.WithFilename(filename))
	require.NoError(t, err)

	want := vi.String()
	vi.Free()
	require.NoError(t, rtInterp.Close(), "interpreter leak check")

	// Baseline AOT + Tier 1.5 Speculative (with leak check).
	rtAOT, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	va, binding, err := aot.EvalBaseline(ctx, rtAOT, script, aot.BaselineConfig{
		Filename:           filename,
		NonStrict:          true,
		SpeculateThreshold: threshold,
	})
	require.NoError(t, err)

	got := va.String()
	va.Free()

	st := binding.Stats()

	require.NoError(t, binding.Close())
	require.NoError(t, rtAOT.Close(), "Tier 1.5 AOT leak check must report zero leaks")
	assert.Equal(t, want, got, "Tier 1.5 AOT must match QuickJS interpreter bit-for-bit")

	return got, st
}

// TestSpeculateEscapeRayTraceVerifyAll runs the RayTrace parity test with a
// verify after every pass. The checkpoint check walked back from a caller's
// deopt into an inlined callee's op that had the same pc number.
func TestSpeculateEscapeRayTraceVerifyAll(t *testing.T) {
	t.Setenv("QNGG_MIR_VERIFY", "all")
	TestSpeculateEscapeColorAndVectorRayTraceParity(t)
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

	before := aot.SpecEscapeStats()
	_, st := evalDiffParity(t, script, "escape_raytrace.js")
	after := aot.SpecEscapeStats()
	t.Logf("RayTraceParity: Speculated=%d Inlined=%d Virtualized=%d ModulesNoCtor=%d",
		st.SpeculatedFunctions, st.InlinedCallSites,
		after.VirtualizedObjects-before.VirtualizedObjects,
		after.ModulesWithoutCtorImport-before.ModulesWithoutCtorImport)
	assert.Positive(t, st.SpeculatedFunctions, "hot shadeStep must upgrade to Tier 1.5")
	pendingO2(t, o2Escape).GreaterOrEqual(st.InlinedCallSites, 8,
		"Vector (subtract/dot/add/multiplyScalar/cross) AND Color (add/multiply/multiplyScalar/addScalar/subtract/limit) must inline")
	pendingO2(t, o2Escape).Positive(after.VirtualizedObjects-before.VirtualizedObjects,
		"Tier 1.5 escape analysis must scalar-replace virtual Vector/Color objects in production")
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

	before := aot.SpecEscapeStats()
	got, st := evalDiffParity(t, script, "escape_invalidation.js")
	after := aot.SpecEscapeStats()
	t.Logf("InvalidationParity: Speculated=%d Inlined=%d Virtualized=%d ModulesNoCtor=%d",
		st.SpeculatedFunctions, st.InlinedCallSites,
		after.VirtualizedObjects-before.VirtualizedObjects,
		after.ModulesWithoutCtorImport-before.ModulesWithoutCtorImport)
	assert.Positive(t, st.SpeculatedFunctions)
	pendingO2(t, o2Escape).Positive(after.VirtualizedObjects-before.VirtualizedObjects,
		"stepVec and stepColor must scalar-replace virtual objects")
	assert.Positive(t, after.ModulesWithoutCtorImport-before.ModulesWithoutCtorImport,
		"stepColor fused return tail must eliminate qjs_rt_call_ctor import")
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

	before := aot.SpecEscapeStats()
	_, _ = evalDiffParity(t, script, "escape_rc.js")
	after := aot.SpecEscapeStats()
	pendingO2(t, o2Escape).Positive(after.VirtualizedObjects-before.VirtualizedObjects,
		"nonEscapingRC must scalar-replace virtual Pair with refcounted fields")

	// Also verify GC + Snapshot/Restore stability after running AOT workload.
	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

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
	require.NoError(t, rt.Close(), "AOT runtime before snapshot must have zero leaks")

	rt2, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	require.NoError(t, rt2.Restore(snap))

	v2, err := rt2.Eval(ctx, `run();`, qngg.WithFilename("post_restore.js"))
	require.NoError(t, err)
	assert.Equal(t, "k:0|k:29|e:29|87|30", v2.String())
	v2.Free()
	require.NoError(t, rt2.Close(), "restored runtime must have zero leaks")
}

func TestSpeculateEscapeDirectCtorNonEscapingAndEscaping(t *testing.T) {
	const script = `
		function Point(x, y) {
			this.x = x;
			this.y = y;
		}
		Point.prototype = {
			constructor: Point,
			add: function (a, b) {
				return new Point(a.x + b.x, a.y + b.y);
			},
			sub: function (a, b) {
				return new Point(a.x - b.x, a.y - b.y);
			},
			dot: function (w) {
				return this.x * w.x + this.y * w.y;
			}
		};

		function chainedDot(a, b, c) {
			return Point.prototype.add(a, b).dot(c);
		}

		function immediateGetX(a, b) {
			return Point.prototype.add(a, b).x;
		}

		function deadDrop(a, b) {
			Point.prototype.add(a, b);
			return a.x + b.y;
		}

		function fusedTail(a, b) {
			var d = Point.prototype.sub(a, b);
			return d.x * d.x + d.y * d.y;
		}

		function multiUseSelfAlias(a, b, c) {
			var d = Point.prototype.sub(a, b);
			return d.dot(c) + d.dot(d);
		}

		function escapingPoint(a, b, sink) {
			var p = Point.prototype.add(a, b);
			sink.push(p);
			return p;
		}

		function run() {
			var a = new Point(3.5, -1.25);
			var b = new Point(-0.5, 4.75);
			var c = new Point(2.0, 0.5);
			var acc = 0;
			var sink = [];
			for (var i = 0; i < 40; i++) {
				acc += chainedDot(a, b, c);
				acc += immediateGetX(a, b);
				acc += deadDrop(a, b);
				acc += fusedTail(a, b);
				acc += multiUseSelfAlias(a, b, c);
				var ep = escapingPoint(a, b, sink);
				if (!(ep instanceof Point)) throw new Error("escaped Point lost prototype");
			}
			if (sink[0] === sink[1]) throw new Error("escaped Point alias bug");
			return acc.toFixed(6) + "|" + sink.length + "|" + sink[39].x + "," + sink[39].y;
		}
		run();
	`

	before := aot.SpecEscapeStats()
	_, st := evalDiffParity(t, script, "escape_direct_ctor.js")
	after := aot.SpecEscapeStats()

	assert.Positive(t, st.SpeculatedFunctions)
	pendingO2(t, o2Escape).GreaterOrEqual(after.VirtualizedObjects-before.VirtualizedObjects, int64(5),
		"direct Point constructor must virtualize chainedDot, immediateGetX, deadDrop, fusedTail, and multiUseSelfAlias")
	assert.GreaterOrEqual(t, after.ModulesWithoutCtorImport-before.ModulesWithoutCtorImport, int64(3),
		"immediateGetX, deadDrop, and fusedTail must eliminate qjs_rt_call_ctor import completely")
}

func TestSpeculateEscapeDeoptAndMaterializationEdgeCases(t *testing.T) {
	t.Run("DelegatedGuardsAndProtoMutationAndMaterialization", func(t *testing.T) {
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
				blue: 0.0,
				initialize: function (r, g, b) {
					if (!r) r = 0.0;
					if (!g) g = 0.0;
					if (!b) b = 0.0;
					this.red = r;
					this.green = g;
					this.blue = b;
				},
				multiplyScalar: function (c, f) {
					var r = new Color(0, 0, 0);
					r.red = c.red * f;
					r.green = c.green * f;
					r.blue = c.blue * f;
					return r;
				},
				add: function (c1, c2) {
					var r = new Color(0, 0, 0);
					r.red = c1.red + c2.red;
					r.green = c1.green + c2.green;
					r.blue = c1.blue + c2.blue;
					return r;
				}
			};

			function Bare(x, y) {
				this.x = x;
				this.y = y;
			}
			Bare.prototype.make = function (a, b) {
				return new Bare(a.x + b.x, a.y + b.y);
			};

			function bareStep(a, b) {
				var p = Bare.prototype.make(a, b);
				return p.x + p.y;
			}

			function vecStep(a, b, c) {
				var d = Vec.prototype.add(a, b);
				return d.dot(c);
			}

			function colorChain(c1, c2, scale) {
				return Color.prototype.add(
					c1,
					Color.prototype.multiplyScalar(c2, scale)
				);
			}

			function run() {
				var a = new Vec(1, 2, 3);
				var b = new Vec(4, 5, 6);
				var c = new Vec(1, 1, 1);
				var ba = new Bare(1, 2);
				var bb = new Bare(3, 4);
				var c1 = new Color(0.25, 0.5, 0.75);
				var c2 = new Color(0.5, 0.25, 0.125);

				var warm = 0;
				for (var i = 0; i < 30; i++) {
					warm += vecStep(a, b, c) + bareStep(ba, bb);
					var cc = colorChain(c1, c2, 0.5);
					warm += cc.red + cc.green + cc.blue;
				}

				// 1. Overriding Function.prototype.apply must invalidate delegated guard.
				var origApply = Function.prototype.apply;
				var applyHits = 0;
				Function.prototype.apply = function (self, args) {
					applyHits++;
					return origApply.call(this, self, args);
				};
				var afterApply = vecStep(a, b, c);
				Function.prototype.apply = origApply;

				// 2. Adding own .apply on Vec.prototype.initialize must trip InitShapeID guard.
				var ownApplyHits = 0;
				Vec.prototype.initialize.apply = function (self, args) {
					ownApplyHits++;
					return origApply.call(this, self, args);
				};
				var afterOwnApply = vecStep(a, b, c);
				delete Vec.prototype.initialize.apply;

				// 3. Replacing Vec.prototype must trip ExpectedProto guard.
				var origProto = Vec.prototype;
				Vec.prototype = {
					initialize: function (x, y, z) {
						this.x = x + 100;
						this.y = y + 100;
						this.z = z + 100;
					},
					dot: origProto.dot,
					add: origProto.add
				};
				var afterProtoSwap = vecStep(a, b, c);
				Vec.prototype = origProto;

				// 4. Shape-patched Color materialization on consumer bailout must
				//    preserve -0.0 and NaN exactly (without Color.initialize falsy coercion!).
				var proxyHits = 0;
				var negZeroColor = new Color(1, 2, 3);
				negZeroColor.red = 1.0;
				negZeroColor.green = NaN;
				var pZero = new Proxy(new Color(0, 0, 0), {
					get: function (target, prop) {
						proxyHits++;
						return prop === "red" ? -0.0 : target[prop];
					}
				});
				var matRes = colorChain(pZero, negZeroColor, -0.0);
				var isNegZero = Object.is(matRes.red, -0.0);
				var isNaNGreen = Number.isNaN(matRes.green);

				// 5. Installing a throwing setter on Object.prototype.x must trip proto_epoch
				//    for Bare (whose prototype does not shadow x) and throw the exact setter error.
				var setterErr = "";
				Object.defineProperty(Object.prototype, "x", {
					set: function () { throw new TypeError("obj-proto-x-setter"); },
					get: function () { return 0; },
					configurable: true
				});
				try {
					bareStep(ba, bb);
				} catch (e) {
					setterErr = e.name + ":" + e.message;
				}
				delete Object.prototype.x;

				return [
					warm.toFixed(4),
					applyHits, afterApply,
					ownApplyHits, afterOwnApply,
					afterProtoSwap,
					proxyHits, isNegZero, isNaNGreen,
					setterErr
				].join("|");
			}
			run();
		`

		before := aot.SpecEscapeStats()
		got, st := evalDiffParity(t, script, "escape_edge_deopt.js")
		after := aot.SpecEscapeStats()
		assert.Positive(t, st.SpeculatedFunctions)
		pendingO2(t, o2Escape).Positive(after.VirtualizedObjects - before.VirtualizedObjects)
		assert.Contains(t, got, "TypeError:obj-proto-x-setter")
		assert.Contains(t, got, "|true|true|")
	})

	t.Run("MonkeyPatchedApplyToBuiltinCFunctionBeforeEval", func(t *testing.T) {
		ctx := context.Background()

		const setup = `Function.prototype.apply = Math.min;`
		const script = `
			var Class = {
				create: function () {
					return function () {
						this.initialize.apply(this, arguments);
					};
				}
			};
			var Box = Class.create();
			Box.prototype = {
				v: 0,
				initialize: function (v) { this.v = v; },
				make: function (v) { return new Box(v); }
			};
			function run() {
				var sum = 0;
				for (var i = 0; i < 20; i++) {
					var b = Box.prototype.make(i);
					sum += b.v;
				}
				return sum;
			}
			run();
		`

		rtInterp, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		v0, err := rtInterp.Eval(ctx, setup)
		require.NoError(t, err)
		v0.Free()
		vi, err := rtInterp.Eval(ctx, script, qngg.WithFilename("patched_apply.js"))
		require.NoError(t, err)
		want := vi.String()
		vi.Free()
		require.NoError(t, rtInterp.Close())

		rtAOT, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		v1, err := rtAOT.Eval(ctx, setup)
		require.NoError(t, err)
		v1.Free()
		va, binding, err := aot.EvalBaseline(ctx, rtAOT, script, aot.BaselineConfig{
			Filename:           "patched_apply.js",
			NonStrict:          true,
			SpeculateThreshold: 8,
		})
		require.NoError(t, err)
		got := va.String()
		va.Free()
		require.NoError(t, binding.Close())
		require.NoError(t, rtAOT.Close())

		// With Function.prototype.apply = Math.min, initialize never runs so b.v
		// stays 0 (from Box.prototype.v); AOT must match interpreter (0) and NOT
		// mistakenly treat Math.min as Function.prototype.apply!
		assert.Equal(t, "0", want)
		assert.Equal(t, want, got)
	})

	t.Run("CtorReassignedBeforeSpeculationSoundness", func(t *testing.T) {
		const script = `
			function Base(x) { this.x = x; }
			Base.prototype = {
				evalVal: function () { return this.x; }
			};
			function Sub(x) { this.x = x; }
			Sub.prototype = {
				evalVal: function () { return this.x * 100; }
			};
			var ActiveCtor = Base;
			function make(x) { return new ActiveCtor(x); }
			function runOne(x) {
				var o = make(x);
				return o.evalVal();
			}
			function run() {
				var sum = 0;
				for (var i = 0; i < 7; i++) sum += runOne(i);
				ActiveCtor = Sub;
				for (var i = 0; i < 20; i++) sum += runOne(i);
				return sum;
			}
			run();
		`

		_, _ = evalDiffParity(t, script, "escape_ctor_swap.js")
	})
}

func TestSpeculateEscapeAsyncRayTraceParity(t *testing.T) {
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
			x: 0.0, y: 0.0, z: 0.0,
			initialize: function (x, y, z) {
				this.x = (x ? x : 0);
				this.y = (y ? y : 0);
				this.z = (z ? z : 0);
			},
			dot: function (w) { return this.x * w.x + this.y * w.y + this.z * w.z; },
			add: function (v, w) { return new Vector(w.x + v.x, w.y + v.y, w.z + v.z); },
			subtract: function (v, w) {
				if (!w || !v) throw 'Vectors must be defined [' + v + ',' + w + ']';
				return new Vector(v.x - w.x, v.y - w.y, v.z - w.z);
			},
			multiplyScalar: function (v, w) { return new Vector(v.x * w, v.y * w, v.z * w); }
		};

		var Color = Class.create();
		Color.prototype = {
			red: 0.0, green: 0.0, blue: 0.0,
			initialize: function (r, g, b) {
				if (!r) r = 0.0;
				if (!g) g = 0.0;
				if (!b) b = 0.0;
				this.red = r;
				this.green = g;
				this.blue = b;
			},
			add: function (c1, c2) {
				var r = new Color(0, 0, 0);
				r.red = c1.red + c2.red;
				r.green = c1.green + c2.green;
				r.blue = c1.blue + c2.blue;
				return r;
			},
			multiply: function (c1, c2) {
				var r = new Color(0, 0, 0);
				r.red = c1.red * c2.red;
				r.green = c1.green * c2.green;
				r.blue = c1.blue * c2.blue;
				return r;
			},
			multiplyScalar: function (c1, f) {
				var r = new Color(0, 0, 0);
				r.red = c1.red * f;
				r.green = c1.green * f;
				r.blue = c1.blue * f;
				return r;
			},
			blend: function (c1, c2, w) {
				var r = Color.prototype.add(
					Color.prototype.multiplyScalar(c1, 1 - w),
					Color.prototype.multiplyScalar(c2, w)
				);
				return r;
			}
		};

		function tracePixel(screen, eq, up, vx, vy, c1, c2) {
			var pos = Vector.prototype.subtract(
				screen,
				Vector.prototype.subtract(
					Vector.prototype.multiplyScalar(eq, vx),
					Vector.prototype.multiplyScalar(up, vy)
				)
			);
			var col = Color.prototype.blend(c1, c2, 0.25);
			var lit = Color.prototype.add(
				col,
				Color.prototype.multiply(
					c1,
					Color.prototype.multiplyScalar(c2, 0.5)
				)
			);
			return pos.dot(eq) + lit.red + lit.green + lit.blue;
		}

		function run() {
			var screen = new Vector(0, 0, -10);
			var eq = new Vector(1, 0, 0);
			var up = new Vector(0, 1, 0);
			var c1 = new Color(0.2, 0.5, 0.8);
			var c2 = new Color(0.7, 0.3, 0.1);
			var acc = 0;
			for (var i = 0; i < 400; i++) {
				acc += tracePixel(screen, eq, up, (i % 10) * 0.1, (i % 7) * 0.1, c1, c2);
			}
			return acc.toFixed(6);
		}
		run();
	`

	ctx := context.Background()

	rtInterp, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	vi, err := rtInterp.Eval(ctx, script, qngg.WithFilename("escape_async_raytrace.js"))
	require.NoError(t, err)
	want := vi.String()
	vi.Free()
	require.NoError(t, rtInterp.Close())

	before := aot.SpecEscapeStats()

	rtAOT, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	// Threshold 32 (> syncSpeculateThresholdCutoff=16) exercises the full async
	// coalescing worker + verifyLiveTargets (both CtorBC and delegated InitBC).
	va, binding, err := aot.EvalBaseline(ctx, rtAOT, script, aot.BaselineConfig{
		Filename:           "escape_async_raytrace.js",
		NonStrict:          true,
		SpeculateThreshold: 32,
	})
	require.NoError(t, err)
	assert.Equal(t, want, va.String())
	va.Free()

	runFn, err := rtAOT.Get("run")
	require.NoError(t, err)

	// Drive calls until the background Cranelift worker finishes and installs
	// the verified Tier 1.5 caller slot with virtualized Vector/Color objects.
	for range 200 {
		r, err := runFn.Call(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, want, r.String())
		r.Free()

		if binding.Stats().SpeculatedFunctions > 0 &&
			aot.SpecEscapeStats().VirtualizedObjects > before.VirtualizedObjects {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	// Execute one more verified run on the installed Tier 1.5 functions.
	rPost, err := runFn.Call(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, want, rPost.String())
	rPost.Free()
	runFn.Free()

	st := binding.Stats()
	after := aot.SpecEscapeStats()

	require.NoError(t, binding.Close())
	require.NoError(t, rtAOT.Close(), "async Tier 1.5 AOT runtime must have zero leaks")

	assert.Positive(t, st.SpeculatedFunctions, "async Tier 1.5 batch must install on JS thread")
	pendingO2(t, o2Escape).Positive(after.VirtualizedObjects-before.VirtualizedObjects,
		"async Tier 1.5 path must verify delegated InitBC and virtualize Vector/Color")
}
