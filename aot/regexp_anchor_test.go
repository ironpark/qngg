package aot_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
)

// regexpAnchorHarnessJS runs a regexp from several lastIndex values, so
// that the JIT and the interpreter can be compared where a pattern starting
// with ^ must only try the start of the input.
const regexpAnchorHarnessJS = `
var anchorInputs = [
	"", "a", "ab", "abc", "bac", "Abc", "aab", "bc", "b\nab", "\na", "x\r\na",
	"x\u2028a", "   # heading", "#", "> quote\n# h", "  ## h2 x",
	"\ud83d\ude00b", "\ud83d\ude00\ud83d\ude00", "\ude00a", "aaab", "\u017f",
	"\u212a", "xa", "a\na\n",
];
function anchorCase(pat, flags) {
	var re = new RegExp(pat, flags), out = [];
	// Twice, so that a threshold of 1 runs the compiled code.
	for (var round = 0; round < 2; round++) {
		for (var i = 0; i < anchorInputs.length; i++) {
			var s = anchorInputs[i];
			for (var li = 0; li <= 3; li++) {
				re.lastIndex = li;
				var m = re.exec(s);
				out.push(m === null ? null : [m.index, m.slice(), m.groups], re.lastIndex);
				re.lastIndex = li;
				out.push(re.test(s), re.lastIndex);
			}
			re.lastIndex = 0;
			out.push(s.search(re), s.match(re), s.replace(re, "[$&]"), s.split(re));
		}
	}
	return JSON.stringify(out);
}
`

var regexpAnchorPatterns = []string{
	`^`, `^$`, `^a`, `^abc`, `^a*`, `^a+?b`, `^ {0,3}(?:#|>)`,
	`^ {0,3}(#{1,6})(?=\s|$)(.*)`, `^(a)|b`, `^a|^b`, `^a|b`, `b|^a`,
	`(?:^a|^b)c`, `(?:^a|b)c`, `(^a)`, `(^a)?b`, `(?:^a)?b`, `(?:^)?a`,
	`(?:^|x)a`, `(?:x|^)a`, `()^a`, `(?<n>^a)(?<m>b)?`, `^(?=a)\w+`,
	`^(?!a)\w`, `\b^a`, `^\b`, `^\s*$`, `^.`, `^[^]`, `^\uD83D`, `^.b`,
	`^\uD83D\uDE00`, `^(?:ab)+$`, `^(a|ab)(c|bcd)(d*)`, `^(?:a\n)*b`,
	`(?:^a)*b`, `(?:^a)+b`, `(?:^a){2,3}`, `(?m:^)a`, `(?-m:^)a`,
	`(?i:^A)`, `^A`, `^\u017f`, `^k`, `^a?`,
}

var regexpAnchorFlags = []string{"", "g", "y", "m", "gm", "i", "u", "gu", "v", "s", "gimsu"}

func TestRegExpJITStartAnchoredParity(t *testing.T) {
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

	evalString(t, refRT, regexpAnchorHarnessJS)
	evalString(t, jitRT, regexpAnchorHarnessJS)

	for _, pat := range regexpAnchorPatterns {
		for _, flags := range regexpAnchorFlags {
			if !strings.ContainsAny(flags, "uv") || evalString(t, refRT,
				fmt.Sprintf(`try { new RegExp(%q, %q); "ok" } catch (e) { "bad" }`, pat, flags)) == "ok" {
				call := fmt.Sprintf("anchorCase(%q, %q)", pat, flags)
				if got, want := evalString(t, jitRT, call), evalString(t, refRT, call); got != want {
					t.Errorf("/%s/%s:\n got: %s\nwant: %s", pat, flags, got, want)
				}
			}
		}
	}

	if st := ctrl.Stats(); st.CompiledPatterns < 300 {
		t.Fatalf("expected >= 300 compiled patterns, got %+v", st)
	}
}

// TestRegExpJITStartAnchoredLinear checks that compiled regexps starting
// with ^ only try the start of the input: each exec below would scan a
// megabyte otherwise.
func TestRegExpJITStartAnchoredLinear(t *testing.T) {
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

	start := time.Now()
	got := evalString(t, rt, `
		var s = "x".repeat(1 << 20), n = 0;
		var re = /^ {0,3}(?:#|>)/, reg = /^(?:x)y/g, rex = /^ab|^cd/;
		for (var i = 0; i < 200; i++) {
			if (re.exec(s) !== null || rex.test(s) || s.search(re) !== -1) throw new Error("match");
			reg.lastIndex = 7;
			if (reg.exec(s) !== null || reg.lastIndex !== 0) throw new Error("match g");
			n++;
		}
		n`)
	elapsed := time.Since(start)

	if got != "200" {
		t.Fatalf("got %s, want 200", got)
	}

	if st := ctrl.Stats(); st.CompiledPatterns < 3 || st.DeclinedPatterns != 0 {
		t.Fatalf("expected the 3 patterns compiled, got %+v", st)
	}

	if elapsed > 250*time.Millisecond {
		t.Fatalf("anchored regexps scanned the input: %v", elapsed)
	}
}
