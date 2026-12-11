package irinterp

import (
	"encoding/binary"
	"math"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// array is a typed array. Float64 arrays use f64 (for parameters, the
// caller's slice); the other element types use raw, little-endian, so the
// Go memory used equals the arena bytes accounted for.
type array struct {
	elem ir.Elem
	n    int
	f64  []float64
	raw  []byte
}

func newArray(e ir.Elem, n int) *array {
	a := &array{elem: e, n: n}
	if e == ir.ElemFloat64 || e == ir.ElemValue {
		a.f64 = make([]float64, n)
	} else {
		a.raw = make([]byte, n<<e.Shift())
	}

	return a
}

var le = binary.LittleEndian

// load returns element i converted to a number: Float32 promoted exactly,
// integer kinds sign- or zero-extended.
func (a *array) load(i int) float64 {
	switch a.elem {
	case ir.ElemInt8:
		return float64(int8(a.raw[i]))
	case ir.ElemUint8, ir.ElemUint8Clamped:
		return float64(a.raw[i])
	case ir.ElemInt16:
		return float64(int16(le.Uint16(a.raw[2*i:])))
	case ir.ElemUint16:
		return float64(le.Uint16(a.raw[2*i:]))
	case ir.ElemInt32:
		return float64(int32(le.Uint32(a.raw[4*i:])))
	case ir.ElemUint32:
		return float64(le.Uint32(a.raw[4*i:]))
	case ir.ElemFloat32:
		return float64(math.Float32frombits(le.Uint32(a.raw[4*i:])))
	default:
		return a.f64[i]
	}
}

// store converts x to the element type and writes element i: Float64
// exact; Float32 round-to-nearest; Uint8Clamped ToUint8Clamp; other integer
// kinds ToInt32 (equivalently ToUint32) truncated to the element width.
func (a *array) store(i int, x float64) {
	switch a.elem {
	case ir.ElemInt8, ir.ElemUint8:
		a.raw[i] = uint8(toUint32(x))
	case ir.ElemUint8Clamped:
		a.raw[i] = toUint8Clamp(x)
	case ir.ElemInt16, ir.ElemUint16:
		le.PutUint16(a.raw[2*i:], uint16(toUint32(x)))
	case ir.ElemInt32, ir.ElemUint32:
		le.PutUint32(a.raw[4*i:], toUint32(x))
	case ir.ElemFloat32:
		le.PutUint32(a.raw[4*i:], math.Float32bits(float32(x)))
	default:
		a.f64[i] = x
	}
}
