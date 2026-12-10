// Package webassembly adds a browser- and Node-compatible globalThis.WebAssembly
// JavaScript API to qngg.Runtime instances, backed natively by QNGG's embedded
// Wasmtime Cranelift JIT with CGO_ENABLED=0.
//
// Install declaratively with WithWebAssembly so the guest Wasmtime Store is
// cleaned up automatically on Runtime.Close and re-attached after
// Runtime.Restore or Pool resets:
//
//	rt, err := qngg.New(
//		qngg.WithMemoryLimit(48<<20),
//		qngg.WithCache(qngg.NewMemoryCache()),
//		webassembly.WithWebAssembly(
//			webassembly.WithMaxMemory(16<<20),
//		),
//	)
//	if err != nil {
//		return err
//	}
//	defer rt.Close()
//
// # Sandbox & Memory Accounting
//
// Each Runtime receives an isolated Wasmtime Store with strict resource caps
// (WithMaxMemory, WithMaxInstances, WithMaxTables, WithMaxTableElements,
// WithMaxMemories, WithMaxModuleBytes, WithMaxCompiledModules) and no WASI
// host capabilities. Guest WebAssembly execution is always epoch-interruptible
// via the active context.Context even when the outer qngg.Runtime uses
// InterruptDefault.
//
// Because QuickJS's heap and guest Wasm linear memories reside in separate
// Wasmtime memories, accessing WebAssembly.Memory.prototype.buffer lazily
// allocates a shadow ArrayBuffer inside QuickJS and synchronizes bytes across
// JS<->Wasm call boundaries. When configuring qngg.WithMemoryLimit alongside
// WithMaxMemory, budget QuickJS memory for both the shadow ArrayBuffer(s) and
// JS heap headroom.
//
// # Snapshots
//
// Live WebAssembly.Module, Instance, Memory, Table, and Global handles are not
// serialized into qngg.Runtime.Snapshot(). Attach WithWebAssembly to qngg.New
// or snap.New so restored runtimes receive a fresh globalThis.WebAssembly.
package webassembly
