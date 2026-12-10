package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
)

func evalAllocString(t *testing.T, rt *qngg.Runtime, src string) string {
	t.Helper()

	v, err := rt.Eval(context.Background(), src, qngg.WithFilename("alloc_test.js"))
	if err != nil {
		t.Fatalf("eval error: %v", err)
	}
	defer v.Free()

	return v.String()
}

func TestSlabAllocObjectChurnAndInlinePropGrowth(t *testing.T) {
	t.Parallel()

	for _, useAOT := range []bool{false, true} {
		name := "interp"
		if useAOT {
			name = "aot"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			opts := []qngg.Option{qngg.WithLeakCheck()}
			if useAOT {
				opts = append(opts, aot.WithAOT(
					aot.WithThreshold(1),
					aot.WithSpeculateThreshold(2),
				))
			}

			rt, err := qngg.New(opts...)
			if err != nil {
				t.Fatalf("qngg.New: %v", err)
			}
			defer func() {
				if err := rt.Close(); err != nil {
					t.Errorf("rt.Close: %v", err)
				}
			}()

			// Exercises inline-property allocation (prop_size <= 8), object/array
			// freelist reuse, growth past QJS_INLINE_PROP_MAX via add_property,
			// resize_properties, and put_field IC, plus delete + compact_properties.
			const src = `
			(function() {
				function Node(k, v) {
					this.key = k;
					this.value = v;
					this.left = null;
					this.right = null;
				}
				function Pair(a, b) {
					this.car = a;
					this.cdr = b;
				}

				// 1. Heavy allocation + immediate drop churn (splay-like & cons-list-like).
				var acc = 0;
				for (var i = 0; i < 4000; i++) {
					var leaf = { array: [0, 1, 2, 3, 4, 5, 6, 7, 8, 9], string: "s" + i };
					var tree = { left: leaf, right: { left: leaf, right: null } };
					var n = new Node(i, tree);
					var p = new Pair(n, leaf.array);
					acc += p.car.key + p.cdr[9];
				}

				// 2. Grow inline-prop objects past 8 properties (all 3 resize paths).
				var lit = { p0: 0, p1: 1 };
				for (var k = 2; k < 24; k++) {
					lit["p" + k] = k;
				}
				var litSum = 0;
				for (var k = 0; k < 24; k++) litSum += lit["p" + k];

				// Fixed-shape ctor instance grown via repeated put_field transitions.
				var grown = [];
				for (var i = 0; i < 64; i++) {
					var o = new Pair(i, i + 1);
					o.a = 1; o.b = 2; o.c = 3; o.d = 4; o.e = 5;
					o.f = 6; o.g = 7; o.h = 8; o.i = 9; o.j = 10;
					grown.push(o);
				}
				var grownSum = 0;
				for (var i = 0; i < grown.length; i++) {
					grownSum += grown[i].car + grown[i].cdr + grown[i].j;
				}

				// 3. Delete properties to trigger compact_properties on both inline & grown objects.
				var compactInline = { a: 1, b: 2, c: 3, d: 4 };
				delete compactInline.b;
				delete compactInline.c;
				compactInline.e = 5;
				delete compactInline.a;
				delete compactInline.d;
				var compactKeys = Object.keys(compactInline).join(",");

				var compactBig = { a: 1 };
				for (var k = 0; k < 30; k++) compactBig["k" + k] = k;
				for (var k = 0; k < 28; k++) delete compactBig["k" + k];
				var compactBigKeys = Object.keys(compactBig).join(",");

				// 4. Cyclic graphs + prototypes + WeakRef (exercise GC cycle collector & non-fast free).
				for (var i = 0; i < 500; i++) {
					var x = { id: i };
					var y = { peer: x, arr: [x, i] };
					x.peer = y;
				}
				var protoObj = { inherited: 42 };
				var child = Object.create(protoObj);
				child.own = 8;

				return [acc, litSum, grownSum, compactKeys, compactBigKeys, child.inherited + child.own].join("|");
			})()
			`

			got := evalAllocString(t, rt, src)
			const want = "8034000|276|4736|e|a,k28,k29|50"
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}

			// Trigger GC to flush freelist cache and collect cycles.
			rt.GC()
			mem := rt.MemoryUsage()
			if mem.MallocSize <= 0 || mem.ObjectCount <= 0 {
				t.Fatalf("unexpected MemoryUsage after GC: %+v", mem)
			}
		})
	}
}

func TestSlabAllocMemoryLimitAndSnapshot(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// 1. Memory limit enforcement must remain exact with freelist cache active.
	rtLim, err := qngg.New(
		qngg.WithMemoryLimit(2<<20),
		aot.WithAOT(aot.WithThreshold(1)),
	)
	if err != nil {
		t.Fatalf("qngg.New with limit: %v", err)
	}
	defer func() { _ = rtLim.Close() }()

	// First churn short-lived objects (populates freelist), then exceed limit.
	_, err = rtLim.Eval(ctx, `
		(function() {
			for (var i = 0; i < 2000; i++) {
				var tmp = { a: i, b: i + 1, c: [i, i + 1] };
			}
			var hold = [];
			for (var i = 0; i < 100000; i++) {
				hold.push({ a: i, b: i + 1, c: i + 2, d: "payload-" + i });
			}
			return hold.length;
		})()
	`)
	if err == nil {
		t.Fatal("expected OOM error under 2 MiB memory limit, got nil")
	}

	// 2. Snapshot & restore after heavy slab allocation churn.
	rtBase, err := qngg.New(
		qngg.WithLeakCheck(),
		aot.WithAOT(aot.WithThreshold(1)),
	)
	if err != nil {
		t.Fatalf("qngg.New base: %v", err)
	}
	defer func() {
		if err := rtBase.Close(); err != nil {
			t.Errorf("rtBase.Close: %v", err)
		}
	}()

	gotBase := evalAllocString(t, rtBase, `
		globalThis.kept = (function() {
			function Pt(x, y, z) { this.x = x; this.y = y; this.z = z; }
			var last = null;
			for (var i = 0; i < 2000; i++) {
				last = new Pt(i, i * 2, i * 3);
			}
			return last;
		})();
		kept.x + "," + kept.y + "," + kept.z
	`)
	if gotBase != "1999,3998,5997" {
		t.Fatalf("base got %q", gotBase)
	}

	snap, err := rtBase.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	rtRestored, err := snap.New(
		qngg.WithLeakCheck(),
		aot.WithAOT(aot.WithThreshold(1)),
	)
	if err != nil {
		t.Fatalf("snap.New: %v", err)
	}
	defer func() {
		if err := rtRestored.Close(); err != nil {
			t.Errorf("rtRestored.Close: %v", err)
		}
	}()

	gotRestored := evalAllocString(t, rtRestored, `
		(function() {
			var s = kept.x + kept.y + kept.z;
			for (var i = 0; i < 1000; i++) {
				var o = { a: i, b: kept.x };
				s += o.a - i;
			}
			return String(s);
		})()
	`)
	if gotRestored != "11994" {
		t.Fatalf("restored got %q, want 11994", gotRestored)
	}
}

func TestRegExpFastPathsAndES2023Fallbacks(t *testing.T) {
	t.Parallel()

	for _, useAOT := range []bool{false, true} {
		name := "interp"
		if useAOT {
			name = "aot"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			opts := []qngg.Option{qngg.WithLeakCheck()}
			if useAOT {
				opts = append(opts, aot.WithAOT(
					aot.WithThreshold(1),
					aot.WithRegExpThreshold(1),
					aot.WithSyncRegExpJIT(),
				))
			}

			rt, err := qngg.New(opts...)
			if err != nil {
				t.Fatalf("qngg.New: %v", err)
			}
			defer func() {
				if err := rt.Close(); err != nil {
					t.Errorf("rt.Close: %v", err)
				}
			}()

			// Part 1: Fast-path semantic verification across test, split, replace, match, exec.
			const fastSrc = `
			(function() {
				function eq(a, b, label) {
					var sa = JSON.stringify(a);
					var sb = JSON.stringify(b);
					if (sa !== sb) throw new Error(label + ": got " + sa + ", want " + sb);
				}

				// --- test() ---
				var reG = /ab/g;
				eq(reG.test("xxabxxabxx"), true, "test g 1");
				eq(reG.lastIndex, 4, "test g li 1");
				eq(reG.test("xxabxxabxx"), true, "test g 2");
				eq(reG.lastIndex, 8, "test g li 2");
				eq(reG.test("xxabxxabxx"), false, "test g 3");
				eq(reG.lastIndex, 0, "test g li 3");

				var reY = /ab/y;
				reY.lastIndex = 2;
				eq(reY.test("xxabxx"), true, "test y hit");
				eq(reY.lastIndex, 4, "test y li hit");
				eq(reY.test("xxabxx"), false, "test y miss");
				eq(reY.lastIndex, 0, "test y li miss");

				var rePlain = /ab/;
				rePlain.lastIndex = 99;
				eq(rePlain.test("ab"), true, "test plain ignores lastIndex");
				eq(rePlain.lastIndex, 99, "test plain preserves lastIndex");

				reG.lastIndex = -5;
				eq(reG.test("ab"), true, "test neg lastIndex");
				eq(reG.lastIndex, 2, "test neg lastIndex updated");

				reG.lastIndex = 100;
				eq(reG.test("ab"), false, "test oob lastIndex");
				eq(reG.lastIndex, 0, "test oob resets lastIndex");

				// Non-int lastIndex with valueOf side effect must still run.
				var liCalls = 0;
				rePlain.lastIndex = { valueOf: function() { liCalls++; return 0; } };
				eq(rePlain.test("ab"), true, "test valueOf lastIndex");
				eq(liCalls, 1, "test valueOf called");

				// >32 capture groups (heap capture buffer fallback).
				var reMany = new RegExp("(a)".repeat(40));
				eq(reMany.test("a".repeat(40)), true, "test >32 captures");
				eq(reMany.test("a".repeat(39)), false, "test >32 captures miss");

				// --- [Symbol.split] / String.prototype.split ---
				var reSplit = /\s?;\s?/;
				for (var i = 0; i < 4; i++) {
					eq("a; b ;c ; d".split(reSplit), ["a", "b", "c", "d"], "split re32");
					eq("a; b ;c ; d".split(reSplit, 2), ["a", "b"], "split re32 lim=2");
					eq("a; b ;c ; d".split(reSplit, 0), [], "split re32 lim=0");
					eq("no-sep".split(reSplit), ["no-sep"], "split no match");
					eq("".split(reSplit), [""], "split empty non-matching");
					eq("".split(/a*/), [], "split empty matching");
					eq("abc".split(/(?=)/), ["a", "b", "c"], "split lookahead empty");
					eq("abc".split(/a*/), ["", "b", "c"], "split a*");
					eq("abc".split(/$/), ["abc"], "split $");
					eq("abc".split(/^/), ["abc"], "split ^");
					eq("abc".split(/b/y), ["a", "c"], "split sticky flag");
					eq("a;b;c".split(/(x)?(;)/), ["a", null, ";", "b", null, ";", "c"], "split captures");
					eq("a;b;c".split(/(;)/, 2), ["a", ";"], "split capture lim=2");
					eq("a\uD83D\uDE00b".split(/(?:)/u), ["a", "\uD83D\uDE00", "b"], "split unicode empty");
					eq("a\uD83D\uDE00b".split(/\uD83D\uDE00/u), ["a", "b"], "split unicode char");
				}
				// Verify split does not mutate rx.lastIndex.
				reSplit.lastIndex = 7;
				eq("x;y".split(reSplit), ["x", "y"], "split preserves lastIndex");
				eq(reSplit.lastIndex, 7, "split lastIndex unchanged");

				// --- [Symbol.replace] / String.prototype.replace ---
				var reTrim = /^\s*(\S*(\s+\S+)*)\s*$/;
				for (var i = 0; i < 4; i++) {
					eq("  hello world  ".replace(reTrim, ""), "", "replace non-global full match");
					eq("foo bar baz".replace(/\s+/g, ""), "foobarbaz", "replace global empty");
					eq("foo bar baz".replace(/\s+/g, "-"), "foo-bar-baz", "replace global literal");
					eq("foobar".replace(/\s+/g, "-"), "foobar", "replace global no match");
					eq("foobar".replace(/z/, "X"), "foobar", "replace non-global no match");
					eq("abc".replace(/b/, "XYZ"), "aXYZc", "replace non-global literal");
					eq("abc".replace(/(?=)/g, "-"), "-a-b-c-", "replace global empty match");
					eq("abc".replace(/b/, "[$&]"), "a[b]c", "replace $& fallback");
					eq("abc".replace(/b/g, function(m) { return m.toUpperCase(); }), "aBc", "replace fn fallback");
					var reSticky = /a/y;
					reSticky.lastIndex = 1;
					eq("ba".replace(reSticky, "X"), "bX", "replace sticky match");
					eq(reSticky.lastIndex, 2, "replace sticky li updated");
					eq("ba".replace(reSticky, "X"), "ba", "replace sticky miss");
					eq(reSticky.lastIndex, 0, "replace sticky li reset");
					var reGY = /a/gy;
					eq("aba".replace(reGY, "X"), "Xba", "replace gy");
					eq(reGY.lastIndex, 0, "replace gy li reset");
					eq("a\uD83D\uDE00b".replace(/(?:)/gu, "|"), "|a|\uD83D\uDE00|b|", "replace unicode empty");
				}

				// --- [Symbol.match] / String.prototype.match ---
				for (var i = 0; i < 4; i++) {
					eq("a1b22c333".match(/\d+/g), ["1", "22", "333"], "match global");
					eq("abc".match(/\d+/g), null, "match global null");
					eq("ab".match(/(?:)/g), ["", "", ""], "match global empty");
					eq("a\uD83D\uDE00".match(/(?:)/gu), ["", "", ""], "match global unicode empty");
					eq("aba".match(/a/gy), ["a"], "match gy");
				}

				// --- exec() with many captures, named groups, indices ---
				var reURL = /(((\w+):\/\/)([^\/:]*)(:(\d+))?)?([^#?]*)(\?([^#]*))?(#(.*))?/;
				var m = reURL.exec("http://example.com:8080/path?q=1#top");
				eq(m.length, 12, "exec 12 captures len");
				eq(m[3], "http", "exec capture 3");
				eq(m[4], "example.com", "exec capture 4");
				eq(m[6], "8080", "exec capture 6");
				eq(m[7], "/path", "exec capture 7");
				eq(m[9], "q=1", "exec capture 9");
				eq(m[11], "top", "exec capture 11");

				var reNamed = /(?<word>\w+)/d;
				var mn = reNamed.exec("  hello  ");
				eq(mn.groups.word, "hello", "exec named group");
				eq(mn.indices[0], [2, 7], "exec indices 0");
				eq(mn.indices.groups.word, [2, 7], "exec indices named");

				return "ok";
			})()
			`

			if got := evalAllocString(t, rt, fastSrc); got != "ok" {
				t.Fatalf("fast path checks failed: %q", got)
			}

			// Part 2: ES2023 override/subclass/mutation fallback soundness checks.
			// Run in isolated scopes and restore built-ins after each check.
			const fallbackSrc = `
			(function() {
				function eq(a, b, label) {
					var sa = JSON.stringify(a);
					var sb = JSON.stringify(b);
					if (sa !== sb) throw new Error(label + ": got " + sa + ", want " + sb);
				}

				// 1. Subclassed RegExp with custom exec.
				class SubRE extends RegExp {
					exec(s) {
						this.calls = (this.calls || 0) + 1;
						return super.exec(s);
					}
				}
				var sub = new SubRE(";");
				eq(sub.test("a;b"), true, "sub test");
				eq(sub.calls, 1, "sub test called custom exec");
				eq("a;b".split(sub), ["a", "b"], "sub split");
				eq("a;b".replace(sub, ":"), "a:b", "sub replace");

				// 2. Own exec override on a standard RegExp instance.
				var reOwn = /a/;
				var ownCalls = 0;
				reOwn.exec = function(s) { ownCalls++; return ["a"]; };
				eq(reOwn.test("zzz"), true, "own exec test");
				eq(ownCalls, 1, "own exec called");

				// 3. arg.toString() mutating re.exec during test().
				var reMut = /a/;
				var mutCalls = 0;
				var evilArg = {
					toString: function() {
						reMut.exec = function() { mutCalls++; return ["x"]; };
						return "zzz";
					}
				};
				eq(reMut.test(evilArg), true, "arg.toString mutated re.exec");
				eq(mutCalls, 1, "mutated exec called once");

				// 4. Non-writable lastIndex throws TypeError on global match/mismatch.
				var reRO = /a/g;
				Object.defineProperty(reRO, "lastIndex", { value: 0, writable: false });
				var threw = false;
				try { reRO.test("a"); } catch (e) { threw = e instanceof TypeError; }
				eq(threw, true, "readonly lastIndex throws TypeError");

				// 5. RegExp.prototype.exec override affects test, split, replace, match.
				var origExec = RegExp.prototype.exec;
				var protoExecCalls = 0;
				try {
					RegExp.prototype.exec = function(s) {
						protoExecCalls++;
						return origExec.call(this, s);
					};
					eq(/a/.test("a"), true, "proto exec test");
					eq("a;b".split(/;/), ["a", "b"], "proto exec split");
					eq("a;b".replace(/;/g, ":"), "a:b", "proto exec replace");
					eq("a;b".match(/;/g), [";"], "proto exec match");
					if (protoExecCalls < 5) throw new Error("proto exec bypassed: " + protoExecCalls);
				} finally {
					RegExp.prototype.exec = origExec;
				}

				// 6. RegExp[Symbol.species] override affects split.
				var speciesDesc = Object.getOwnPropertyDescriptor(RegExp, Symbol.species);
				var speciesCalls = 0;
				try {
					Object.defineProperty(RegExp, Symbol.species, {
						configurable: true,
						get: function() {
							speciesCalls++;
							return RegExp;
						}
					});
					eq("a;b".split(/;/), ["a", "b"], "species split");
					eq(speciesCalls, 1, "species getter called");
				} finally {
					Object.defineProperty(RegExp, Symbol.species, speciesDesc);
				}

				// 7. RegExp.prototype.flags getter override affects split & replace.
				var flagsDesc = Object.getOwnPropertyDescriptor(RegExp.prototype, "flags");
				var flagsCalls = 0;
				try {
					Object.defineProperty(RegExp.prototype, "flags", {
						configurable: true,
						get: function() {
							flagsCalls++;
							return flagsDesc.get.call(this);
						}
					});
					eq("a;b".split(/;/), ["a", "b"], "flags split");
					eq("a;b".replace(/;/g, ":"), "a:b", "flags replace");
					eq(flagsCalls, 2, "flags getter called twice");
				} finally {
					Object.defineProperty(RegExp.prototype, "flags", flagsDesc);
				}

				// 8. RegExp.prototype.sticky getter override affects flags -> split/replace.
				var stickyDesc = Object.getOwnPropertyDescriptor(RegExp.prototype, "sticky");
				var stickyCalls = 0;
				try {
					Object.defineProperty(RegExp.prototype, "sticky", {
						configurable: true,
						get: function() {
							stickyCalls++;
							return stickyDesc.get.call(this);
						}
					});
					eq("a;b".split(/;/), ["a", "b"], "sticky getter split");
					eq("a;b".replace(/;/g, ":"), "a:b", "sticky getter replace");
					if (stickyCalls < 2) throw new Error("sticky getter bypassed: " + stickyCalls);
				} finally {
					Object.defineProperty(RegExp.prototype, "sticky", stickyDesc);
				}

				// 9. RegExp.prototype[Symbol.split] & [Symbol.replace] overrides.
				var origSplit = RegExp.prototype[Symbol.split];
				var origReplace = RegExp.prototype[Symbol.replace];
				var customSplit = 0, customReplace = 0;
				try {
					RegExp.prototype[Symbol.split] = function(s, l) { customSplit++; return origSplit.call(this, s, l); };
					RegExp.prototype[Symbol.replace] = function(s, r) { customReplace++; return origReplace.call(this, s, r); };
					eq("a;b".split(/;/), ["a", "b"], "custom Symbol.split");
					eq("a;b".replace(/;/, ":"), "a:b", "custom Symbol.replace");
					eq(customSplit, 1, "custom Symbol.split called");
					eq(customReplace, 1, "custom Symbol.replace called");
				} finally {
					RegExp.prototype[Symbol.split] = origSplit;
					RegExp.prototype[Symbol.replace] = origReplace;
				}

				// 10. Confirm fast paths resume cleanly after restoring built-ins.
				eq(/;/.test("a;b"), true, "restored test");
				eq("a;b;c".split(/\s?;\s?/), ["a", "b", "c"], "restored split");
				eq("a;b;c".replace(/;/g, ""), "abc", "restored replace");

				return "ok";
			})()
			`

			if got := evalAllocString(t, rt, fallbackSrc); got != "ok" {
				t.Fatalf("fallback checks failed: %q", got)
			}
		})
	}
}
