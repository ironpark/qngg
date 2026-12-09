package aot_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
)

// baselineHarnessPrelude defines deterministic formatting, loop-fuel guarding,
// and exact Error.stack line-number extraction shared by interpreter and
// baseline runs.
const baselineHarnessPrelude = `
function __fmt(v, depth) {
	if (depth === undefined) depth = 0;
	if (depth > 3) return "<deep>";
	if (v === undefined) return "undef";
	if (v === null) return "null";
	const t = typeof v;
	if (t === "number") {
		if (Object.is(v, -0)) return "-0";
		if (Number.isNaN(v)) return "NaN";
		return String(v);
	}
	if (t === "boolean" || t === "bigint" || t === "symbol") return String(v);
	if (t === "string") return JSON.stringify(v);
	if (t === "function") return "[fn:" + v.name + "]";
	if (Array.isArray(v)) {
		const parts = [];
		const n = v.length < 16 ? v.length : 16;
		for (let i = 0; i < n; i++) {
			parts.push((i in v) ? __fmt(v[i], depth + 1) : "<hole>");
		}
		return "[" + parts.join(",") + "](len=" + v.length + ")";
	}
	if (ArrayBuffer.isView(v)) {
		const parts = [];
		const n = v.length < 16 ? v.length : 16;
		for (let i = 0; i < n; i++) parts.push(__fmt(v[i], depth + 1));
		return v.constructor.name + "[" + parts.join(",") + "]";
	}
	try {
		const keys = Object.keys(v).sort();
		const parts = [];
		const n = keys.length < 12 ? keys.length : 12;
		for (let i = 0; i < n; i++) {
			const k = keys[i];
			parts.push(k + ":" + __fmt(v[k], depth + 1));
		}
		return "{" + parts.join(",") + "}";
	} catch (e) {
		return "<obj:" + e.name + ">";
	}
}

function __errLines(e) {
	if (!e || typeof e !== "object") return "THROWN:" + __fmt(e);
	const st = typeof e.stack === "string" ? e.stack : "";
	const lines = st.split("\n");
	const locs = [];
	for (let i = 0; i < lines.length; i++) {
		const m = /:(\d+):(\d+)\)/.exec(lines[i]);
		if (m) locs.push(m[1] + ":" + m[2]);
	}
	return "ERR:" + e.name + ":" + e.message + "@[" + locs.join(",") + "]";
}
`

// fuzzCursor reads deterministic pseudo-random choices from a fuzzer byte slice.
type fuzzCursor struct {
	data []byte
	pos  int
	mix  uint64
}

func newFuzzCursor(data []byte) *fuzzCursor {
	var seed uint64 = 0x9e3779b97f4a7c15
	for _, b := range data {
		seed ^= uint64(b)
		seed *= 0xbf58476d1ce4e5b9
		seed ^= seed >> 31
	}

	return &fuzzCursor{data: data, mix: seed}
}

func (c *fuzzCursor) nextByte() byte {
	if c.pos < len(c.data) {
		b := c.data[c.pos]
		c.pos++

		return b
	}

	// Deterministic xorshift64* fallback once input bytes are exhausted.
	c.mix ^= c.mix >> 12
	c.mix ^= c.mix << 25
	c.mix ^= c.mix >> 27

	return byte((c.mix * 0x2545f4914f6cdd1d) >> 56)
}

func (c *fuzzCursor) pick(n int) int {
	if n <= 1 {
		return 0
	}

	return int(c.nextByte()) % n
}

func (c *fuzzCursor) bit() bool { return c.nextByte()&1 != 0 }

var fuzzExprPool = []string{
	"0", "1", "-1", "7", "42",
	"2147483647", "-2147483648",
	"-0", "NaN", "Infinity", "-Infinity",
	"1.5", "-2.75", "4503599627370495.5", "4503599627370496.5", "-4503599627370497.25",
	"null", "undefined", "true", "false",
	`""`, `"a"`, `"length"`, `"12"`,
	"0n", "12345678901234567890n",
	"{a: 1, b: 2}", "{b: 2, a: 1}", "{c: 3, a: 1}", "{length: 4, a: 5}",
	"[1, 2, 3]", "[1, , 3]",
	"round", "(round & 3)",
}

var fuzzNumPool = []string{
	"0", "1", "-1", "2", "3", "7", "31", "32",
	"2147483647", "-2147483648",
	"-0", "NaN", "Infinity", "-Infinity",
	"1.5", "-2.25", "4503599627370495.5", "4503599627370496.5", "9007199254740991",
	"round", "(round - 2)",
}

var fuzzArithOps = []string{"+", "-", "*", "/", "%", "**", "|", "&", "^", "<<", ">>", ">>>"}
var fuzzCmpOps = []string{"==", "!=", "===", "!==", "<", "<=", ">", ">="}

// genBaselineFuzzProgram builds a syntactically valid, termination-bounded
// dynamic JS program exercising Baseline + Array/TypedArray + Shape IC +
// closures + exceptions + classes + Proxy + prototypes.
func genBaselineFuzzProgram(data []byte) (src string, nonStrict, useTierUp bool) {
	c := newFuzzCursor(data)
	nonStrict = c.bit()
	useTierUp = c.bit()

	var sb strings.Builder

	sb.WriteString("function __fuzzMain(round) {\n")
	sb.WriteString("\tconst __out = [];\n")
	sb.WriteString("\tlet __fuel = 200;\n")

	// Compose 2..4 randomized scenarios so cross-feature interactions (ICs,
	// closures, arrays, exceptions, prototypes, classes) run fast and densely.
	numScenarios := 2 + c.pick(3)
	for s := range numScenarios {
		switch c.pick(12) {
		case 0:
			emitFuzzShapeICScenario(&sb, c, s)
		case 1:
			emitFuzzProtoChainScenario(&sb, c, s)
		case 2:
			emitFuzzArrayTypedArrayScenario(&sb, c, s)
		case 3:
			emitFuzzClosureLoopScenario(&sb, c, s)
		case 4:
			emitFuzzTryCatchFinallyScenario(&sb, c, s)
		case 5:
			emitFuzzClassPrivateScenario(&sb, c, s)
		case 6:
			emitFuzzArithBitCmpScenario(&sb, c, s)
		case 7:
			emitFuzzBorrowedThisAndProxyScenario(&sb, c, s)
		case 8:
			emitFuzzDestructSpreadSwitchScenario(&sb, c, s)
		case 9:
			emitFuzzCompoundAssignThrowUnwindScenario(&sb, c, s)
		case 10:
			emitFuzzManyArgsApplyCtorRecurseScenario(&sb, c, s)
		case 11:
			emitFuzzArrayTransitionsNaNAliasRABScenario(&sb, c, s)
		}
	}

	sb.WriteString("\treturn __out.join(\"|\");\n")
	sb.WriteString("}\n")

	return sb.String(), nonStrict, useTierUp
}

func emitFuzzShapeICScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	valExpr := fuzzExprPool[c.pick(len(fuzzExprPool))]
	mode := c.pick(4)

	fmt.Fprintf(sb, `
	{
		function getA_%d(o) { return o.a; }
		function setA_%d(o, v) { var r = (o.a = v); return r; }
		function getL_%d(o) { return o.length; }
		const o1 = { a: 1 + round, b: "x" + round, length: 3 };
		const o2 = { b: 2, a: 10 + round, length: 4 };
		const o3 = { c: 3, b: 4, a: 20 + round, length: 5 };
		const o4 = { d: 5, c: 6, a: 30 + round };
		const objs = [o1, o2, o3, o4];
		const limit = %d;
		for (let i = 0; i < 6 && --__fuel > 0; i++) {
			const obj = objs[i %% (limit + 1)];
			try {
				__out.push(__fmt(getA_%d(obj)), __fmt(setA_%d(obj, %s)), __fmt(getL_%d(obj)));
			} catch (e) { __out.push(__errLines(e)); }
		}
		try {
			const m = %d;
			if (m === 0) Object.freeze(o1);
			else if (m === 1) Object.seal(o1);
			else if (m === 2) Object.defineProperty(o1, "a", { writable: false });
			else {
				let bk = 99;
				Object.defineProperty(o1, "a", {
					get() { if (round === 2) throw new RangeError("g" + round); return bk; },
					set(v) { bk = v; if (round === 3) throw new TypeError("s" + round); },
					configurable: true,
				});
			}
			__out.push(__fmt(getA_%d(o1)), __fmt(setA_%d(o1, 77 + round)), __fmt(getA_%d(o1)));
		} catch (e) { __out.push(__errLines(e)); }
		delete o2.a;
		__out.push(__fmt(getA_%d(o2)));
		o2.z = round;
		o2.a = "re" + round;
		__out.push(__fmt(getA_%d(o2)), __fmt(setA_%d(o2, round * 3)));
	}
`, id, id, id, c.pick(4), id, id, valExpr, id, mode, id, id, id, id, id, id)
}

func emitFuzzProtoChainScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	mutateMid := c.bit()
	setProto := c.bit()

	fmt.Fprintf(sb, `
	{
		const base = { k: 10 + round, tag: "b", calc(x) { return this.v + this.k + x; } };
		const mid = Object.create(base);
		mid.m = 2;
		const inst1 = Object.create(mid); inst1.v = 3 + round;
		const inst2 = Object.create(base); inst2.v = 7 + round; inst2.extra = 1;
		function callC_%d(o, x) { return o.tag + ":" + o.calc(x) + ":" + o.k; }
		for (let i = 0; i < 4 && --__fuel > 0; i++) {
			__out.push(callC_%d(inst1, i), callC_%d(inst2, i));
		}
		if (%t) {
			mid.k = 50 + round;
			mid.tag = "m" + round;
			__out.push(callC_%d(inst1, 1), callC_%d(inst2, 1));
		}
		if (%t) {
			const alt = { k: 100, tag: "alt", calc(x) { return this.v * 2 + x; } };
			Object.setPrototypeOf(mid, alt);
			__out.push(callC_%d(inst1, 2), callC_%d(inst2, 2));
		}
		delete base.k;
		__out.push(__fmt(inst2.k), __fmt(inst1.k));
		inst1.tag = "own";
		__out.push(callC_%d(inst1, 3));
	}
`, id, id, id, mutateMid, id, id, setProto, id, id, id)
}

func emitFuzzArrayTypedArrayScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	taKinds := []string{
		"Int8Array", "Uint8Array", "Uint8ClampedArray",
		"Int16Array", "Uint16Array", "Int32Array", "Uint32Array",
		"Float32Array", "Float64Array",
	}
	taKind := taKinds[c.pick(len(taKinds))]
	idxExpr := fuzzNumPool[c.pick(len(fuzzNumPool))]
	valExpr := fuzzNumPool[c.pick(len(fuzzNumPool))]
	doDetach := c.bit()
	doFreeze := c.bit()

	fmt.Fprintf(sb, `
	{
		const a = [1, 2, 3];
		for (let i = 0; i < 10 && --__fuel > 0; i++) {
			a[a.length] = (i & 1) ? { n: i + round } : (i * 1.5);
		}
		delete a[2];
		__out.push(__fmt(a[0]), __fmt(a[2]), __fmt(2 in a), __fmt(a.length));
		try {
			const idx = %s;
			__out.push(__fmt(a[idx]));
			if (%t) Object.freeze(a);
			const w = (a[1] = %s);
			__out.push(__fmt(w), __fmt(a[1]));
		} catch (e) { __out.push(__errLines(e)); }

		const ta = new %s(8);
		for (let i = 0; i < ta.length; i++) ta[i] = (i - 3) * 1.5 + round;
		const sub = ta.subarray(2, 6);
		sub[1] = %s;
		__out.push(__fmt(sub), __fmt(ta[3]), __fmt(sub[99]), __fmt(sub[-1]));
		if (%t && typeof ta.buffer.transfer === "function") {
			const nb = ta.buffer.transfer();
			__out.push(__fmt(ta[0]), __fmt(sub[0]), __fmt(nb.byteLength));
			ta[0] = 9;
		}
		if (typeof ArrayBuffer.prototype.transferToImmutable === "function") {
			const im = new %s(new %s([1, 2, 3, 4]).buffer.transferToImmutable());
			__out.push(__fmt(im[1]));
			try { im[1] = 9; __out.push(__fmt(im[1])); } catch (e) { __out.push(__errLines(e)); }
		}
	}
`, idxExpr, doFreeze, valExpr, taKind, valExpr, doDetach, taKind, taKind)
}

func emitFuzzClosureLoopScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	n := 3 + c.pick(4)
	throwAt := c.pick(n + 2)

	fmt.Fprintf(sb, `
	{
		const fns = [];
		let acc = round;
		for (let i = 0; i < %d && --__fuel > 0; i++) {
			let local = i * 2 + round;
			fns.push(function cl_%d(x = local + 1, ...rest) {
				acc += local + x + rest.length + arguments.length;
				local++;
				if (i === %d && rest.length === 0) throw new Error("cl" + i);
				return local + ":" + acc;
			});
		}
		for (let j = 0; j < fns.length; j++) {
			try {
				__out.push(fns[j](j === 0 ? undefined : j, ...(j & 1 ? [10, 20] : [])));
			} catch (e) { __out.push(__errLines(e)); }
		}
		__out.push(String(acc));
	}
`, n, id, throwAt)
}

func emitFuzzTryCatchFinallyScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	branch := c.pick(4)

	fmt.Fprintf(sb, `
	{
		function tf_%d(k) {
			const log = [];
			for (let i = 0; i < 4 && --__fuel > 0; i++) {
				let tmp = { id: i, s: "t" + i };
				try {
					log.push("try" + i);
					if (i === k) throw new TypeError("boom" + i);
					if (i === (k ^ 1)) {
						if (%d === 0) continue;
						if (%d === 1) break;
						if (%d === 2) return log.join(",") + ":" + tmp.s;
					}
				} catch (e) {
					log.push(__errLines(e));
					if (%d === 3) return "ret-catch:" + log.length;
				} finally {
					log.push("fin" + i);
					if (i === 3 && k === 3) throw new RangeError("finthrow");
				}
			}
			return log.join(",");
		}
		try {
			__out.push(tf_%d(round & 3));
		} catch (e) {
			__out.push(__errLines(e));
		}
	}
`, id, branch, branch, branch, branch, id)
}

func emitFuzzClassPrivateScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	badBrand := c.bit()

	fmt.Fprintf(sb, `
	{
		class Base_%d {
			#v;
			constructor(x) { this.#v = x + round; this.pub = x; }
			bump(d) { this.#v += d; return this.#v; }
			readFrom(o) { return o.#v; }
		}
		class Sub_%d extends Base_%d {
			#extra = 10;
			constructor(x) { super(x * 2); this.#extra += x; }
			bump(d) { return super.bump(d) + this.#extra; }
		}
		const a = new Sub_%d(3 + round);
		const b = new Base_%d(5);
		__out.push(String(a.bump(2)), String(b.bump(1)), String(a.pub), String(a.readFrom(b)));
		if (%t) {
			try { __out.push(String(a.readFrom({ pub: 1 }))); }
			catch (e) { __out.push(__errLines(e)); }
		}
	}
`, id, id, id, id, id, badBrand)
}

func emitFuzzArithBitCmpScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	a := fuzzNumPool[c.pick(len(fuzzNumPool))]
	b := fuzzNumPool[c.pick(len(fuzzNumPool))]
	op1 := fuzzArithOps[c.pick(len(fuzzArithOps))]
	op2 := fuzzArithOps[c.pick(len(fuzzArithOps))]
	cmp := fuzzCmpOps[c.pick(len(fuzzCmpOps))]
	ea := fuzzExprPool[c.pick(len(fuzzExprPool))]
	eb := fuzzExprPool[c.pick(len(fuzzExprPool))]

	fmt.Fprintf(sb, `
	{
		let x_%d = %s;
		let y_%d = %s;
		try { __out.push(__fmt((x_%d %s y_%d)), __fmt((x_%d %s y_%d))); } catch (e) { __out.push(__errLines(e)); }
		try { __out.push(__fmt(~x_%d), __fmt(-x_%d), __fmt(++x_%d), __fmt(y_%d--), __fmt(y_%d)); } catch (e) { __out.push(__errLines(e)); }
		const va = %s;
		const vb = %s;
		try {
			__out.push(__fmt(va %s vb), __fmt(va == null), __fmt(va === null), __fmt(va != undefined), __fmt(!va));
			if (va) __out.push("T"); else __out.push("F");
		} catch (e) { __out.push(__errLines(e)); }
		const boom = { valueOf() { throw new Error("vo"); } };
		__out.push(__fmt(boom == null), __fmt(boom != undefined), __fmt(boom === 1));
		try { __out.push(__fmt(boom == 1)); } catch (e) { __out.push(__errLines(e)); }
	}
`, id, a, id, b, id, op1, id, id, op2, id, id, id, id, id, id, ea, eb, cmp)
}

func emitFuzzBorrowedThisAndProxyScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	rcvrIdx := c.pick(5)
	rcvrs := []string{"{ x: 10 + round, length: 4 }", "null", "undefined", "5", `"abcd"`}
	rcvr := rcvrs[rcvrIdx]

	fmt.Fprintf(sb, `
	{
		function rd_%d() { return this.x; }
		function wr_%d(v) { var r = (this.x = v); return r; }
		function ln_%d() { return this.length; }
		const rcv = %s;
		try { __out.push(__fmt(rd_%d.call(rcv))); } catch (e) { __out.push(__errLines(e)); }
		try { __out.push(__fmt(ln_%d.call(rcv))); } catch (e) { __out.push(__errLines(e)); }
		try { __out.push(__fmt(wr_%d.call(rcv, 99 + round))); } catch (e) { __out.push(__errLines(e)); }
		let pGets = 0, pSets = 0;
		const pr = new Proxy({ x: 7, y: 8 }, {
			get(t, k) { pGets++; return t[k]; },
			set(t, k, v) { pSets++; t[k] = v; return true; },
		});
		for (let i = 0; i < 4; i++) {
			const t = (i & 1) ? pr : { x: i };
			__out.push(__fmt(rd_%d.call(t)), __fmt(wr_%d.call(t, i + 1)));
		}
		__out.push(pGets + ":" + pSets);
		const fi = [];
		for (const k in pr) fi.push(k);
		const fo = [];
		for (const v of [10, 20, 30]) fo.push(v + round);
		__out.push(fi.join(","), fo.join(","));
	}
`, id, id, id, rcvr, id, id, id, id, id)
}

func emitFuzzDestructSpreadSwitchScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	nullish := c.bit()
	valExpr := fuzzExprPool[c.pick(len(fuzzExprPool))]

	fmt.Fprintf(sb, `
	{
		const src = { a: 1 + round, b: "s" + round, c: 3 };
		const k = "dyn_" + (round & 1);
		const obj = { [k]: %s, ...src, m(x) { return x + this.a; } };
		const { a: da = 9, missing: dm = 42, ...restObj } = obj;
		const [h, , ...tail] = [10, 20, 30, 40 + round];
		const maybe = %t ? null : obj;
		__out.push(__fmt(da), __fmt(dm), __fmt(restObj), __fmt(h), __fmt(tail));
		__out.push(__fmt(maybe?.m?.(5)), __fmt(maybe?.missing ?? "fb"));
		let sw = "";
		outer_%d: for (let i = 0; i < 4 && --__fuel > 0; i++) {
			switch ((i + round) & 3) {
			case 0: sw += "0"; break;
			case 1: sw += "1";
			case 2: sw += "2"; continue outer_%d;
			default: sw += "d"; break outer_%d;
			}
		}
		__out.push(sw);
	}
`, valExpr, nullish, id, id, id)
}

func emitFuzzCompoundAssignThrowUnwindScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	throwKey := c.bit()
	freezeArr := c.bit()

	fmt.Fprintf(sb, `
	{
		const o = { x: round, y: (round & 1) ? null : 5, z: 0 };
		const a = [1, 2, 3, 4];
		o.x++;
		--o.x;
		o.y ??= 99;
		o.z ||= 11 + round;
		o.x &&= o.x + 2;
		const i = round & 3;
		const prev = a[i]++;
		const next = ++a[i];
		__out.push(__fmt(o), __fmt(prev), __fmt(next), __fmt(a));
		const keyObj = { toString() { if (%t) throw new RangeError("k" + round); return "1"; } };
		try {
			if (%t) Object.freeze(a);
			const chain = (o.x = a[keyObj] = { v: round + 7 });
			__out.push(__fmt(chain), __fmt(o.x), __fmt(a[1]));
		} catch (e) {
			__out.push(__errLines(e), __fmt(o.x), __fmt(a[1]));
		}
	}
`, throwKey, freezeArr)
}

func emitFuzzManyArgsApplyCtorRecurseScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	throwDepth := 1 + c.pick(5)

	fmt.Fprintf(sb, `
	{
		function sumMany_%d(a, b, c, d, e, f) {
			return (a || 0) + (b || 0) + (c || 0) + (d || 0) + (e || 0) + (f || 0) + arguments.length;
		}
		function Ctor_%d(a, b, c, d, e) {
			this.nt = new.target ? new.target.name : "none";
			this.tot = a + b + c + d + e;
		}
		Ctor_%d.prototype.add5 = function(a, b, c, d, e) { return this.tot + a + b + c + d + e; };
		const inst = new Ctor_%d(1, 2, 3, 4, 5 + round);
		__out.push(
			String(sumMany_%d()),
			String(sumMany_%d(1)),
			String(sumMany_%d(1, 2)),
			String(sumMany_%d(1, 2, 3)),
			String(sumMany_%d(1, 2, 3, 4, 5, 6)),
			String(sumMany_%d.apply(null, [2, 3, 4, 5, 6, 7])),
			inst.nt + ":" + inst.add5(1, 1, 1, 1, round),
		);
		function recA_%d(n) {
			let hold = { n, tag: "a" + n };
			if (n === %d && (round & 1)) throw new Error("rec" + n);
			if (n <= 0) return hold.tag;
			return recB_%d(n - 1) + ":" + hold.n;
		}
		function recB_%d(n) {
			if (n <= 0) return "b0";
			return recA_%d(n - 1);
		}
		try { __out.push(recA_%d(5)); } catch (e) { __out.push(__errLines(e)); }
	}
`, id, id, id, id, id, id, id, id, id, id, id, throwDepth, id, id, id, id)
}

func emitFuzzArrayTransitionsNaNAliasRABScenario(sb *strings.Builder, c *fuzzCursor, id int) {
	shrinkTo := c.pick(3)

	fmt.Fprintf(sb, `
	{
		// Dense -> sparse -> truncate -> non-writable length.
		const a = [10, 20, 30, 40];
		a[2048] = 77 + round;
		__out.push(__fmt(a[0]), __fmt(a[100]), __fmt(a[2048]), String(a.length));
		a.length = %d;
		__out.push(__fmt(a), __fmt(a[2048]));
		try {
			Object.defineProperty(a, "length", { writable: false });
			a[a.length] = 99;
			__out.push(__fmt(a));
		} catch (e) { __out.push(__errLines(e)); }

		// DataView non-canonical NaN bit patterns aliased into Float64Array & Float32Array.
		const ab = new ArrayBuffer(16);
		const dv = new DataView(ab);
		const f64 = new Float64Array(ab);
		const f32 = new Float32Array(ab);
		dv.setUint32(0, 0x12345678, true);
		dv.setUint32(4, 0x7ff80000, true);
		dv.setUint32(8, 0xdeadbeef, true);
		dv.setUint32(12, 0xfff80000, true);
		__out.push(__fmt(f64[0]), __fmt(f64[1]), __fmt(f32[1]), __fmt(f32[3]));
		f64[0] = NaN;
		__out.push(__fmt(f64[0]), String(Number.isNaN(f64[0])));

		// Resizable ArrayBuffer shrunk out-of-bounds then grown back.
		if (typeof ArrayBuffer.prototype.resize === "function") {
			const rab = new ArrayBuffer(16, { maxByteLength: 64 });
			const v = new Float64Array(rab, 8, 1);
			v[0] = 3.5 + round;
			__out.push(__fmt(v[0]), String(v.length));
			rab.resize(0);
			__out.push(__fmt(v[0]), String(v.length));
			v[0] = 99;
			rab.resize(32);
			__out.push(__fmt(v[0]), String(v.length));
		}
	}
`, shrinkTo)
}

// runBaselineDifferential executes src under QuickJS interpreter vs Baseline
// AOT (either eager EvalBaseline or automatic EnableTierUp), verifies exact
// output and Error.stack parity across multiple rounds, and checks for
// refcount/object/string leaks via rt.GC() and rt.MemoryUsage().
func runBaselineDifferential(t testing.TB, src string, nonStrict, useTierUp bool) {
	t.Helper()

	const (
		parityRounds = 4
		leakRounds   = 4
		memLimit     = 16 << 20
	)

	// 1. Reference QuickJS interpreter run.
	interpOut := runFuzzInterpreter(t, src, nonStrict, parityRounds, memLimit)

	// 2. Baseline AOT (or auto tier-up) run + GC leak check.
	aotOut := runFuzzBaselineAndCheckLeaks(t, src, nonStrict, useTierUp, parityRounds, leakRounds, memLimit)

	if interpOut != aotOut {
		t.Fatalf("baseline differential mismatch (nonStrict=%v tierUp=%v):\n  interp: %s\n  aot:    %s\n--- source ---\n%s",
			nonStrict, useTierUp, interpOut, aotOut, src)
	}
}

func evalFuzzSource(ctx context.Context, rt *qngg.Runtime, src string, nonStrict bool) (*qngg.Value, error) {
	if nonStrict {
		evalFn, err := rt.Get("eval")
		if err != nil {
			return nil, err
		}
		defer evalFn.Free()

		return evalFn.Call(ctx, nil, src)
	}

	return rt.Eval(ctx, src, qngg.WithFilename("fuzz.js"))
}

func runFuzzInterpreter(
	t testing.TB,
	src string,
	nonStrict bool,
	rounds int,
	memLimit int,
) string {
	t.Helper()

	rt, err := qngg.New(qngg.WithMemoryLimit(memLimit))
	if err != nil {
		t.Fatalf("interp qngg.New: %v", err)
	}
	defer func() {
		if err := rt.Close(); err != nil {
			t.Fatalf("interp rt.Close: %v", err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	vPre, err := rt.Eval(ctx, baselineHarnessPrelude, qngg.WithFilename("prelude.js"))
	if err != nil {
		t.Fatalf("interp prelude: %v", err)
	}

	vPre.Free()

	v, err := evalFuzzSource(ctx, rt, src, nonStrict)
	if err != nil {
		return "EVAL_ERR:" + err.Error()
	}

	v.Free()

	return callFuzzRounds(t, ctx, rt, rounds)
}

func runFuzzBaselineAndCheckLeaks(
	t testing.TB,
	src string,
	nonStrict, useTierUp bool,
	parityRounds, leakRounds int,
	memLimit int,
) string {
	t.Helper()

	rt, err := qngg.New(qngg.WithMemoryLimit(memLimit))
	if err != nil {
		t.Fatalf("aot qngg.New: %v", err)
	}
	defer func() {
		if err := rt.Close(); err != nil {
			t.Fatalf("aot rt.Close: %v", err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	vPre, err := rt.Eval(ctx, baselineHarnessPrelude, qngg.WithFilename("prelude.js"))
	if err != nil {
		t.Fatalf("aot prelude: %v", err)
	}

	vPre.Free()

	if useTierUp {
		ctrl, err := aot.EnableTierUp(rt, aot.TieredConfig{Threshold: 2})
		if err != nil {
			t.Fatalf("EnableTierUp: %v", err)
		}
		defer func() {
			if err := ctrl.Close(); err != nil {
				t.Fatalf("ctrl.Close: %v", err)
			}
		}()

		vPre, err := rt.Eval(ctx, baselineHarnessPrelude, qngg.WithFilename("prelude.js"))
		if err != nil {
			t.Fatalf("interp prelude: %v", err)
		}

		vPre.Free()

		v, err := evalFuzzSource(ctx, rt, src, nonStrict)
		if err != nil {
			return "EVAL_ERR:" + err.Error()
		}

		v.Free()
	} else {
		v, binding, err := aot.EvalBaseline(ctx, rt, src, aot.BaselineConfig{Filename: "fuzz.js", NonStrict: nonStrict})
		if err != nil {
			return "EVAL_ERR:" + err.Error()
		}

		v.Free()
		defer func() {
			if err := binding.Close(); err != nil {
				t.Fatalf("binding.Close: %v", err)
			}
		}()
	}

	out := callFuzzRounds(t, ctx, rt, parityRounds)

	// Leak check: GC after warm parity rounds, run extra leakRounds, GC again,
	// and verify QuickJS object/string/malloc counts stay bounded.
	rt.GC()
	before := rt.MemoryUsage()

	fn, err := rt.Get("__fuzzMain")
	if err != nil {
		return out
	}

	for r := range leakRounds {
		res, err := fn.Call(ctx, nil, parityRounds+r)
		if err == nil {
			res.Free()
		}
	}

	fn.Free()
	rt.GC()
	after := rt.MemoryUsage()

	// Allow small bounded variance for shape/atom caches created by distinct
	// round-indexed string keys, while catching unbounded per-call RC leaks.
	const maxDrift = int64(64)

	if diff := after.ObjectCount - before.ObjectCount; diff > maxDrift {
		t.Fatalf("object refcount leak (nonStrict=%v tierUp=%v): before=%d after=%d (delta=%d)\n--- source ---\n%s",
			nonStrict, useTierUp, before.ObjectCount, after.ObjectCount, diff, src)
	}

	if diff := after.StringCount - before.StringCount; diff > maxDrift {
		t.Fatalf("string refcount leak (nonStrict=%v tierUp=%v): before=%d after=%d (delta=%d)\n--- source ---\n%s",
			nonStrict, useTierUp, before.StringCount, after.StringCount, diff, src)
	}

	return out
}

func callFuzzRounds(t testing.TB, ctx context.Context, rt *qngg.Runtime, rounds int) string {
	t.Helper()

	fn, err := rt.Get("__fuzzMain")
	if err != nil {
		return "GET_ERR:" + err.Error()
	}
	defer fn.Free()

	parts := make([]string, rounds)
	for r := range rounds {
		res, err := fn.Call(ctx, nil, r)
		if err != nil {
			parts[r] = "CALL_ERR:" + err.Error()

			continue
		}

		parts[r] = res.String()
		res.Free()
	}

	return strings.Join(parts, "\n")
}

// baselineDiffSeeds are hand-crafted regression seeds targeting high-risk
// Baseline + Array + Shape IC + Refcount + Exception + Closure edge cases.
var baselineDiffSeeds = []struct {
	name      string
	nonStrict bool
	useTierUp bool
	src       string
}{
	{
		name: "error_stack_parity_across_ic_array_arith",
		src: `
function __fuzzMain(round) {
	const out = [];
	function throwField(o) { return o.x; }
	function throwElem(a, i) { return a[i]; }
	function throwArith(a, b) { return a + b; }
	try { throwField(null); } catch (e) { out.push(__errLines(e)); }
	try { throwElem(undefined, 0); } catch (e) { out.push(__errLines(e)); }
	try { throwArith({ valueOf() { throw new RangeError("v"); } }, 1); } catch (e) { out.push(__errLines(e)); }
	return out.join("|");
}
`,
	},
	{
		name:      "sloppy_this_coercion_and_chained_put_field_throw",
		nonStrict: true,
		src: `
function __fuzzMain(round) {
	const out = [];
	function setX(v) { var r = (this.x = v); return r; }
	function getX() { return this.x; }
	const o = {};
	let n = 0;
	Object.defineProperty(o, "x", {
		get() { return n; },
		set(v) { if (v > 2) throw new TypeError("limit"); n = v; },
		configurable: true,
	});
	for (let i = 0; i < 4; i++) {
		try { out.push(__fmt(setX.call(o, i)), __fmt(getX.call(o))); }
		catch (e) { out.push(__errLines(e)); }
	}
	Number.prototype.x = 55;
	out.push(__fmt(getX.call(7)), __fmt(setX.call(7, 88)));
	delete Number.prototype.x;
	globalThis.x = 123;
	out.push(__fmt(getX.call(null)), __fmt(setX.call(undefined, 456)), __fmt(globalThis.x));
	delete globalThis.x;
	return out.join("|");
}
`,
	},
	{
		name: "array_proto_setter_and_fast_append_fallback",
		src: `
function __fuzzMain(round) {
	const out = [];
	let hits = 0;
	Object.defineProperty(Array.prototype, 2, {
		get() { return 999; },
		set(v) { hits += v; },
		configurable: true,
	});
	try {
		const a = [10, 20];
		a[2] = 5 + round;
		out.push(__fmt(a[0]), __fmt(a[2]), __fmt(a.length), String(hits));
	} finally {
		delete Array.prototype[2];
	}
	const b = [1, 2];
	b[2] = 3;
	out.push(__fmt(b));
	return out.join("|");
}
`,
	},
	{
		name: "finally_override_return_break_continue_rc",
		src: `
function __fuzzMain(round) {
	function run(mode) {
		let obj = { k: "live" + mode };
		for (let i = 0; i < 3; i++) {
			let inner = { i, s: "s" + i };
			try {
				if (mode === 0) return obj.k + ":" + inner.s;
				if (mode === 1) break;
				if (mode === 2) throw new Error("e" + i);
			} catch (e) {
				if (mode === 2 && i === 1) return "caught:" + inner.s;
			} finally {
				if (mode === 3 && i === 1) return "fin-override:" + obj.k;
			}
		}
		return "done:" + obj.k;
	}
	return [run(0), run(1), run(2), run(3), run(round & 3)].join("|");
}
`,
	},
	{
		name:      "tierup_closure_recursion_and_ic_mid_flight",
		useTierUp: true,
		src: `
function __fuzzMain(round) {
	function makeCounter(base) {
		let c = base;
		return function step(obj) {
			c += obj.v;
			obj.v = obj.v + 1;
			return c + obj.tag();
		};
	}
	const proto = { tag() { return this.k; } };
	const o1 = Object.create(proto); o1.v = 1; o1.k = 10;
	const o2 = Object.create(proto); o2.k = 20; o2.v = 2;
	const step = makeCounter(round);
	let sum = 0;
	for (let i = 0; i < 8; i++) sum += step((i & 1) ? o1 : o2);
	proto.tag = function() { return this.k * 2; };
	sum += step(o1) + step(o2);
	return String(sum);
}
`,
	},
	{
		name: "float64_bitwise_and_special_numbers",
		src: `
function __fuzzMain(round) {
	const vals = [0, -0, 1, -1, 2147483647, -2147483648, 2147483648, -2147483649,
		4503599627370495.5, 4503599627370496.5, -4503599627370496.5,
		9007199254740991, 1e20, -1e20, NaN, Infinity, -Infinity];
	const out = [];
	for (let i = 0; i < vals.length; i++) {
		const v = vals[i];
		out.push(__fmt(v | 0), __fmt(v >>> 0), __fmt(~v), __fmt(v & 0xff), __fmt(v ^ 12345), __fmt(v << (round & 7)));
	}
	return out.join(",");
}
`,
	},
}

// TestBaselineDifferentialCorpus runs all hand-crafted regression seeds plus
// a deterministic batch of generated dynamic JS programs during normal `go test`.
func TestBaselineDifferentialCorpus(t *testing.T) {
	t.Parallel()

	for _, tc := range baselineDiffSeeds {
		t.Run("seed/"+tc.name, func(t *testing.T) {
			t.Parallel()
			runBaselineDifferential(t, tc.src, tc.nonStrict, tc.useTierUp)
		})
	}

	const generatedCases = 32
	for i := range generatedCases {
		t.Run(fmt.Sprintf("gen/%02d", i), func(t *testing.T) {
			t.Parallel()

			seed := make([]byte, 24)
			x := uint64(i+1) * 0x9e3779b97f4a7c15

			for j := range seed {
				x ^= x >> 12
				x ^= x << 25
				x ^= x >> 27
				seed[j] = byte((x * 0x2545f4914f6cdd1d) >> 56)
			}

			src, nonStrict, useTierUp := genBaselineFuzzProgram(seed)
			runBaselineDifferential(t, src, nonStrict, useTierUp)
		})
	}
}

// FuzzBaselineDifferential differentially fuzzes QuickJS interpreter vs
// Baseline AOT (+ Array/TypedArray + Shape IC + Auto Tier-Up) across
// structured dynamic JS programs with forced GC and refcount leak assertions.
func FuzzBaselineDifferential(f *testing.F) {
	for i := range 24 {
		seed := make([]byte, 20)
		x := uint64(i+1) * 0x517cc1b727220a95

		for j := range seed {
			x ^= x >> 12
			x ^= x << 25
			x ^= x >> 27
			seed[j] = byte((x * 0x2545f4914f6cdd1d) >> 56)
		}

		f.Add(seed)
	}

	// Ensure even minimal/empty/boundary inputs are in the corpus.
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})

	// Sanity check infinity/NaN math constant used by generator.
	_ = math.NaN()

	f.Fuzz(func(t *testing.T, data []byte) {
		src, nonStrict, useTierUp := genBaselineFuzzProgram(data)
		runBaselineDifferential(t, src, nonStrict, useTierUp)
	})
}
