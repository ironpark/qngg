package mir

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// Pass is one function transformation.
type Pass struct {
	Name string
	Run  func(f *Func) error
}

// PassStat records one pass run.
type PassStat struct {
	Name     string
	Duration time.Duration
}

// Pipeline runs passes in order (plan §5).
type Pipeline struct {
	Passes []Pass
	// Verify runs Verify after every pass (and before the first). It
	// defaults to on when QNGG_MIR_VERIFY=all.
	Verify bool
	// Trace, if set, is called with the function after every pass.
	Trace func(pass string, f *Func)
	// Stats, if non-nil, collects the duration of each pass of the last Run.
	Stats []PassStat
}

// VerifyAllFromEnv reports whether QNGG_MIR_VERIFY=all asks for a Verify
// after every pass.
func VerifyAllFromEnv() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("QNGG_MIR_VERIFY")), "all")
}

// NewPipeline returns a pipeline of passes, verifying after each one when
// QNGG_MIR_VERIFY=all.
func NewPipeline(passes ...Pass) *Pipeline {
	return &Pipeline{Passes: passes, Verify: VerifyAllFromEnv()}
}

// Run runs the passes on f. It stops at the first pass error or Verify
// failure, naming the pass.
func (p *Pipeline) Run(f *Func) error {
	p.Stats = p.Stats[:0]

	if p.Verify {
		if err := Verify(f); err != nil {
			return fmt.Errorf("mir: before the first pass: %w", err)
		}
	}

	for _, pass := range p.Passes {
		var start time.Time
		if p.Stats != nil {
			start = time.Now()
		}

		err := pass.Run(f)

		if p.Stats != nil {
			p.Stats = append(p.Stats, PassStat{Name: pass.Name, Duration: time.Since(start)})
		}

		if err != nil {
			return fmt.Errorf("mir: pass %s: %w", pass.Name, err)
		}

		if p.Trace != nil {
			p.Trace(pass.Name, f)
		}

		if p.Verify {
			if err := Verify(f); err != nil {
				return fmt.Errorf("mir: after pass %s: %w", pass.Name, err)
			}
		}
	}

	return nil
}

// FinalizePass is Finalize as a pass.
var FinalizePass = Pass{Name: "finalize", Run: Finalize}

// DCEPass removes pure values without uses (ops with OpInfo.Pure and no
// state), repeating until nothing changes. Parameters stay.
var DCEPass = Pass{Name: "dce", Run: func(f *Func) error {
	changed := true
	// Compact in place. Calling RemoveValue for each dead instruction
	// would repeatedly scan and shift the same block.
	dead := func(v *Value) bool {
		if len(v.uses) > 0 || !v.Info().Pure || v.State != nil || isParam(v.Op) {
			return false
		}

		v.dropArgs()
		v.Block = nil
		changed = true

		return true
	}

	for changed {
		changed = false

		for _, b := range f.Blocks {
			b.Phis = slices.DeleteFunc(b.Phis, dead)
			b.Insts = slices.DeleteFunc(b.Insts, dead)
		}
	}

	return nil
}}

func isParam(op Op) bool {
	switch op {
	case OpParam, OpThis, OpNewTarget, OpFuncObj, OpArgCount:
		return true
	default:
		return false
	}
}
