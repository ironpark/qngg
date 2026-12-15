// Package dts generates ambient TypeScript declarations for qngg hosts.
// Supply the same values as Runtime.Set and the same exports as a registry
// native module. Generation neither starts a runtime nor invokes loaders.
//
// Go integers (including int64 and uint64) produce JS numbers, potentially
// losing precision. A 64-bit uint above MaxInt64 produces a bigint. big.Int
// maps to bigint, time.Time to Date and []byte to ArrayBuffer. Other slices
// and arrays become arrays and map keys become strings. Pointers, maps and
// slices can produce null. Integer inputs also accept in-range bigints.
//
// Structs expose exported fields and methods. Embedded structs flatten,
// json:"-" hides fields, and options like omitempty and string have no effect.
// Struct inputs allow missing fields. Signatures require fixed arguments even
// though qngg zero-fills missing ones, and omit incidental coercions such as
// numeric strings. A leading context.Context is implicit. Variadics become
// rest parameters and multiple results become tuples. A trailing error throws
// or rejects an async call, leaving void if no other results remain.
//
// Reflection sees concrete generic instantiations. Opaque JS values, arbitrary
// interfaces, custom JSON decoder inputs on fields and unsupported types
// become unknown. For a DynamicObject proxy,
// supply a representative struct or map describing its properties.
package dts

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ironpark/exits/ts/ast"
	"github.com/ironpark/exits/ts/scanner"
	"github.com/ironpark/exits/tsgen"

	"github.com/ironpark/qngg"
)

// Builder describes a host API. Its zero value is ready for use.
type Builder struct {
	// FieldNameMapper should match qngg.WithFieldNameMapper, if used.
	FieldNameMapper qngg.FieldNameMapper
	globals         map[string]any
	modules         map[string]map[string]any
}

// Global declares or replaces a global binding.
func (b *Builder) Global(name string, value any) {
	if b.globals == nil {
		b.globals = make(map[string]any)
	}

	b.globals[name] = value
}

// Module describes a registry native module with named exports and the
// exports object as its default export. A later call replaces the module.
func (b *Builder) Module(specifier string, exports map[string]any) {
	if b.modules == nil {
		b.modules = make(map[string]map[string]any)
	}

	b.modules[specifier] = maps.Clone(exports)
}

// Render returns a standalone .d.ts script. Top-level declare const bindings
// keep declare module blocks ambient (an external module would augment them).
func (b *Builder) Render() (string, error) {
	g := generator{
		FileBuilder: tsgen.NewFile(),
		mapper:      tsgen.NewGoMapper(),
		names:       b.FieldNameMapper,
		structs:     make(map[shape]string),
		active:      make(map[shape]bool),
	}
	if g.names == nil {
		g.names = qngg.TagFieldNameMapper("json", false)
	}

	for _, name := range slices.Sorted(maps.Keys(b.globals)) {
		if !binding(name) {
			return "", fmt.Errorf("invalid global identifier %q", name)
		}

		g.AddConst(name, g.value(b.globals[name]), nil, tsgen.Declare())
	}

	for _, spec := range slices.Sorted(maps.Keys(b.modules)) {
		if spec == "" || strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "/") || strings.Contains(spec, "*") {
			return "", fmt.Errorf("expected a bare module specifier, got %q", spec)
		}

		g.module(spec, b.modules[spec])
	}

	if g.err != nil {
		return "", g.err
	}

	src, err := g.Render()
	if err != nil {
		return "", fmt.Errorf("render declarations: %w", err)
	}

	return src, nil
}

func binding(name string) bool {
	k := scanner.GetIdentifierToken(name)

	return scanner.IsValidIdentifier(name) &&
		(k < ast.KindFirstReservedWord || k > ast.KindLastFutureReservedWord) && name != "await"
}

func (g *generator) module(spec string, exports map[string]any) {
	body := tsgen.NewFile()

	local := "__exports"
	for {
		if _, ok := exports[local]; !ok {
			break
		}

		local += "_"
	}

	obj := g.ObjectLiteral(func(ib *tsgen.InterfaceBuilder) {
		for _, name := range slices.Sorted(maps.Keys(exports)) {
			typ := g.value(exports[name])
			if name != "default" {
				if !binding(name) {
					g.err = fmt.Errorf("invalid export identifier %q in %q", name, spec)

					return
				}

				body.AddConst(name, typ, nil, tsgen.Export())
				typ = body.Factory().NewTypeQueryNode(body.Factory().NewIdentifier(name), nil)
			}

			ib.Property(name, typ)
		}
	})
	body.AddConst(local, obj, nil)
	body.AddExportDefault(body.Factory().NewIdentifier(local))
	f := g.Factory()
	mods := f.NewModifierList([]*ast.Node{f.NewModifier(ast.KindDeclareKeyword)})
	g.AddNode(f.NewModuleDeclaration(mods, ast.KindModuleKeyword,
		f.NewStringLiteral(spec, ast.TokenFlagsNone), nil,
		f.NewModuleBlock(body.SourceFile("").Statements)))
}

func (g *generator) value(v any) *ast.TypeNode {
	if v == nil {
		return g.Null()
	}

	if fn, ok := v.(qngg.AsyncFunc); ok {
		t := fn.Type()
		if t == nil || t.Kind() != reflect.Func {
			g.err = fmt.Errorf("invalid async function %v", t)

			return g.Unknown()
		}

		for arg := range t.Ins() {
			if arg.Kind() == reflect.Func || arg == reflect.TypeFor[*qngg.Value]() {
				g.err = fmt.Errorf("invalid async parameter %v", arg)

				return g.Unknown()
			}
		}

		return g.function(t, 0, false, true)
	}

	if _, ok := v.(qngg.Function); ok {
		return g.FunctionType([]tsgen.Param{{Name: "args", Rest: true, Type: g.Array(g.Unknown())}}, g.Unknown())
	}

	return g.node(reflect.TypeOf(v), false)
}
