// Package sourcemap decodes single-source inline v3 maps for QuickJS.
package sourcemap

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"
)

const (
	Directive = "//# sourceMappingURL=data:application/json"
	maxSize   = 4 << 20
	alphabet  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
)

// Split removes a final standalone inline directive. External URLs are never fetched.
func Split(src string) (code, payload string) {
	trimmed := strings.TrimRight(src, " \t\r\n")
	start := strings.LastIndexByte(trimmed, '\n') + 1

	tail, ok := strings.CutPrefix(strings.TrimLeft(trimmed[start:], " \t"), Directive)
	if !ok {
		return src, ""
	}

	tail = strings.TrimPrefix(tail, ";charset=utf-8")

	data, ok := strings.CutPrefix(tail, ";base64,")
	if !ok || data == "" || !base64Text(data) {
		return src, ""
	}

	return src[:start], data
}

// Require a standalone payload. A directive-like line inside a block
// comment or continued string can include its closing delimiter.
func base64Text(data string) bool {
	for i := range len(data) {
		c := data[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '+', c == '/', c == '=':
		default:
			return false
		}
	}

	return true
}

// Decode returns a packed QNGGSourceMap for the compiler, or nil on invalid
// or oversized input. The runtime's filename identifies the original source.
func Decode(code, payload string) []byte {
	if len(payload) == 0 || len(payload) > maxSize {
		return nil
	}

	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil
	}

	var doc struct {
		Version  int      `json:"version"`
		Sources  []string `json:"sources"`
		Mappings string   `json:"mappings"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.Version != 3 || len(doc.Sources) != 1 {
		return nil
	}

	return decodeMappings(code, doc.Mappings)
}

// VLQ values have five data bits per digit, low bits first, with the
// sign in bit zero. Reject overflow before applying the delta.
func delta(s *string, previous int) (int, bool) {
	var v uint64

	for shift := 0; shift <= 30 && *s != ""; shift += 5 {
		digit := strings.IndexByte(alphabet, (*s)[0])
		if digit < 0 {
			return 0, false
		}

		*s = (*s)[1:]

		v |= uint64(digit&31) << shift
		if digit < 32 {
			n := int64(v >> 1)
			if v&1 != 0 {
				n = -n
			}

			n += int64(previous)

			return int(n), v != 1 && v <= math.MaxUint32 && n >= 0 && n < math.MaxInt32
		}
	}

	return 0, false
}

// Only the generated column resets at a line break. The original position
// and optional name index accumulate across lines and unmapped segments.
type position struct{ line, column, name int }

func (p *position) original(seg string) (int, int, bool) {
	if seg == "" {
		return 0, 0, true
	}

	source, ok := delta(&seg, 0)
	if !ok || source != 0 {
		return 0, 0, false
	}

	p.line, ok = delta(&seg, p.line)
	if !ok {
		return 0, 0, false
	}

	p.column, ok = delta(&seg, p.column)
	if !ok {
		return 0, 0, false
	}

	if seg != "" {
		p.name, ok = delta(&seg, p.name)
		if !ok || seg != "" {
			return 0, 0, false
		}
	}

	return p.line + 1, p.column + 1, true
}

// Generated columns count UTF-16 code units. QuickJS uses UTF-8 byte
// offsets. Walk each generated line once, keeping original columns in UTF-16.
func decodeMappings(code, mappings string) []byte {
	result := make([]byte, 4, min(maxSize, 4+len(mappings)*3))

	var original position

	line := 0
	for row := range strings.SplitSeq(mappings, ";") {
		line++

		var js string

		js, code, _ = strings.Cut(code, "\n")

		if row == "" {
			continue
		}

		units, offset := 0, 0
		for seg := range strings.SplitSeq(row, ",") {
			col, ok := delta(&seg, units)
			if !ok || col < units {
				return nil
			}

			for units < col && offset < len(js) {
				r, n := utf8.DecodeRuneInString(js[offset:])
				offset += n

				units++
				if r > 0xffff {
					units++
				}
			}

			if units != col || len(result)+16 > maxSize {
				return nil
			}

			l, c, valid := original.original(seg)
			if !valid {
				return nil
			}

			for _, v := range [...]int{line, offset + 1, l, c} {
				result = binary.LittleEndian.AppendUint32(result, uint32(v))
			}
		}
	}

	if len(result) == 4 {
		return nil
	}

	binary.LittleEndian.PutUint32(result, uint32((len(result)-4)/16))

	return result
}
