package qngg

import (
	"encoding/binary"
	"math"
	"reflect"
	"slices"
)

// Values in bulk. Converting an object or array between Go and JavaScript
// one property at a time takes several calls into wasm per property. The C
// helpers of helpers.c instead fetch or set all of them in one call, through
// buffers of records, and carry strings as UTF-8, so that creating or
// reading a string needs no call of its own.

// notString marks a value record without string contents.
const notString = math.MaxUint32

// bulk holds values fetched in bulk, with the contents of their strings in
// Runtime.bulkStrs from index strs on and their Values in Runtime.bulkVals
// from valStart on. Bulks are freed in the reverse order of their creation,
// as they come from nested conversions.
type bulk struct {
	vals     []Value
	valStart int
	strs     int
}

// bulkValues calls a helper returning value records (see QJS_GetOwnEntries
// in helpers.c), perCount records per unit of the count they start with,
// and returns their values. The values are borrowed: the caller frees them
// with freeBulk. Strings come with their contents, so that String does not
// call into wasm, and objects come with their objectKind pre-populated.
func (r *Runtime) bulkValues(perCount int, x export, args ...uint64) (bulk, error) {
	b := bulk{valStart: len(r.bulkVals), strs: len(r.bulkStrs)}

	ok := r.callOut(x, r.freePtr, func(data []byte) {
		count := int(binary.LittleEndian.Uint32(data[0:4]))
		strOffset := int(binary.LittleEndian.Uint32(data[4:8]))
		total := perCount * count

		r.bulkVals = slices.Grow(r.bulkVals, total)
		r.bulkVals = r.bulkVals[:b.valStart+total]
		b.vals = r.bulkVals[b.valStart : b.valStart+total]

		// Copy only the contiguous UTF-8 string pool (no binary headers).
		var all string
		if strOffset < len(data) {
			all = string(data[strOffset:])
		}

		recPos := 8
		strPos := 0

		for i := range b.vals {
			ref := binary.LittleEndian.Uint64(data[recPos:])
			size := binary.LittleEndian.Uint32(data[recPos+8:])
			kind := binary.LittleEndian.Uint32(data[recPos+12:])
			recPos += 16

			v := Value{rt: r, ref: ref, borrowed: true}
			if kind != 0 {
				v.kindPlus1 = uint8(kind) + 1
			}

			if size != notString {
				r.bulkStrs = append(r.bulkStrs, all[strPos:strPos+int(size)])
				v.bulkStr = uint32(len(r.bulkStrs))
				strPos += int(size)
			}

			b.vals[i] = v
		}
	}, args...)
	if !ok {
		return bulk{}, r.takeException()
	}

	return b, nil
}

// freeBulk frees the values from bulkValues.
func (r *Runtime) freeBulk(b bulk) {
	r.freeRefs(len(b.vals), func(i int) uint64 { return b.vals[i].ref })

	clear(r.bulkStrs[b.strs:])
	r.bulkStrs = r.bulkStrs[:b.strs]

	clear(r.bulkVals[b.valStart:])
	r.bulkVals = r.bulkVals[:b.valStart]
}

// freeRefs frees the n JSValues ref returns in one call into wasm. Like
// freeValue, it is a no-op once the runtime is closed or interrupted.
func (r *Runtime) freeRefs(n int, ref func(i int) uint64) {
	if r.closed || r.interruptErr() != nil {
		return
	}

	count := 0

	for i := range n {
		if hasRefCount(ref(i)) {
			count++
		}
	}

	if count == 0 {
		return
	}

	buf := r.alloc(uint32(8 * count))
	defer r.drop(buf)

	view := r.view(buf.ptr, uint32(8*count))
	count = 0

	for i := range n {
		if raw := ref(i); hasRefCount(raw) {
			binary.LittleEndian.PutUint64(view[8*count:], raw)
			count++
		}
	}

	r.call(xFreeValues, r.jsCtx, uint64(buf.ptr), uint64(count))
}

// Kinds of value in the records of QJS_NewObjectFrom.
const (
	recordValue  = 0 // a JSValue, taken over
	recordString = 1 // UTF-8 of a string to create
)

// objectBuilder collects the properties of an object, or the elements of an
// array, to create it with one call into wasm (see QJS_NewObjectFrom).
type objectBuilder struct {
	rt   *Runtime
	data []byte
	n    int
	refs []uint64 // values taken, freed if the object is not built
}

// newObjectBuilder returns a builder, reusing one released earlier.
func (r *Runtime) newObjectBuilder() *objectBuilder {
	if n := len(r.builders); n > 0 {
		b := r.builders[n-1]
		r.builders = r.builders[:n-1]

		return b
	}

	return &objectBuilder{rt: r}
}

// release frees the values of an object not built and makes the builder
// available again.
func (b *objectBuilder) release() {
	b.rt.freeRefs(len(b.refs), func(i int) uint64 { return b.refs[i] })
	b.data, b.n, b.refs = b.data[:0], 0, b.refs[:0]
	b.rt.builders = append(b.rt.builders, b)
}

// key adds the name of the next property.
func (b *objectBuilder) key(name string) {
	b.data = binary.LittleEndian.AppendUint32(b.data, uint32(len(name)))
	b.data = append(b.data, name...)
}

// value adds the next property value, or element, converted to JavaScript
// with tracker. Strings, booleans and numbers of the basic types are added
// without creating a Value.
func (b *objectBuilder) value(tracker *convTracker, rv reflect.Value) error {
	if rv.Kind() == reflect.Interface {
		rv = rv.Elem()
	}

	var raw uint64

	switch rv.Kind() {
	case reflect.String:
		if rv.Type() != stringType {
			return b.convert(tracker, rv)
		}

		s := rv.String()

		b.data = append(b.data, recordString)
		b.data = binary.LittleEndian.AppendUint32(b.data, uint32(len(s)))
		b.data = append(b.data, s...)
		b.n++

		return nil
	case reflect.Bool:
		raw = uint64(tagBool) << 32
		if rv.Bool() {
			raw |= 1
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		raw = int64Raw(rv.Int())
	case reflect.Uint8, reflect.Uint16, reflect.Uint32:
		raw = int64Raw(int64(rv.Uint()))
	case reflect.Float32, reflect.Float64:
		raw = float64Raw(rv.Float())
	default:
		return b.convert(tracker, rv)
	}

	// Named types may convert differently, such as through methods.
	if rv.Type().PkgPath() != "" {
		return b.convert(tracker, rv)
	}

	b.addRaw(raw)

	return nil
}

// convert adds a value converted by toJsValue.
func (b *objectBuilder) convert(tracker *convTracker, rv reflect.Value) error {
	var v any
	if rv.IsValid() && rv.CanInterface() {
		v = rv.Interface()
	}

	jsVal, err := tracker.toJsValue(b.rt, v)
	if err != nil {
		return err
	}

	raw := jsVal.take()
	b.refs = append(b.refs, raw)
	b.addRaw(raw)

	return nil
}

// addValue adds a Value, which it takes over.
func (b *objectBuilder) addValue(v *Value) {
	raw := v.take()
	b.refs = append(b.refs, raw)
	b.addRaw(raw)
}

func (b *objectBuilder) addRaw(raw uint64) {
	b.data = append(b.data, recordValue)
	b.data = binary.LittleEndian.AppendUint64(b.data, raw)
	b.n++
}

// build creates the object, or the array if array is set, and releases the
// builder.
func (b *objectBuilder) build(array bool) (_ *Value, err error) {
	r := b.rt
	defer b.release()
	defer recoverInterrupt(r, &err)

	data := r.push(b.data)
	defer r.drop(data)

	raw := r.call(xNewObjectFrom, r.jsCtx, boolArg(array), uint64(data.ptr), uint64(b.n))

	// The values belong to the object now, or were freed.
	b.refs = b.refs[:0]

	return r.result(raw)
}
