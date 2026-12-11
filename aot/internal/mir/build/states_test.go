package build

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// stressSite is one deopt stress site parsed from baseline's Wasm: what the
// compiled code spills to resume the interpreter at an instruction.
type stressSite struct {
	checkPC, resumePC, depth, flags int
	written                         map[int]bool   // frame slots stored (args, vars, stack)
	consts                          map[int]uint64 // slots stored from an i64.const
	liveL                           int            // slots baseline's liveness keeps, -1 if unknown
}

// deoptFlagGosub is QJS_DEOPT_F_GOSUB (baseline's deoptFlagGosub).
const deoptFlagGosub = 1 << 1

// stressSites extracts the stress sites of a function body. Each is
//
//	local.get ctx; i32.const pc; call check; if
//	  global.get 0; local.tee; i32.const n; i32.sub; local.tee buf; global.set 0
//	  (local.get buf; <value>; i64.store offset=slot*8)...
//	  i32.const resume_pc; local.set; i32.const depth; local.set; i32.const flags; local.set; br
//	end
func stressSites(body []wasmInst, check uint64) ([]stressSite, error) {
	var sites []stressSite

	for k := 1; k+1 < len(body); k++ {
		if body[k].op != 0x10 || body[k].imm != check {
			continue
		}

		if body[k-1].op != 0x41 || body[k+1].op != 0x04 {
			return nil, fmt.Errorf("check call at %d without its pc and if", k)
		}

		end := matchingEnd(body, k+1)
		if end < 0 || end-(k+2) < 13 {
			return nil, fmt.Errorf("check call at %d: bad if body", k)
		}

		s, err := parseSpill(body[k+2:end], int(body[k-1].simm))
		if err != nil {
			return nil, fmt.Errorf("check call at %d: %w", k, err)
		}

		sites = append(sites, s)
	}

	return sites, nil
}

// matchingEnd returns the index of the end of the block opened at i.
func matchingEnd(body []wasmInst, i int) int {
	depth := 0

	for j := i; j < len(body); j++ {
		switch body[j].op {
		case 0x02, 0x03, 0x04:
			depth++
		case 0x0b:
			depth--
			if depth == 0 {
				return j
			}
		}
	}

	return -1
}

func parseSpill(in []wasmInst, checkPC int) (stressSite, error) {
	s := stressSite{checkPC: checkPC, written: map[int]bool{}, consts: map[int]uint64{}, liveL: -1}

	for k, want := range []byte{0x23, 0x22, 0x41, 0x6b, 0x22, 0x24} {
		if in[k].op != want {
			return s, fmt.Errorf("spill prologue op %d is 0x%02x", k, in[k].op)
		}
	}

	buf := in[4].imm
	n := len(in)

	for k, want := range []byte{0x41, 0x21, 0x41, 0x21, 0x41, 0x21, 0x0c} {
		if in[n-7+k].op != want {
			return s, fmt.Errorf("spill epilogue op %d is 0x%02x", k, in[n-7+k].op)
		}
	}

	s.resumePC, s.depth, s.flags = int(in[n-7].simm), int(in[n-5].simm), int(in[n-3].simm)
	depth := 0

	for j := 6; j < n-7; j++ {
		switch in[j].op {
		case 0x02, 0x03, 0x04:
			depth++
		case 0x0b:
			depth--
		case 0x37: // i64.store
			if depth != 0 {
				continue
			}

			if in[j].imm%8 != 0 {
				return s, fmt.Errorf("store at offset %d", in[j].imm)
			}

			slot := int(in[j].imm / 8)
			s.written[slot] = true

			if j >= 8 && in[j-1].op == 0x42 && in[j-2].op == 0x20 && in[j-2].imm == buf {
				s.consts[slot] = in[j-1].imm
			}
		}
	}

	return s, nil
}

// retKey is a finally return stack: "slot:retpc ..." sorted by slot.
func retKey(rets map[int]int) string {
	var sb strings.Builder

	for _, k := range slices.Sorted(maps.Keys(rets)) {
		fmt.Fprintf(&sb, "%d:%d ", k, rets[k])
	}

	return sb.String()
}

type siteKey struct {
	pc   int
	rets string
}

// baselineKey keys a stress site by its resume pc and the return
// addresses (tag-int constants) in its stack slots.
func (s *stressSite) key(nslots int) siteKey {
	rets := map[int]int{}

	for slot, v := range s.consts {
		if slot >= nslots && int32(v>>32) == rtabi.TagInt {
			rets[slot-nslots] = int(int32(uint32(v)))
		}
	}

	return siteKey{s.resumePC, retKey(rets)}
}

func stateKey(st *mir.FrameState) siteKey {
	rets := map[int]int{}

	for k, sl := range st.Stack {
		if sl.Kind == mir.SlotRetPC {
			rets[k] = int(sl.Aux)
		}
	}

	return siteKey{int(st.PC), retKey(rets)}
}

// stateCheck accumulates the cross-check's counts.
type stateCheck struct {
	files, stressSites, compared, sitesMatched int
	unmatched                                  map[string]int
	sharedStates, deadHandlerInsts             int
	conservativeHandlers                       int
	skipped                                    map[string]int // functions MIR builds and baseline skips, by reason
	liveCompared, liveMisaligned               int
}

// TestFrameStatesMatchDeoptStress cross-checks MIR's frame states against
// the state baseline's deopt stress mode spills at the same boundary, read
// from the Wasm it emits: for every ResumeAt state of every function both
// compile, there must be a stress site with the same resume pc and finally
// return stack (slot and return pc), and each such site must spill a stack
// of the state's depth, exactly the argument and variable slots the state
// does not leave in var_refs, each try block's catch offset where the
// state has one with the same handler pc (and nowhere else), and set the
// finally flag exactly when the state has a copy id. Conversely no stress
// site may sit in a catch handler MIR found unreachable unless its try
// region holds only instructions the interpreter cannot throw from. Where
// a site is its own instruction's (not a goto's), the state's live slots
// (neither Dead nor in a var_ref) must number what baseline's liveness
// keeps there (DeoptStressReport.LiveSlotsLiveness), except in functions
// with init_ctor, which MIR keeps all arguments of. No two ResumeAt states
// of a function may share (copy id, pc).
func TestFrameStatesMatchDeoptStress(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("compiles the corpus in deopt stress mode")
	}

	sc := &stateCheck{unmatched: map[string]int{}, skipped: map[string]int{}}

	for _, cf := range mirtest.LoadCorpus(t) {
		sc.checkFile(t, cf)
	}

	t.Logf("frame states: %d files, %d stress sites parsed (= baseline's count), %d MIR states compared "+
		"against %d matching sites; %d ResumeAt states share (copy, pc) with another; "+
		"%d instructions in MIR-unreachable handlers (%d handlers baseline compiles, whose try regions hold "+
		"only non-throwing instructions); not compared: %v",
		sc.files, sc.stressSites, sc.compared, sc.sitesMatched, sc.sharedStates, sc.deadHandlerInsts,
		sc.conservativeHandlers, sc.unmatched)
	t.Logf("functions MIR builds but baseline skips, by baseline's reason: %v", sc.skipped)
	t.Logf("live slot counts compared at %d sites; files whose report does not align with the Wasm: %d",
		sc.liveCompared, sc.liveMisaligned)

	if sc.unmatched["no stress site"] != 0 {
		t.Errorf("%d MIR states without a stress site", sc.unmatched["no stress site"])
	}

	if sc.sharedStates != 0 || sc.liveMisaligned != 0 || sc.compared == 0 || sc.liveCompared == 0 {
		t.Errorf("%d shared states, %d misaligned reports, %d states and %d live counts compared",
			sc.sharedStates, sc.liveMisaligned, sc.compared, sc.liveCompared)
	}
}

func (sc *stateCheck) checkFile(t *testing.T, cf mirtest.CorpusFile) {
	t.Helper()

	out, err := baseline.Compile(cf.File, rtabi.DefaultABI(), baseline.Options{
		EnableArrayFastPath: true, EnableICFastPath: true, DeoptStress: true,
	})
	if err != nil {
		t.Fatalf("%s: baseline.Compile: %v", cf.Name, err)
	}

	if len(out.Funcs) == 0 {
		return
	}

	m, err := parseWasm(out.Wasm)
	if err != nil {
		t.Fatalf("%s: %v", cf.Name, err)
	}

	check, ok := m.importIdx["qjs_rt_deopt_stress_check"]
	if !ok {
		if len(out.Funcs) > 0 && out.DeoptStress.Sites > 0 {
			t.Fatalf("%s: no stress check import", cf.Name)
		}

		return
	}

	preorder := map[string]int{}
	for _, f := range out.Funcs {
		preorder[f.ExportName] = f.PreorderIndex
	}

	sites := map[int][]stressSite{}
	total := 0

	bodies := map[string][][]*stressSite{} // export name -> its bodies' sites

	for i, body := range m.bodies {
		ss, err := stressSites(body, uint64(check))
		if err != nil {
			t.Fatalf("%s body %d: %v", cf.Name, i, err)
		}

		total += len(ss)

		if len(ss) > 0 {
			name := strings.TrimSuffix(out.FuncNames[i], ".fast")

			fi, ok := preorder[name]
			if !ok {
				t.Fatalf("%s: stress sites in %q", cf.Name, out.FuncNames[i])
			}

			start := len(sites[fi])
			sites[fi] = append(sites[fi], ss...)

			var bs []*stressSite
			for k := range ss {
				bs = append(bs, &sites[fi][start+k])
			}

			bodies[name] = append(bodies[name], bs)
		}
	}

	sc.alignLiveCounts(out, bodies)

	if total != out.DeoptStress.Sites || total == 0 && len(out.Funcs) > 0 {
		t.Fatalf("%s: parsed %d stress sites, baseline reports %d", cf.Name, total, out.DeoptStress.Sites)
	}

	sc.files++
	sc.stressSites += total

	skipReason := map[int]string{}
	for _, sk := range out.Skipped {
		skipReason[sk.PreorderIndex] = sk.Reason
	}

	compiled := map[int]bool{}
	for _, f := range out.Funcs {
		compiled[f.PreorderIndex] = true
	}

	for fi, fn := range cf.File.Funcs() {
		b, rej := build(fn, Options{})
		if rej != nil {
			continue
		}

		if !compiled[fi] {
			sc.unmatched["baseline skipped the function"] += len(b.f.States)
			sc.skipped[skipReason[fi]]++

			continue
		}

		sc.checkFunc(t, fmt.Sprintf("%s func %d", cf.Name, fi), fn, b, sites[fi])
	}
}

func (sc *stateCheck) checkFunc(t *testing.T, name string, fn *qjsbc.Func, b *builder, sites []stressSite) {
	t.Helper()

	nslots := fn.ArgCount + fn.VarCount
	byKey := map[siteKey][]*stressSite{}
	byCheck := map[siteKey]bool{}

	for i := range sites {
		s := &sites[i]
		k := s.key(nslots)
		byKey[k] = append(byKey[k], s)
		byCheck[siteKey{s.checkPC, k.rets}] = true
	}

	seen := map[[2]int32]bool{}
	hasInitCtor := slices.ContainsFunc(fn.Insts, func(in qjsbc.Inst) bool { return in.Op == qjsbc.OpInitCtor })

	for _, st := range b.f.States {
		switch {
		case st.Entry:
			sc.unmatched["entry"]++

			continue
		case st.Mode != mir.ResumeAt:
			sc.unmatched["resume-after (iterator_close)"]++

			continue
		}

		if id := [2]int32{st.CopyID, st.PC}; seen[id] {
			sc.sharedStates++
		} else {
			seen[id] = true
		}

		matches := byKey[stateKey(st)]
		if len(matches) == 0 {
			sc.unmatched["no stress site"]++

			if sc.unmatched["no stress site"] <= 10 {
				t.Errorf("%s: s%d (pc %d copy %d) has no stress site", name, st.ID, st.PC, st.CopyID)
			}

			continue
		}

		sc.compared++
		sc.sitesMatched += len(matches)

		for _, s := range matches {
			if msg := compareState(st, s, nslots); msg != "" {
				t.Errorf("%s: s%d pc %d (site at pc %d): %s", name, st.ID, st.PC, s.checkPC, msg)
			}

			if s.liveL < 0 || s.checkPC != s.resumePC || hasInitCtor {
				continue
			}

			sc.liveCompared++

			if msg := compareLive(st, s); msg != "" {
				t.Errorf("%s: s%d pc %d: %s", name, st.ID, st.PC, msg)
			}
		}
	}

	for _, cb := range b.dead {
		baselineLive := false

		for i := cb.start; i < cb.end; i++ {
			rets := map[int]int{}
			for _, r := range b.retsAt(i) {
				rets[r.slot] = r.retPC
			}

			sc.deadHandlerInsts++
			baselineLive = baselineLive || byCheck[siteKey{b.c.insts[i].inst.PC, retKey(rets)}]
		}

		if !baselineLive {
			continue
		}

		// Baseline's type dataflow enters a handler from every block of its
		// try region, throwing or not: check that the region holds only
		// instructions the interpreter cannot throw from.
		sc.conservativeHandlers++

		if op, ok := throwingInRegion(b.c, cb); ok {
			t.Errorf("%s: handler at pc %d dropped, but its try region has %v", name, b.c.insts[cb.start].inst.PC, op)
		}
	}
}

// nonThrowing are the opcodes the interpreter never raises an exception
// from, judged from quickjs.c independently of MIR's op table.
var nonThrowing = map[qjsbc.Op]bool{
	qjsbc.OpPushI32: true, qjsbc.OpPushConst: true, qjsbc.OpUndefined: true, qjsbc.OpNull: true,
	qjsbc.OpPushFalse: true, qjsbc.OpPushTrue: true, qjsbc.OpPushEmptyString: true, qjsbc.OpNop: true,
	qjsbc.OpDrop: true, qjsbc.OpNip: true, qjsbc.OpNip1: true, qjsbc.OpDup: true, qjsbc.OpDup1: true,
	qjsbc.OpDup2: true, qjsbc.OpDup3: true, qjsbc.OpInsert2: true, qjsbc.OpInsert3: true, qjsbc.OpInsert4: true,
	qjsbc.OpPerm3: true, qjsbc.OpPerm4: true, qjsbc.OpPerm5: true, qjsbc.OpSwap: true, qjsbc.OpSwap2: true,
	qjsbc.OpRot3l: true, qjsbc.OpRot3r: true, qjsbc.OpRot4l: true, qjsbc.OpRot5l: true,
	qjsbc.OpGetLoc: true, qjsbc.OpPutLoc: true, qjsbc.OpSetLoc: true, qjsbc.OpGetArg: true, qjsbc.OpPutArg: true,
	qjsbc.OpSetArg: true, qjsbc.OpGetVarRef: true, qjsbc.OpPutVarRef: true, qjsbc.OpSetVarRef: true,
	qjsbc.OpSetLocUninitialized: true, qjsbc.OpIfFalse: true, qjsbc.OpIfTrue: true, qjsbc.OpGoto: true,
	qjsbc.OpCatch: true, qjsbc.OpNipCatch: true, qjsbc.OpReturn: true, qjsbc.OpReturnUndef: true,
	qjsbc.OpLnot: true, qjsbc.OpIsUndefinedOrNull: true, qjsbc.OpIsUndefined: true, qjsbc.OpIsNull: true,
	qjsbc.OpTypeofIsUndefined: true, qjsbc.OpTypeofIsFunction: true,
}

// throwingInRegion returns an instruction of the try region of handler h
// that the interpreter may throw from.
func throwingInRegion(c *funcCFG, h *cfgBlock) (qjsbc.Op, bool) {
	for _, b := range c.blocks {
		for i := b.start; i < b.end; i++ {
			ci := &c.insts[i]
			inRegion := false

			for _, fr := range slices.Backward(ci.catches) {
				if !fr.isIter {
					inRegion = fr.targetInst == h.start

					break
				}
			}

			if inRegion && !nonThrowing[ci.inst.Op] {
				return ci.inst.Op, true
			}
		}
	}

	return 0, false
}

// alignLiveCounts gives each parsed site the number of slots baseline's
// liveness keeps (DeoptStressReport.LiveSlotsLiveness). The report lists
// sites in compile order: function by function (out.Funcs), each body's
// sites in code order, a fast-ABI body before or after the other. A body
// is aligned when the report's spilled slot counts (LiveSlots) equal its
// parsed sites' written slots.
func (sc *stateCheck) alignLiveCounts(out *baseline.Output, bodies map[string][][]*stressSite) {
	r := out.DeoptStress
	k := 0

	fits := func(bs []*stressSite, at int) bool {
		if at+len(bs) > len(r.LiveSlots) {
			return false
		}

		for j, s := range bs {
			if r.LiveSlots[at+j] != len(s.written) {
				return false
			}
		}

		return true
	}

	type span struct {
		bs []*stressSite
		at int
	}

	var spans []span

	for _, f := range out.Funcs {
		bs := bodies[f.ExportName]

		switch {
		case len(bs) == 0:
		case len(bs) == 1 && fits(bs[0], k):
			spans = append(spans, span{bs[0], k})
			k += len(bs[0])
		case len(bs) == 2 && fits(bs[0], k) && fits(bs[1], k+len(bs[0])):
			spans = append(spans, span{bs[0], k}, span{bs[1], k + len(bs[0])})
			k += len(bs[0]) + len(bs[1])
		case len(bs) == 2 && fits(bs[1], k) && fits(bs[0], k+len(bs[1])):
			spans = append(spans, span{bs[1], k}, span{bs[0], k + len(bs[1])})
			k += len(bs[0]) + len(bs[1])
		default:
			sc.liveMisaligned++

			return
		}
	}

	if k != len(r.LiveSlots) {
		sc.liveMisaligned++

		return
	}

	for _, sp := range spans {
		for j, s := range sp.bs {
			s.liveL = r.LiveSlotsLiveness[sp.at+j]
		}
	}
}

// compareLive compares the slots a state keeps (neither Dead nor in a
// var_ref, plus the stack) with baseline's liveness count at a site of
// the same instruction.
func compareLive(st *mir.FrameState, s *stressSite) string {
	n := len(st.Stack)

	for k := range len(st.Args) + len(st.Vars) {
		if kind := st.Slot(k).Kind; kind != mir.SlotDead && kind != mir.SlotInVarRef {
			n++
		}
	}

	if n != s.liveL {
		return fmt.Sprintf("%d live slots, baseline's liveness %d", n, s.liveL)
	}

	return ""
}

// compareState compares a ResumeAt state with a stress site of its key.
func compareState(st *mir.FrameState, s *stressSite, nslots int) string {
	if s.depth != len(st.Stack) {
		return fmt.Sprintf("depth %d, state %d", s.depth, len(st.Stack))
	}

	for k := range nslots {
		sl := st.Slot(k)
		if s.written[k] == (sl.Kind == mir.SlotInVarRef) {
			return fmt.Sprintf("frame slot %d written %v, state %v", k, s.written[k], sl.Kind)
		}
	}

	for slot := range s.written {
		if slot >= nslots+s.depth {
			return fmt.Sprintf("spill writes slot %d beyond depth %d", slot, s.depth)
		}
	}

	for k, sl := range st.Stack {
		if !s.written[nslots+k] {
			return fmt.Sprintf("stack slot %d not written", k)
		}

		c, isConst := s.consts[nslots+k]
		tryMarker := sl.Kind == mir.SlotCatchOffset && sl.Aux != 0
		isCatch := isConst && int32(c>>32) == rtabi.TagCatchOffset

		switch {
		case tryMarker != isCatch:
			return fmt.Sprintf("stack slot %d: spill catch offset %v, state %v", k, isCatch, sl.Kind)
		case tryMarker && int64(uint32(c)) != sl.Aux:
			return fmt.Sprintf("stack slot %d: handler pc %d, state %d", k, uint32(c), sl.Aux)
		case sl.Kind == mir.SlotRetPC && (!isConst || c != rtabi.BoxInt32(int32(sl.Aux))):
			return fmt.Sprintf("stack slot %d: return address %#x, state %d", k, c, sl.Aux)
		}
	}

	if (s.flags&deoptFlagGosub != 0) != (st.CopyID != 0) {
		return fmt.Sprintf("finally flag %v, copy id %d", s.flags&deoptFlagGosub != 0, st.CopyID)
	}

	return ""
}

// TestCompareStateDetects checks that compareState tells each kind of
// difference from a matching site.
func TestCompareStateDetects(t *testing.T) {
	t.Parallel()

	v := &mir.Value{}
	state := func() *mir.FrameState {
		return &mir.FrameState{
			Args:   []mir.Slot{{Kind: mir.SlotDead}},
			Vars:   []mir.Slot{{Kind: mir.SlotInVarRef}},
			Stack:  []mir.Slot{{Kind: mir.SlotCatchOffset, Aux: 40}, {Kind: mir.SlotRetPC, Aux: 7}, {Kind: mir.SlotValue, V: v}},
			CopyID: 1,
		}
	}
	site := func() *stressSite {
		return &stressSite{
			depth: 3, flags: deoptFlagGosub,
			written: map[int]bool{0: true, 2: true, 3: true, 4: true},
			consts: map[int]uint64{
				2: uint64(uint32(rtabi.TagCatchOffset))<<32 | 40,
				3: rtabi.BoxInt32(7),
			},
		}
	}

	if msg := compareState(state(), site(), 2); msg != "" {
		t.Fatalf("matching site: %s", msg)
	}

	for name, mutate := range map[string]func(*mir.FrameState, *stressSite){
		"depth":       func(_ *mir.FrameState, s *stressSite) { s.depth = 2 },
		"varref":      func(_ *mir.FrameState, s *stressSite) { s.written[1] = true },
		"arg":         func(_ *mir.FrameState, s *stressSite) { delete(s.written, 0) },
		"stack":       func(_ *mir.FrameState, s *stressSite) { delete(s.written, 4) },
		"beyond":      func(_ *mir.FrameState, s *stressSite) { s.written[5] = true },
		"handler":     func(_ *mir.FrameState, s *stressSite) { s.consts[2]++ },
		"no catch":    func(_ *mir.FrameState, s *stressSite) { delete(s.consts, 2) },
		"extra catch": func(st *mir.FrameState, _ *stressSite) { st.Stack[0] = mir.Slot{Kind: mir.SlotValue, V: v} },
		"ret":         func(_ *mir.FrameState, s *stressSite) { s.consts[3] = rtabi.BoxInt32(8) },
		"flag":        func(_ *mir.FrameState, s *stressSite) { s.flags = 0 },
	} {
		st, s := state(), site()
		mutate(st, s)

		if compareState(st, s, 2) == "" {
			t.Errorf("%s: difference not detected", name)
		}
	}
}
