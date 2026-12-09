package regexpjit_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/ironpark/qngg/aot/internal/regexpjit"
)

func buildTestBytecode(flags regexpjit.Flags, capCount, regCount uint8, body []byte) []byte {
	buf := make([]byte, 8+len(body))
	binary.LittleEndian.PutUint16(buf[0:2], uint16(flags))
	buf[2] = capCount
	buf[3] = regCount
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(body)))
	copy(buf[8:], body)

	return buf
}

func appendU16(b []byte, v uint16) []byte {
	return binary.LittleEndian.AppendUint16(b, v)
}

func appendU32(b []byte, v uint32) []byte {
	return binary.LittleEndian.AppendUint32(b, v)
}

func TestDecodeValidationAndDeclines(t *testing.T) {
	t.Parallel()

	t.Run("short header", func(t *testing.T) {
		t.Parallel()
		_, err := regexpjit.Decode([]byte{1, 2, 3})
		if !regexpjit.IsDeclined(err) {
			t.Fatalf("expected declined error, got %v", err)
		}
	})

	t.Run("backref declined", func(t *testing.T) {
		t.Parallel()
		body := []byte{
			byte(regexpjit.OpSaveStart), 0,
			byte(regexpjit.OpBackReference), 1, 1,
			byte(regexpjit.OpSaveEnd), 0,
			byte(regexpjit.OpMatch),
		}
		_, err := regexpjit.Decode(buildTestBytecode(0, 2, 0, body))
		if !regexpjit.IsDeclined(err) {
			t.Fatalf("expected declined error for backref, got %v", err)
		}
	})

	t.Run("lookbehind prev declined", func(t *testing.T) {
		t.Parallel()
		body := []byte{
			byte(regexpjit.OpSaveStart), 0,
			byte(regexpjit.OpPrev),
			byte(regexpjit.OpSaveEnd), 0,
			byte(regexpjit.OpMatch),
		}
		_, err := regexpjit.Decode(buildTestBytecode(0, 1, 0, body))
		if !regexpjit.IsDeclined(err) {
			t.Fatalf("expected declined error for lookbehind, got %v", err)
		}
	})

	t.Run("range16 ffff infinity expansion", func(t *testing.T) {
		t.Parallel()
		var body []byte
		body = append(body, byte(regexpjit.OpSaveStart), 0)
		body = append(body, byte(regexpjit.OpRange))
		body = appendU16(body, 2)
		body = appendU16(body, 0)
		body = appendU16(body, 'a'-1)
		body = appendU16(body, 'a'+1)
		body = appendU16(body, 0xffff)
		body = append(body, byte(regexpjit.OpSaveEnd), 0, byte(regexpjit.OpMatch))

		prog, err := regexpjit.Decode(buildTestBytecode(regexpjit.FlagSticky, 1, 0, body))
		if err != nil {
			t.Fatalf("unexpected decode error: %v", err)
		}

		got := prog.Insts[1].Ranges
		if len(got) != 2 || got[1].Hi != 0xffffffff {
			t.Fatalf("expected last 0xffff expanded to 0xffffffff, got %+v", got)
		}
	})
}

func TestAnalyzePureLiteralAndUnicodeKS(t *testing.T) {
	t.Parallel()

	// Unanchored wrapper + save_start 0 + char 'a' + char 'b' + save_end 0 + match.
	var body []byte
	body = append(body, byte(regexpjit.OpSplitGotoFirst))
	body = appendU32(body, 6) // jump to PC 11
	body = append(body, byte(regexpjit.OpAny))
	rel := int32(-11)
	body = append(body, byte(regexpjit.OpGoto))
	body = appendU32(body, uint32(rel))
	body = append(body, byte(regexpjit.OpSaveStart), 0)
	body = append(body, byte(regexpjit.OpChar))
	body = appendU16(body, 'a')
	body = append(body, byte(regexpjit.OpChar))
	body = appendU16(body, 'b')
	body = append(body, byte(regexpjit.OpSaveEnd), 0)
	body = append(body, byte(regexpjit.OpMatch))

	prog, err := regexpjit.Decode(buildTestBytecode(0, 1, 0, body))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	a := regexpjit.Analyze(prog)
	if !a.Unanchored || a.BodyStart != 3 {
		t.Fatalf("expected unanchored bodyStart=3, got unanchored=%v bodyStart=%d", a.Unanchored, a.BodyStart)
	}

	if a.PureLiteral == nil || len(a.PureLiteral.Chars) != 2 {
		t.Fatalf("expected 2-char pure literal plan, got %+v", a.PureLiteral)
	}

	wasm, err := regexpjit.CompileProgram(prog)
	if err != nil {
		t.Fatalf("CompileProgram: %v", err)
	}

	if !bytes.HasPrefix(wasm, []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}) {
		t.Fatalf("invalid wasm header")
	}

	// Verify /iu pattern containing 's' declines PureLiteral so U+017F matches via general JIT.
	var bodyIU []byte
	bodyIU = append(bodyIU, byte(regexpjit.OpSaveStart), 0)
	bodyIU = append(bodyIU, byte(regexpjit.OpCharI))
	bodyIU = appendU16(bodyIU, 's')
	bodyIU = append(bodyIU, byte(regexpjit.OpSaveEnd), 0)
	bodyIU = append(bodyIU, byte(regexpjit.OpMatch))

	progIU, err := regexpjit.Decode(buildTestBytecode(regexpjit.FlagSticky|regexpjit.FlagIgnoreCase|regexpjit.FlagUnicode, 1, 0, bodyIU))
	if err != nil {
		t.Fatalf("Decode /iu: %v", err)
	}

	aIU := regexpjit.Analyze(progIU)
	if aIU.PureLiteral != nil {
		t.Fatalf("expected /iu 's' to avoid pure literal fast path for U+017F parity")
	}
}
