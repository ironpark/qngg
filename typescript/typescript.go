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
// Transform emits an inline source map. By default, QNGG records original
// TypeScript locations in bytecode and reports them in JavaScript stacks
// and qngg.Error.Stack. Use qngg.WithSourceMaps(false) at compilation time
// for generated locations. Transpile returns plain JavaScript without a map.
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

// Transform compiles .ts and .mts files to JavaScript with inline source
// maps and returns other code unchanged. Pass it to qngg.WithTransform.
//
// It caches up to 256 files (32 MiB of input and output combined) so that
// runtimes loading the same code, such as those of a Pool, compile it once.
func Transform(name, src string) (string, error) {
	if !IsTypeScript(name) {
		return src, nil
	}

	key := name + "\x00" + src
	if js, ok := cache.get(key); ok {
		return js, nil
	}

	js, err := transpile(name, src, core.TSTrue)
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
	bytes   int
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

	const maxBytes = 32 << 20
	if len(key)+len(value) > maxBytes {
		return
	}

	c.bytes += len(key) + len(value)
	c.entries[key] = c.order.PushFront(&lruEntry{key: key, value: value})

	for c.order.Len() > c.size || c.bytes > maxBytes {
		oldest := c.order.Back()
		c.order.Remove(oldest)

		if entry, ok := oldest.Value.(*lruEntry); ok {
			c.bytes -= len(entry.key) + len(entry.value)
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
	return transpile(name, src, core.TSUnknown)
}

func transpile(name, src string, inlineMap core.Tristate) (string, error) {
	out, err := exits.Transpile(context.Background(), src,
		exits.WithTranspileFileName(name),
		exits.WithTranspileDiagnostics(true),
		exits.WithTranspileCompilerOptions(&core.CompilerOptions{
			Target:          core.ScriptTargetES2023,
			InlineSourceMap: inlineMap,
			Module:          core.ModuleKindESNext,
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
