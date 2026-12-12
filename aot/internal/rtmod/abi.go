// Package rtmod assembles MIR modules, plans inline and direct call sites,
// and emits internal generic fast-call helpers for O2 batches.
package rtmod

import (
	"crypto/sha256"
	"sync"

	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// CompilerVersion identifies the shared module layout and runtime contract.
// MIR code generation has a separate fingerprint in mir/codegen.
const CompilerVersion = "rtmod-v1"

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
