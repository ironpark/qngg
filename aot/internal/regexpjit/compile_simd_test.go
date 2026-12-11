package regexpjit_test

import (
	"bytes"
	"encoding/binary"
	"testing"
	"unicode/utf16"

	"github.com/ironpark/qngg/aot/internal/regexpjit"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

type regexpWasmHarness struct {
	eng          *wasmtime.Engine
	store        *wasmtime.Store
	mem          *wasmtime.Memory
	exec         *wasmtime.Func
	timeoutCalls int
	timeoutRet   int32
}

func newRegExpHarness(t *testing.T, wasm []byte) *regexpWasmHarness {
	t.Helper()

	if err := wasmtime.LoadError(); err != nil {
		t.Fatalf("wasmtime load: %v", err)
	}

	eng := wasmengine.NewEngine()
	store := wasmtime.NewStore(eng)

	mod, err := wasmtime.NewModule(eng, wasm)
	if err != nil {
		store.Close()
		eng.Close()
		t.Fatalf("wasmtime.NewModule: %v", err)
	}
	defer mod.Close()

	memType, err := wasmtime.NewMemoryType(2, false, 0, false)
	if err != nil {
		store.Close()
		eng.Close()
		t.Fatalf("NewMemoryType: %v", err)
	}

	mem, err := wasmtime.NewMemory(store, memType)
	if err != nil {
		store.Close()
		eng.Close()
		t.Fatalf("NewMemory: %v", err)
	}

	h := &regexpWasmHarness{eng: eng, store: store, mem: mem}

	linker := wasmtime.NewLinker(eng)
	defer linker.Close()

	if err := linker.Define(store, "qjs", "memory", mem); err != nil {
		t.Fatalf("Define memory: %v", err)
	}

	if err := linker.DefineFunc(store, "qjs", "qjs_rt_lre_check_timeout", func(_ int32) int32 {
		h.timeoutCalls++

		return h.timeoutRet
	}); err != nil {
		t.Fatalf("DefineFunc timeout: %v", err)
	}

	if err := linker.DefineFunc(store, "qjs", "qjs_rt_lre_canonicalize", func(c, _ int32) int32 {
		if c >= 'a' && c <= 'z' {
			return c - ('a' - 'A')
		}

		return c
	}); err != nil {
		t.Fatalf("DefineFunc canonicalize: %v", err)
	}

	if err := linker.DefineFunc(store, "qjs", "qjs_rt_lre_is_space_non_ascii", func(c int32) int32 {
		if c == 0x00a0 || c == 0xfeff || c == 0x2028 || c == 0x2029 {
			return 1
		}

		return 0
	}); err != nil {
		t.Fatalf("DefineFunc space_non_ascii: %v", err)
	}

	inst, err := linker.Instantiate(store, mod)
	if err != nil {
		store.Close()
		eng.Close()
		t.Fatalf("Instantiate: %v", err)
	}

	fn := inst.GetFunc(store, "exec")
	if fn == nil {
		store.Close()
		eng.Close()
		t.Fatalf("missing exec export")
	}

	h.exec = fn
	t.Cleanup(func() {
		store.Close()
		eng.Close()
	})

	return h
}

// run8 executes the compiled RegExp against an 8-bit Latin-1 string starting at cindex.
// Memory layout: [0..63] ctx, [64..255] capture pointers, [256..4095] bt_stack, [4096..] cbuf.
func (h *regexpWasmHarness) run8(t *testing.T, input string, cindex, capCount int) (int32, [][2]int) {
	t.Helper()

	const (
		ctxPtr  = 0
		capPtr  = 64
		btPtr   = 256
		btCap   = 512
		cbufPtr = 4096
	)

	data := h.mem.UnsafeData(h.store)
	clear(data[capPtr : capPtr+capCount*8])
	copy(data[cbufPtr:], input)

	res, err := h.exec.Call(
		h.store,
		int32(ctxPtr),
		int32(capPtr),
		int32(cbufPtr),
		int32(cindex),
		int32(len(input)),
		int32(0), // 8-bit
		int32(btPtr),
		int32(btCap),
	)
	if err != nil {
		t.Fatalf("exec trap: %v", err)
	}

	ret := res.(int32)
	caps := make([][2]int, capCount)

	if ret == 1 {
		for i := range capCount {
			s := int(binary.LittleEndian.Uint32(data[capPtr+i*8:]))
			e := int(binary.LittleEndian.Uint32(data[capPtr+i*8+4:]))
			if s == 0 {
				caps[i] = [2]int{-1, -1}
			} else {
				caps[i] = [2]int{s - cbufPtr, e - cbufPtr}
			}
		}
	}

	return ret, caps
}

func (h *regexpWasmHarness) run16(t *testing.T, input string, cindex, capCount int) (int32, [][2]int) {
	t.Helper()

	const (
		ctxPtr  = 0
		capPtr  = 64
		btPtr   = 256
		btCap   = 512
		cbufPtr = 4096
	)

	units := utf16.Encode([]rune(input))
	data := h.mem.UnsafeData(h.store)
	clear(data[capPtr : capPtr+capCount*8])

	for i, u := range units {
		binary.LittleEndian.PutUint16(data[cbufPtr+i*2:], u)
	}

	res, err := h.exec.Call(
		h.store,
		int32(ctxPtr),
		int32(capPtr),
		int32(cbufPtr),
		int32(cindex),
		int32(len(units)),
		int32(1), // 16-bit
		int32(btPtr),
		int32(btCap),
	)
	if err != nil {
		t.Fatalf("exec16 trap: %v", err)
	}

	ret := res.(int32)
	caps := make([][2]int, capCount)

	if ret == 1 {
		for i := range capCount {
			s := int(binary.LittleEndian.Uint32(data[capPtr+i*8:]))
			e := int(binary.LittleEndian.Uint32(data[capPtr+i*8+4:]))
			if s == 0 {
				caps[i] = [2]int{-1, -1}
			} else {
				caps[i] = [2]int{(s - cbufPtr) / 2, (e - cbufPtr) / 2}
			}
		}
	}

	return ret, caps
}

// appendUnanchoredPrefix prepends QuickJS's standard unanchored search wrapper:
//
//	split_goto_first -> +6 (body); any; goto -11
func appendUnanchoredPrefix(body []byte) []byte {
	var out []byte
	out = append(out, byte(regexpjit.OpSplitGotoFirst))
	out = appendU32(out, 6)
	out = append(out, byte(regexpjit.OpAny))
	rel := int32(-11)
	out = append(out, byte(regexpjit.OpGoto))
	out = appendU32(out, uint32(rel))

	return append(out, body...)
}

func appendCharSeq(dst []byte, s string) []byte {
	for i := range len(s) {
		dst = append(dst, byte(regexpjit.OpChar))
		dst = appendU16(dst, uint16(s[i]))
	}

	return dst
}

func TestSIMDExecPureLiteral8And16Bit(t *testing.T) {
	t.Parallel()

	// Unanchored /needle/ (6 bytes -> exercises 16-byte SIMD scan + verification).
	var inner []byte
	inner = append(inner, byte(regexpjit.OpSaveStart), 0)
	inner = appendCharSeq(inner, "needle")
	inner = append(inner, byte(regexpjit.OpSaveEnd), 0, byte(regexpjit.OpMatch))

	prog, err := regexpjit.Decode(buildTestBytecode(0, 1, 0, appendUnanchoredPrefix(inner)))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	a := regexpjit.Analyze(prog)
	if a.PureLiteral == nil {
		t.Fatalf("expected PureLiteral plan")
	}

	wasm, err := regexpjit.CompileProgram(prog)
	if err != nil {
		t.Fatalf("CompileProgram: %v", err)
	}

	h := newRegExpHarness(t, wasm)

	// Long haystack > 32 bytes so SIMD vector loop executes multiple iterations.
	hay := "0123456789abcdef0123456789abcdef_needle_tail"
	ret, caps := h.run8(t, hay, 0, 1)
	if ret != 1 || caps[0] != [2]int{33, 39} {
		t.Fatalf("8-bit match = (%d, %v), want (1, [33 39])", ret, caps)
	}

	// Start after match -> no match.
	ret, _ = h.run8(t, hay, 34, 1)
	if ret != 0 {
		t.Fatalf("8-bit miss after match = %d, want 0", ret)
	}

	// 16-bit UTF-16 haystack with non-ASCII prefix.
	hay16 := "한글테스트0123456789abcdef_needle_끝"
	ret, caps = h.run16(t, hay16, 0, 1)
	if ret != 1 || caps[0] != [2]int{22, 28} {
		t.Fatalf("16-bit match = (%d, %v), want (1, [22 28])", ret, caps)
	}
}

func TestSIMDTeddyAlternationPrefilter(t *testing.T) {
	t.Parallel()

	// Unanchored /cat|dog|fox/ built as split chain:
	// save_start 0
	// split_next_first -> arm2; "cat"; goto end
	// arm2: split_next_first -> arm3; "dog"; goto end
	// arm3: "fox"
	// end: save_end 0; match
	var inner []byte
	inner = append(inner, byte(regexpjit.OpSaveStart), 0)

	// Each arm body "xxx" is 3*3 = 9 bytes; goto is 5 bytes -> 14 bytes per non-last arm.
	// split_next_first is 5 bytes.
	inner = append(inner, byte(regexpjit.OpSplitNextFirst))
	inner = appendU32(inner, 14) // jump over "cat"(9) + goto(5)
	inner = appendCharSeq(inner, "cat")
	inner = append(inner, byte(regexpjit.OpGoto))
	inner = appendU32(inner, 5+14+9) // jump to save_end

	inner = append(inner, byte(regexpjit.OpSplitNextFirst))
	inner = appendU32(inner, 14) // jump over "dog"(9) + goto(5)
	inner = appendCharSeq(inner, "dog")
	inner = append(inner, byte(regexpjit.OpGoto))
	inner = appendU32(inner, 9) // jump over "fox"(9) to save_end

	inner = appendCharSeq(inner, "fox")
	inner = append(inner, byte(regexpjit.OpSaveEnd), 0, byte(regexpjit.OpMatch))

	prog, err := regexpjit.Decode(buildTestBytecode(0, 1, 0, appendUnanchoredPrefix(inner)))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	a := regexpjit.Analyze(prog)
	if a.Teddy == nil {
		t.Fatalf("expected 2-nibble Teddy plan for /cat|dog|fox/, got nil")
	}

	wasm, err := regexpjit.CompileProgram(prog)
	if err != nil {
		t.Fatalf("CompileProgram: %v", err)
	}

	// Verify emitted Wasm actually contains i8x16.swizzle (0xfd 0x0e).
	swizzleBytes := append([]byte{wasmenc.OpPrefixFD}, wasmenc.AppendULEB(nil, uint64(wasmenc.FDI8x16Swizzle))...)
	if !bytes.Contains(wasm, swizzleBytes) {
		t.Fatalf("expected Teddy Wasm to emit i8x16.swizzle")
	}

	h := newRegExpHarness(t, wasm)

	for _, tc := range []struct {
		in   string
		want [2]int
		hit  int32
	}{
		{"__________________________cat___", [2]int{26, 29}, 1},
		{"__________________________________dog!", [2]int{34, 37}, 1},
		{"0123456789abcdef0123456789abcdef_fox", [2]int{33, 36}, 1},
		{"0123456789abcdef0123456789abcdef_zzz", [2]int{0, 0}, 0},
	} {
		ret, caps := h.run8(t, tc.in, 0, 1)
		if ret != tc.hit {
			t.Fatalf("input %q: ret=%d, want %d", tc.in, ret, tc.hit)
		}

		if tc.hit == 1 && caps[0] != tc.want {
			t.Fatalf("input %q: caps=%v, want %v", tc.in, caps[0], tc.want)
		}
	}
}

func TestEndQuantTrimPlanExec(t *testing.T) {
	t.Parallel()

	// Unanchored /^\s+|\s+$/ (trim whitespace pattern):
	// save_start 0
	// split_next_first -> arm2
	//   line_start; space; split_goto_first -> space(-3-5); goto end
	// arm2:
	//   space; split_goto_first -> space(-3-5); line_end
	// end: save_end 0; match
	var inner []byte
	inner = append(inner, byte(regexpjit.OpSaveStart), 0)

	// arm1: line_start(1) + space(1) + split_goto_first(5) + goto(5) = 12 bytes
	// arm2: space(1) + split_goto_first(5) + line_end(1) = 7 bytes
	relBack := int32(-6)
	inner = append(inner, byte(regexpjit.OpSplitNextFirst))
	inner = appendU32(inner, 12)
	inner = append(inner, byte(regexpjit.OpLineStart), byte(regexpjit.OpSpace))
	inner = append(inner, byte(regexpjit.OpSplitGotoFirst))
	inner = appendU32(inner, uint32(relBack)) // back to OpSpace
	inner = append(inner, byte(regexpjit.OpGoto))
	inner = appendU32(inner, 7) // skip arm2

	inner = append(inner, byte(regexpjit.OpSpace))
	inner = append(inner, byte(regexpjit.OpSplitGotoFirst))
	inner = appendU32(inner, uint32(relBack)) // back to OpSpace
	inner = append(inner, byte(regexpjit.OpLineEnd))

	inner = append(inner, byte(regexpjit.OpSaveEnd), 0, byte(regexpjit.OpMatch))

	prog, err := regexpjit.Decode(buildTestBytecode(0, 1, 0, appendUnanchoredPrefix(inner)))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	a := regexpjit.Analyze(prog)
	if a.EndQuant == nil || !a.EndQuant.HasLeadArm || !a.EndQuant.MinOne {
		t.Fatalf("expected EndQuant(HasLeadArm=true, MinOne=true), got %+v", a.EndQuant)
	}

	wasm, err := regexpjit.CompileProgram(prog)
	if err != nil {
		t.Fatalf("CompileProgram: %v", err)
	}

	h := newRegExpHarness(t, wasm)

	ret, caps := h.run8(t, "   hello   ", 0, 1)
	if ret != 1 || caps[0] != [2]int{0, 3} {
		t.Fatalf("leading spaces = (%d, %v), want (1, [0 3])", ret, caps)
	}

	ret, caps = h.run8(t, "   hello   ", 3, 1)
	if ret != 1 || caps[0] != [2]int{8, 11} {
		t.Fatalf("trailing spaces = (%d, %v), want (1, [8 11])", ret, caps)
	}

	ret, _ = h.run8(t, "hello", 0, 1)
	if ret != 0 {
		t.Fatalf("no spaces = %d, want 0", ret)
	}
}

func TestInlineInterruptCounterCoarsening(t *testing.T) {
	t.Parallel()

	// Unanchored /z/ searched over a 40 KB non-matching string exercises the
	// 16 KB SIMD chunk timeout check path.
	var inner []byte
	inner = append(inner, byte(regexpjit.OpSaveStart), 0)
	inner = appendCharSeq(inner, "z")
	inner = append(inner, byte(regexpjit.OpSaveEnd), 0, byte(regexpjit.OpMatch))

	prog, err := regexpjit.Decode(buildTestBytecode(0, 1, 0, appendUnanchoredPrefix(inner)))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	const offIntCounter = 16

	wasm, err := regexpjit.CompileProgramWithOptions(prog, regexpjit.CompileOptions{
		OffCtxInterruptCounter: offIntCounter,
	})
	if err != nil {
		t.Fatalf("CompileProgramWithOptions: %v", err)
	}

	h := newRegExpHarness(t, wasm)
	hay := string(bytes.Repeat([]byte{'a'}, 40000))

	// With a positive interrupt_counter (10), inline decrements never reach <= 0,
	// so qjs_rt_lre_check_timeout must NOT be called at all.
	data := h.mem.UnsafeData(h.store)
	binary.LittleEndian.PutUint32(data[offIntCounter:], 10)
	h.timeoutRet = 1

	ret, _ := h.run8(t, hay, 0, 1)
	if ret != 0 {
		t.Fatalf("expected no match (0), got %d", ret)
	}

	if h.timeoutCalls != 0 {
		t.Fatalf("expected 0 host timeout calls while interrupt_counter > 0, got %d", h.timeoutCalls)
	}

	after := int32(binary.LittleEndian.Uint32(data[offIntCounter:]))
	if after >= 10 {
		t.Fatalf("expected inline interrupt_counter decrement from 10, got %d", after)
	}

	// With interrupt_counter = 1 and timeoutRet = 1, the very first chunk check
	// decrements to 0, invokes host timeout stub, and returns -2 (timeout).
	binary.LittleEndian.PutUint32(data[offIntCounter:], 1)
	ret, _ = h.run8(t, hay, 0, 1)
	if ret != -2 {
		t.Fatalf("expected timeout (-2), got %d", ret)
	}

	if h.timeoutCalls != 1 {
		t.Fatalf("expected 1 host timeout call on counter<=0, got %d", h.timeoutCalls)
	}
}
