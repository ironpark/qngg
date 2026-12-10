package aot_test

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// protoEpochTiers runs a differential test on Tier 1 alone and with Tier 1.5
// speculation after a few calls.
var protoEpochTiers = []struct {
	name string
	cfg  aot.BaselineConfig
}{
	{"tier1", aot.BaselineConfig{NonStrict: true, DisableSpeculate: true}},
	{"tier1.5", aot.BaselineConfig{NonStrict: true, SpeculateThreshold: 4}},
}

func evalAOTConfigString(t *testing.T, script string, cfg aot.BaselineConfig) string {
	t.Helper()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	cfg.Filename = "proto_epoch.js"
	v, binding, err := aot.EvalBaseline(ctx, rt, script, cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, binding.Close()) }()

	res := v.String()
	v.Free()

	return res
}

// TestProtoICInvalidationDifferential mutates prototypes, and frees and
// reallocates prototype objects and functions, after property, call and
// constructor caches have recorded them, and checks every result against the
// interpreter. Freeing a function only bumps proto_epoch when a cache pinned
// that very object, so these cover the address reuse (ABA) cases the epoch no
// longer guards: a recycled function or prototype must never hit an entry of
// the freed one.
func TestProtoICInvalidationDifferential(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "ProtoMutationsAfterCaching",
			src: `
				function A() {}
				A.prototype.m = function() { return "A" + this.v; };
				A.prototype.k = 1;
				function B(v) { this.v = v; }
				B.prototype = Object.create(A.prototype);
				function getM(o) { return o.m(); }
				function getK(o) { return o.k; }
				function snap(o) { return getM(o) + ":" + getK(o); }
				var out = [];
				var b = new B(5);
				for (var i = 0; i < 30; i++) out.push(snap(b));
				// add a shadowing property on the intermediate prototype
				B.prototype.k = 2;
				B.prototype.m = function() { return "B" + this.v; };
				for (var i = 0; i < 10; i++) out.push(snap(b));
				// delete it again
				delete B.prototype.k;
				delete B.prototype.m;
				for (var i = 0; i < 10; i++) out.push(snap(b));
				// redefine on the holder: data -> accessor -> data
				Object.defineProperty(A.prototype, "k", { configurable: true, get: function() { return this.v * 100; } });
				for (var i = 0; i < 10; i++) out.push(snap(b));
				Object.defineProperty(A.prototype, "k", { configurable: true, writable: true, value: 7 });
				for (var i = 0; i < 10; i++) out.push(snap(b));
				// shadow on the receiver itself
				b.k = 9;
				for (var i = 0; i < 10; i++) out.push(snap(b));
				delete b.k;
				// setPrototypeOf on an intermediate prototype and on the receiver
				var alt = { m: function() { return "alt" + this.v; }, k: 3 };
				Object.setPrototypeOf(B.prototype, alt);
				for (var i = 0; i < 10; i++) out.push(snap(b));
				Object.setPrototypeOf(b, A.prototype);
				for (var i = 0; i < 10; i++) out.push(snap(b));
				// replace a method value in place
				A.prototype.m = function() { return "A2" + this.v; };
				for (var i = 0; i < 10; i++) out.push(snap(b));
				out.join(",");
			`,
		},
		{
			name: "FreedAndReallocatedPrototypes",
			src: `
				function read(o) { return o.x; }
				function call(o) { return o.f(); }
				var out = [];
				for (var round = 0; round < 60; round++) {
					// A short-lived prototype, read through a cached prototype hit,
					// then dropped together with its instances.
					var proto;
					if (round % 3 === 0) {
						proto = { x: round, f: function() { return "a" + this.y; } };
					} else if (round % 3 === 1) {
						proto = { f: function() { return "b" + this.y; }, x: -round };
					} else {
						proto = Object.create({ x: "deep" + round, f: function() { return "c" + this.y; } });
					}
					var objs = [];
					for (var i = 0; i < 4; i++) {
						var o = Object.create(proto);
						o.y = i;
						objs.push(o);
					}
					var s = "";
					for (var j = 0; j < 8; j++) {
						for (var i = 0; i < objs.length; i++) s += read(objs[i]) + call(objs[i]);
					}
					out.push(s);
					proto = null;
					objs = null;
				}
				out.join("|");
			`,
		},
		{
			name: "AccessorDataSwitchOnPrototype",
			src: `
				var P = { get v() { return "get"; } };
				function rd(o) { return o.v; }
				var o = Object.create(P);
				var out = [];
				for (var r = 0; r < 6; r++) {
					for (var i = 0; i < 12; i++) out.push(rd(o));
					if (r % 2 === 0) {
						Object.defineProperty(P, "v", { configurable: true, writable: true, value: "data" + r });
					} else {
						Object.defineProperty(P, "v", { configurable: true, get: function() { return "acc" + r; } });
					}
				}
				out.join(",");
			`,
		},
		{
			name: "CallICClosureChurnAndReuse",
			src: `
				function apply(fn, x) { return fn(x); }
				function each(arr, fn) { var s = 0; for (var i = 0; i < arr.length; i++) s += fn(arr[i]); return s; }
				var out = [];
				var arr = [1, 2, 3, 4];
				for (var round = 0; round < 80; round++) {
					// A closure created per round and called through call ICs,
					// then freed; the next round's closure, possibly at the same
					// address, may run a different function.
					var k = round;
					var f;
					switch (round % 4) {
					case 0: f = function(x) { return x + k; }; break;
					case 1: f = function(x) { return x * k; }; break;
					case 2: f = function(x) { return "s" + x + k; }; break;
					default: f = function(x) { return -x - k; }; break;
					}
					var s = 0;
					for (var i = 0; i < 6; i++) s += apply(f, i);
					out.push(s, each(arr, f));
					f = null;
				}
				// A stable function at a site that also saw churning closures.
				function stable(x) { return x * 3; }
				for (var i = 0; i < 20; i++) out.push(apply(stable, i));
				out.join(",");
			`,
		},
		{
			name: "ConstructorCacheFunctionReuse",
			src: `
				function make(kind) {
					if (kind === 0) return function(a, b) { this.a = a; this.b = b; };
					if (kind === 1) return function(a, b) { this.b = b; this.a = a; this.c = 1; };
					return function(a) { this.z = a; };
				}
				var Ctor;
				function build(i) { return new Ctor(i, i + 1); }
				var shared = { tag: "shared" };
				var out = [];
				for (var round = 0; round < 60; round++) {
					// A constructor cached by Tier 1.5 constructor inlining and the
					// constructor cache, then freed; the next one may be
					// allocated at its address, with the same prototype object
					// from the second half on.
					Ctor = make(round % 3);
					if (round >= 30) Ctor.prototype = shared;
					var s = "";
					for (var i = 0; i < 8; i++) {
						var o = build(i);
						s += JSON.stringify(o) + (o.tag || "");
					}
					out.push(s);
				}
				out.join("|");
			`,
		},
		{
			name: "PrototypeMethodFunctionsReallocated",
			src: `
				function Base() {}
				function callM(o, x) { return o.m(x); }
				var out = [];
				for (var round = 0; round < 40; round++) {
					// The holder stays, its method function is replaced and the
					// old one freed: a cached or speculated method must not
					// survive in a new function at the same address.
					Base.prototype.m = round % 2 === 0
						? function(x) { return x + round; }
						: function(x) { return x * round; };
					var o = new Base();
					var s = 0;
					for (var i = 0; i < 8; i++) s += callM(o, i);
					out.push(s);
				}
				out.join(",");
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			want := evalInterpString(t, tc.src)

			for _, tier := range protoEpochTiers {
				got := evalAOTConfigString(t, tc.src, tier.cfg)
				assert.Equal(t, want, got, tier.name)
			}
		})
	}
}

// closureChurnScript models the patterns that used to bump proto_epoch
// tens of thousands of times per Web Tooling iteration: CoffeeScript's
// traverseChildren (a closure created per call and passed to eachChild, which
// calls it at a standalone call site), helper closures defined per call of a
// callback (CoffeeScript's Rewriter), and Jison's addDataToNode(...)(node).
const closureChurnScript = `
	function Node(v, kids) { this.v = v; this.kids = kids; }
	Node.prototype.eachChild = function(func) {
		for (var i = 0; i < this.kids.length; i++) {
			if (func(this.kids[i]) === false) return this;
		}
		return this;
	};
	Node.prototype.traverse = function(func) {
		return this.eachChild(function(child) {
			func(child);
			return child.traverse(func);
		});
	};
	Node.prototype.sum = function() { return this.v; };
	function addData(tag) {
		return function(obj) { obj.tag = tag; return obj; };
	}
	function tree(depth) {
		var kids = [];
		if (depth > 0) for (var i = 0; i < 3; i++) kids.push(tree(depth - 1));
		return addData("d" + depth)(new Node(depth, kids));
	}
	function scan(tokens, cb) {
		var n = 0;
		for (var i = 0; i < tokens.length; i++) n += cb(tokens[i], i);
		return n;
	}
	function work() {
		var t = tree(4);
		var total = 0;
		t.traverse(function(n) { total += n.sum(); });
		total += scan([1, 2, 3, 4, 5, 6, 7, 8], function(tok, i) {
			var isOdd = function() { return tok % 2 === 1; };
			var plus = function(x) { return x + i; };
			return isOdd() ? plus(tok) : 0;
		});
		return total;
	}
`

// TestProtoEpochStableUnderClosureChurn checks that closures created per call
// and called through call ICs no longer bump proto_epoch, which invalidated
// every prototype inline cache of the runtime (and deoptimized Tier 1.5 code)
// each time one was freed.
func TestProtoEpochStableUnderClosureChurn(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	v, binding, err := aot.EvalBaseline(ctx, rt, closureChurnScript, aot.BaselineConfig{
		Filename:           "closure_churn.js",
		NonStrict:          true,
		SpeculateThreshold: 4,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)
	cp, ok := host.(aotbridge.ContextProvider)
	require.True(t, ok, "host should implement ContextProvider")
	abi, err := host.ABIOffsets()
	require.NoError(t, err)
	require.NotZero(t, abi.RuntimeProtoEpoch)

	readU32 := func(addr uint32) uint32 {
		b, err := host.Memory().Read(addr, 4)
		require.NoError(t, err)

		return binary.LittleEndian.Uint32(b)
	}
	rtPtr := readU32(cp.ContextPtr() + abi.CtxRuntime)
	require.NotZero(t, rtPtr)
	epoch := func() uint32 { return readU32(rtPtr + abi.RuntimeProtoEpoch) }

	work, err := rt.Get("work")
	require.NoError(t, err)
	defer work.Free()

	call := func() string {
		r, err := work.Call(ctx, nil)
		require.NoError(t, err)
		defer r.Free()

		return r.String()
	}

	// Warm up: tier up, record call ICs, speculate.
	first := call()
	for range 20 {
		assert.Equal(t, first, call())
	}

	before := epoch()

	const iters = 50
	for range iters {
		assert.Equal(t, first, call())
	}

	// Each call frees over a hundred closures that went through call ICs;
	// every one of them used to bump the epoch.
	assert.LessOrEqual(t, epoch()-before, uint32(2), "proto_epoch bumps over %d calls", iters)
	assert.Equal(t, evalInterpString(t, closureChurnScript+"; work()"), first)
}
