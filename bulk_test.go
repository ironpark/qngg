package qngg

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBulkConversion(t *testing.T) {
	rt := must(New(WithLeakCheck()))
	// Registered first, so it runs after the cleanups freeing the values.
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	ctx := context.Background()
	eval := func(code string) *Value {
		t.Helper()

		v, err := rt.Eval(ctx, code, WithFilename("bulk.js"))
		require.NoError(t, err)
		t.Cleanup(v.Free)

		return v
	}

	t.Run("large_objects_and_strings", func(t *testing.T) {
		// Records past the 4 KiB output buffer come back by pointer.
		v := eval(`const o = {}; for (let i = 0; i < 2000; i++) o["key" + i] = "v".repeat(i % 50) + i; o`)

		m := must(v.As[map[string]string]())
		require.Len(t, m, 2000)
		assert.Equal(t, strings.Repeat("v", 1999%50)+"1999", m["key1999"])

		arr := eval(`Array.from({length: 3000}, (_, i) => i % 2 ? "s" + i : i)`)
		items := must(arr.As[[]any]())
		require.Len(t, items, 3000)
		assert.Equal(t, "s2999", items[2999])
		assert.Equal(t, int64(2998), items[2998])
	})

	t.Run("unicode_and_nul", func(t *testing.T) {
		v := eval(`({"키": "값 🎉", "nul": "a\0b", "": "empty"})`)
		m := must(v.As[map[string]string]())
		assert.Equal(t, map[string]string{"키": "값 🎉", "nul": "a\x00b", "": "empty"}, m)

		back := must(rt.ToValue(m))
		defer back.Free()
		nul := must(back.Get("nul"))
		defer nul.Free()
		assert.Equal(t, "a\x00b", nul.String())
	})

	t.Run("throwing_getters", func(t *testing.T) {
		v := eval(`({a: 1, get b() { throw new Error("no") }, c: 3})`)
		assert.Equal(t, map[string]any{"a": int64(1), "c": int64(3)}, must(v.As[map[string]any]()))

		arr := eval(`const a = [1, 2]; Object.defineProperty(a, 1, {get() { throw new Error("bad element") }}); a`)
		_, err := arr.As[[]int]()
		assert.ErrorContains(t, err, "bad element")
	})

	t.Run("holes_symbols_maps_sets", func(t *testing.T) {
		assert.Equal(t, []any{int64(1), nil, int64(3)}, must(eval(`[1, , 3]`).As[[]any]()))

		jsMap := eval(`new Map([["a", 1], ["b", "two"]])`)
		assert.Equal(t, map[string]any{"a": int64(1), "b": "two"}, must(jsMap.As[map[string]any]()))

		set := eval(`new Set(["x", "y"])`)
		assert.Equal(t, []string{"x", "y"}, must(set.As[[]string]()))
	})

	t.Run("go_to_js", func(t *testing.T) {
		type level string

		type inner struct {
			Level level    `json:"level"`
			Tags  []string `json:"tags"`
		}

		type outer struct {
			Name  string         `json:"name"`
			Count int            `json:"count"`
			Ratio float32        `json:"ratio"`
			On    bool           `json:"on"`
			Big   int64          `json:"big"`
			Any   any            `json:"any"`
			Nil   any            `json:"nil"`
			Inner *inner         `json:"inner"`
			Meta  map[int]string `json:"meta"`
			Proto map[string]int `json:"proto"`
		}

		in := outer{
			Name: "n", Count: 3, Ratio: 0.5, On: true, Big: 1 << 40, Any: []any{"x", 1.5, nil},
			Inner: &inner{Level: "high", Tags: []string{"a", "b"}},
			Meta:  map[int]string{1: "one"},
			Proto: map[string]int{"__proto__": 1},
		}

		v := must(rt.ToValue(in))
		defer v.Free()

		got := must(rt.Eval(ctx, `(o) => JSON.stringify([o.name, o.count, o.ratio, o.on, o.big, o.any, o.nil,
			o.inner.level, o.inner.tags, o.meta[1], Object.getPrototypeOf(o.proto) === Object.prototype,
			Object.hasOwn(o.proto, "__proto__")])`, WithFilename("check.js"),
		))
		defer got.Free()

		out := must(got.Call(ctx, nil, v))
		defer out.Free()
		assert.Equal(t, `["n",3,0.5,true,1099511627776,["x",1.5,null],null,"high",["a","b"],"one",true,true]`, out.String())
	})

	t.Run("go_to_js_errors", func(t *testing.T) {
		// The values converted before the failing one are freed.
		_, err := rt.ToValue([]any{"a", map[string]any{"x": []int{1}}, errors.New("e"), unsafe.Pointer(nil)})
		require.Error(t, err)

		_, err = rt.ToValue(map[string]any{"ok": struct{ S []string }{S: []string{"s"}}, "bad": unsafe.Pointer(nil)})
		require.Error(t, err)

		v := must(rt.ToValue([]string{"still", "works"}))
		defer v.Free()
		assert.Equal(t, "still,works", v.String())
	})
}
