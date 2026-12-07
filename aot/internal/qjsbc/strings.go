package qjsbc

import (
	"encoding/binary"
	"unicode/utf16"
	"unicode/utf8"
)

// jsStringLenMax is QuickJS's JS_STRING_LEN_MAX.
const jsStringLenMax = 1<<30 - 1

// wireString is one decoded JS_ReadString payload.
type wireString struct {
	// text is the UTF-8 rendering; a lone UTF-16 surrogate becomes U+FFFD.
	text string
	// key is the WTF-8 encoding of the UTF-16 code units: it equals text
	// for well-formed strings and, unlike text, is injective on the code
	// unit sequence (8-bit and 16-bit strings with equal contents share it).
	key        string
	wellFormed bool
}

// readString decodes a JS_WriteString payload: a LEB128 header len<<1|wide
// followed by len Latin-1 bytes or len UTF-16LE code units.
func (r *reader) readString(what string) (wireString, error) {
	start := r.pos

	hdr, err := r.uleb32(what)
	if err != nil {
		return wireString{}, err
	}

	wide := hdr&1 != 0
	n := hdr >> 1

	if n > jsStringLenMax {
		return wireString{}, r.errAt(start, ErrMalformed, "%s: string length %d too long", what, n)
	}

	size := n
	if wide {
		size *= 2
	}

	raw, err := r.bytes(size, what)
	if err != nil {
		return wireString{}, err
	}

	if !wide {
		s := latin1ToUTF8(raw)

		return wireString{text: s, key: s, wellFormed: true}, nil
	}

	key, lone := utf16LEToUTF8(raw, true)
	if !lone {
		return wireString{text: key, key: key, wellFormed: true}, nil
	}

	text, _ := utf16LEToUTF8(raw, false)

	return wireString{text: text, key: key, wellFormed: false}, nil
}

// latin1ToUTF8 converts an 8-bit QuickJS string (ISO-8859-1) to UTF-8.
func latin1ToUTF8(b []byte) string {
	i := 0
	for i < len(b) && b[i] < utf8.RuneSelf {
		i++
	}

	if i == len(b) {
		return string(b)
	}

	out := make([]byte, i, len(b)+(len(b)-i))
	copy(out, b[:i])

	for _, c := range b[i:] {
		out = utf8.AppendRune(out, rune(c))
	}

	return string(out)
}

// utf16LEToUTF8 converts UTF-16LE code units to UTF-8. Surrogate pairs are
// combined; a lone surrogate is written as its 3-byte WTF-8 sequence when
// wtf8 is set and as U+FFFD otherwise. lone reports whether one was seen.
func utf16LEToUTF8(raw []byte, wtf8 bool) (s string, lone bool) {
	n := len(raw) / 2
	out := make([]byte, 0, n+n/2)

	for i := 0; i < n; i++ {
		u := rune(binary.LittleEndian.Uint16(raw[2*i:]))

		if utf16.IsSurrogate(u) {
			if u < 0xDC00 && i+1 < n {
				u2 := rune(binary.LittleEndian.Uint16(raw[2*i+2:]))
				if c := utf16.DecodeRune(u, u2); c != utf8.RuneError {
					out = utf8.AppendRune(out, c)
					i++

					continue
				}
			}

			lone = true

			if wtf8 {
				out = append(out, 0xE0|byte(u>>12), 0x80|byte(u>>6)&0x3F, 0x80|byte(u)&0x3F)

				continue
			}

			u = utf8.RuneError
		}

		out = utf8.AppendRune(out, u)
	}

	return string(out), lone
}
