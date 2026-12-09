// Package registry provides a unified CommonJS (require) and ES Module (import)
// module registry for qngg runtimes.
//
// A Registry is configured once and may be enabled concurrently across many
// *qngg.Runtime instances (including through a *qngg.Pool). Each runtime gets
// isolated module state (its own require.cache and ES module instances) while
// sharing the registry's loaders, filesystem, transformer, and native Go module
// definitions.
package registry

import (
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/qngg"
)

var (
	// ErrModuleNotFound is returned when a module specifier cannot be resolved.
	// Custom SourceLoader implementations may return ErrModuleNotFound or
	// fs.ErrNotExist / os.ErrNotExist to indicate that a path does not exist.
	ErrModuleNotFound = errors.New("module not found")

	// ErrAsyncModule is returned when CommonJS require() attempts to
	// synchronously load an ES module graph that uses top-level await.
	ErrAsyncModule = errors.New("ERR_REQUIRE_ASYNC_MODULE: cannot require() an ES module with top-level await")

	// ErrCJSDisabled is returned when a CommonJS operation is attempted on a
	// registry configured with WithDisableCJS.
	ErrCJSDisabled = errors.New("CommonJS modules are disabled")

	// ErrESMDisabled is returned when an ES module operation is attempted on a
	// registry configured with WithDisableESM.
	ErrESMDisabled = errors.New("ES modules are disabled")

	// ErrCircularESM is returned when a CommonJS module synchronously requires
	// an ES module that is currently being resolved or instantiated.
	ErrCircularESM = errors.New("cannot synchronously require() an ES module that is currently loading")
)

// defaultExtensions are probed in order when a module specifier omits an
// extension.
var defaultExtensions = []string{".js", ".mjs", ".cjs", ".json"}

// SourceLoader loads raw module bytes for a clean slash-separated path.
// Returning ErrModuleNotFound or fs.ErrNotExist signals that no file exists at
// path so resolution may continue probing extensions and fallback directories.
// Any other error aborts resolution immediately.
type SourceLoader func(path string) ([]byte, error)

// Transformer rewrites module source code before compilation or evaluation
// (for example, compiling TypeScript with github.com/ironpark/qngg/typescript.Transform).
// Returning src unchanged keeps the original source.
type Transformer func(path, src string) (string, error)

// NativeModuleLoader populates module.exports for a native Go module.
//
// The module argument is a JavaScript object with id, filename, and exports
// properties (initially an empty object). The loader may add properties to
// module.exports or replace module.exports directly via module.Set("exports", ...).
// The loader does not own module and must not call module.Free().
type NativeModuleLoader func(rt *qngg.Runtime, module *qngg.Value) error

// Option configures a Registry.
type Option func(*Registry)

// WithLoader sets a custom SourceLoader for reading module files.
// If both WithLoader and WithFS are configured, the loader is consulted first
// and fs.ErrNotExist / ErrModuleNotFound falls back to the fs.FS.
func WithLoader(loader SourceLoader) Option {
	return func(r *Registry) {
		r.loader = loader
	}
}

// WithFS configures an fs.FS (such as embed.FS, os.DirFS, or fstest.MapFS)
// from which modules and package.json files are resolved and loaded.
func WithFS(fsys fs.FS) Option {
	return func(r *Registry) {
		r.fsys = fsys
	}
}

// WithGlobalFolders appends fallback directories searched for bare module
// specifiers after upward node_modules lookup.
func WithGlobalFolders(folders ...string) Option {
	return func(r *Registry) {
		for _, folder := range folders {
			cleaned := normalizeFolderPath(folder)
			if cleaned != "" {
				r.globalFolders = append(r.globalFolders, cleaned)
			}
		}
	}
}

// WithTransformer sets a source transformer invoked on non-JSON JS/TS modules
// before compilation or execution.
func WithTransformer(transformer Transformer) Option {
	return func(r *Registry) {
		r.transformer = transformer
	}
}

// WithExtensions replaces the ordered list of file extensions probed when
// resolving extensionless module specifiers and directory index files.
// Entries without a leading dot are normalized to include one.
// Defaults to .js, .mjs, .cjs, .json.
func WithExtensions(exts ...string) Option {
	return func(r *Registry) {
		if len(exts) == 0 {
			r.extensions = nil

			return
		}

		out := make([]string, 0, len(exts))
		for _, ext := range exts {
			if ext == "" {
				continue
			}

			if !strings.HasPrefix(ext, ".") {
				ext = "." + ext
			}

			if !slices.Contains(out, ext) {
				out = append(out, ext)
			}
		}

		r.extensions = out
	}
}

// WithBaseDir sets the base directory used to resolve top-level relative
// specifiers (from Require, Import, EvalModule, and global scripts).
func WithBaseDir(dir string) Option {
	return func(r *Registry) {
		r.baseDir = normalizeFolderPath(dir)
	}
}

// WithDisableCJS disables CommonJS require() support.
func WithDisableCJS() Option {
	return func(r *Registry) {
		r.disableCJS = true
	}
}

// WithDisableESM disables ES Module import / import() integration.
func WithDisableESM() Option {
	return func(r *Registry) {
		r.disableESM = true
	}
}

// Registry holds shared, concurrency-safe module resolution configuration and
// native Go module definitions. Configure a Registry once and call Enable on
// each *qngg.Runtime that should use it.
type Registry struct {
	mu            sync.RWMutex
	loader        SourceLoader
	fsys          fs.FS
	globalFolders []string
	transformer   Transformer
	extensions    []string
	baseDir       string
	disableCJS    bool
	disableESM    bool
	nativeModules map[string]NativeModuleLoader
}

// New creates a new Registry configured with opts.
// Both CommonJS (require) and ES Modules (import / import()) are enabled by
// default, with default extensions .js, .mjs, .cjs, .json.
func New(opts ...Option) *Registry {
	r := &Registry{
		extensions:    slices.Clone(defaultExtensions),
		nativeModules: make(map[string]NativeModuleLoader),
	}

	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}

	return r
}

// RegisterNativeModule registers a native Go module under name.
// Native modules take precedence over filesystem and node_modules lookups for
// both require(name) and import ... from name. Passing a nil loader removes
// any existing registration for name.
//
// RegisterNativeModule is safe for concurrent use.
func (r *Registry) RegisterNativeModule(name string, loader NativeModuleLoader) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if loader == nil {
		delete(r.nativeModules, name)

		return
	}

	r.nativeModules[name] = loader
}

func (r *Registry) lookupNative(name string) (NativeModuleLoader, bool) {
	r.mu.RLock()
	loader, ok := r.nativeModules[name]
	r.mu.RUnlock()

	return loader, ok
}

func normalizeFolderPath(dir string) string {
	dir = strings.ReplaceAll(strings.TrimSpace(dir), "\\", "/")
	if dir == "" {
		return ""
	}

	cleaned := path.Clean(dir)
	if cleaned == "." {
		return ""
	}

	return cleaned
}
