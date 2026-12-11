package aot

import (
	"encoding/binary"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Global constant speculation.
//
// A global variable read whose IC is monomorphic and whose variable holds a
// number or a boolean compiles to that value in Tier 1.5 code:
//
//   - An initialized global lexical `const` (in ctx->global_var_obj, not
//     writable) can never change, so the value needs no guard.
//   - A watched global `var` (a property of ctx->global_obj that
//     JS_DefineGlobalVar created with QJS_PROP_AOT_WATCH and that has not
//     changed value since) gets a guard cell in JSRuntime.aot_gconst. C
//     clears the cell on any write that changes the variable, on delete and
//     on Object.defineProperty, and compiled code reads the cell before
//     using the value (see aot_rt_ops.c).
//
// Cells are allocated here, while the speculation callback runs inside
// qjs.wasm and nothing else can touch linear memory.

const (
	jsPropWatch uint8 = 1 << 3 // JS_PROP_LENGTH, QJS_PROP_AOT_WATCH on global vars

	gconstHdrSize  = 8  // QJSAOTGConstTable.count, .cap
	gconstCellSize = 12 // QJSAOTGConstCell.valid, .atom, .holder
	maxGConstCells = 1 << 16
)

// specGlobalConstSites counts global variable reads compiled as constants by
// installed Tier 1.5 code (a test diagnostic).
var specGlobalConstSites atomic.Int64

// recordGlobalConst adds the constant feedback of the global variable read
// site icIndex whose monomorphic IC entry is e0.
func (rc *specReadCtx) recordGlobalConst(fb *baseline.SpecFeedback, icIndex int, e0 rawICEntry) {
	rc.recordGlobalConstOf(fb, icIndex, e0, isEmbeddableGlobalConst)
}

// recordGlobalConstOf is recordGlobalConst for the values embeddable
// accepts.
func (rc *specReadCtx) recordGlobalConstOf(
	fb *baseline.SpecFeedback, icIndex int, e0 rawICEntry, embeddable func(uint64) bool,
) {
	gvShape, ok := rc.readObjShapeID(rc.globalVarObjPtr)
	if !ok || gvShape != e0.shapeID {
		return
	}

	holder := rc.globalVarObjPtr

	switch e0.holderPtr {
	case 0:
		gShape, ok := rc.readObjShapeID(rc.globalObjPtr)
		if !ok || gShape != e0.protoEpoch {
			return
		}

		holder = rc.globalObjPtr
	case 1:
	default:
		return
	}

	atom, flags, ok := rc.readShapePropAt(holder, e0.slotOffset)
	if !ok || (flags&jsPropTMask) != jsPropNormal {
		return
	}

	val, ok := rc.readObjPropValue(holder, e0.slotOffset)
	if !ok || !embeddable(val) {
		return
	}

	var cell uint32

	if e0.holderPtr == 1 {
		// A lexical binding: only a const is immutable.
		if flags&jsPropWritable != 0 {
			return
		}
	} else {
		if flags&jsPropWatch == 0 {
			return
		}

		if cell = rc.globalConstCell(holder, atom); cell == 0 {
			return
		}
	}

	if fb.GlobalConsts == nil {
		fb.GlobalConsts = make(map[int]baseline.SpecGlobalConst)
	}

	fb.GlobalConsts[icIndex] = baseline.SpecGlobalConst{Value: val, CellAddr: cell}
}

// isEmbeddableGlobalConst reports whether v is an int32, float64 or boolean.
// null and undefined are left out: a var holding them usually waits for its
// real value (`var planner = null`).
func isEmbeddableGlobalConst(v uint64) bool {
	if v >= rtabi.RefCountThreshold {
		return false
	}

	switch int32(uint32(v >> 32)) {
	case rtabi.TagInt, rtabi.TagBool:
		return true
	}

	// JS_TAG_IS_FLOAT64: uint64(v + Float64AddShift) >= Float64Threshold.
	return v+rtabi.Float64AddShift >= rtabi.Float64Threshold
}

// readShapePropAt returns the atom and flags of the property of objPtr whose
// value lives at objPtr->prop + slotOffset.
func (rc *specReadCtx) readShapePropAt(objPtr, slotOffset uint32) (uint32, uint8, bool) {
	abi := rc.m.abi
	if abi.OffShapeProto < 20 || abi.OffShapeID != abi.OffShapeProto+4 ||
		abi.SizeofJSProperty == 0 || slotOffset%abi.SizeofJSProperty != 0 {
		return 0, 0, false
	}

	shPtr, ok := rc.m.readU32(objPtr + abi.OffObjShape)
	if !ok || shPtr == 0 {
		return 0, 0, false
	}

	// JSShape fields: prop_hash_mask (-20), prop_size (-16), prop_count (-12)
	// relative to proto, as in findOwnPropByAtom.
	hdr, err := rc.m.host.Memory().Read(shPtr+abi.OffShapeProto-20, 12)
	if err != nil || len(hdr) < 12 {
		return 0, 0, false
	}

	hashMask := binary.LittleEndian.Uint32(hdr[0:4])
	propCount := binary.LittleEndian.Uint32(hdr[8:12])
	idx := slotOffset / abi.SizeofJSProperty

	if (hashMask&(hashMask+1)) != 0 || hashMask > 65535 || idx >= propCount || propCount > maxShapeWalkProps {
		return 0, 0, false
	}

	propAddr := shPtr + (abi.OffShapeID + 4) + (hashMask+1)*4 + idx*8

	b, err := rc.m.host.Memory().Read(propAddr, 8)
	if err != nil || len(b) < 8 {
		return 0, 0, false
	}

	return binary.LittleEndian.Uint32(b[4:8]), uint8(binary.LittleEndian.Uint32(b[0:4]) >> 26), true
}

// globalConstCell returns the address of the valid word of a valid guard
// cell for (holder, atom), allocating one if needed, or 0 when the runtime
// has no cell table or it is full.
func (rc *specReadCtx) globalConstCell(holder, atom uint32) uint32 {
	m := rc.m
	if m.abi.OffRTAOTGConst == 0 || rc.rtPtr == 0 || atom == 0 {
		return 0
	}

	tbl, ok := m.readU32(rc.rtPtr + m.abi.OffRTAOTGConst)
	if !ok || tbl == 0 {
		return 0
	}

	hdr, err := m.host.Memory().Read(tbl, gconstHdrSize)
	if err != nil || len(hdr) < gconstHdrSize {
		return 0
	}

	count := binary.LittleEndian.Uint32(hdr[0:4])
	capacity := binary.LittleEndian.Uint32(hdr[4:8])

	if count > capacity || capacity > maxGConstCells {
		return 0
	}

	cells := tbl + gconstHdrSize

	if count > 0 {
		b, err := m.host.Memory().Read(cells, count*gconstCellSize)
		if err != nil || len(b) < int(count*gconstCellSize) {
			return 0
		}

		for i := range count {
			c := b[i*gconstCellSize:]
			if binary.LittleEndian.Uint32(c[0:4]) == 1 &&
				binary.LittleEndian.Uint32(c[4:8]) == atom &&
				binary.LittleEndian.Uint32(c[8:12]) == holder {
				return cells + i*gconstCellSize
			}
		}
	}

	if count == capacity {
		return 0
	}

	addr := cells + count*gconstCellSize

	var buf [gconstCellSize]byte
	binary.LittleEndian.PutUint32(buf[0:4], 1)
	binary.LittleEndian.PutUint32(buf[4:8], atom)
	binary.LittleEndian.PutUint32(buf[8:12], holder)

	if m.host.Memory().Write(addr, buf[:]) != nil || !m.writeU32(tbl, count+1) {
		return 0
	}

	return addr
}
