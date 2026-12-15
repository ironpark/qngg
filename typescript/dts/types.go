package dts

import (
	"context"
	json "encoding/json/v2"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/exits/ts/ast"
	"github.com/ironpark/exits/tsgen"

	"github.com/ironpark/qngg"
)

type shape struct {
	typ   reflect.Type
	input bool // JavaScript to Go
}

type generator struct {
	*tsgen.FileBuilder

	mapper  *tsgen.GoMapper
	names   qngg.FieldNameMapper
	structs map[shape]string
	active  map[shape]bool
	err     error
}

func (g *generator) node(t reflect.Type, input bool) *ast.TypeNode {
	switch t {
	case reflect.TypeFor[*qngg.Value](), reflect.TypeFor[qngg.Value](), reflect.TypeFor[qngg.AsyncFunc]():
		return g.Unknown()
	}

	if t.Implements(reflect.TypeFor[error]()) {
		return g.Ref("Error")
	}

	if t.Kind() == reflect.Pointer {
		elem := t.Elem()
		if elem.Kind() == reflect.Struct && elem != reflect.TypeFor[time.Time]() && elem != reflect.TypeFor[big.Int]() {
			return g.Nullable(g.structure(t, input))
		}
	}

	switch t {
	case reflect.TypeFor[time.Time]():
		return g.Ref("Date")
	case reflect.TypeFor[big.Int]():
		return g.BigInt()
	case reflect.TypeFor[[]byte]():
		buf := g.Ref("ArrayBuffer")
		if input {
			return g.Union(buf, g.Ref("ArrayBufferView"), g.Array(g.Number()))
		}

		return g.Nullable(buf)
	}

	if t.Kind() == reflect.Struct {
		return g.structure(t, input)
	}
	// Named collections and functions can refer to themselves without a struct.
	key := shape{t, input}
	if g.active[key] {
		return g.Unknown()
	}

	g.active[key] = true
	defer delete(g.active, key)

	return g.other(t, input)
}

func (g *generator) other(t reflect.Type, input bool) *ast.TypeNode {
	switch t.Kind() {
	case reflect.Pointer:
		inner := g.node(t.Elem(), input)
		if inner.Kind == ast.KindFunctionType {
			inner = g.Factory().NewParenthesizedTypeNode(inner)
		}

		return g.Nullable(inner)
	case reflect.Func:
		return g.function(t, 0, input, false)
	case reflect.Slice:
		elem := g.node(t.Elem(), input)

		arr := g.Array(elem)
		if input {
			return g.Union(arr, g.Ref("Set", elem))
		}

		return g.Nullable(arr)
	case reflect.Array:
		return g.Array(g.node(t.Elem(), input))
	case reflect.Map:
		elem := g.node(t.Elem(), input)

		obj := g.Record(g.String(), elem)
		if input {
			return g.Union(obj, g.Ref("Map", g.node(t.Key(), true), elem))
		}

		return g.Nullable(obj)
	case reflect.Complex64, reflect.Complex128:
		if input {
			return g.Number()
		}

		return g.ObjectLiteral(func(ib *tsgen.InterfaceBuilder) {
			ib.Property("real", g.Number()).Property("imag", g.Number())
		})
	}

	if (input && t.Kind() >= reflect.Int && t.Kind() <= reflect.Uintptr) ||
		(t == reflect.TypeFor[uint]() && t.Bits() == 64) {
		return g.Union(g.Number(), g.BigInt())
	}

	return g.mapper.AddType(g.FileBuilder, t)
}

func (g *generator) function(t reflect.Type, start int, input, async bool) *ast.TypeNode {
	if start < t.NumIn() && t.In(start) == reflect.TypeFor[context.Context]() {
		start++
	}

	var params []tsgen.Param

	for i := start; i < t.NumIn(); i++ {
		arg := t.In(i)
		rest := t.IsVariadic() && i == t.NumIn()-1

		var typ *ast.TypeNode
		if rest {
			typ = g.Array(g.node(arg.Elem(), !input))
		} else {
			typ = g.node(arg, !input)
		}

		params = append(params, tsgen.Param{Name: "arg" + strconv.Itoa(i-start), Type: typ, Rest: rest})
	}

	n := t.NumOut()
	if n > 0 && t.Out(n-1).Implements(reflect.TypeFor[error]()) {
		n--
	}

	ret := g.Void()
	if n == 1 {
		ret = g.node(t.Out(0), input)
	} else if n > 1 {
		elems := make([]*ast.TypeNode, n)
		for i := range n {
			elems[i] = g.node(t.Out(i), input)
		}

		ret = g.Tuple(elems...)
	}

	if async {
		ret = g.Promise(ret)
	}

	return g.FunctionType(params, ret)
}

func (g *generator) structure(t reflect.Type, input bool) *ast.TypeNode {
	base := t
	if t.Kind() == reflect.Pointer {
		base = t.Elem()
	}

	if input {
		t = base
	}

	key := shape{t, input}
	if name, ok := g.structs[key]; ok {
		return g.Ref(name)
	}

	stem, _, _ := strings.Cut(base.Name(), "[")

	name := "Qngg" + strconv.Itoa(len(g.structs)+1) + "_" + stem
	if input {
		name += "Input"
	}

	g.structs[key] = name
	g.AddInterface(name, func(ib *tsgen.InterfaceBuilder) {
		seen := make(map[string]bool)

		if !input {
			for m := range t.Methods() {
				if prop := g.names.MethodName(t, m); prop != "" && !seen[prop] {
					ib.Property(prop, g.function(m.Type, 1, false, false))
					seen[prop] = true
				}
			}
		}

		g.fields(ib, base, input, seen)
	})

	return g.Ref(name)
}

// Breadth-first traversal selects the first field at the shallowest depth,
// including embedded structs whose own tags qngg ignores.
func (g *generator) fields(ib *tsgen.InterfaceBuilder, base reflect.Type, input bool, seen map[string]bool) {
	type embedded struct {
		typ      reflect.Type
		optional bool
	}

	queue := []embedded{{base, input}}
	visited := make(map[reflect.Type]bool)

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		if visited[cur.typ] {
			continue
		}

		visited[cur.typ] = true
		for f := range cur.typ.Fields() {
			if !f.IsExported() {
				continue
			}

			if f.Anonymous {
				ft := f.Type

				ptr := ft.Kind() == reflect.Pointer
				if ptr {
					ft = ft.Elem()
				}

				if ft.Kind() == reflect.Struct {
					queue = append(queue, embedded{ft, cur.optional || ptr})

					continue
				}
			}

			name := g.names.FieldName(cur.typ, f)
			if name == "" || seen[name] {
				continue
			}

			seen[name] = true

			var opts []tsgen.PropOption
			if cur.optional {
				opts = append(opts, tsgen.Optional())
			}

			ib.Property(name, g.fieldType(f.Type, input), opts...)
		}
	}
}

// qngg stringifies the JS value before decoding fields with a custom JSON decoder.
func (g *generator) fieldType(t reflect.Type, input bool) *ast.TypeNode {
	if !input {
		return g.node(t, false)
	}

	for _, decoder := range []reflect.Type{reflect.TypeFor[json.Unmarshaler](), reflect.TypeFor[json.UnmarshalerFrom]()} {
		if t.Implements(decoder) || reflect.PointerTo(t).Implements(decoder) {
			return g.Unknown()
		}
	}

	return g.node(t, true)
}
