// Package baseline compiles QuickJS-NG bytecode functions into Core WebAssembly
// modules that share linear memory and runtime helpers with qjs.wasm.
//
// Every compiled function uses the uniform JSAOTFunc signature:
//
//	(param ctx i32, funcObj i64, thisVal i64, argc i32, argv i32, icData i32) (result i64)
//
// All normal JavaScript values live in Wasm i64 locals using QuickJS-NG's
// 64-bit NaN-boxing layout. Before emitting Wasm for any function, the compiler
// runs a static reference-count verification pass (VerifyRefcount) proving
// balanced ownership across every control-flow, catch, and unwind path.
package baseline

import (
	"crypto/sha256"
	"sync"

	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// CompilerVersion identifies the baseline Wasm code generator revision for
// native-code cache keys. Bump whenever emitted Wasm semantics or ABI
// assumptions change (enforced by TestCompilerVersionMatchesCodegenFingerprint).
const CompilerVersion = "baseline-v2.14"

var runtimeManifestHashOnce = sync.OnceValue(func() [sha256.Size]byte {
	return rtabi.RuntimeManifestHash(CompilerVersion)
})

// RuntimeManifestHash returns a deterministic SHA-256 digest covering
// CompilerVersion, the qjs import module/memory/stack-pointer names,
// AOTFuncSig, and every ordered qjs_rt_* import name and Wasm signature.
func RuntimeManifestHash() [sha256.Size]byte {
	return runtimeManifestHashOnce()
}

// DeoptStressManifestHash covers the names and signatures of the imports
// only the deopt stress mode uses, for cache keys of code compiled with it.
func DeoptStressManifestHash() [sha256.Size]byte {
	return rtabi.DeoptStressManifestHash()
}
