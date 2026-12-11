package mir

// LoopRange is the immediate of OpLoopRangeOK (package mir/opt,
// loop_bce.go): a loop's trip test "stay while p+C Cmp bound" on an
// induction variable p that steps by Step (+1 or -1) bounds the number of
// iterations T, and an induction variable q stepping by QStep takes the
// values q0 + QStep*t for t in [0, T); the loop indexes an array with
// q+d for d in [DMin, DMax]. The op holds when T is 0 or every such index
// is in [0, count).
type LoopRange struct {
	Cmp        CompareOp // CmpLt, CmpLte, CmpGt or CmpGte
	Step       int8      // +1 or -1
	QStep      int8
	C          int8
	DMin, DMax int16
}

// Pack encodes r as an Aux: bits 0-3 Cmp, bit 4 a negative Step, 8-15
// QStep, 16-23 C, 24-39 DMin, 40-55 DMax.
func (r LoopRange) Pack() int64 {
	neg := int64(0)
	if r.Step < 0 {
		neg = 1
	}

	return int64(r.Cmp)&0xf | neg<<4 | int64(uint8(r.QStep))<<8 | int64(uint8(r.C))<<16 |
		int64(uint16(r.DMin))<<24 | int64(uint16(r.DMax))<<40
}

// UnpackLoopRange decodes an OpLoopRangeOK Aux.
func UnpackLoopRange(aux int64) LoopRange {
	u := uint64(aux)
	step := int8(1)

	if u&(1<<4) != 0 {
		step = -1
	}

	return LoopRange{
		Cmp:   CompareOp(u & 0xf),
		Step:  step,
		QStep: int8(uint8(u >> 8)),
		C:     int8(uint8(u >> 16)),
		DMin:  int16(uint16(u >> 24)),
		DMax:  int16(uint16(u >> 40)),
	}
}
