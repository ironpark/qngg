package aot_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
)

const regexpDiffHarnessJS = `
function runCase(pat, flags, inputs) {
	var re = new RegExp(pat, flags);
	var out = [];
	// Run twice per input so threshold=1/2 hits JIT and exercises warm path too.
	for (var round = 0; round < 2; round++) {
		for (var i = 0; i < inputs.length; i++) {
			var s = inputs[i];
			re.lastIndex = 0;
			var execRes = [];
			if (re.global || re.sticky) {
				for (var iter = 0; iter < 32; iter++) {
					var m = re.exec(s);
					if (!m) {
						execRes.push(null, re.lastIndex);
						break;
					}
					var row = [m.index, re.lastIndex];
					for (var k = 0; k < m.length; k++) row.push(m[k] === undefined ? "<undef>" : m[k]);
					if (m.groups) row.push(JSON.stringify(m.groups));
					if (m.indices) row.push(JSON.stringify(m.indices));
					execRes.push(row);
					if (m[0] === "") {
						re.lastIndex++;
						if (re.lastIndex > s.length) break;
					}
				}
			} else {
				var m = re.exec(s);
				if (!m) {
					execRes.push(null);
				} else {
					var row = [m.index];
					for (var k = 0; k < m.length; k++) row.push(m[k] === undefined ? "<undef>" : m[k]);
					if (m.groups) row.push(JSON.stringify(m.groups));
					if (m.indices) row.push(JSON.stringify(m.indices));
					execRes.push(row);
				}
			}
			re.lastIndex = 0;
			var matched = s.match(re);
			re.lastIndex = 0;
			var repEmpty = s.replace(re, "");
			re.lastIndex = 0;
			var repX = s.replace(re, "[$&]");
			re.lastIndex = 0;
			var searched = s.search(re);
			re.lastIndex = 0;
			var tested = re.test(s);
			re.lastIndex = 0;
			var splitted = s.split(re);
			if (round === 1) {
				out.push({
					e: execRes,
					m: matched,
					r0: repEmpty,
					rx: repX,
					sc: searched,
					t: tested,
					sp: splitted,
				});
			}
		}
	}
	return JSON.stringify(out);
}
`

func evalString(t *testing.T, rt *qngg.Runtime, src string) string {
	t.Helper()

	v, err := rt.Eval(context.Background(), src, qngg.WithFilename("test.js"))
	if err != nil {
		t.Fatalf("eval %q: %v", src, err)
	}
	defer v.Free()

	return v.String()
}

func TestRegExpJITDifferentialParity(t *testing.T) {
	refRT, err := qngg.New()
	if err != nil {
		t.Fatalf("new ref runtime: %v", err)
	}
	defer refRT.Close()

	jitRT, err := qngg.New()
	if err != nil {
		t.Fatalf("new jit runtime: %v", err)
	}
	defer jitRT.Close()

	ctrl, err := aot.EnableRegExpJIT(jitRT, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
	if err != nil {
		t.Fatalf("EnableRegExpJIT: %v", err)
	}
	defer ctrl.Close()

	evalString(t, refRT, regexpDiffHarnessJS)
	evalString(t, jitRT, regexpDiffHarnessJS)

	type tc struct {
		pat    string
		flags  string
		inputs []string
	}

	cases := []tc{
		// Pure literals & anchors
		{`abc`, ``, []string{``, `a`, `ab`, `abc`, `zzabczz`, `ABC`}},
		{`abc`, `g`, []string{`abcabc`, `xabcyabcz`, `nope`}},
		{`abc`, `i`, []string{`ABC`, `aBc`, `zzAbCzz`, `ab`}},
		{`abc`, `gi`, []string{`AbC-aBc-ABC`, `none`}},
		{`^ba`, ``, []string{`ba`, `bar`, `aba`, ``, `b`}},
		{`ba$`, ``, []string{`ba`, `aba`, `bar`, ``}},
		{`^abc$`, ``, []string{`abc`, `abcd`, `xabc`, ``}},
		{`\bfoo\b`, `g`, []string{`foo`, `foobar`, `a foo bar`, `foo_bar`, `_foo`, `foo-bar`}},
		{`\Bfoo\B`, `g`, []string{`afoob`, `foo`, `afoo`, `foob`}},

		// Character classes, ranges, dot, dotAll, space/not_space
		{`a.b`, ``, []string{"axb", "a\nb", "a\rb", "a\u2028b", "a\u2029b", "a😀b"}},
		{`a.b`, `s`, []string{"axb", "a\nb", "a\rb", "a\u2028b", "a\u2029b"}},
		{`a.b`, `u`, []string{"a😀b", "a\nb", "axb"}},
		{`a.b`, `su`, []string{"a😀b", "a\nb", "a\u2028b"}},
		{`\s+`, `g`, []string{"a  b\t\nc\u00a0d\u2000e\u3000f\ufeffg", "nospace", ""}},
		{`\S+`, `g`, []string{"  hello \t world\u00a0!\u3000ok  ", "   ", ""}},
		{`[a-z0-9_]+`, `g`, []string{"abc_123-XYZ", "!!!", "a1_b2"}},
		{`[^a-z]+`, `gi`, []string{"123abc456DEF789", "abc", "😀123"}},
		{`[^a]`, `u`, []string{"a", "b", "😀", "\uffff"}},
		{`[\s\xa0]+`, `g`, []string{" \t\r\n\u00a0abc\u00a0 "}},

		// Multiline ^ and $
		{`^foo`, `gm`, []string{"foo\nfoo\rfoo\u2028foo\u2029foo", "bar\nfoo", "xfoo"}},
		{`foo$`, `gm`, []string{"foo\nfoo\rfoo\u2028foo\u2029foo", "foo\nbar", "foox"}},
		{`^\s*|\s*$`, `g`, []string{"  hello  ", "hello", "", "   "}},
		{`^\s+|\s+$`, `g`, []string{"  hello  ", "hello", "", "   "}},

		// Captures, optional captures, save_reset, named groups, indices
		{`(((\w+):\/\/)([^\/:]*)(:(\d+))?)?([^#?]*)(\?([^#]*))?(#(.*))?`, ``, []string{
			"http://example.com:8080/path?q=1#frag",
			"https://www.facebook.com/login.php",
			"/relative/path",
			"",
		}},
		{`(?:(a)|(b))+`, ``, []string{"ab", "ba", "aa", "bb", "aba"}},
		{`(?<word>\w+)-(?<num>\d+)`, `d`, []string{"foo-42", "bar-0", "nope"}},
		{`(?<x>a)|(?<x>b)`, `d`, []string{"a", "b", "c"}},
		{`(\d*)(\D*)`, `g`, []string{"528", "528.9", "abc", ""}},
		{`^\s*(\S*(\s+\S+)*)\s*$`, ``, []string{"  foo   bar  baz  ", "single", "   ", ""}},

		// Required literal optimization pattern (Octane re17) on both 8-bit and 16-bit strings
		{`(^|[^\\])"\\\/Qngr\((-?[0-9]+)\)\\\/"`, `g`, []string{
			`{"a":"\/Qngr(12345)\/","b":"\u2030"}`,
			`{"a":"\/Qngr(-62135568000000)\/","c":"\\\/Qngr(99)\/"}`,
			`"\/Qngr(0)\/"`,
			`no match here \u2030`,
		}},

		// Alternation & backtracking
		{`qqqq|qqq|qq|q|ZZZZ|ZZZ|ZZ|Z|llll|ll|l`, `g`, []string{"qqqq, ZZZ q, llll", "xyz"}},
		{`(a+)+b`, ``, []string{"aaab", "aaaaac", "b", "ab"}},
		{`a+?b`, `g`, []string{"aaabaaab", "ab", "aaa"}},
		{`(a*)*b`, ``, []string{"aaab", "b", "aaa"}},
		{`(?:a*)+b`, ``, []string{"aaab", "b", "aaaa"}},

		// Multi-literal Teddy SIMD alternations (2..10 arms, /i, /iu, leading ^, interior RequiredTeddy)
		{`Fnsnev|Xbadhrebe|XUGZY`, `gi`, []string{
			strings.Repeat("ab", 15) + "fnsnev" + strings.Repeat("cd", 12) + "XUGZY",
			strings.Repeat("F", 20) + "Xbadhrebe",
			strings.Repeat("fxFX", 16),
			"Fnsne",
			"\u2030" + strings.Repeat("a", 20) + "xugzy",
		}},
		{`(?:ZFVR.(\d+\.\d+))|(?:(?:Sversbk|TenaCnenqvfb|Vprjrnfry).(\d+\.\d+))|(?:Bcren.(\d+\.\d+))|(?:NccyrJroXvg.(\d+(?:\.\d+)?))`, ``, []string{
			"Zbmvyyn/5.0 (Jvaqbjf; H; Jvaqbjf AG 5.1; ra-HF) NccyrJroXvg/528.9 (XUGZY, yvxr Trpxb)",
			strings.Repeat("Z S T V B N ", 8) + "Bcren/9.64",
			strings.Repeat("Z S T V B N ", 8),
		}},
		{`(\$\{0\})|(\$0\b)`, `g`, []string{
			strings.Repeat("x", 18) + "${0}" + strings.Repeat("$1", 10) + "$0 end",
			"$0",
			"${0}",
			strings.Repeat("$a", 20),
		}},
		{`^zz|foo|bar|qux`, `g`, []string{
			"zz" + strings.Repeat("a", 20) + "qux" + strings.Repeat("b", 17) + "foo",
			strings.Repeat("fbq", 15) + "zz",
			"zz",
			"fo",
		}},
		{`(?:a|b)cd`, `g`, []string{strings.Repeat("ab", 16) + "bcd" + strings.Repeat("x", 17) + "acd", "ac", "bc"}},
		{`a(b|c)`, `g`, []string{strings.Repeat("ax", 17) + "ac" + strings.Repeat("ay", 16) + "ab", "a"}},
		{`aa|bb|cc|dd|ee|ff|gg|hh|ii|jj`, `g`, []string{
			strings.Repeat("abcdefghij", 4) + "jj" + strings.Repeat("xy", 16) + "ii",
			strings.Repeat("abcdefghij", 5),
		}},
		{`sk|kx`, `iu`, []string{
			strings.Repeat("a", 20) + "\u017fk",
			strings.Repeat("a", 20) + "\u212ax",
			"SK KX",
		}},
		{`\?[\w\W]*(sevraqvq|punaaryvq|tebhcvq)=([^\&\?#]*)`, `i`, []string{
			"http://example.com/?" + strings.Repeat("a=1&", 40) + "SeVrAqVq=42&z=1",
			"http://example.com/?" + strings.Repeat("s=1&p=2&t=3&", 20),
			"http://example.com/noquery",
			"?tebhcvq=ok",
			"?se",
			"\u2030?" + strings.Repeat("x", 20) + "punaaryvq=99",
		}},
		{`.+(?:ei|vg|en|vr)[\/: ]([\d.]+)`, ``, []string{
			strings.Repeat("abcde", 20) + "en/1.2",
			strings.Repeat("abcde", 20),
			"xen:3.4",
			"en:3.4",
		}},
		{`(^|\s)lhv\-h(\s|$)`, ``, []string{
			strings.Repeat("a ", 20) + "lhv-h",
			"lhv-h",
			strings.Repeat(" ", 25) + "lhv-h ",
			strings.Repeat("a ", 20),
		}},

		// EndQuant / Trim patterns including UTF-16 surrogate pairs
		{`^\s*|\s*$`, `gu`, []string{"  a😀b  ", "a😀b", "   ", "", strings.Repeat("x", 30)}},
		{`^\s+|\s+$`, `gu`, []string{"  a😀b  ", "a😀b", "   ", "", "a😀  ", "  😀"}},
		{`\s+$`, `g`, []string{"hello   ", "   ", "hello", "", strings.Repeat("a", 30) + "  "}},
		{`\s*$`, `g`, []string{"hello   ", "   ", "hello", ""}},
		{`^a|b+$`, `g`, []string{"abbb", "bbb", "cccbbb", "ccc", "a"}},
		{`^a|b*$`, `g`, []string{"abbb", "bbb", "cccbbb", "ccc", "a", ""}},

		// Bounded quantifiers {n}, {n,m}, {n,} (REOP_set_i32 / REOP_loop* / check_advance)
		{`a{3}`, `g`, []string{"aa", "aaa", "aaaaaa"}},
		{`a{2,4}`, `g`, []string{"a", "aa", "aaa", "aaaa", "aaaaa"}},
		{`a{2,4}?`, `g`, []string{"a", "aa", "aaa", "aaaa", "aaaaa"}},
		{`(a?){2,5}b`, ``, []string{"b", "ab", "aaab", "aaaaab"}},
		{`(a*){2,4}b`, ``, []string{"b", "ab", "aaab", "aaaaab", "aaa"}},
		{`\|p:([a-z]{2})`, `i`, []string{"|p:en", "|P:FR", "|p:a"}},

		// Lookahead & negative lookahead (including captures inside lookahead)
		{`HF(?=;)`, `i`, []string{"hf;", "HF;", "hf:", "xxxHF;yyy"}},
		{`a(?=(b+))b`, ``, []string{"abbb", "ab", "ac"}},
		{`a(?=(b+))c|a(b+)`, ``, []string{"abbb", "ac"}},
		{`a(?!b)c`, ``, []string{"ac", "abc", "axc"}},
		{`^(?!foo)\w+`, ``, []string{"bar", "foo", "foobar", "fo"}},
		{`(?=(a+))a+b`, ``, []string{"aaab", "aaa"}},

		// Sticky (/y)
		{`foo`, `y`, []string{"foo", "xfoo", "foofoo"}},
		{`\s?;\s?`, `y`, []string{"; ", " ; ", "a;b", ";", ""}},
		{`[+, ]`, `y`, []string{"+", ",", " ", "a", ""}},
		{`\s+`, `y`, []string{"   abc", "\t\n\u00a0x", "abc", ""}},
		{`;\s*`, `y`, []string{";   abc", ";", "abc", ""}},

		// SIMD128 multi-byte literal, swizzle nibble-lookup, and fused `+` / `*` edge cases
		{`aaaab`, `g`, []string{strings.Repeat("a", 50) + "b", strings.Repeat("a", 16) + "b", "aaab", ""}},
		{`FooBar`, `gi`, []string{strings.Repeat("x", 33) + "fOoBaR" + strings.Repeat("y", 17), strings.Repeat("z", 64), "fooba"}},
		{`[aeiou02468]+`, `g`, []string{strings.Repeat("x", 15) + "a2e" + strings.Repeat("z", 17) + "8u", strings.Repeat("b", 48)}},
		{`[^a-zA-Z0-9\s]+`, `g`, []string{strings.Repeat("a", 18) + "!@#" + strings.Repeat("b", 16) + "\u00e9\u00fc", strings.Repeat("x", 35)}},
		{`[qZluUzfgsm\u00e9]+`, `g`, []string{strings.Repeat("a", 20) + "qZ\u00e9" + strings.Repeat("b", 19) + "sm", strings.Repeat("a", 40)}},
		{`[^+>~] [^+>~]`, `g`, []string{strings.Repeat("a", 19) + " b" + strings.Repeat("+", 17) + " c", "a b", "+++"}},
		{`\b\w+\b`, `g`, []string{strings.Repeat(" ", 18) + "hello_world_1234567890" + strings.Repeat(" ", 17) + "end", "   "}},
		{`\w+a`, `g`, []string{strings.Repeat("b", 20) + "a" + strings.Repeat("c", 18) + "a", "bbbb"}},
		{`\w*\b`, `g`, []string{"abc def", "", "  "}},
		{`([a-z]+)z`, ``, []string{strings.Repeat("a", 25) + "z", strings.Repeat("a", 25)}},
		{`((a)b)?`, ``, []string{"ab", "a", "x", ""}},
		{`((a|))`, ``, []string{"a", "b", ""}},
		{`^\s*$`, ``, []string{"", "   ", strings.Repeat(" ", 20), strings.Repeat(" ", 20) + "x"}},

		// Latin-1 & Unicode case-folding edge cases (0x80..0xff, ſ U+017F, K U+212A, emoji)
		{`é`, `i`, []string{"é", "É", "e", "xÉy"}},
		{`é`, `iu`, []string{"é", "É", "e", "xÉy"}},
		{`[a-z]`, `iu`, []string{"a", "Z", "\u017f", "\u212a", "0"}},
		{`s`, `iu`, []string{"s", "S", "\u017f", "x\u017fy"}},
		{`k`, `iu`, []string{"k", "K", "\u212a", "x\u212ay"}},
		{`s`, `i`, []string{"s", "S", "\u017f"}},
		{`k`, `i`, []string{"k", "K", "\u212a"}},
		{`\bkelvin\b`, `iu`, []string{"\u212aelvin", "kelvin", "a\u212aelvin"}},
		{`😀+`, `u`, []string{"😀😀", "a😀b", "x"}},
		{`[😀-🙏]+`, `gu`, []string{"a😀😁😂b🙏c", "plain"}},
		{`a`, `u`, []string{"😀a😀", "x😀y"}},

		// Declined patterns (backreferences & lookbehind) must still match identically via fallback
		{`(\w+)\s+\1`, `g`, []string{"the the cat", "a b c", "foo foo"}},
		{`(?<=foo)bar`, `g`, []string{"foobar", "bazbar", "foo_bar"}},
		{`(?<!foo)bar`, `g`, []string{"foobar", "bazbar"}},
	}

	for _, c := range cases {
		var sb strings.Builder
		sb.WriteString("runCase(")
		fmt.Fprintf(&sb, "%q, %q, [", c.pat, c.flags)
		for i, in := range c.inputs {
			if i > 0 {
				sb.WriteByte(',')
			}

			fmt.Fprintf(&sb, "%q", in)
		}

		sb.WriteString("])")

		callSrc := sb.String()
		want := evalString(t, refRT, callSrc)
		got := evalString(t, jitRT, callSrc)
		if got != want {
			t.Errorf("parity mismatch for /%s/%s:\n got: %s\nwant: %s", c.pat, c.flags, got, want)
		}
	}

	stats := ctrl.Stats()
	if stats.CompiledPatterns < 40 {
		t.Fatalf("expected >= 40 compiled patterns, got %+v", stats)
	}

	if stats.DeclinedPatterns < 3 {
		t.Fatalf("expected >= 3 declined patterns (backref/lookbehind), got %+v", stats)
	}
}

func TestRegExpJITMidSurrogateLastIndex(t *testing.T) {
	script := `
	(function() {
		var s = "a😀b";
		var out = [];
		var re = /😀/gu;
		for (var r = 0; r < 3; r++) {
			re.lastIndex = 2; // middle of surrogate pair (indices 1..2)
			var m = re.exec(s);
			out.push(m ? [m.index, m[0], re.lastIndex] : null);
		}
		var re2 = /a/gu;
		for (var r = 0; r < 3; r++) {
			re2.lastIndex = 2;
			var m2 = re2.exec(s);
			out.push(m2 ? [m2.index, m2[0], re2.lastIndex] : null);
		}
		return JSON.stringify(out);
	})()
	`

	refRT, err := qngg.New()
	if err != nil {
		t.Fatal(err)
	}
	defer refRT.Close()

	jitRT, err := qngg.New()
	if err != nil {
		t.Fatal(err)
	}
	defer jitRT.Close()

	ctrl, err := aot.EnableRegExpJIT(jitRT, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()

	want := evalString(t, refRT, script)
	got := evalString(t, jitRT, script)
	if got != want {
		t.Fatalf("mid-surrogate parity mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestRegExpJITBacktrackOverflowAndTimeout(t *testing.T) {
	t.Run("stack overflow falls back cleanly", func(t *testing.T) {
		// Deep nested alternation pushes > 8192 stack words on a long input,
		// triggering QJS_REGEXP_JIT_FALLBACK (-100) and seamless lre_exec fallback.
		script := `
		(function() {
			var re = /(?:a|a){0,5000}b/;
			var s = "a".repeat(3000) + "b";
			var r1 = re.exec(s);
			var r2 = re.exec(s);
			return (r1 && r1[0].length === 3001 && r2 && r2[0].length === 3001) ? "ok" : "bad";
		})()
		`

		rt, err := qngg.New()
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		ctrl, err := aot.EnableRegExpJIT(rt, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ctrl.Close()

		if got := evalString(t, rt, script); got != "ok" {
			t.Fatalf("got %q, want ok", got)
		}
	})

	t.Run("catastrophic backtracking honors context timeout", func(t *testing.T) {
		rt, err := qngg.New()
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		ctrl, err := aot.EnableRegExpJIT(rt, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ctrl.Close()

		// Warm up the pattern so it compiles to Wasm first.
		evalString(t, rt, `var evil = /(a+)+b/; evil.test("aab"); evil.test("aaab");`)
		if ctrl.Stats().CompiledPatterns == 0 {
			t.Fatal("expected evil regex to compile")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err = rt.Eval(ctx, `evil.test("a".repeat(40) + "X")`, qngg.WithFilename("timeout.js"))
		if err == nil {
			t.Fatal("expected interruption error on catastrophic backtracking")
		}
	})

	t.Run("long SIMD scan loop honors context timeout promptly", func(t *testing.T) {
		rt, err := qngg.New()
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		ctrl, err := aot.EnableRegExpJIT(rt, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ctrl.Close()

		evalString(t, rt, `
			var big = "abcdefghij".repeat(20000);
			var reTeddy = /sevraqvq|punaaryvq|tebhcvq/g;
			reTeddy.test(big);
			reTeddy.test(big);
		`)

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		t0 := time.Now()
		_, err = rt.Eval(ctx, `while (true) { reTeddy.lastIndex = 0; reTeddy.test(big); }`, qngg.WithFilename("simd_timeout.js"))
		if err == nil {
			t.Fatal("expected interruption error on infinite SIMD scan loop")
		}

		if elapsed := time.Since(t0); elapsed > 2*time.Second {
			t.Fatalf("SIMD interruption took too long: %v", elapsed)
		}
	})
}

func TestRegExpJITLRUEvictionTableCapAndGCABA(t *testing.T) {
	t.Run("LRU eviction stays bounded and ABA-safe", func(t *testing.T) {
		rt, err := qngg.New(qngg.WithMaxAOTTableSlots(32))
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		ctrl, err := aot.EnableRegExpJIT(rt, aot.RegExpConfig{Threshold: 1, MaxSlots: 4, SyncCompile: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ctrl.Close()

		script := `
		(function() {
			var res = [];
			for (var i = 0; i < 20; i++) {
				res.push(new RegExp("pat_" + i + "_(\\d+)"));
			}
			for (var round = 0; round < 3; round++) {
				for (var i = 0; i < res.length; i++) {
					var m = res[i].exec("xx pat_" + i + "_99 yy");
					if (!m || m[1] !== "99") return "fail-match-" + i;
					if (res[i].test("xx pat_" + ((i + 1) % 20) + "_99 yy")) return "fail-wrong-" + i;
				}
			}
			return "ok";
		})()
		`

		if got := evalString(t, rt, script); got != "ok" {
			t.Fatalf("got %q, want ok", got)
		}

		st := ctrl.Stats()
		if st.ActiveSlots > 4 {
			t.Fatalf("active slots %d exceeded MaxSlots 4", st.ActiveSlots)
		}

		if st.EvictedPatterns == 0 {
			t.Fatalf("expected LRU evictions, got stats %+v", st)
		}
	})

	t.Run("GC finalization ABA safety", func(t *testing.T) {
		rt, err := qngg.New()
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		ctrl, err := aot.EnableRegExpJIT(rt, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ctrl.Close()

		for round := range 5 {
			src := fmt.Sprintf(`
			(function() {
				for (var i = 0; i < 40; i++) {
					var r = new RegExp("r%d_k" + i + "_([a-z]+)");
					for (var k = 0; k < 3; k++) {
						var m = r.exec("prefix r%d_k" + i + "_hello suffix");
						if (!m || m[1] !== "hello") return "mismatch-" + i;
						if (r.test("prefix r%d_k" + (i + 1) + "_hello suffix")) return "aba-" + i;
					}
				}
				return "ok";
			})()
			`, round, round, round)
			if got := evalString(t, rt, src); got != "ok" {
				t.Fatalf("round %d: got %q, want ok", round, got)
			}

			rt.GC()
		}
	})
}

func TestRegExpJITSnapshotRestoreAndBaselineIntegration(t *testing.T) {
	rt, err := qngg.New()
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(context.Background(), rt, `
		var re = /user_(\d+)/g;
		function findUsers(s) {
			re.lastIndex = 0;
			var out = [];
			var m;
			while ((m = re.exec(s)) !== null) out.push(m[1]);
			return out.join(",");
		}
		findUsers("user_1 user_2");
		findUsers("user_3 user_4");
	`, aot.BaselineConfig{Filename: "snap.js"})
	if err != nil {
		t.Fatalf("EvalBaseline: %v", err)
	}

	if v.String() != "3,4" {
		t.Fatalf("got %q, want 3,4", v.String())
	}
	v.Free()

	snap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// Closing binding after Snapshot must be a safe no-op.
	if err := binding.Close(); err != nil {
		t.Fatalf("binding.Close after Snapshot: %v", err)
	}

	// Original runtime still works after Snapshot (with RegExp JIT disabled by snapshot).
	if got := evalString(t, rt, `findUsers("user_5 user_6")`); got != "5,6" {
		t.Fatalf("post-snapshot original runtime: got %q, want 5,6", got)
	}

	// Restored fresh runtime works without and with RegExp JIT re-enabled.
	rt2, err := snap.New()
	if err != nil {
		t.Fatalf("snap.New: %v", err)
	}
	defer rt2.Close()

	if got := evalString(t, rt2, `findUsers("user_7 user_8")`); got != "7,8" {
		t.Fatalf("snap.New before re-enable: got %q, want 7,8", got)
	}

	ctrl2, err := aot.EnableRegExpJIT(rt2, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
	if err != nil {
		t.Fatalf("EnableRegExpJIT on restored runtime: %v", err)
	}
	defer ctrl2.Close()

	if got := evalString(t, rt2, `findUsers("user_9 user_10")`); got != "9,10" {
		t.Fatalf("snap.New with RegExp JIT: got %q, want 9,10", got)
	}

	// In-place Restore on rt2 resets JIT state cleanly.
	if err := rt2.Restore(snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if got := evalString(t, rt2, `findUsers("user_11 user_12")`); got != "11,12" {
		t.Fatalf("after in-place Restore: got %q, want 11,12", got)
	}
}

func TestRegExpJITOctaneChecksumAndStats(t *testing.T) {
	baseBytes, err := os.ReadFile(filepath.Join("..", "benchmarks", "octane", "base.js"))
	if err != nil {
		t.Skipf("octane base.js unavailable: %v", err)
	}

	reBytes, err := os.ReadFile(filepath.Join("..", "benchmarks", "octane", "regexp.js"))
	if err != nil {
		t.Skipf("octane regexp.js unavailable: %v", err)
	}

	src := string(baseBytes) + "\n" + string(reBytes) + `
		BenchmarkSuite.ResetRNG();
		var bench = new RegExpBenchmark();
		bench.run();
		"ok";
	`

	rt, err := qngg.New()
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	ctrl, err := aot.EnableRegExpJIT(rt, aot.RegExpConfig{Threshold: 2, SyncCompile: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()

	// Run Octane RegExp via standalone EnableRegExpJIT (EvalBaseline + RegExpJIT
	// integration is already covered by TestBaselineOctaneParityAndGCLeak/RegExp).
	wrapped := fmt.Sprintf("(0, eval)(%q)", src)

	v, err := rt.Eval(context.Background(), wrapped, qngg.WithFilename("octane_regexp.js"))
	if err != nil {
		t.Fatalf("Eval Octane RegExp: %v", err)
	}
	defer v.Free()

	if v.String() != "ok" {
		t.Fatalf("got %q, want ok", v.String())
	}

	st := ctrl.Stats()
	t.Logf("Octane RegExp JIT stats: %+v", st)

	if st.CompiledPatterns < 150 {
		t.Fatalf("expected >= 150 compiled Octane RegExp patterns, got %+v", st)
	}
}

func TestRegExpJITSIMDBoundaries(t *testing.T) {
	refRT, err := qngg.New()
	if err != nil {
		t.Fatal(err)
	}
	defer refRT.Close()

	jitRT, err := qngg.New()
	if err != nil {
		t.Fatal(err)
	}
	defer jitRT.Close()

	ctrl, err := aot.EnableRegExpJIT(jitRT, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()

	// Exercise SIMD128 16-byte / 8-code-unit boundaries for lengths 0..64 across
	// pure literals, case-insensitive literals, required literals, swizzle char
	// filters, negated/Latin-1 char filters, and fused quantifiers.
	script := `
	(function() {
		var pats = [
			/needle/g,
			/NeEdLe/gi,
			/ab/g,
			/=/g,
			/d1/g,
			/[+, ]/g,
			/\s+/g,
			/\b\w+\b/g,
			/qqqq|qqq|qq|q|ZZZZ|ZZZ|ZZ|Z|llll|ll|l|mm|m/g,
			/[^\/:]+/g,
			/(^|[^\\])"\\\/Qngr\((-?[0-9]+)\)\\\/"/g,
			/[aeiou\u00e9\u00a0]+/g,
			/Fnsnev|Xbadhrebe|XUGZY/gi,
			/^zz|foo|bar|qux/g,
			/(\$\{0\})|(\$0\b)/g,
			/\?[\w\W]*(sevraqvq|punaaryvq|tebhcvq)=/gi,
			/^\s*|\s*$/g,
			/^\s+|\s+$/g,
			/\s+$/g
		];
		var out = [];
		for (var p = 0; p < pats.length; p++) {
			var re = pats[p];
			for (var round = 0; round < 2; round++) {
				for (var n = 0; n <= 48; n++) {
					var pad = "x".repeat(n);
					var s8 = pad + "needle, d1=1 $0 \u00e9 qqq XUGZY foo ?sevraqvq= \"\\/Qngr(42)\\/\" " + pad;
					var s16 = "\u2030" + pad + "NeEdLe d1=1 ${0} Fnsnev bar ?tebhcvq= \"\\/Qngr(-7)\\/\" " + pad;
					var tail8 = pad + "foo";
					var tail16 = "\u2030" + pad + "bar";
					var miss8 = "x".repeat(n);
					var miss16 = "\u2030" + "x".repeat(n);
					var inputs = [s8, s16, tail8, tail16, miss8, miss16];
					if (round === 1) {
						for (var k = 0; k < inputs.length; k++) {
							re.lastIndex = 0;
							var m = inputs[k].match(re);
							out.push(m ? m.join("|") : "");
						}
					} else {
						re.lastIndex = 0;
						re.exec(s8);
					}
				}
			}
		}
		return out.join("#");
	})()
	`

	want := evalString(t, refRT, script)
	got := evalString(t, jitRT, script)
	if got != want {
		t.Fatalf("SIMD boundary parity mismatch (len got=%d want=%d)", len(got), len(want))
	}
}

func BenchmarkRegExpJIT(b *testing.B) {
	ctx := context.Background()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "LiteralLong8Bit",
			src: `
			var s = "a".repeat(4000) + "NQ_VQ" + "b".repeat(4000);
			var re = /NQ_VQ/g;
			function run() {
				var sum = 0;
				for (var i = 0; i < 200; i++) {
					re.lastIndex = 0;
					var m = re.exec(s);
					if (m) sum += m.index;
				}
				return sum;
			}`,
		},
		{
			name: "LiteralICaseLong8Bit",
			src: `
			var s = "x".repeat(4000) + "fOoBaR" + "y".repeat(4000);
			var re = /foobar/gi;
			function run() {
				var sum = 0;
				for (var i = 0; i < 200; i++) {
					re.lastIndex = 0;
					var m = re.exec(s);
					if (m) sum += m.index;
				}
				return sum;
			}`,
		},
		{
			name: "ReqLiteralJSON16Bit",
			src: `
			var s = ('{"k":"val","num":123,"sym":"\u2030"},').repeat(60) + '"\\/Qngr(98765)\\/"';
			var re = /(^|[^\\])"\\\/Qngr\((-?[0-9]+)\)\\\/"/g;
			function run() {
				var sum = 0;
				for (var i = 0; i < 200; i++) {
					re.lastIndex = 0;
					var m = re.exec(s);
					if (m) sum += m.index;
				}
				return sum;
			}`,
		},
		{
			name: "CharClassSwizzle8Bit",
			src: `
			var s = "abcde0123456789".repeat(250) + "qqqq" + "abcde0123456789".repeat(250);
			var re = /qqqq|qqq|qq|q|ZZZZ|ZZZ|ZZ|Z|llll|ll|l|uu|u|UU|U|zz|z|ff|f|gg|g|sss|ss|s|mmm|mm|m/g;
			function run() {
				var sum = 0;
				for (var i = 0; i < 200; i++) {
					re.lastIndex = 0;
					var m = re.exec(s);
					if (m) sum += m.index;
				}
				return sum;
			}`,
		},
		{
			name: "WhitespaceScan8Bit",
			src: `
			var s = "abcdefghijklmnopqrstuvwxyz0123456789".repeat(120);
			var re = /^\s*|\s*$/g;
			function run() {
				var sum = 0;
				for (var i = 0; i < 200; i++) {
					sum += s.replace(re, "").length;
				}
				return sum;
			}`,
		},
		{
			name: "FusedQuantNegClass8Bit",
			src: `
			var s = "http://www.example.com/" + "pathsegment".repeat(300) + "?query=1#hash";
			var re = /(((\w+):\/\/)([^\/:]*)(:(\d+))?)?([^#?]*)(\?([^#]*))?(#(.*))?/;
			function run() {
				var sum = 0;
				for (var i = 0; i < 200; i++) {
					var m = re.exec(s);
					if (m) sum += m[7].length;
				}
				return sum;
			}`,
		},
		{
			name: "MultiLiteralTeddy8Bit",
			src: `
			var s = "s1p2t3f4x5z6n7b8".repeat(250) + "punaaryvq" + "s1p2t3f4x5z6n7b8".repeat(250);
			var re = /sevraqvq|punaaryvq|tebhcvq|Fnsnev|Xbadhrebe|XUGZY/gi;
			function run() {
				var sum = 0;
				for (var i = 0; i < 200; i++) {
					re.lastIndex = 0;
					var m = re.exec(s);
					if (m) sum += m.index;
				}
				return sum;
			}`,
		},
		{
			name: "RequiredTeddyQuery8Bit",
			src: `
			var s = "http://example.com/?" + "foo=bar&baz=qux&s=1&p=2&t=3&".repeat(140);
			var re = /\?[\w\W]*(sevraqvq|punaaryvq|tebhcvq)=([^\&\?#]*)/i;
			function run() {
				var sum = 0;
				for (var i = 0; i < 200; i++) {
					var m = re.exec(s);
					if (m) sum += m.index;
				}
				return sum;
			}`,
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			for _, enableJIT := range []bool{false, true} {
				label := "lre_exec"
				if enableJIT {
					label = "regexpjit"
				}

				b.Run(label, func(b *testing.B) {
					rt, err := qngg.New()
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(func() { rt.Close() })

					if enableJIT {
						ctrl, err := aot.EnableRegExpJIT(rt, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
						if err != nil {
							b.Fatal(err)
						}
						b.Cleanup(func() { _ = ctrl.Close() })
					}

					v, err := rt.Eval(ctx, tc.src, qngg.WithFilename("bench.js"))
					if err != nil {
						b.Fatal(err)
					}
					v.Free()

					runFn, err := rt.Get("run")
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(runFn.Free)

					// Warm up JIT.
					w, err := runFn.Call(ctx, nil)
					if err != nil {
						b.Fatal(err)
					}
					w.Free()

					for b.Loop() {
						r, err := runFn.Call(ctx, nil)
						if err != nil {
							b.Fatal(err)
						}
						r.Free()
					}
				})
			}
		})
	}
}

func FuzzRegExpDifferential(f *testing.F) {
	seeds := []struct {
		pat, flags, input string
	}{
		{`abc`, `g`, `abcxabc`},
		{`(a+)+b`, ``, `aaab`},
		{`^foo|bar$`, `gm`, "foo\nbar"},
		{`(?=(a+))a+b`, ``, `aaab`},
		{`[a-z0-9_]+`, `gi`, `Hello_123`},
		{`s|k`, `iu`, "\u017f\u212a"},
		{`a.b`, `su`, "a😀b\na\nb"},
		{`(\w{1,3})-(\d{2,4})`, `g`, `ab-123 cd-45`},
	}

	for _, s := range seeds {
		f.Add(s.pat, s.flags, s.input)
	}

	f.Fuzz(func(t *testing.T, pat, flags, input string) {
		if len(pat) > 64 || len(input) > 128 {
			return
		}

		// Filter to valid JS flag characters without duplicates.
		var cleanFlags strings.Builder
		seen := map[rune]bool{}
		for _, r := range flags {
			if strings.ContainsRune("gimsuyd", r) && !seen[r] {
				seen[r] = true
				cleanFlags.WriteRune(r)
			}
		}

		fStr := cleanFlags.String()

		refRT, err := qngg.New()
		if err != nil {
			t.Fatal(err)
		}
		defer refRT.Close()

		jitRT, err := qngg.New()
		if err != nil {
			t.Fatal(err)
		}
		defer jitRT.Close()

		ctrl, err := aot.EnableRegExpJIT(jitRT, aot.RegExpConfig{Threshold: 1, SyncCompile: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ctrl.Close()

		src := fmt.Sprintf(`
		(function() {
			var re;
			try {
				re = new RegExp(%q, %q);
			} catch (e) {
				return "SYNTAX_ERR";
			}
			var s = %q;
			var out = [];
			for (var r = 0; r < 2; r++) {
				re.lastIndex = 0;
				var m = re.exec(s);
				out.push(m ? [m.index, re.lastIndex, Array.from(m)] : [null, re.lastIndex]);
				re.lastIndex = 0;
				out.push(s.replace(re, "X"));
				re.lastIndex = 0;
				out.push(s.search(re));
			}
			return JSON.stringify(out);
		})()
		`, pat, fStr, input)

		refCtx, refCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		refVal, refErr := refRT.Eval(refCtx, src, qngg.WithFilename("fuzz.js"))
		refCancel()
		if refErr != nil {
			// Skip pathological patterns that time out in QuickJS itself.
			return
		}

		want := refVal.String()
		refVal.Free()

		jitCtx, jitCancel := context.WithTimeout(context.Background(), 2*time.Second)
		jitVal, jitErr := jitRT.Eval(jitCtx, src, qngg.WithFilename("fuzz.js"))
		jitCancel()
		if jitErr != nil {
			t.Fatalf("jit error for /%s/%s on %q (ref=%s): %v", pat, fStr, input, want, jitErr)
		}

		got := jitVal.String()
		jitVal.Free()

		if got != want {
			t.Fatalf("mismatch for /%s/%s on %q:\n got: %s\nwant: %s", pat, fStr, input, got, want)
		}
	})
}
