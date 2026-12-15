// Package typescript runs TypeScript in QNGG runtimes. Pass Transform to
// qngg.WithTransform, and the runtime compiles TypeScript to JavaScript as it
// loads it:
//
//	rt, err := qngg.New(qngg.WithDir(dir), qngg.WithTransform(typescript.Transform))
//	...
//	result, err := rt.EvalFile(ctx, "main.ts", qngg.WithModule())
//
// The compiler is the one of TypeScript 7, through
// github.com/ironpark/exits. Like tsc with isolatedModules, it compiles each
// file on its own and only removes types, without checking them: a type
// error does not stop the code from running, but a syntax error does. Run
// tsc to check types.
//
// Error locations refer to the compiled JavaScript, whose lines can differ
// from those of the TypeScript code.
package typescript

import (
	"container/list"
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/ironpark/exits"
	"github.com/ironpark/exits/ts/core"

	"github.com/ironpark/qngg"
)

// Transform compiles code whose name ends in .ts or .mts with Transpile,
// and returns other code unchanged. It is meant for Config.Transform.
//
// It keeps the JavaScript of the last 256 files it compiled, so that
// runtimes loading the same code, such as those of a Pool, compile it once.
func Transform(name, src string) (string, error) {
	if !IsTypeScript(name) {
		return src, nil
	}

	key := name + "\x00" + src
	if js, ok := cache.get(key); ok {
		return js, nil
	}

	js, err := Transpile(name, src)
	if err == nil {
		cache.add(key, js)
	}

	return js, err
}

// cache holds the output of recent compilations by Transform.
var cache = newLRU(256)

// lru is a least recently used cache of strings, safe for concurrent use.
type lru struct {
	mu      sync.Mutex
	size    int
	entries map[string]*list.Element
	order   *list.List // of *lruEntry, most recent first
}

type lruEntry struct {
	key, value string
}

func newLRU(size int) *lru {
	return &lru{size: size, entries: make(map[string]*list.Element), order: list.New()}
}

func (c *lru) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.entries[key]
	if !ok {
		return "", false
	}

	c.order.MoveToFront(e)

	entry, _ := e.Value.(*lruEntry)

	return entry.value, true
}

func (c *lru) add(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if e, ok := c.entries[key]; ok {
		c.order.MoveToFront(e)

		return
	}

	c.entries[key] = c.order.PushFront(&lruEntry{key: key, value: value})

	if c.order.Len() > c.size {
		oldest := c.order.Back()
		c.order.Remove(oldest)

		if entry, ok := oldest.Value.(*lruEntry); ok {
			delete(c.entries, entry.key)
		}
	}
}

// IsTypeScript reports whether name is the name of TypeScript code that
// Transform compiles: whether it ends in .ts or .mts. Declaration files,
// .tsx files and CommonJS .cts files are not.
func IsTypeScript(name string) bool {
	return (strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".mts")) &&
		!strings.HasSuffix(name, ".d.ts") && !strings.HasSuffix(name, ".d.mts")
}

// Transpile compiles the TypeScript code src to JavaScript for QuickJS-NG.
// The code keeps its modules and needs no helpers beyond those emitted
// inline; syntax that QuickJS-NG lacks, such as decorators, is lowered to
// ES2023. name names the code in errors and decides, as for tsc, whether it
// is a module: .mts code always is, and .ts code when it imports or exports.
// Syntax errors are returned as an *qngg.Error named "SyntaxError".
func Transpile(name, src string) (string, error) {
	out, err := exits.Transpile(context.Background(), src,
		exits.WithTranspileFileName(name),
		exits.WithTranspileDiagnostics(true),
		exits.WithTranspileCompilerOptions(&core.CompilerOptions{
			Target: core.ScriptTargetES2023,
			Module: core.ModuleKindESNext,
		}))
	if err != nil {
		return "", fmt.Errorf("typescript: %s: %w", name, err)
	}

	diags := make([]exits.Diagnostic, len(out.Diagnostics))
	for i, d := range out.Diagnostics {
		diags[i] = exits.FormatDiagnostic(d)
	}

	var errs []string

	for _, diag := range exits.ErrorsOnly(diags) {
		if diag.Line > 0 {
			errs = append(errs, fmt.Sprintf("%s:%d:%d: %s (TS%d)", name, diag.Line, diag.Column, diag.Message, diag.Code))
		} else {
			errs = append(errs, fmt.Sprintf("%s: %s (TS%d)", name, diag.Message, diag.Code))
		}
	}

	if len(errs) > 0 {
		return "", &qngg.Error{Name: "SyntaxError", Message: strings.Join(errs, "\n")}
	}

	return out.OutputText, nil
}
