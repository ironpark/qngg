package qngg

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime/debug"
	"sync"

	"github.com/ironpark/qngg/internal/sourcemap"
)

// QuickJS eval flags.
const (
	jsEvalTypeGlobal      = 0
	jsEvalTypeModule      = 1 << 0
	jsEvalFlagStrict      = 1 << 3
	jsEvalFlagCompileOnly = 1 << 5
	jsEvalFlagAsync       = 1 << 7

	defaultEvalName   = "<eval>"
	defaultModuleName = "<module>"
	bytecodeName      = "<bytecode>"
)

// EvalOption configures how code is evaluated or compiled.
type EvalOption func(*evalConfig)

type evalConfig struct {
	flags    uint64
	filename string
}

// WithFilename sets the source filename used for stack traces, source
// transforms, and relative ES module imports. When omitted, scripts default to
// "<eval>" and modules default to "<module>".
func WithFilename(name string) EvalOption {
	return func(c *evalConfig) { c.filename = name }
}

// WithModule evaluates or compiles the code as an ES module rather than a
// script. Eval then returns the module's default export, or undefined.
func WithModule() EvalOption {
	return func(c *evalConfig) { c.flags |= jsEvalTypeModule }
}

// WithTopLevelAwait allows `await` at the top level of a script. Modules
// always allow it.
func WithTopLevelAwait() EvalOption {
	return func(c *evalConfig) { c.flags |= jsEvalFlagAsync }
}

// WithNonStrict evaluates or compiles a global script in classic non-strict
// ("sloppy") mode instead of strict mode. Ignored when WithModule is set, since
// ES modules are always strict.
func WithNonStrict() EvalOption {
	return func(c *evalConfig) { c.flags &^= jsEvalFlagStrict }
}

func newEvalConfig(opts []EvalOption) evalConfig {
	c := evalConfig{flags: jsEvalTypeGlobal | jsEvalFlagStrict}

	for _, opt := range opts {
		if opt != nil {
			opt(&c)
		}
	}

	if c.flags&jsEvalTypeModule != 0 {
		c.flags |= jsEvalFlagStrict
	}

	return c
}

func (c evalConfig) resolvedName() string {
	if c.filename != "" {
		return c.filename
	}

	if c.flags&jsEvalTypeModule != 0 {
		return defaultModuleName
	}

	return defaultEvalName
}

// Program is precompiled QuickJS bytecode produced by Compile, Runtime.Compile,
// Runtime.CompileFile, or ProgramFromBytes. A Program is immutable and safe to
// run concurrently across multiple Runtimes or Pools via Runtime.Run,
// Runtime.RunAs, or Runtime.LoadModuleProgram.
type Program struct {
	bytecode []byte
	name     string
	module   bool
}

// ProgramFromBytes wraps previously serialized QuickJS bytecode (from
// Program.Bytes) into a Program.
func ProgramFromBytes(bytecode []byte) (*Program, error) {
	if len(bytecode) == 0 {
		return nil, errors.New("bytecode is empty")
	}

	return &Program{
		bytecode: bytes.Clone(bytecode),
		name:     bytecodeName,
	}, nil
}

// Bytes returns a copy of the serialized QuickJS bytecode suitable for caching
// on disk or passing to ProgramFromBytes.
func (p *Program) Bytes() []byte {
	if p == nil {
		return nil
	}

	return bytes.Clone(p.bytecode)
}

// Name returns the filename the Program was compiled with, or "<bytecode>" if
// created via ProgramFromBytes.
func (p *Program) Name() string {
	if p == nil {
		return ""
	}

	return p.name
}

// IsModule reports whether the Program was compiled with WithModule.
func (p *Program) IsModule() bool {
	if p == nil {
		return false
	}

	return p.module
}

var (
	compilerMu sync.Mutex
	compilerRT *Runtime
)

// Compile compiles JavaScript source into a reusable *Program without creating
// a Runtime. The returned Program is immutable and safe to execute on any
// Runtime or Pool via Runtime.Run, Runtime.RunAs, or Runtime.LoadModuleProgram.
// Compile is safe for concurrent use.
func Compile(src string, opts ...EvalOption) (*Program, error) {
	compilerMu.Lock()
	defer compilerMu.Unlock()

	if compilerRT == nil {
		rt, err := New(WithInterruption(InterruptDisabled))
		if err != nil {
			return nil, err
		}

		// Disable leak tracking on the shared internal compiler runtime so
		// QNGG_LEAKCHECK never reports internal compiler state.
		rt.leaks = nil
		compilerRT = rt
	}

	return compilerRT.Compile(src, opts...)
}

// evalInput is the code to evaluate: source, bytecode, or neither to load
// the file `name` from CWD/FS.
type evalInput struct {
	name     string
	source   *string
	bytecode []byte
}

// Eval runs src, a script (or module with WithModule), and returns its
// completion value. Promises are awaited, and pending jobs, timers and async
// Go calls (see Async and NewPromise) run before Eval returns. A JavaScript
// exception is returned as an *Error.
//
// Pass WithFilename to set the source filename for stack traces and relative
// imports; otherwise scripts default to "<eval>" and modules to "<module>".
//
// Cancelling ctx, or reaching its deadline, interrupts the code, after which
// the runtime fails every call with ErrInterrupted until it is closed, or
// reset with Runtime.Restore.
func (r *Runtime) Eval(ctx context.Context, src string, opts ...EvalOption) (*Value, error) {
	cfg := newEvalConfig(opts)

	return r.eval(ctx, evalInput{name: cfg.resolvedName(), source: &src}, cfg)
}

// EvalModuleNamespace evaluates src as an ES module, awaiting top-level await
// and pending jobs, and returns its module namespace object containing all
// named exports and any default export.
func (r *Runtime) EvalModuleNamespace(ctx context.Context, src string, opts ...EvalOption) (*Value, error) {
	cfg := newEvalConfig(append([]EvalOption{WithModule()}, opts...))

	return r.evalModuleNS(ctx, evalInput{name: cfg.resolvedName(), source: &src}, false)
}

// EvalModuleNamespaceSync evaluates src as a synchronous ES module and returns
// its module namespace object. If the module or any of its dependencies uses
// top-level await, it fails immediately with a TypeError instead of awaiting
// the promise.
func (r *Runtime) EvalModuleNamespaceSync(ctx context.Context, src string, opts ...EvalOption) (*Value, error) {
	cfg := newEvalConfig(append([]EvalOption{WithModule()}, opts...))

	return r.evalModuleNS(ctx, evalInput{name: cfg.resolvedName(), source: &src}, true)
}

func (r *Runtime) evalModuleNS(ctx context.Context, in evalInput, syncOnly bool) (result *Value, err error) {
	err = r.withEvalOptions(ctx, in, jsEvalTypeModule|jsEvalFlagStrict, func(opts uint64) (err error) {
		result, err = r.result(r.call(xEvalModuleNS, r.jsCtx, opts, boolArg(syncOnly)))

		return err
	})

	return result, err
}

// EvalAs evaluates src like Eval, converts the result to T, and frees the
// intermediate JavaScript value.
func (r *Runtime) EvalAs[T any](ctx context.Context, src string, opts ...EvalOption) (T, error) {
	v, err := r.Eval(ctx, src, opts...)
	if err != nil {
		var zero T

		return zero, err
	}
	defer v.Free()

	return v.As[T]()
}

// EvalFile is like Eval for the file at path, in WithFS or relative to
// WithDir. Path separators are converted to "/", the separator module names use.
func (r *Runtime) EvalFile(ctx context.Context, path string, opts ...EvalOption) (*Value, error) {
	return r.eval(ctx, evalInput{name: filepath.ToSlash(path)}, newEvalConfig(opts))
}

// EvalFileAs evaluates the file at path like EvalFile, converts the result to
// T, and frees the intermediate JavaScript value.
func (r *Runtime) EvalFileAs[T any](ctx context.Context, path string, opts ...EvalOption) (T, error) {
	v, err := r.EvalFile(ctx, path, opts...)
	if err != nil {
		var zero T

		return zero, err
	}
	defer v.Free()

	return v.As[T]()
}

// Run evaluates a precompiled Program produced by Compile, Runtime.Compile,
// Runtime.CompileFile, or ProgramFromBytes. The bytecode records whether it is
// a module (WithModule) or a script with top-level await (WithTopLevelAwait),
// so it runs the way it was compiled.
func (r *Runtime) Run(ctx context.Context, prog *Program, opts ...EvalOption) (*Value, error) {
	if prog == nil || len(prog.bytecode) == 0 {
		return nil, errors.New("program is empty")
	}

	name := prog.name
	if name == "" {
		name = bytecodeName
	}

	return r.eval(ctx, evalInput{name: name, bytecode: prog.bytecode}, newEvalConfig(opts))
}

// RunAs evaluates prog like Run, converts the result to T, and frees the
// intermediate JavaScript value.
func (r *Runtime) RunAs[T any](ctx context.Context, prog *Program, opts ...EvalOption) (T, error) {
	v, err := r.Run(ctx, prog, opts...)
	if err != nil {
		var zero T

		return zero, err
	}
	defer v.Free()

	return v.As[T]()
}

// Compile compiles src using this runtime's transform (if configured) into a
// *Program for Run or LoadModuleProgram, without executing it. Since no
// JavaScript runs, it takes no context and cannot be interrupted.
func (r *Runtime) Compile(src string, opts ...EvalOption) (*Program, error) {
	cfg := newEvalConfig(opts)
	name := cfg.resolvedName()

	bc, err := r.compile(evalInput{name: name, source: &src}, cfg)
	if err != nil {
		return nil, err
	}

	return &Program{
		bytecode: bc,
		name:     name,
		module:   cfg.flags&jsEvalTypeModule != 0,
	}, nil
}

// CompileFile is like Compile for the file at path, in WithFS or relative to
// WithDir.
func (r *Runtime) CompileFile(path string, opts ...EvalOption) (*Program, error) {
	cfg := newEvalConfig(opts)
	name := filepath.ToSlash(path)

	bc, err := r.compile(evalInput{name: name}, cfg)
	if err != nil {
		return nil, err
	}

	return &Program{
		bytecode: bc,
		name:     name,
		module:   cfg.flags&jsEvalTypeModule != 0,
	}, nil
}

// LoadModule compiles the module src and registers it as `name`, so that
// later code can import it, without running it.
func (r *Runtime) LoadModule(ctx context.Context, name, src string) error {
	return r.load(ctx, evalInput{name: name, source: &src})
}

// LoadModuleFile is like LoadModule for the file at path, in WithFS or
// relative to WithDir, registered under that path.
func (r *Runtime) LoadModuleFile(ctx context.Context, path string) error {
	return r.load(ctx, evalInput{name: filepath.ToSlash(path)})
}

// LoadModuleProgram is like LoadModule for a module Program compiled with
// WithModule. The module keeps the name it was compiled with.
func (r *Runtime) LoadModuleProgram(ctx context.Context, prog *Program) error {
	if prog == nil || len(prog.bytecode) == 0 {
		return errors.New("program is empty")
	}

	name := prog.name
	if name == "" {
		name = bytecodeName
	}

	return r.load(ctx, evalInput{name: name, bytecode: prog.bytecode})
}

func (r *Runtime) eval(ctx context.Context, in evalInput, config evalConfig) (result *Value, err error) {
	err = r.withEvalOptions(ctx, in, config.flags, func(opts uint64) (err error) {
		result, err = r.result(r.call(xEval, r.jsCtx, opts))

		return err
	})

	return result, err
}

func (r *Runtime) load(ctx context.Context, in evalInput) error {
	return r.withEvalOptions(ctx, in, jsEvalTypeModule|jsEvalFlagStrict, func(opts uint64) error {
		// The module value stays referenced by the context's module list;
		// it must not be freed as a value.
		if raw := r.call(xLoad, r.jsCtx, opts); tagOf(raw) == tagException {
			return r.takeException()
		}

		return nil
	})
}

func (r *Runtime) compile(in evalInput, config evalConfig) (bytecode []byte, err error) {
	err = r.withEvalOptions(context.Background(), in, config.flags, func(opts uint64) error {
		res := r.call(xCompile, r.jsCtx, opts)
		if res == outFailed {
			return r.takeException()
		}

		ptr, size := uint32(res>>32), uint32(res)
		bytecode = bytes.Clone(r.view(ptr, size))
		r.call(xJSFree, r.jsCtx, uint64(ptr))

		return nil
	})

	return bytecode, err
}

// withEvalOptions runs fn, a call governed by ctx, with the QJSEvalOptions
// for in.
func (r *Runtime) withEvalOptions(
	ctx context.Context, in evalInput, flags uint64, fn func(opts uint64) error,
) (err error) {
	if in.name == "" {
		return ErrInvalidFileName
	}

	if err := r.enter(ctx); err != nil {
		return err
	}
	defer r.exit()
	defer recoverInterrupt(r, &err)

	var source, bytecode tmp

	if in.source != nil {
		source = r.pushCString(*in.source)
		defer r.drop(source)
	}

	if in.bytecode != nil {
		bytecode = r.push(in.bytecode)
		defer r.drop(bytecode)
	}

	file := r.pushCString(in.name)
	defer r.drop(file)

	// QJSEvalOptions on wasm32: buf, bytecode_buf, bytecode_len, filename
	// and eval_flags, each 4 bytes.
	opts := r.alloc(5 * 4)
	defer r.drop(opts)

	view := r.view(opts.ptr, 5*4)
	for i, field := range [5]uint32{source.ptr, bytecode.ptr, uint32(len(in.bytecode)), file.ptr, uint32(flags)} {
		binary.LittleEndian.PutUint32(view[4*i:], field)
	}

	return fn(uint64(opts.ptr))
}

// hostTransform implements the jsHostTransform import: it passes the source
// code at src, of the file or eval named at name, to Config.Transform, and
// returns undefined to keep the code, the string of the code to compile
// instead, or an exception.
//
// An error is only returned when the runtime was interrupted.
func (r *Runtime) hostTransform(mapOut, name, nameLen, src, srcLen uint32) (uint64, error) {
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	// The runtime's own setup code and internal helpers are not transformed.
	transform := r.config.transform
	if r.jsCtx == 0 || r.internalEval {
		return jsUndefined, nil
	}

	buf := r.view(src, srcLen)
	if transform == nil && !bytes.Contains(buf, []byte(sourcemap.Directive)) {
		return jsUndefined, nil
	}

	in := string(buf)
	out := in

	if transform != nil {
		var err error

		out, err = runTransform(transform, string(r.view(name, nameLen)), in)
		if err != nil {
			return r.throw(err), nil
		}
	}

	// Keep the directive out of QuickJS source strings. The compiler
	// consumes the table before resolving imports or running code.
	out, payload := sourcemap.Split(out)
	if !r.config.disableSourceMaps && payload != "" {
		r.writeSourceMap(mapOut, sourcemap.Decode(out, payload))
	}

	if out == in {
		return jsUndefined, nil
	}

	return r.NewString(out).take(), nil
}

// writeSourceMap transfers a malloc-owned table to eval_source in eval.c.
// If allocation fails, QuickJS can still compile with generated locations.
func (r *Runtime) writeSourceMap(mapOut uint32, data []byte) {
	if len(data) == 0 {
		return
	}

	ptr := uint32(r.malloc(uint64(len(data))))
	if ptr == 0 {
		return
	}

	copy(r.view(ptr, uint32(len(data))), data)
	binary.LittleEndian.PutUint32(r.view(mapOut, 4), ptr)
}

// runTransform calls transform, turning a panic into an error.
func runTransform(transform func(name, src string) (string, error), name, src string) (out string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic in Config.Transform: %v\n%s", rec, debug.Stack())
		}
	}()

	return transform(name, src)
}

// hostLoadModule implements the jsHostLoadModule import: it passes the
// imported module name to Runtime.SetModuleLoader (and/or Config.ModuleLoader)
// and returns undefined to fall back to the filesystem loader, a JS string
// with the source code (or raw JSON when isJSON is true), or an exception.
func (r *Runtime) hostLoadModule(name, nameLen uint32, isJSON bool) (uint64, error) {
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	if r.jsCtx == 0 {
		return jsUndefined, nil
	}

	ctx := r.interrupt.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	modName := string(r.view(name, nameLen))

	attrType := ""
	if isJSON {
		attrType = "json"
	}

	if loader := r.moduleLoader; loader != nil {
		src, err := runDynamicModuleLoader(ctx, loader, modName, attrType)
		if err == nil {
			return r.NewString(src).take(), nil
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return r.throw(err), nil
		}

		if r.config.moduleLoader == nil {
			if r.config.cwd != "" || r.config.fs != nil {
				return jsUndefined, nil
			}

			return r.throw(err), nil
		}
	}

	loader := r.config.moduleLoader
	if loader == nil {
		return jsUndefined, nil
	}

	src, err := runModuleLoader(ctx, loader, modName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && (r.config.cwd != "" || r.config.fs != nil) {
			return jsUndefined, nil
		}

		return r.throw(err), nil
	}

	return r.NewString(src).take(), nil
}

func runDynamicModuleLoader(
	ctx context.Context,
	loader func(ctx context.Context, name, attrType string) (string, error),
	name, attrType string,
) (src string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic in module loader: %v\n%s", rec, debug.Stack())
		}
	}()

	return loader(ctx, name, attrType)
}

// hostNormalizeModule implements the jsHostNormalizeModule import: it passes
// the importer's base name and imported specifier to
// Runtime.SetModuleNormalizer and returns undefined to fall back to QuickJS's
// default normalization, a normalized JS string, or an exception.
func (r *Runtime) hostNormalizeModule(_ uint32, base, baseLen, name, nameLen uint32) (uint64, error) {
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	normalizer := r.moduleNormalizer
	if normalizer == nil || r.jsCtx == 0 {
		return jsUndefined, nil
	}

	ctx := r.interrupt.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	baseStr := string(r.view(base, baseLen))
	nameStr := string(r.view(name, nameLen))

	resolved, err := runModuleNormalizer(ctx, normalizer, baseStr, nameStr)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return jsUndefined, nil
		}

		return r.throw(err), nil
	}

	return r.NewString(resolved).take(), nil
}

func runModuleNormalizer(
	ctx context.Context,
	normalizer func(ctx context.Context, base, name string) (string, error),
	base, name string,
) (resolved string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic in module normalizer: %v\n%s", rec, debug.Stack())
		}
	}()

	return normalizer(ctx, base, name)
}

func runModuleLoader(
	ctx context.Context,
	loader func(ctx context.Context, name string) (string, error),
	name string,
) (src string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic in Config.ModuleLoader: %v\n%s", rec, debug.Stack())
		}
	}()

	return loader(ctx, name)
}
