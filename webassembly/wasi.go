package webassembly

import (
	"fmt"
	"io"
	"os"

	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// WASIOption configures opt-in sandboxed WASI (wasi_snapshot_preview1) support
// for guest WebAssembly modules enabled via WithWASI.
//
// By default, WASI grants no filesystem mounts, no environment variables, no
// argv, and discards stdout/stderr. Only explicitly configured capabilities are
// exposed to guest modules.
type WASIOption func(*wasiConfig)

type wasiDirMount struct {
	hostDir  string
	guestDir string
	writable bool
}

type wasiEnvEntry struct {
	key   string
	value string
}

type wasiConfig struct {
	enabled bool
	stdout  io.Writer
	stderr  io.Writer
	args    []string
	env     []wasiEnvEntry
	dirs    []wasiDirMount
}

// WithWASI enables opt-in sandboxed wasi_snapshot_preview1 imports for guest
// WebAssembly modules. When enabled, modules importing from
// "wasi_snapshot_preview1" automatically receive Wasmtime's sandboxed WASI
// functions unless explicitly overridden in importObject.
func WithWASI(opts ...WASIOption) Option {
	return func(c *config) {
		c.wasi.enabled = true

		for _, opt := range opts {
			if opt != nil {
				opt(&c.wasi)
			}
		}
	}
}

// WithWASIStdout routes guest WASI fd_write(1, ...) output to w. Nil discards output.
func WithWASIStdout(w io.Writer) WASIOption {
	return func(c *wasiConfig) {
		c.stdout = w
	}
}

// WithWASIStderr routes guest WASI fd_write(2, ...) output to w. Nil discards output.
func WithWASIStderr(w io.Writer) WASIOption {
	return func(c *wasiConfig) {
		c.stderr = w
	}
}

// WithWASIArgs sets the argv passed to guest WASI modules.
func WithWASIArgs(args ...string) WASIOption {
	return func(c *wasiConfig) {
		c.args = append([]string(nil), args...)
	}
}

// WithWASIEnv adds an environment variable visible to guest WASI modules.
func WithWASIEnv(key, value string) WASIOption {
	return func(c *wasiConfig) {
		c.env = append(c.env, wasiEnvEntry{key: key, value: value})
	}
}

// WithWASIDir preopens hostDir at guestDir inside the guest WASI sandbox.
func WithWASIDir(hostDir, guestDir string, writable bool) WASIOption {
	return func(c *wasiConfig) {
		if hostDir != "" && guestDir != "" {
			c.dirs = append(c.dirs, wasiDirMount{
				hostDir:  hostDir,
				guestDir: guestDir,
				writable: writable,
			})
		}
	}
}

func (e *Env) initWASI() error {
	if !e.cfg.wasi.enabled {
		return nil
	}

	wc := wasmtime.NewWasiConfig()
	failed := true

	defer func() {
		if failed {
			wc.Close()
		}
	}()

	if len(e.cfg.wasi.args) > 0 {
		wc.SetArgv(e.cfg.wasi.args)
	}

	if len(e.cfg.wasi.env) > 0 {
		keys := make([]string, len(e.cfg.wasi.env))
		vals := make([]string, len(e.cfg.wasi.env))

		for i, kv := range e.cfg.wasi.env {
			keys[i] = kv.key
			vals[i] = kv.value
		}

		wc.SetEnv(keys, vals)
	}

	switch out := e.cfg.wasi.stdout; out {
	case nil:
	case os.Stdout:
		wc.InheritStdout()
	default:
		if err := wc.SetStdoutWriter(out); err != nil {
			return fmt.Errorf("webassembly: set WASI stdout: %w", err)
		}
	}

	switch out := e.cfg.wasi.stderr; out {
	case nil:
	case os.Stderr:
		wc.InheritStderr()
	default:
		if err := wc.SetStderrWriter(out); err != nil {
			return fmt.Errorf("webassembly: set WASI stderr: %w", err)
		}
	}

	for _, m := range e.cfg.wasi.dirs {
		if err := wc.PreopenDir(m.hostDir, m.guestDir, m.writable); err != nil {
			return fmt.Errorf("webassembly: preopen WASI dir %q: %w", m.hostDir, err)
		}
	}

	linker := wasmtime.NewLinker(e.engine)
	if err := linker.DefineWasi(); err != nil {
		linker.Close()

		return fmt.Errorf("webassembly: define WASI linker: %w", err)
	}

	e.store.SetWasi(wc)

	failed = false
	e.wasiLinker = linker

	return nil
}

func (e *Env) resolveWASIImport(name string) (wasmtime.AsExtern, error) {
	if e.wasiLinker == nil {
		return nil, taggedErr(errLinkError, "WASI is not enabled (configure webassembly.WithWASI)")
	}

	ext := e.wasiLinker.Get(e.activeStore(), "wasi_snapshot_preview1", name)
	if ext == nil {
		return nil, taggedErr(errLinkError, "unknown WASI import: wasi_snapshot_preview1."+name)
	}

	return ext, nil
}
