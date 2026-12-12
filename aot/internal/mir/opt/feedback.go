package opt

// Feedback is what O2 speculates on: the Tier 1 inline caches of one
// function (b->aot_ic), decoded per IC site. The aot package fills it on
// the JS thread from linear memory (aot/mir_o2_feedback.go); everything
// here is plain data, so the passes can run on the speculation worker.
type Feedback struct {
	// Sites is indexed by IC site number (Value.Site); a missing entry
	// (beyond the slice) is SiteUnknown.
	Sites []SiteFeedback
	// Ctors are the constructor templates of the function's new
	// expressions, by call instruction (mir.Func.CallInst; M4d).
	Ctors map[int]*CtorTemplate
}

// Site returns the feedback of IC site i.
func (fb *Feedback) Site(i int32) *SiteFeedback {
	if fb == nil || i < 0 || int(i) >= len(fb.Sites) {
		return &unknownSite
	}

	return &fb.Sites[i]
}

var unknownSite = SiteFeedback{}

// SiteState classifies one IC site's entry.
type SiteState uint8

// Site states.
const (
	// SiteUnknown: nothing decoded (no feedback, or the site kind is not
	// one O2 reads).
	SiteUnknown SiteState = iota
	// SiteEmpty: the entry is all zeros. For a standalone call site this
	// means the call never ran in Tier 1 code (every call records its
	// callee); for property sites it says little (getters, absent
	// properties and inline array lengths leave the entry empty).
	SiteEmpty
	// SiteWays: 1..4 ways (Ways).
	SiteWays
	// SiteMega: the megamorphic sentinel.
	SiteMega
)

// Way is one way of a property inline cache.
type Way struct {
	// Shape is the receiver's shape_id.
	Shape uint32
	// SlotOff is the byte offset of the property in its holder's prop
	// array.
	SlotOff uint32
	// Holder is 0 for an own property, else the prototype the property
	// was found on.
	Holder uint32
	// ValHint is the tags an own get saw when it filled the way
	// (rtabi.ValHint*): a hint, checked where used.
	ValHint uint8
	// EpochCell is the epoch cell of a prototype way (mir.EpochGuard);
	// 0 when none could be had, which makes the way unusable.
	EpochCell uint32
}

// GConst is a global variable a get_var site reads as a constant
// (aot/speculate_gconst.go).
type GConst struct {
	// Value is the NaN-boxed number or boolean.
	Value uint64
	// Cell is the address of the variable's guard cell, valid while the
	// variable keeps Value; 0 for an initialized global const, which
	// needs no guard.
	Cell uint32
}

// SiteFeedback is the decoded entry of one IC site.
type SiteFeedback struct {
	MinMax *IntrinsicCall // unpaired Math.min/max method lookup
	State  SiteState
	Ways   []Way
	// GConst, for a get_var site, is the constant the variable holds.
	GConst *GConst
	// Atom, for a property site, is the runtime atom of its property (0
	// if unknown): escape analysis matches it with object layouts (M4d).
	Atom uint32
}
