package qngg

import (
	"reflect"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// FieldNameMapper controls how Go struct fields and methods are named when
// converted to and from JavaScript objects via Runtime.ToValue and Value.As.
// Returning an empty string hides the field or method from JavaScript.
type FieldNameMapper interface {
	FieldName(t reflect.Type, f reflect.StructField) string
	MethodName(t reflect.Type, m reflect.Method) string
}

// TagFieldNameMapper returns a FieldNameMapper that derives struct field names
// from the given struct tag (for example "json"), ignoring fields tagged "-".
// When uncapMethods is true, exported method names have their leading
// uppercase character lowercased (e.g. "GetUser" -> "getUser").
func TagFieldNameMapper(tag string, uncapMethods bool) FieldNameMapper {
	return tagFieldNameMapper{tag: tag, uncapMethods: uncapMethods}
}

// UncapFieldNameMapper returns a FieldNameMapper that lowercases the leading
// character of exported Go field and method names (e.g. "FirstName" ->
// "firstName", "GetUser" -> "getUser"). Fields tagged json:"-" are still
// omitted.
func UncapFieldNameMapper() FieldNameMapper {
	return uncapFieldNameMapper{}
}

type tagFieldNameMapper struct {
	tag          string
	uncapMethods bool
}

func (m tagFieldNameMapper) FieldName(_ reflect.Type, f reflect.StructField) string {
	if !f.IsExported() {
		return ""
	}

	if m.tag != "" {
		name, _, _ := strings.Cut(f.Tag.Get(m.tag), ",")

		switch name {
		case "-":
			return ""
		case "":
			return f.Name
		default:
			return name
		}
	}

	return f.Name
}

func (m tagFieldNameMapper) MethodName(_ reflect.Type, method reflect.Method) string {
	if m.uncapMethods {
		return uncapitalize(method.Name)
	}

	return method.Name
}

type uncapFieldNameMapper struct{}

func (uncapFieldNameMapper) FieldName(_ reflect.Type, f reflect.StructField) string {
	if !f.IsExported() {
		return ""
	}

	if tag, _, _ := strings.Cut(f.Tag.Get("json"), ","); tag == "-" {
		return ""
	}

	return uncapitalize(f.Name)
}

func (uncapFieldNameMapper) MethodName(_ reflect.Type, method reflect.Method) string {
	return uncapitalize(method.Name)
}

func uncapitalize(name string) string {
	if name == "" {
		return ""
	}

	r, size := utf8.DecodeRuneInString(name)
	if !unicode.IsUpper(r) {
		return name
	}

	return string(unicode.ToLower(r)) + name[size:]
}

// structField is a field of a struct type that converts to and from a
// property of a JavaScript object, possibly promoted from an embedded struct.
type structField struct {
	reflect.StructField

	name  string // property name: mapped name, json tag name, or field name
	index []int  // path from the outer struct, through exported embedded structs
}

// structFields lists the fields of a struct type in declaration order, with
// the fields of embedded structs in place of them.
type structFields struct {
	list   []structField
	byName map[string]int // index in list
}

type mappedFieldCacheKey struct {
	typ    reflect.Type
	mapper FieldNameMapper
}

var (
	structFieldCache       sync.Map // reflect.Type -> *structFields (default mapper)
	mappedStructFieldCache sync.Map // mappedFieldCacheKey -> *structFields
)

// structFieldsOf returns the fields of the struct type t using the default
// encoding/json naming rules.
func structFieldsOf(t reflect.Type) *structFields {
	return structFieldsFor(t, nil)
}

// structFieldsFor returns the fields of struct type t using mapper (or the
// default encoding/json rules when mapper is nil).
func structFieldsFor(t reflect.Type, mapper FieldNameMapper) *structFields {
	if mapper == nil {
		if fields, ok := structFieldCache.Load(t); ok {
			return fields.(*structFields) //nolint:forcetypeassert // only *structFields is stored
		}

		fields := buildStructFields(t, nil)
		actual, _ := structFieldCache.LoadOrStore(t, fields)

		return actual.(*structFields) //nolint:forcetypeassert // only *structFields is stored
	}

	comparableMapper := reflect.TypeOf(mapper).Comparable()
	if comparableMapper {
		key := mappedFieldCacheKey{typ: t, mapper: mapper}
		if fields, ok := mappedStructFieldCache.Load(key); ok {
			return fields.(*structFields) //nolint:forcetypeassert // only *structFields is stored
		}

		fields := buildStructFields(t, mapper)
		actual, _ := mappedStructFieldCache.LoadOrStore(key, fields)

		return actual.(*structFields) //nolint:forcetypeassert // only *structFields is stored
	}

	return buildStructFields(t, mapper)
}

func buildStructFields(t reflect.Type, mapper FieldNameMapper) *structFields {
	var candidates []structField

	collectFields(t, nil, map[reflect.Type]bool{t: true}, mapper, &candidates)

	fields := &structFields{byName: make(map[string]int)}
	depth := make(map[string]int)

	for _, f := range candidates {
		if d, seen := depth[f.name]; seen && d <= len(f.index) {
			continue
		}

		depth[f.name] = len(f.index)
	}

	for _, f := range candidates {
		if _, taken := fields.byName[f.name]; !taken && depth[f.name] == len(f.index) {
			fields.byName[f.name] = len(fields.list)
			fields.list = append(fields.list, f)
		}
	}

	return fields
}

// collectFields appends the fields of t, under the index path prefix, to
// fields. visited holds the embedded struct types on the path, to stop at
// types that embed themselves.
func collectFields(
	t reflect.Type,
	prefix []int,
	visited map[reflect.Type]bool,
	mapper FieldNameMapper,
	fields *[]structField,
) {
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}

		index := append(append([]int{}, prefix...), i)

		if field.Anonymous {
			ft := field.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}

			if ft.Kind() == reflect.Struct {
				if visited[ft] {
					continue
				}

				visited[ft] = true
				collectFields(ft, index, visited, mapper, fields)
				delete(visited, ft)

				continue
			}
		}

		var name string
		if mapper != nil {
			name = mapper.FieldName(t, field)
		} else {
			name = jsonFieldName(field)
		}

		if name == "" {
			continue
		}

		*fields = append(*fields, structField{StructField: field, name: name, index: index})
	}
}

// jsonFieldName returns the property name of field: its json tag name, or
// its name if the tag has none. It is empty for fields tagged json:"-".
func jsonFieldName(field reflect.StructField) string {
	tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")

	switch tag {
	case "-":
		return ""
	case "":
		return field.Name
	default:
		return tag
	}
}
