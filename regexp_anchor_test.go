package qngg

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// regexpAnchorHarnessJS runs every pattern of a corpus twice: as written,
// and behind an empty lookahead "(?=)", which matches like nothing at all
// but keeps libregexp from seeing that the pattern starts with ^, so the
// second run takes the generic search loop. Both must give the same
// results; run returns the first difference, or "" if there is none.
const regexpAnchorHarnessJS = `
function runAll(re, s, lastIndex) {
	var out = [];
	re.lastIndex = lastIndex;
	if (re.global || re.sticky) {
		for (var i = 0; i < 8; i++) {
			var m = re.exec(s);
			out.push(m === null ? null : [m.index, m.slice(), m.groups], re.lastIndex);
			if (m === null) break;
			if (m[0] === "") re.lastIndex++;
		}
	} else {
		var m = re.exec(s);
		out.push(m === null ? null : [m.index, m.slice(), m.groups], re.lastIndex);
	}
	re.lastIndex = lastIndex;
	out.push(re.test(s), re.lastIndex);
	re.lastIndex = lastIndex;
	out.push(s.search(re), s.match(re), s.replace(re, "[$&]"), s.split(re));
	if (re.global) out.push(Array.from(s.matchAll(re), function (m) { return [m.index, m.slice()]; }));
	return JSON.stringify(out);
}
// Strings with lone surrogates cannot come from Go.
var inputs = [
	"", "a", "ab", "abc", "bac", "Abc", "aab", "ac", "bc", "b\nab", "\na",
	"x\r\na", "x\u2028a", "   # heading", "#", "> quote\n# h", "  ## h2 x",
	"\ud83d\ude00b", "\ud83d\ude00\ud83d\ude00", "\ude00a", "\ud83da",
	"aaab", "abcd", "\u017f", "\u212a", "xa", "a\na\n",
];
function run(patterns, flagsList) {
	var checked = 0;
	for (var p = 0; p < patterns.length; p++) {
		for (var f = 0; f < flagsList.length; f++) {
			var flags = flagsList[f], re, ref;
			try {
				re = new RegExp(patterns[p], flags);
			} catch (e) {
				continue; // e.g. Annex B syntax with u or v
			}
			ref = new RegExp("(?=)" + patterns[p], flags);
			for (var i = 0; i < inputs.length; i++) {
				for (var li = 0; li <= 3; li++) {
					var got = runAll(re, inputs[i], li), want = runAll(ref, inputs[i], li);
					if (got !== want)
						return "/" + patterns[p] + "/" + flags + " on " + JSON.stringify(inputs[i]) +
							" lastIndex " + li + ": got " + got + ", want " + want;
					checked++;
				}
			}
		}
	}
	return "checked " + checked;
}
`

var regexpAnchorPatterns = []string{
	`^`,
	`^$`,
	`^a`,
	`^abc`,
	`^a*`,
	`^a+?b`,
	`^ {0,3}(?:#|>)`,
	`^ {0,3}(#{1,6})(?=\s|$)(.*)`,
	`^(a)|b`,
	`^a|^b`,
	`^a|b`,
	`b|^a`,
	`(?:^a|^b)c`,
	`(?:^a|b)c`,
	`(^a)`,
	`(^a)?b`,
	`(?:^a)?b`,
	`(?:^)?a`,
	`(?:^|x)a`,
	`(?:x|^)a`,
	`(?:)^a`,
	`()^a`,
	`(?<n>^a)(?<m>b)?`,
	`^(?=a)\w+`,
	`^(?!a)\w`,
	`(?<=^)a`,
	`(?<=^a)b`,
	`(?<!^)a`,
	`^(?<=^)a`,
	`\b^a`,
	`^\b`,
	`^\s*$`,
	`^.`,
	`^[^]`,
	`^\uD83D`,
	`^.b`,
	`^😀`,
	`^(?:ab)+$`,
	`^(a|ab)(c|bcd)(d*)`,
	`^(?:a\n)*b`,
	`(?:^a)*b`,
	`(?:^a)+b`,
	`(?m:^)a`,
	`(?-m:^)a`,
	`(?i:^A)`,
	`^A`,
	`^ſ`,
	`^k`,
	`^(?:)`,
	`^a?`,
}

var regexpAnchorFlags = []string{"", "g", "y", "gy", "m", "gm", "i", "gi", "u", "gu", "v", "my", "s", "d", "gimsu"}


func TestRegExpStartAnchoredParity(t *testing.T) {
	rt, err := New()
	require.NoError(t, err)
	defer rt.Close()

	_, err = rt.Eval(context.Background(), regexpAnchorHarnessJS, WithFilename("harness.js"))
	require.NoError(t, err)

	g := rt.Global()
	defer g.Free()

	res, err := g.Invoke(context.Background(), "run", regexpAnchorPatterns, regexpAnchorFlags)
	require.NoError(t, err)
	defer res.Free()

	got := res.String()
	require.Regexp(t, `^checked \d+$`, got)
	t.Log(got)
}

// TestRegExpStartAnchoredResults checks literal results of patterns
// anchored with ^ where the regexp starts at a later position.
func TestRegExpStartAnchoredResults(t *testing.T) {
	rt, err := New()
	require.NoError(t, err)
	defer rt.Close()

	tests := []struct{ code, want string }{
		{`/^a/.exec("ba")`, `null`},
		{`JSON.stringify(/^a/.exec("ab"))`, `["a"]`},
		{`var re = /^a/g; re.lastIndex = 1; JSON.stringify([re.exec("aa"), re.lastIndex])`, `[null,0]`},
		{`var re = /^a/g; JSON.stringify([re.exec("aa"), re.lastIndex, re.exec("aa"), re.lastIndex])`, `[["a"],1,null,0]`},
		{`var re = /^a/y; re.lastIndex = 1; JSON.stringify([re.exec("aa"), re.lastIndex])`, `[null,0]`},
		{`var re = /^a/my; re.lastIndex = 2; JSON.stringify([re.exec("a\na"), re.lastIndex])`, `[["a"],3]`},
		{`var re = /^a/gm; JSON.stringify("a\na\nba".match(re))`, `["a","a"]`},
		{`JSON.stringify("a\na".match(/^a/g))`, `["a"]`},
		{`"aaa".replace(/^a/g, "x")`, `xaa`},
		{`JSON.stringify("a,^a,b".split(/^a/))`, `["",",^a,b"]`},
		{`JSON.stringify(/^a|b/.exec("cb"))`, `["b"]`},
		{`JSON.stringify(/(^a)?b/.exec("ab cb"))`, `["ab","a"]`},
		{`JSON.stringify(/(?:^a)?c/.exec("bc"))`, `["c"]`},
		{`JSON.stringify(/(?<=^a)b/.exec("ab"))`, `["b"]`},
		{`JSON.stringify(/^(?=b)/.exec("ab"))`, `null`},
		{`JSON.stringify(/^$/.exec(""))`, `[""]`},
		{`JSON.stringify(/^/g[Symbol.replace]("", "x"))`, `"x"`},
		{`JSON.stringify(/^A/i.exec("abc"))`, `["a"]`},
		// cindex 1 in the middle of a surrogate pair goes back to 0 with u.
		{`var re = /^😀/gu; re.lastIndex = 1; var m = re.exec("😀"); JSON.stringify([m && m.index, re.lastIndex])`, `[0,2]`},
		{`var re = /^\uDE00/g; re.lastIndex = 1; var m = re.exec("😀"); JSON.stringify([m && m.index, re.lastIndex])`, `[null,0]`},
	}
	for _, tc := range tests {
		v, err := rt.Eval(context.Background(), tc.code)
		require.NoError(t, err, tc.code)
		require.Equal(t, tc.want, v.String(), tc.code)
		v.Free()
	}
}

// TestRegExpStartAnchoredLinear checks that a regexp starting with ^ which
// fails at its start position does not go on to try the rest of the string:
// each exec below would scan a megabyte without the fix.
func TestRegExpStartAnchoredLinear(t *testing.T) {
	rt, err := New()
	require.NoError(t, err)
	defer rt.Close()

	const code = `
		var s = "x".repeat(1 << 20), n = 0;
		var re = /^ {0,3}(?:#|>)/, reg = /^(?:x)y/g, rex = /^ab|^cd/;
		for (var i = 0; i < 200; i++) {
			if (re.exec(s) !== null || rex.test(s) || s.search(re) !== -1) throw new Error("match");
			reg.lastIndex = 7;
			if (reg.exec(s) !== null || reg.lastIndex !== 0) throw new Error("match g");
			n++;
		}
		n`
	start := time.Now()
	v, err := rt.Eval(context.Background(), code)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Equal(t, int32(200), v.Int32())
	v.Free()
	// Scanning takes seconds; trying the start position only takes a few
	// milliseconds, most of them to build the string.
	require.Less(t, elapsed, 250*time.Millisecond, "anchored regexps scanned the input")
	t.Logf("%v", elapsed)
}

func TestRegExpStartAnchoredMarkdownRepro(t *testing.T) {
	rt, err := New()
	require.NoError(t, err)
	defer rt.Close()

	const code = `
		var s = "x".repeat(76000), n = 0; const re = /^ {0,3}(?:#|>)/;
		while (s.length) { re.exec(s); s = s.substring(20); n++ }
		n`
	start := time.Now()
	v, err := rt.Eval(context.Background(), code)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Equal(t, int32(3800), v.Int32())
	v.Free()
	// About 700 ms when each exec scans the rest of the string, under 1 ms
	// when it only tries the start.
	require.Less(t, elapsed, 100*time.Millisecond, "anchored regexps scanned the input")
	t.Logf("%v", elapsed)
}
