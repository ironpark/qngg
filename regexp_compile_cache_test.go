package qngg

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRegExpCompileCache(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	eval := func(src string) {
		t.Helper()
		v, err := rt.EvalAs[bool](context.Background(), src)
		require.NoError(t, err)
		require.True(t, v)
	}

	eval(`(() => {
		const a = new RegExp("a", "g");
		a.lastIndex = 1;
		const b = new RegExp("a", "g");
		if (a === b || b.lastIndex !== 0 || !b.test("ba") ||
		    a.lastIndex !== 1 || b.lastIndex !== 2) return false;
		if (!new RegExp("a", "i").test("A") || new RegExp("a").test("A")) return false;
		try { new RegExp("a", "gg"); return false; } catch (e) {
			if (!(e instanceof SyntaxError)) return false;
		}
		if (!new RegExp("a\0b").test("a\0b") || new RegExp("a\0c").test("a\0b")) return false;
		// a must still work after eviction.
		return a.exec("baa").index === 1;
	})()`)

	// Drop the first object, leaving only the cache's bytecode reference.
	eval(`new RegExp("(?<face>😀)", "uy").test("😀")`)
	rt.GC()
	eval(`(() => {
		const r = new RegExp("(?<face>😀)", "yu");
		if (r.exec("x😀") !== null) return false;
		r.lastIndex = 1;
		const m = r.exec("x😀");
		for (let i = 0; i < 2000; i++) {
			const s = "p" + i;
			new RegExp(s);
			if (!new RegExp(s).test(s)) return false;
		}
		return m.groups.face === "😀" && r.lastIndex === 3 &&
		       new RegExp("x".repeat(300)).test("x".repeat(300));
	})()`)
	rt.GC()
}
