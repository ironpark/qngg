// Package wasmengine creates the Wasmtime configs and engines used throughout
// qngg, so that every engine in the process shares the settings that keep
// concurrent compilation safe.
//
// # Native unwind info on macOS
//
// By default Wasmtime registers the .eh_frame of every module it compiles or
// deserializes with the system unwinder, and unregisters it when the code is
// freed. On macOS that is libunwind's __unw_add_dynamic_eh_frame_section and
// __unw_remove_dynamic_eh_frame_section, which take a process-wide
// pthread_rwlock for writing. When several goroutines create and drop modules
// at once, that lock can lose a wakeup: every thread ends up parked in
// __psynch_rw_wrlock although no thread holds it, and the process hangs in
// wasmtime.NewModule, Module.Close or Store.Close for good. It depends on Go's
// asynchronous preemption signals; with GODEBUG=asyncpreemptoff=1, or with the
// unwind info disabled, it does not happen.
//
// The unwind info only lets external unwinders walk through wasm frames.
// Wasmtime's own traps and wasm backtraces do not use it, and qngg never
// unwinds through wasm frames natively (Go panics in host functions are
// recovered by the trampolines), so it is disabled on Apple platforms. Windows
// requires it, and other systems keep Wasmtime's default.
package wasmengine

import (
	"runtime"

	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// nativeUnwindInfo reports whether engines register native unwind info.
var nativeUnwindInfo = runtime.GOOS != "darwin" && runtime.GOOS != "ios"

// Profile describes the settings NewConfig applies. Cache keys of serialized
// modules include it, since Wasmtime rejects artifacts compiled with other
// settings.
var Profile = func() string {
	if nativeUnwindInfo {
		return "unwind=1"
	}

	return "unwind=0"
}()

// NewConfig returns a Wasmtime config with qngg's process-wide settings
// applied. Callers add their own settings on top of it.
func NewConfig() *wasmtime.Config {
	cfg := wasmtime.NewConfig()
	if !nativeUnwindInfo {
		cfg.SetNativeUnwindInfo(false)
	}

	return cfg
}

// NewEngine returns an engine with Wasmtime's defaults plus the settings of
// NewConfig. Use it instead of wasmtime.NewEngine.
func NewEngine() *wasmtime.Engine {
	return wasmtime.NewEngineWithConfig(NewConfig())
}
