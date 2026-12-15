package sourcemap

import (
	"encoding/base64"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVLQ(t *testing.T) {
	for _, tc := range []struct {
		s string
		n int
	}{{"A", 0}, {"C", 1}, {"D", -1}, {"gB", 16}, {"hB", -16}, {"+B", 31}, {"gqB", 672}} {
		s := tc.s + ","
		got, ok := delta(&s, 100)
		require.True(t, ok, tc.s)
		require.Equal(t, 100+tc.n, got)
		require.Equal(t, ",", s)
	}
	for _, s := range []string{"", "?", "g", "D", "///////A", "ggggggE"} {
		_, ok := delta(&s, 0)
		require.False(t, ok)
	}
}

func TestInline(t *testing.T) {
	const code = "🎉x\nabc\n"
	data := base64.StdEncoding.EncodeToString([]byte(`{"version":3,"sources":["app.ts"],"names":["x"],"mappings":"AAEIA,E;CACF"}`))
	js, payload := Split(code + Directive + ";charset=utf-8;base64," + data + "\r\n")
	require.Equal(t, code, js)
	packed := Decode(js, payload)
	// count, then one-based (generated line, byte column, original line, UTF-16 column).
	var words []uint32
	for len(packed) > 0 {
		words = append(words, binary.LittleEndian.Uint32(packed))
		packed = packed[4:]
	}
	require.Equal(t, []uint32{3, 1, 1, 3, 5, 1, 5, 0, 0, 2, 2, 4, 3}, words)
}

func TestInvalid(t *testing.T) {
	for _, mapping := range []string{"", ";", "A,", "AA", "AAA", "AAAAAA", "ACAA", "AADA", "CAAA,DAAA", "g", "!", "gBAAA", strings.Repeat("A,", maxSize/16) + "A"} {
		if decodeMappings("xyz", mapping) != nil {
			t.Fatalf("accepted invalid mappings (length %d)", len(mapping))
		}
	}
	for _, json := range []string{"!", "{}", `{"version":2,"sources":["x"],"mappings":"AAAA"}`, `{"version":3,"sources":["x","y"],"mappings":"AAAA"}`} {
		require.Nil(t, Decode("abc", base64.StdEncoding.EncodeToString([]byte(json))))
	}
	require.Nil(t, Decode("", "!"))
	require.Nil(t, Decode("", strings.Repeat("A", maxSize+1)))
	for _, src := range []string{
		"//# sourceMappingURL=x.js.map",
		"x " + Directive + ";base64,AA==",
		Directive + ";base64,AA==\nrun()",
		"/*\n" + Directive + ";base64,AA==*/",
	} {
		js, payload := Split(src)
		require.Equal(t, src, js)
		require.Empty(t, payload)
	}
}
