package webassembly

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const wasiModuleName = "wasi_snapshot_preview1"

// IsWasm reports whether name refers to a WebAssembly binary module (.wasm).
func IsWasm(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".wasm")
}

// Transform compiles a raw .wasm binary into an ES Module JavaScript wrapper
// compatible with qngg.WithTransform and registry.WithTransformer.
//
// Files not ending in .wasm are returned unchanged. When imported in a runtime
// configured with WithWebAssembly() (and optionally registry.WithRegistry),
// scripts can directly import Wasm exports:
//
//	import { add, memory } from "./math.wasm";
//
// Wasm imports from other module specifiers are wired automatically via ES
// namespace imports; "wasi_snapshot_preview1" imports are left to
// webassembly.WithWASI() when configured.
func Transform(name, src string) (string, error) {
	if !IsWasm(name) {
		return src, nil
	}

	if err := wasmtime.LoadError(); err != nil {
		return "", fmt.Errorf("webassembly: load wasmtime: %w", err)
	}

	raw := []byte(src)
	if err := wasmtime.ModuleValidate(getGuestEngine(), raw); err != nil {
		return "", fmt.Errorf("webassembly: invalid module %q: %w", name, err)
	}

	meta := scanModuleMeta(raw)

	return emitWasmESMWrapper(raw, meta), nil
}

// ChainTransform composes webassembly.Transform ahead of next so both .wasm
// modules and another transformer (such as typescript.Transform) work together
// in qngg.WithTransform or registry.WithTransformer.
func ChainTransform(next func(name, src string) (string, error)) func(name, src string) (string, error) {
	return func(name, src string) (string, error) {
		if IsWasm(name) {
			return Transform(name, src)
		}

		if next == nil {
			return src, nil
		}

		return next(name, src)
	}
}

func emitWasmESMWrapper(raw []byte, meta moduleMeta) string {
	var b strings.Builder

	// 1. Wire non-WASI module imports via ES namespace imports.
	impIndex := make(map[string]int)

	var impOrder []string

	for _, imp := range meta.imports {
		if imp.module == wasiModuleName {
			continue
		}

		if _, exists := impIndex[imp.module]; !exists {
			impIndex[imp.module] = len(impOrder)
			impOrder = append(impOrder, imp.module)
		}
	}

	for i, modSpec := range impOrder {
		fmt.Fprintf(&b, "import * as __qngg_wimp_%d from %s;\n", i, strconv.Quote(modSpec))
	}

	// 2. Decode embedded base64 bytes into Uint8Array without external helpers.
	b64 := base64.StdEncoding.EncodeToString(raw)

	b.WriteString("const __qngg_wb64 = ")
	b.WriteString(strconv.Quote(b64))
	b.WriteString(";\n")
	b.WriteString(`const __qngg_wbytes = (function(s) {
  const lut = new Uint8Array(128);
  const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
  for (let i = 0; i < 64; i++) lut[alpha.charCodeAt(i)] = i;
  let pad = 0;
  if (s.endsWith("==")) pad = 2; else if (s.endsWith("=")) pad = 1;
  const out = new Uint8Array((s.length * 3) / 4 - pad);
  let p = 0;
  for (let i = 0; i < s.length; i += 4) {
    const a = lut[s.charCodeAt(i)];
    const b0 = lut[s.charCodeAt(i + 1)];
    const c = lut[s.charCodeAt(i + 2)];
    const d = lut[s.charCodeAt(i + 3)];
    out[p++] = (a << 2) | (b0 >> 4);
    if (p < out.length) out[p++] = ((b0 & 15) << 4) | (c >> 2);
    if (p < out.length) out[p++] = ((c & 3) << 6) | d;
  }
  return out;
})(__qngg_wb64);
`)

	// 3. Build importObject & instantiate synchronously.
	if len(impOrder) == 0 {
		b.WriteString("const __qngg_winst = new WebAssembly.Instance(new WebAssembly.Module(__qngg_wbytes));\n")
	} else {
		b.WriteString("const __qngg_wimports = Object.create(null);\n")

		for i, modSpec := range impOrder {
			fmt.Fprintf(&b, "__qngg_wimports[%s] = __qngg_wimp_%d;\n", strconv.Quote(modSpec), i)
		}

		b.WriteString(
			"const __qngg_winst = new WebAssembly.Instance(" +
				"new WebAssembly.Module(__qngg_wbytes), __qngg_wimports);\n",
		)
	}

	// 4. Re-export every Wasm export under its exact export name.
	for i, exp := range meta.exports {
		quoted := strconv.Quote(exp.name)
		fmt.Fprintf(&b, "const __qngg_wexp_%d = __qngg_winst.exports[%s];\n", i, quoted)

		if isSimpleJSIdent(exp.name) {
			fmt.Fprintf(&b, "export { __qngg_wexp_%d as %s };\n", i, exp.name)
		} else {
			fmt.Fprintf(&b, "export { __qngg_wexp_%d as %s };\n", i, quoted)
		}
	}

	return b.String()
}

func isSimpleJSIdent(s string) bool {
	if len(s) == 0 || s == "default" {
		return false
	}

	for i := range len(s) {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
		isDigit := c >= '0' && c <= '9'

		if i == 0 && !isLetter {
			return false
		}

		if i > 0 && !isLetter && !isDigit {
			return false
		}
	}

	return true
}
