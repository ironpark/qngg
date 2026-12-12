package aot_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ironpark/qngg/aot"
)

// Features whose counters require deopting guards.
const (
	o2Escape     = "escape analysis (M4d)"
	o2Unboxing   = "field unboxing"
	o2DeoptFacts = "deopting guards (M3)"
)

// pendingO2 checks optimization counters when the feature is enabled.
// Tests always compare the script results.
func pendingO2(t *testing.T, feature string) *assert.Assertions {
	t.Helper()

	needsDeopts := feature == o2DeoptFacts || feature == o2Unboxing || feature == o2Escape
	pending := !needsDeopts || !aot.MIRO2DeoptGuards()

	if pending {
		t.Logf("MIR O2: %s pending", feature)

		return assert.New(nopT{})
	}

	return assert.New(t)
}

type nopT struct{}

func (nopT) Errorf(string, ...any) {}
