package aot

import (
	"encoding/binary"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// o2Feedback decodes the inline caches of the function at bcPtr for MIR O2
// (opt.Feedback), on the JS thread: the 1..4 ways of every property site,
// with an epoch cell for each prototype way whose epoch is the live one,
// the constants of global variable reads (with their gconst cells), and
// whether each standalone call ran. The sites are baseline's
// (InspectFuncSites), which MIR numbers identically (checked when the
// function is compiled, see mirO2Prepare). It returns nil when the
// function has no inline caches.
func (rc *specReadCtx) o2Feedback(bcPtr uint32, entry *specEntry) *opt.Feedback {
	sm := entry.ensureSiteMap()
	if sm == nil || sm.ICCount == 0 {
		return nil
	}

	icPtr, ok := rc.m.readU32(bcPtr + rc.m.abi.OffFuncBCAOTIC)
	if !ok || icPtr == 0 {
		return nil
	}

	icBytes, err := rc.m.host.Memory().Read(icPtr, uint32(sm.ICCount)*rtabi.PropICSize)
	if err != nil {
		return nil
	}

	fb := &opt.Feedback{Sites: make([]opt.SiteFeedback, sm.ICCount)}

	for i, site := range sm.Sites {
		if site.ICIndex < 0 || site.ICIndex >= sm.ICCount {
			continue
		}

		sf := &fb.Sites[site.ICIndex]
		off := site.ICIndex * int(rtabi.PropICSize)

		switch site.Kind {
		case rtabi.SiteGetField, rtabi.SiteGetField2, rtabi.SitePutField:
			if site.Kind == rtabi.SiteGetField2 && site.CallInstIdx < 0 && i > 0 {
				sf.MinMax = rc.unpairedMinMax(icBytes, sm.Sites[i-1], site)
			}

			rc.o2PropSite(sf, icBytes[off:off+int(rtabi.PropICSize)], site.Kind == rtabi.SitePutField)

			// The property's runtime atom, for escape analysis (M4d).
			if a, ok := rc.readLiveAtomAtPC(bcPtr, site.PC); ok && a&(1<<31) == 0 {
				sf.Atom = a
			}
		case rtabi.SiteGetVar:
			rc.o2GlobalSite(sf, icBytes, site.ICIndex)
		case rtabi.SiteCall:
			// A call records its callee in the first word (the
			// megamorphic sentinel once it saw several).
			if binary.LittleEndian.Uint32(icBytes[off:]) == 0 {
				sf.State = opt.SiteEmpty
			} else {
				sf.State = opt.SiteWays
			}
		default:
		}
	}

	return fb
}

// o2PropSite decodes the 4-way cache ic of a property site.
func (rc *specReadCtx) o2PropSite(sf *opt.SiteFeedback, ic []byte, put bool) {
	for w := range maxPolyInlineWays {
		e := ic[w*int(rtabi.PropICEntrySize):]
		sid := binary.LittleEndian.Uint32(e)

		if sid == 0 {
			break
		}

		if sid == 0xFFFFFFFF {
			sf.State, sf.Ways = opt.SiteMega, nil

			return
		}

		if hasWay(sf.Ways, sid) {
			continue
		}

		way := opt.Way{
			Shape:   sid,
			SlotOff: binary.LittleEndian.Uint32(e[4:]),
			Holder:  binary.LittleEndian.Uint32(e[12:]),
		}
		epoch := binary.LittleEndian.Uint32(e[8:])

		switch {
		case way.Holder == 0 && !put:
			way.ValHint = uint8(epoch)
		case way.Holder > 1 && !put && epoch == rc.curEpoch:
			way.EpochCell = rc.protoLookupCell(sid, way.Holder, way.SlotOff, 0, 0)
		default:
		}

		sf.Ways = append(sf.Ways, way)
	}

	if len(sf.Ways) == 0 {
		sf.State = opt.SiteEmpty
	} else {
		sf.State = opt.SiteWays
	}
}

func hasWay(ways []opt.Way, sid uint32) bool {
	for _, w := range ways {
		if w.Shape == sid {
			return true
		}
	}

	return false
}

// o2GlobalSite decodes a global variable read: empty or not, and the
// constant its variable holds (speculate_gconst.go).
func (rc *specReadCtx) o2GlobalSite(sf *opt.SiteFeedback, icBytes []byte, icIdx int) {
	off := icIdx * int(rtabi.PropICSize)
	if binary.LittleEndian.Uint32(icBytes[off:]) == 0 {
		sf.State = opt.SiteEmpty

		return
	}

	sf.State = opt.SiteWays

	e0, ok := readMonoICEntry(icBytes, icIdx)
	if !ok {
		return
	}

	tmp := &baseline.SpecFeedback{}
	// O2 takes objects too (opt's OpConstObj, a dup of the value).
	rc.recordGlobalConstOf(tmp, icIdx, e0, func(v uint64) bool {
		return isEmbeddableGlobalConst(v) || v >= rtabi.ObjectTagThreshold
	})

	if gc, ok := tmp.GlobalConsts[icIdx]; ok {
		sf.GConst = &opt.GConst{Value: gc.Value, Cell: gc.CellAddr}
	}
}

// o2Speculative reports whether fb has a site O2 could speculate on.
func o2Speculative(fb *opt.Feedback) bool {
	if fb == nil {
		return false
	}

	for i := range fb.Sites {
		sf := &fb.Sites[i]
		if sf.GConst != nil || sf.State == opt.SiteWays && len(sf.Ways) > 0 {
			return true
		}
	}

	return false
}

// unpairedMinMax recognizes a global lookup immediately followed by
// get_field2. The baseline matcher stops at a block boundary in the
// arguments. Save only a hint here. The call still guards the actual
// function value and C signature, even if evaluating an argument ran JS.
func (rc *specReadCtx) unpairedMinMax(ic []byte, prev, site baseline.FuncSite) *opt.IntrinsicCall {
	if prev.Kind != rtabi.SiteGetVar || prev.InstIdx+1 != site.InstIdx || !rc.m.abi.HasIntrinsicGuards() {
		return nil
	}

	val, _, ok := rc.walkGlobalChain(ic, []int{prev.ICIndex, site.ICIndex})
	if !ok {
		return nil
	}

	kind, sig, ok := rc.matchBuiltinIntrinsic(val, 0)
	if !ok || kind != baseline.IntrinsicMathMin && kind != baseline.IntrinsicMathMax {
		return nil
	}

	return o2Intrinsic(&baseline.SpecIntrinsicTarget{Kind: kind, ExpectedFunc: val, ExpectedCFunc: sig})
}
