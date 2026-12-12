package aot_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ironpark/qngg/aot"
)

// Tier 1.5 features MIR O2 does not have yet (docs/mir-plan.md M4), which
// pendingO2 names.
const (
	o2Inlining   = "inlining and intrinsics (M4b)"
	o2Escape     = "escape analysis (M4d)"
	o2Unboxing   = "field unboxing"
	o2DeoptFacts = "deopting guards (M3)"
	// o2CallIntrinsics: O2 has no push/pop/charCodeAt/call intrinsics, so
	// O2 everywhere's admission leaves their callers at Tier 1 (M4f).
	o2CallIntrinsics = "push, pop, charCodeAt and call intrinsics"
)

// pendingO2 returns the assertions on a Tier 1.5 metric of feature: with
// QNGG_AOT_MIR=o2, MIR O2 compiles the functions instead and, until it has
// the feature, they check nothing (the test's results are still compared).
func pendingO2(t *testing.T, feature string) *assert.Assertions {
	t.Helper()

	needsDeopts := feature == o2DeoptFacts || feature == o2Unboxing || feature == o2Escape
	pending := !needsDeopts || !aot.MIRO2DeoptGuards()

	if feature == o2CallIntrinsics {
		pending = aot.MIRO2Admits()
	}

	if aot.MIRO2Enabled() && pending {
		t.Logf("MIR O2: %s pending", feature)

		return assert.New(nopT{})
	}

	return assert.New(t)
}

type nopT struct{}

func (nopT) Errorf(string, ...any) {}
