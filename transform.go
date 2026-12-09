package qngg

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"runtime/debug"
)

// hostTransform implements the jsHostTransform import: it passes the source
// code at src, of the file or eval named at name, to Config.Transform, and
// returns undefined to keep the code, the string of the code to compile
// instead, or an exception.
//
// An error is only returned when the runtime was interrupted.
func (r *Runtime) hostTransform(name, nameLen, src, srcLen uint32) (uint64, error) {
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	// The runtime's own setup code, run by New_QJS before the context is
	// known, is not transformed.
	transform := r.config.Transform
	if transform == nil || r.jsCtx == 0 {
		return jsUndefined, nil
	}

	in := string(r.view(src, srcLen))

	out, err := runTransform(transform, string(r.view(name, nameLen)), in)
	if err != nil {
		return r.throw(err), nil
	}

	if out == in {
		return jsUndefined, nil
	}

	return r.NewString(out).take(), nil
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

		if r.config.ModuleLoader == nil {
			if r.config.CWD != "" || r.config.FS != nil {
				return jsUndefined, nil
			}

			return r.throw(err), nil
		}
	}

	loader := r.config.ModuleLoader
	if loader == nil {
		return jsUndefined, nil
	}

	src, err := runModuleLoader(ctx, loader, modName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && (r.config.CWD != "" || r.config.FS != nil) {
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
func (r *Runtime) hostNormalizeModule(base, baseLen, name, nameLen uint32) (uint64, error) {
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
