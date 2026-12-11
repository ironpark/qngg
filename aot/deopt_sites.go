package aot

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/ironpark/qngg/internal/aotbridge"
)

// Per-site deopt counts (docs/mir-plan.md §6.4, the input of M4's
// invalidation policy).
//
// qjs_rt_deopt_resume counts every deopt of compiled code by bytecode
// function and resume pc, whichever compiled code (baseline's stress mode,
// MIR exits) took it and however it resumed. The pc is the bytecode offset of
// the instruction the interpreter resumes at: it is the same for every
// finally copy of an instruction and survives recompiling the function,
// unlike a frame state or exit id. The counts live in qjs.wasm's linear
// memory, in the deopt state QJS_DeoptStressState returns; a function's
// counts go when its bytecode is freed.

// DeoptSiteCount is the number of deopts of one function at one pc.
type DeoptSiteCount struct {
	// Bytecode is the address of the function's JSFunctionBytecode (the
	// pointers baseline bindings resolve, resolveBaselineBytecodeTree).
	Bytecode uint32
	// PC is the bytecode offset of the instruction resumed at.
	PC uint32
	// Count is the number of deopts there (saturating at 2^32-1).
	Count uint32
}

// QJSDeoptSiteFunc and QJSDeoptSiteCount layouts (wasm32).
const (
	deoptSiteFuncSize    = 16 // b, n, cap, sites
	deoptSiteFuncOffN    = 4
	deoptSiteFuncOffList = 12
	deoptSiteCountSize   = 8 // pc, count
	deoptSiteDeleted     = 1
)

// deoptSiteCounts reads the per-site deopt counts of host's runtime, sorted
// by bytecode address and pc. It reads linear memory only, so it can run
// after an interrupt.
func deoptSiteCounts(host aotbridge.Host, addr uint32) ([]DeoptSiteCount, error) {
	mem := host.Memory()

	hdr, err := mem.Read(addr+deoptStateOffSites, 8)
	if err != nil {
		return nil, fmt.Errorf("aot: read deopt site table: %w", err)
	}

	tab := binary.LittleEndian.Uint32(hdr)
	capacity := binary.LittleEndian.Uint32(hdr[4:])

	if tab == 0 || capacity == 0 {
		return nil, nil
	}

	raw, err := mem.Read(tab, capacity*deoptSiteFuncSize)
	if err != nil {
		return nil, fmt.Errorf("aot: read deopt site table: %w", err)
	}

	var out []DeoptSiteCount

	for i := range capacity {
		e := raw[i*deoptSiteFuncSize:]

		b := binary.LittleEndian.Uint32(e)
		if b == 0 || b == deoptSiteDeleted {
			continue
		}

		n := binary.LittleEndian.Uint32(e[deoptSiteFuncOffN:])
		if n == 0 {
			continue
		}

		list, err := mem.Read(binary.LittleEndian.Uint32(e[deoptSiteFuncOffList:]), n*deoptSiteCountSize)
		if err != nil {
			return nil, fmt.Errorf("aot: read deopt sites: %w", err)
		}

		for k := range n {
			s := list[k*deoptSiteCountSize:]
			out = append(out, DeoptSiteCount{
				Bytecode: b,
				PC:       binary.LittleEndian.Uint32(s),
				Count:    binary.LittleEndian.Uint32(s[4:]),
			})
		}
	}

	slices.SortFunc(out, func(x, y DeoptSiteCount) int {
		if x.Bytecode != y.Bytecode {
			return int(int64(x.Bytecode) - int64(y.Bytecode))
		}

		return int(int64(x.PC) - int64(y.PC))
	})

	return out, nil
}
