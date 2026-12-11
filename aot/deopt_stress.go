package aot

import (
	"encoding/binary"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ironpark/qngg/internal/aotbridge"
)

// Deopt stress mode.
//
// A test-only mode for the M0 experiment of docs/mir-plan.md. With it, Tier
// 1 baseline code checks at each instruction boundary whether to deopt: it
// then spills its frame and resumes the call in the QuickJS interpreter
// through qjs_rt_deopt_resume (internal/qjswasm/aot_rt_deopt.c). The choice
// is a deterministic pseudo-random sequence per runtime, seeded by
//
//	QNGG_AOT_DEOPT_STRESS=<seed>[:<rate>]
//
// where rate is the probability that a check fires (default 0.01). The mode
// turns speculation (Tier 1.5) and Tier 2 off and changes cache keys.

// deoptStressEnv names the environment variable that turns the mode on.
const deoptStressEnv = "QNGG_AOT_DEOPT_STRESS"

// deoptStressDefaultRate is the firing probability when the variable gives
// none.
const deoptStressDefaultRate = 0.01

// deoptStressConfig is the mode's configuration.
type deoptStressConfig struct {
	seed uint64
	rate float64
}

var (
	deoptStressEnvOnce sync.Once
	deoptStressEnvCfg  *deoptStressConfig
)

// parseDeoptStress parses the value of QNGG_AOT_DEOPT_STRESS, nil if it is
// empty or malformed.
func parseDeoptStress(v string) *deoptStressConfig {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}

	seedStr, rateStr, hasRate := strings.Cut(v, ":")

	seed, err := strconv.ParseUint(seedStr, 0, 64)
	if err != nil {
		return nil
	}

	rate := deoptStressDefaultRate

	if hasRate {
		rate, err = strconv.ParseFloat(rateStr, 64)
		if err != nil || rate < 0 || rate > 1 || math.IsNaN(rate) {
			return nil
		}
	}

	return &deoptStressConfig{seed: seed, rate: rate}
}

// activeDeoptStress returns the mode's configuration, nil if it is off.
func activeDeoptStress() *deoptStressConfig {
	deoptStressEnvOnce.Do(func() {
		deoptStressEnvCfg = parseDeoptStress(os.Getenv(deoptStressEnv))
	})

	return deoptStressEnvCfg
}

// QJSDeoptStress layout (internal/qjswasm/aot_rt_deopt.c, wasm32): the
// header, stats and mir_stats (deoptStressBaseStats counters each), then the
// per-site count table.
const (
	deoptStateOffPRNG      = 0
	deoptStateOffThreshold = 8
	deoptStateOffFireAt    = 16
	deoptStateOffFlags     = 24
	deoptStateOffDepth     = 28
	deoptStateOffStats     = 32
	deoptStateHeaderSize   = deoptStateOffStats
	deoptStateOffSites     = deoptStateOffStats + 8*2*uint32(deoptStressNumStats) // sites, sites_cap
)

// deoptStressBaseStats are the deopt counters, in QJS_DEOPT_STAT_* order.
var deoptStressBaseStats = [...]string{
	"checks",
	"resumes",
	"varrefs",
	"varref_shared",
	"gosub",
	"ctor_before_super",
	"ctor_after_super",
	"for_of",
	"for_in",
	"try",
	"catch_handler",
	"entry_interrupt",
	"exception",
	"nested",
	"fast_abi",
	"unlinked",
	"dispatcher",
	"ctor",
	"mapped_args",
	"goto",
	"extra_args",
	"stack_overflow",
	"direct",
	"entry_state",
	"inlined",
	"inlined_nested",
	"virtual",
	"virtual_objects",
}

const deoptStressNumStats = len(deoptStressBaseStats)

// deoptStressStatNames names QJSDeoptStress.stats then mir_stats (the
// resumes from MIR code, prefixed "mir_").
var deoptStressStatNames = func() []string {
	names := make([]string, 0, 2*deoptStressNumStats)
	names = append(names, deoptStressBaseStats[:]...)

	for _, n := range deoptStressBaseStats {
		names = append(names, "mir_"+n)
	}

	return names
}()

// QJSDeoptStress.flags bits: QJS_DEOPT_KNOB_ENTRY_INTERRUPT and
// QJS_DEOPT_KNOB_NESTED, and a bit the
// runtime helpers ignore that marks the state enabled (seeded or configured).
const (
	deoptStressKnobEntryInterrupt = 1 << 0
	deoptStressKnobNested         = 1 << 1
	// Mutations of virtual object materialization (M4d tests).
	deoptStressKnobVirtNoDup   = 1 << 2
	deoptStressKnobVirtReorder = 1 << 3
	deoptStressKnobEnabled     = 1 << 31
)

// deoptStressStateAddr returns the address of host's QJSDeoptStress, 0 if
// qjs.wasm has none. It calls into qjs.wasm: not from host callbacks.
func deoptStressStateAddr(host aotbridge.Host) uint32 {
	p, ok := host.(aotbridge.DeoptStressProvider)
	if !ok {
		return 0
	}

	return p.DeoptStressState()
}

// enableDeoptStress reports whether the mode is on for host: if host's
// stress state is not enabled yet and the mode is on (QNGG_AOT_DEOPT_STRESS),
// it seeds and enables it. Tests can also enable it for one runtime by
// configuring its state directly (deoptStressPerRuntime).
func enableDeoptStress(host aotbridge.Host) bool {
	cfg := activeDeoptStress()
	if cfg == nil && !deoptStressPerRuntime.Load() {
		return false
	}

	addr := deoptStressStateAddr(host)
	if addr == 0 {
		return false
	}

	mem := host.Memory()

	hdr, err := mem.Read(addr, deoptStateHeaderSize)
	if err != nil {
		return false
	}

	if binary.LittleEndian.Uint32(hdr[deoptStateOffFlags:])&deoptStressKnobEnabled == 0 {
		if cfg == nil {
			return false
		}

		var buf [deoptStateOffDepth]byte

		binary.LittleEndian.PutUint64(buf[deoptStateOffPRNG:], deoptStressPRNGSeed(cfg.seed))
		binary.LittleEndian.PutUint64(buf[deoptStateOffThreshold:], uint64(cfg.rate*(1<<32)))
		binary.LittleEndian.PutUint32(buf[deoptStateOffFlags:], deoptStressKnobEnabled)

		if err := mem.Write(addr, buf[:]); err != nil {
			return false
		}
	}

	registerDeoptStressSink(host, mem, addr)

	return true
}

// deoptStressSinkHosts holds the hosts whose counters go to
// deoptStressStatsSink when they close.
var deoptStressSinkHosts sync.Map // aotbridge.Host -> struct{}

func registerDeoptStressSink(host aotbridge.Host, mem aotbridge.Memory, addr uint32) {
	sink := deoptStressStatsSink
	if sink == nil {
		return
	}

	cn, ok := host.(aotbridge.CloseNotifier)
	if !ok {
		return
	}

	if _, loaded := deoptStressSinkHosts.LoadOrStore(host, struct{}{}); loaded {
		return
	}

	cn.OnClose(func() {
		deoptStressSinkHosts.Delete(host)

		// Fails after an interrupt: those runtimes go uncounted.
		if raw, err := mem.Read(addr+deoptStateOffStats, uint32(8*len(deoptStressStatNames))); err == nil {
			sink(raw)
		}
	})
}

// deoptStressPerRuntime is set once a test has enabled the mode for a runtime
// by configuring its stress state; until then enableDeoptStress does not
// look at the state when QNGG_AOT_DEOPT_STRESS is unset.
var deoptStressPerRuntime atomic.Bool

// deoptStressStatsSink, if set (by tests), receives the raw counters of each
// runtime the mode seeded when it closes.
var deoptStressStatsSink func(raw []byte)

// deoptStressPRNGSeed maps a seed to a non-zero xorshift64 state
// (splitmix64).
func deoptStressPRNGSeed(seed uint64) uint64 {
	z := seed + 0x9e3779b97f4a7c15
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb

	z ^= z >> 31
	if z == 0 {
		z = 1
	}

	return z
}
