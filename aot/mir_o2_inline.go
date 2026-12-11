package aot

import (
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
)

// specKnobs are the settings a specManager compiles with, captured when
// it is made, so that interleaved measurements of runtimes in different
// settings keep each runtime's (compiles run in the background, after the
// globals may have changed).
type specKnobs struct {
	// noCall, noInline, noDirect and noIntrinsic make Tier 1.5 compile
	// without what it does at call sites (all of it, inlining and
	// constructor templates, direct and polymorphic direct calls,
	// intrinsics): docs/mir-plan.md M4b step 0 compares O2 with that
	// Tier 1.5. noFastABI keeps direct calls but not the fast ABI.
	noCall, noInline, noDirect, noIntrinsic, noFastABI bool
	// o2All: O2 takes every function it can (o2DeferToTier15 off).
	o2All bool
	// o2Mode is O2's guard mode.
	o2Mode opt.GuardMode
}

// Measurement knobs (tests), captured by captureSpecKnobs.
var specNoCallSpec, specNoInline, specNoDirect, specNoIntrinsic, specNoFastABI bool

func captureSpecKnobs() specKnobs {
	return specKnobs{
		noCall: specNoCallSpec, noInline: specNoInline, noDirect: specNoDirect, noIntrinsic: specNoIntrinsic,
		noFastABI: specNoFastABI, o2All: !o2DeferToTier15, o2Mode: o2Mode,
	}
}

// stripCallSpec drops fb's call site feedback (and rc's direct call
// companions) as the manager's knobs say.
func (rc *specReadCtx) stripCallSpec(fb *baseline.SpecFeedback) {
	k := &rc.m.knobs
	if fb == nil {
		return
	}

	if k.noInline || k.noCall {
		fb.Inlines, fb.Ctors = nil, nil
	}

	if k.noDirect || k.noCall {
		fb.DirectCalls, fb.PolyDirectCalls = nil, nil
		rc.companions, rc.directCallees = nil, nil
	}

	if k.noIntrinsic || k.noCall {
		fb.Intrinsics = nil
	}
}

// buildBatchItems is buildBatchItems with the manager's knobs applied.
func (m *specManager) buildBatchItems(group []specJob) []baseline.SpecBatchItem {
	items := buildBatchItems(group)

	if m.knobs.noFastABI {
		for i := range items {
			items[i].Opt.DisableFastABI = true
		}
	}

	return items
}
