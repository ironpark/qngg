package aot

import (
	"encoding/binary"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Epoch cells (see aot/internal/baseline/epoch_cell.go and "Epoch cells" in
// aot_rt_ops.c).
//
// A speculation site whose guard trusts a prototype holder or a function
// object address gets a cell in JSRuntime.aot_gconst holding the
// rt->proto_epoch its assumptions were last known to hold at. Compiled code
// compares the live epoch with the cell instead of with a constant, and asks
// C to check the assumptions again when they differ, so one unrelated
// prototype change no longer fails the site forever.
//
// Cells are allocated here, while the speculation callback runs inside
// qjs.wasm and nothing else can touch linear memory. Sites with the same
// assumptions share a cell: the cell then stands for one fact, and a compile
// that is dropped before install does not leak its cells.

const (
	ecellHdrSize  = 32 // target_gen, ecount, ecap, reval_ok, reval_fail, reval_skip, ereserved[2]
	ecellSize     = 16 // QJSAOTEpochCell.epoch, .fail, .gen, .budget
	ecellCap      = 4096
	ecellPinLimit = 16 // functions one cell may pin (QJSAOTEpochCell.budget)
)

// specEpochCells counts epoch cells allocated (a test diagnostic).
var specEpochCells atomic.Int64

// epochCellKey names the assumptions of a cell. Two sites with equal keys
// assume the same thing of the same objects.
type epochCellKey struct {
	shapeID  uint32 // receiver shape_id of a prototype lookup, else 0
	atom     uint32 // property looked up, else 0
	holder   uint32 // prototype holder, else 0
	slotOff  uint32
	expected uint64 // function object, else 0
	calleeBC uint32 // its bytecode, else 0
	gen      uint32 // target_gen the cell was allocated at
}

// epochCellPool is Go's record of the cells of one table.
type epochCellPool struct {
	rtPtr uint32 // JSRuntime* owning the table
	base  uint32 // address of the epoch cell header
	count uint32 // cells allocated, as Go wrote QJSAOTGConstTable.ecount
	byKey map[epochCellKey]uint32
}

// epochCellBase returns the address of the epoch cell header of the
// runtime's table, or 0.
func (rc *specReadCtx) epochCellBase() (tbl, base uint32) {
	m := rc.m
	if m.abi.OffRTAOTGConst == 0 || rc.rtPtr == 0 {
		return 0, 0
	}

	tbl, ok := m.readU32(rc.rtPtr + m.abi.OffRTAOTGConst)
	if !ok || tbl == 0 {
		return 0, 0
	}

	capacity, ok := m.readU32(tbl + 4)
	if !ok || capacity > maxGConstCells {
		return 0, 0
	}

	return tbl, tbl + gconstHdrSize + capacity*gconstCellSize
}

// epochCell returns the address of a cell for key whose assumptions held at
// rc.curEpoch, or 0 when none can be had (no table, or it is full).
func (rc *specReadCtx) epochCell(key epochCellKey) uint32 {
	m := rc.m

	tbl, base := rc.epochCellBase()
	if base == 0 {
		return 0
	}

	hdr, err := m.host.Memory().Read(base, ecellHdrSize)
	if err != nil || len(hdr) < ecellHdrSize {
		return 0
	}

	gen := binary.LittleEndian.Uint32(hdr[0:4])
	count := binary.LittleEndian.Uint32(hdr[4:8])
	capacity := binary.LittleEndian.Uint32(hdr[8:12])

	if capacity != ecellCap || count > capacity {
		return 0
	}

	if m.epochPools == nil {
		m.epochPools = make(map[uint32]*epochCellPool)
	}

	// Go writes every cell, so a count other than Go's means the table is a
	// new one at the address of a freed one: forget the old cells.
	pool := m.epochPools[tbl]
	if pool == nil || pool.count != count {
		pool = &epochCellPool{rtPtr: rc.rtPtr, base: base, count: count, byKey: make(map[epochCellKey]uint32)}
		m.epochPools[tbl] = pool
	}

	key.gen = gen
	if addr, ok := pool.byKey[key]; ok {
		return addr
	}

	if count == capacity {
		return 0
	}

	addr := base + ecellHdrSize + count*ecellSize

	var buf [ecellSize]byte
	binary.LittleEndian.PutUint32(buf[0:4], rc.curEpoch)
	binary.LittleEndian.PutUint32(buf[4:8], 0)
	binary.LittleEndian.PutUint32(buf[8:12], gen)
	binary.LittleEndian.PutUint32(buf[12:16], ecellPinLimit)

	if m.host.Memory().Write(addr, buf[:]) != nil || !m.writeU32(base+4, count+1) {
		return 0
	}

	pool.count = count + 1
	pool.byKey[key] = addr

	specEpochCells.Add(1)

	return addr
}

// protoLookupCell returns the cell of a prototype lookup of atom, found at
// slotOff of holder from receivers of shapeID, followed, when calleeBC != 0,
// by a call of expected.
func (rc *specReadCtx) protoLookupCell(shapeID, holder, slotOff uint32, expected uint64, calleeBC uint32) uint32 {
	if holder <= 1 || shapeID == 0 || shapeID >= rtabi.StringICShapeID {
		return 0
	}

	atom, _, ok := rc.readShapePropAt(holder, slotOff)
	if !ok || atom == 0 {
		return 0
	}

	return rc.epochCell(epochCellKey{
		shapeID: shapeID, atom: atom, holder: holder, slotOff: slotOff,
		expected: expected, calleeBC: calleeBC,
	})
}

// funcIdentityCell returns the cell of a call of expected, whose bytecode is
// calleeBC.
func (rc *specReadCtx) funcIdentityCell(expected uint64, calleeBC uint32) uint32 {
	if expected < rtabi.ObjectTagThreshold || calleeBC == 0 {
		return 0
	}

	return rc.epochCell(epochCellKey{expected: expected, calleeBC: calleeBC})
}

// assignEpochCells gives every site of fb, and of the feedback of the
// callees it inlines, whose guard compares rt->proto_epoch an epoch cell.
// Constructor and instanceof guards keep comparing with the baked epoch.
func (rc *specReadCtx) assignEpochCells(fb *baseline.SpecFeedback) {
	if fb == nil {
		return
	}

	for _, targets := range fb.Inlines {
		for i := range targets {
			rc.assignInlineCell(&targets[i])
		}
	}

	for idx, t := range fb.Intrinsics {
		if t.LookupKind == baseline.InlineProtoMethod && t.LookupInstIdx >= 0 {
			t.EpochCell = rc.protoLookupCell(t.ShapeID, t.HolderPtr, t.SlotOffset, 0, 0)
			fb.Intrinsics[idx] = t
		}
	}

	for idx, t := range fb.DirectCalls {
		t.EpochCell = rc.funcIdentityCell(t.ExpectedFunc, t.CalleeBC)
		fb.DirectCalls[idx] = t
	}

	for _, arms := range fb.PolyDirectCalls {
		for i := range arms {
			arms[i].EpochCell = rc.funcIdentityCell(arms[i].ExpectedFunc, arms[i].CalleeBC)
		}
	}

	// Inlined bodies compile a prototype field load against feedback, and
	// so do the compiled function's own monomorphic sites (the
	// constant-shape path in front of their IC, ic_const.go).
	for idx, f := range fb.Fields {
		if f.HolderPtr > 1 {
			f.EpochCell = rc.protoLookupCell(f.ShapeID, f.HolderPtr, f.SlotOffset, 0, 0)
			fb.Fields[idx] = f
		}
	}
}

func (rc *specReadCtx) assignInlineCell(t *baseline.SpecInlineTarget) {
	switch t.Kind {
	case baseline.InlineProtoMethod:
		t.EpochCell = rc.protoLookupCell(t.ShapeID, t.HolderPtr, t.SlotOffset, t.ExpectedFunc, t.CalleeBC)
	case baseline.InlineOwnMethod, baseline.InlineGlobalFunc, baseline.InlineDirectFunc:
		t.EpochCell = rc.funcIdentityCell(t.ExpectedFunc, t.CalleeBC)
	}

	rc.assignEpochCells(t.CalleeFeedback)
}
