package aot

import (
	"encoding/binary"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/internal/aotbridge"
)

// EscapeStats exposes Tier 1.5 escape-analysis diagnostic counters to
// external package aot_test tests without exporting process-global state in
// the public package API.
type EscapeStats = escapeStats

// SpecEscapeStats returns cumulative escape-analysis diagnostics (Tier
// 1.5's and MIR O2's; only O2's with QNGG_TEST_O2_ESCAPE_ONLY=1, to see
// what O2 does of the escape tests).
func SpecEscapeStats() EscapeStats {
	if os.Getenv("QNGG_TEST_O2_ESCAPE_ONLY") == "1" {
		s := specEscapeStats()
		s.VirtualizedObjects, s.DeadCtorsElided = o2VirtualObjects.Load(), o2DeadAllocs.Load()

		return s
	}

	return specEscapeStats()
}

// SpecGlobalConstSites returns the cumulative number of global variable reads
// compiled as constants into Tier 1.5 code.
func SpecGlobalConstSites() int64 {
	return specGlobalConstSites.Load()
}

// DeoptStressStatNames lists the deopt stress counters.
func DeoptStressStatNames() []string { return deoptStressStatNames }

// DeoptStressStats reads rt's deopt stress counters, by name.
func DeoptStressStats(rt *qngg.Runtime) (map[string]uint64, error) {
	host, addr, err := deoptStressHost(rt)
	if err != nil {
		return nil, err
	}

	raw, err := host.Memory().Read(addr+deoptStateOffStats, uint32(8*len(deoptStressStatNames)))
	if err != nil {
		return nil, err
	}

	out := make(map[string]uint64, len(deoptStressStatNames))
	for i, name := range deoptStressStatNames {
		out[name] = binary.LittleEndian.Uint64(raw[8*i:])
	}

	return out, nil
}

// ConfigureDeoptStress enables the deopt stress mode for baseline code rt
// compiles from now on, and sets its stress state: the PRNG seed and firing
// rate (random firing off if rate is 0), the check that fires regardless
// (none if 0), and the knobs (DeoptStressKnobEntryInterrupt). It leaves the
// counters alone.
func ConfigureDeoptStress(rt *qngg.Runtime, seed uint64, rate float64, fireAt uint64, knobs uint32) error {
	host, addr, err := deoptStressHost(rt)
	if err != nil {
		return err
	}

	var prng uint64
	if rate > 0 {
		prng = deoptStressPRNGSeed(seed)
	}

	var buf [deoptStateOffDepth]byte

	binary.LittleEndian.PutUint64(buf[deoptStateOffPRNG:], prng)
	binary.LittleEndian.PutUint64(buf[deoptStateOffThreshold:], uint64(rate*(1<<32)))
	binary.LittleEndian.PutUint64(buf[deoptStateOffFireAt:], fireAt)
	binary.LittleEndian.PutUint32(buf[deoptStateOffFlags:], knobs|deoptStressKnobEnabled)

	deoptStressPerRuntime.Store(true)

	return host.Memory().Write(addr, buf[:])
}

// DeoptStressKnobEntryInterrupt is the ConfigureDeoptStress knob that makes
// the next resume poll an interrupt at entry.
const DeoptStressKnobEntryInterrupt = deoptStressKnobEntryInterrupt

// DeoptStressKnobNested is the ConfigureDeoptStress knob that makes every
// resume nested (qjs_rt_deopt_resume's own JS_CallInternal), never direct.
const DeoptStressKnobNested = deoptStressKnobNested

// DeoptSiteCounts reads rt's per-site deopt counts.
func DeoptSiteCounts(rt *qngg.Runtime) ([]DeoptSiteCount, error) {
	host, addr, err := deoptStressHost(rt)
	if err != nil {
		return nil, err
	}

	return deoptSiteCounts(host, addr)
}

// deoptStressAddrs caches the stress state address of each runtime, which
// stays readable after an interrupt (when calls into qjs.wasm fail).
var deoptStressAddrs sync.Map // *qngg.Runtime -> uint32

func deoptStressHost(rt *qngg.Runtime) (aotbridge.Host, uint32, error) {
	host, err := aotbridge.HostFor(rt)
	if err != nil {
		return nil, 0, err
	}

	if addr, ok := deoptStressAddrs.Load(rt); ok {
		return host, addr.(uint32), nil
	}

	addr := deoptStressStateAddr(host)
	if addr == 0 {
		return nil, 0, errors.New("aot: qjs.wasm has no deopt stress state")
	}

	deoptStressAddrs.Store(rt, addr)

	return host, addr, nil
}

// DeoptStressStatsFileEnv names the file a test binary run in deopt stress
// mode appends the counters of each closed runtime to, one line each.
const DeoptStressStatsFileEnv = "QNGG_AOT_DEOPT_STRESS_STATS"

var deoptStressStatsFileMu sync.Mutex

var _ = func() struct{} {
	path := os.Getenv(DeoptStressStatsFileEnv)
	if path == "" {
		return struct{}{}
	}

	deoptStressStatsSink = func(raw []byte) {
		var line strings.Builder

		for i := 0; i+8 <= len(raw); i += 8 {
			if i > 0 {
				line.WriteByte(' ')
			}

			line.WriteString(strconv.FormatUint(binary.LittleEndian.Uint64(raw[i:]), 10))
		}

		line.WriteByte('\n')

		deoptStressStatsFileMu.Lock()
		defer deoptStressStatsFileMu.Unlock()

		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}

		_, _ = f.WriteString(line.String())
		_ = f.Close()
	}

	return struct{}{}
}()

// MIRGuardsEnv, set in a test binary's environment, replaces the guards
// of QNGG_AOT_DEOPT_STRESS in the MIR code the binary compiles (whose rate
// can be 0 to collect the counters only):
//
//   - "int32": a type guard (mir.OpCheckTag) admitting only int32 values
//     before every op with a tagged operand that a guard can precede; it
//     fails whenever the operand is not an int32;
//   - "term": the stress guards, each a branch to a block ending in
//     mir.TermDeopt instead of a DeoptIf.
const MIRGuardsEnv = "QNGG_TEST_MIR_GUARDS"

var _ = func() struct{} {
	switch os.Getenv(MIRGuardsEnv) {
	case "int32":
		mirGuards.Store(&mir.DeoptStressOptions{CheckTag: mir.TInt32})
	case "term":
		mirGuards.Store(&mir.DeoptStressOptions{Terminators: true})
	}

	return struct{}{}
}()

// MIRO0Enabled reports whether MIR O0 compiles Tier 1 code
// (QNGG_AOT_MIR=o0): in the deopt stress mode, MIR code deopts at its own
// guards.
func MIRO0Enabled() bool { return mirO0Enabled() }

// ActiveDeoptStress returns the QNGG_AOT_DEOPT_STRESS configuration.
func ActiveDeoptStress() (seed uint64, rate float64, ok bool) {
	cfg := activeDeoptStress()
	if cfg == nil {
		return 0, 0, false
	}

	return cfg.seed, cfg.rate, true
}

// EpochCellStats summarizes rt's Tier 1.5 epoch cells (speculate_epoch.go).
type EpochCellStats struct {
	Cells   int // cells allocated
	Current int // cells valid at rt->proto_epoch now
	OK      int // revalidations that found the assumptions holding
	Fail    int // revalidations that found them broken
	Skip    int // revalidation calls answered from the cell alone
	Epoch   uint32
}

// SpecEpochCellStats reads rt's epoch cells.
func SpecEpochCellStats(rt *qngg.Runtime) (EpochCellStats, error) {
	host, err := aotbridge.HostFor(rt)
	if err != nil {
		return EpochCellStats{}, err
	}

	specManagersMu.Lock()
	m := specManagers[host.Table()]
	specManagersMu.Unlock()

	var st EpochCellStats

	if m == nil {
		return st, nil
	}

	for _, pool := range m.epochPools {
		hdr, err := host.Memory().Read(pool.base, ecellHdrSize)
		if err != nil {
			return st, err
		}

		epoch, _ := m.readU32(pool.rtPtr + m.abi.OffRTProtoEpoch)
		st.Epoch = epoch
		st.OK += int(binary.LittleEndian.Uint32(hdr[12:]))
		st.Fail += int(binary.LittleEndian.Uint32(hdr[16:]))
		st.Skip += int(binary.LittleEndian.Uint32(hdr[20:]))

		count := binary.LittleEndian.Uint32(hdr[4:])
		st.Cells += int(count)

		for i := range count {
			if e, ok := m.readU32(pool.base + ecellHdrSize + i*ecellSize); ok && e == epoch {
				st.Current++
			}
		}
	}

	return st, nil
}

// MIRO2Enabled reports whether MIR O2 replaces Tier 1.5 (QNGG_AOT_MIR=o2).
func MIRO2Enabled() bool { return mirO2Enabled() }

// MIRO2DeoptGuards reports whether O2's guards deoptimize (otherwise they
// fall back to the generic op, which keeps the facts a guard established
// from reaching past its join).
func MIRO2DeoptGuards() bool { return o2Mode == opt.GuardDeopt }

// MIRO2All reports whether O2 takes every function it can
// (QNGG_MIR_O2_ALL=1), not leaving any to Tier 1.5 by policy.
func MIRO2All() bool { return !o2DeferToTier15 }

// MIRO2Admits reports whether O2 everywhere leaves the functions it gains
// nothing on at Tier 1 (QNGG_MIR_O2_POLICY).
func MIRO2Admits() bool { return MIRO2All() && o2PolicyKnob.admit }
