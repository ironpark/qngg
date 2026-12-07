package ir

import (
	"fmt"
	"math"
)

// Verify checks every structural and typing invariant documented in ir.go
// for f, which must be in Finalize'd form; mod resolves call targets. It
// returns a *VerifyError describing the first violation.
//
// Checks run in a fixed order, so the reported violation is deterministic:
// the signature; block structure (IDs, terminators and Succs, Preds equal
// to the incoming edges, an entry without predecessors, reachability,
// reverse postorder); value lists (phis only in Phis, Value.Block, dense
// unique IDs, NumValues); then, block by block in order, every phi,
// instruction and terminator (arity, operand and result types, SSA
// dominance, call signatures, OOB modes).
//
// Any reverse postorder is accepted, not only the one Finalize produces.
// mod may be nil when f contains no calls. If mod.Funcs[f.Index] is set, it
// must be f.
func Verify(f *Func, mod *Module) error {
	if f == nil {
		return &VerifyError{Block: -1, Value: -1, Msg: "nil function"}
	}

	vr := &verifier{f: f, mod: mod}
	if err := vr.run(); err != nil {
		return err
	}

	return nil
}

type verifier struct {
	f   *Func
	mod *Module

	values    []*Value // values[id]
	pos       []int    // pos[id]: index of the value in its block, phis first
	dom       *DomTree
	paramSeen []bool
	sawUndef  bool
	sawUninit bool
}

// endOfBlock is a use position after every value of a block.
const endOfBlock = math.MaxInt

func (vr *verifier) run() *VerifyError {
	phases := []func() *VerifyError{
		vr.checkSignature,
		vr.checkBlocks,
		vr.checkEdges,
		vr.checkOrder,
		vr.checkValueLists,
	}
	for _, phase := range phases {
		if err := phase(); err != nil {
			return err
		}
	}

	vr.dom = ComputeDominators(vr.f)
	vr.paramSeen = make([]bool, len(vr.f.Params))

	for _, b := range vr.f.Blocks {
		if err := vr.checkBlock(b); err != nil {
			return err
		}
	}

	return nil
}

// errf builds a VerifyError located at block b and value v (either may be
// nil). The location is repeated at the start of Msg for readability.
func (vr *verifier) errf(b *Block, v *Value, format string, args ...any) *VerifyError {
	e := &VerifyError{Func: vr.f.Name, Block: -1, Value: -1}
	prefix := ""

	if b != nil {
		e.Block = b.ID
		prefix = fmt.Sprintf("b%d: ", b.ID)
	}

	if v != nil {
		e.Value = v.ID
		prefix += fmt.Sprintf("v%d (%s): ", v.ID, opName(v.Op))
	}

	e.Msg = prefix + fmt.Sprintf(format, args...)

	return e
}

func (vr *verifier) checkSignature() *VerifyError {
	f := vr.f

	for i, p := range f.Params {
		if !validParamType(p) {
			return vr.errf(nil, nil, "parameter %d has type %s; want number, an array type or ignored", i, typeString(p))
		}
	}

	if !validResultType(f.Result) {
		return vr.errf(nil, nil, "result type %s; want number, bool or undef", typeString(f.Result))
	}

	if m := vr.mod; m != nil && f.Index >= 0 && f.Index < len(m.Funcs) &&
		m.Funcs[f.Index] != nil && m.Funcs[f.Index] != f {
		return vr.errf(nil, nil, "Module.Funcs[%d] (Func.Index) is a different function", f.Index)
	}

	return nil
}

// isBlock reports whether b is a block of f at position b.ID.
func (vr *verifier) isBlock(b *Block) bool {
	return b != nil && b.ID >= 0 && b.ID < len(vr.f.Blocks) && vr.f.Blocks[b.ID] == b
}

func (vr *verifier) checkBlocks() *VerifyError {
	f := vr.f
	if len(f.Blocks) == 0 {
		return vr.errf(nil, nil, "function has no blocks")
	}

	for i, b := range f.Blocks {
		if b == nil {
			return vr.errf(nil, nil, "Blocks[%d] is nil", i)
		}

		if b.ID != i {
			return &VerifyError{Func: f.Name, Block: i, Value: -1, Msg: fmt.Sprintf("Blocks[%d] has ID %d", i, b.ID)}
		}
	}

	for _, b := range f.Blocks {
		if err := vr.checkSuccs(b); err != nil {
			return err
		}
	}

	return nil
}

func (vr *verifier) checkSuccs(b *Block) *VerifyError {
	want := 0

	switch b.Term.Kind {
	case TermJump:
		want = 1
	case TermBranch:
		want = 2
	case TermReturn, TermTailCall, TermBail:
	default:
		return vr.errf(b, nil, "invalid terminator kind %d", b.Term.Kind)
	}

	if len(b.Succs) != want {
		return vr.errf(b, nil, "%s terminator has %d successors, want %d", termName(b.Term.Kind), len(b.Succs), want)
	}

	for k, s := range b.Succs {
		if !vr.isBlock(s) {
			return vr.errf(b, nil, "successor %d is not a block of this function", k)
		}
	}

	if want == 2 && b.Succs[0] == b.Succs[1] {
		return vr.errf(b, nil, "both branch targets are b%d", b.Succs[0].ID)
	}

	return nil
}

// checkEdges checks that every block's Preds lists exactly its incoming
// edges, each once, and that the entry has none.
func (vr *verifier) checkEdges() *VerifyError {
	f := vr.f
	listed := make([]int, len(f.Blocks)) // listed[p] == b+1: p seen in b.Preds
	preds, edges := 0, 0

	for _, b := range f.Blocks {
		for k, p := range b.Preds {
			if !vr.isBlock(p) {
				return vr.errf(b, nil, "Preds[%d] is not a block of this function", k)
			}

			if listed[p.ID] == b.ID+1 {
				return vr.errf(b, nil, "predecessor b%d is listed twice", p.ID)
			}

			listed[p.ID] = b.ID + 1

			if !containsBlock(p.Succs, b) {
				return vr.errf(b, nil, "predecessor b%d has no edge to this block", p.ID)
			}
		}

		preds += len(b.Preds)
		edges += len(b.Succs)
	}

	// Every Preds entry is a distinct edge, so equal counts mean Preds lists
	// every edge. Otherwise find the missing one.
	if preds != edges {
		for _, b := range f.Blocks {
			for _, s := range b.Succs {
				if !containsBlock(s.Preds, b) {
					return vr.errf(s, nil, "edge b%d -> b%d is missing from Preds", b.ID, s.ID)
				}
			}
		}
	}

	if len(f.Blocks[0].Preds) != 0 {
		return vr.errf(f.Blocks[0], nil, "the entry block has predecessors")
	}

	return nil
}

// checkOrder checks that every block is reachable and that f.Blocks is a
// reverse postorder of some depth-first search from the entry.
//
// An order is such a reverse postorder iff it is a preorder of a spanning
// tree T of graph edges in which every edge u→w with w at or before u goes
// to a T-ancestor of u (siblings appear in reverse exploration order, so
// tree, forward and cross edges all point forward). Choosing as parent the
// deepest predecessor on the current root path makes every ancestor set as
// large as possible, so the greedy tree below succeeds whenever any tree
// does.
func (vr *verifier) checkOrder() *VerifyError {
	f := vr.f
	n := len(f.Blocks)

	reached := make([]bool, n)
	reached[0] = true

	for work := []int{0}; len(work) > 0; {
		b := work[len(work)-1]
		work = work[:len(work)-1]

		for _, s := range f.Blocks[b].Succs {
			if !reached[s.ID] {
				reached[s.ID] = true
				work = append(work, s.ID)
			}
		}
	}

	for i, ok := range reached {
		if !ok {
			return vr.errf(f.Blocks[i], nil, "block is unreachable from the entry")
		}
	}

	end := make([]int, n)     // end[b]: one past the last block of b's subtree
	isPred := make([]bool, n) // scratch
	path := []int{0}

	for i := 1; i < n; i++ {
		b := f.Blocks[i]
		for _, p := range b.Preds {
			isPred[p.ID] = true
		}

		for len(path) > 0 && !isPred[path[len(path)-1]] {
			end[path[len(path)-1]] = i
			path = path[:len(path)-1]
		}

		for _, p := range b.Preds {
			isPred[p.ID] = false
		}

		if len(path) == 0 {
			return vr.errf(b, nil, "blocks are not in reverse postorder: "+
				"no predecessor is on the DFS path to the previous block")
		}

		path = append(path, i)
	}

	for _, b := range path {
		end[b] = n
	}

	for _, b := range f.Blocks {
		for _, s := range b.Succs {
			if w := s.ID; w <= b.ID && b.ID >= end[w] {
				return vr.errf(b, nil, "blocks are not in reverse postorder: "+
					"edge b%d -> b%d goes backwards to a block that is not a DFS ancestor", b.ID, w)
			}
		}
	}

	return nil
}

// checkValueLists registers every value by ID, checking list membership,
// Value.Block and dense unique IDs.
func (vr *verifier) checkValueLists() *VerifyError {
	f := vr.f
	count := 0

	for _, b := range f.Blocks {
		count += len(b.Phis) + len(b.Insts)
	}

	if f.NumValues != count {
		return vr.errf(nil, nil, "NumValues is %d, but the blocks hold %d values", f.NumValues, count)
	}

	vr.values = make([]*Value, count)
	vr.pos = make([]int, count)

	for _, b := range f.Blocks {
		for k, v := range b.Phis {
			if err := vr.register(b, v, k, true); err != nil {
				return err
			}
		}

		for k, v := range b.Insts {
			if err := vr.register(b, v, len(b.Phis)+k, false); err != nil {
				return err
			}
		}
	}

	return nil
}

func (vr *verifier) register(b *Block, v *Value, pos int, inPhis bool) *VerifyError {
	switch {
	case v == nil:
		return vr.errf(b, nil, "nil value at position %d", pos)
	case v.Op == OpInvalid || int(v.Op) >= NumOps:
		return vr.errf(b, v, "invalid op %d", v.Op)
	case inPhis && v.Op != OpPhi:
		return vr.errf(b, v, "non-phi value in Phis")
	case !inPhis && v.Op == OpPhi:
		return vr.errf(b, v, "phi in Insts")
	case v.Block != b:
		return vr.errf(b, v, "Value.Block is %s, but the value is listed in this block", blockRef(v.Block))
	case v.ID < 0 || v.ID >= len(vr.values):
		return vr.errf(b, v, "ID out of range [0, %d)", len(vr.values))
	case vr.values[v.ID] == v:
		return vr.errf(b, v, "value is listed twice")
	case vr.values[v.ID] != nil:
		return vr.errf(b, v, "ID is also used by another value in b%d", vr.values[v.ID].Block.ID)
	}

	vr.values[v.ID] = v
	vr.pos[v.ID] = pos

	return nil
}

// local reports whether a is a registered value of f.
func (vr *verifier) local(a *Value) bool {
	return a.ID >= 0 && a.ID < len(vr.values) && vr.values[a.ID] == a
}

// available reports whether a is defined before position at of block b.
func (vr *verifier) available(a *Value, b *Block, at int) bool {
	if a.Block == b {
		return vr.pos[a.ID] < at
	}

	return vr.dom.Dominates(a.Block.ID, b.ID)
}

func (vr *verifier) checkBlock(b *Block) *VerifyError {
	for _, phi := range b.Phis {
		if err := vr.checkPhi(b, phi); err != nil {
			return err
		}
	}

	for _, v := range b.Insts {
		if err := vr.checkInst(b, v); err != nil {
			return err
		}
	}

	return vr.checkTerm(b)
}

// use describes one use of a value, for checking and error messages.
type use struct {
	b     *Block // the block holding the user
	user  *Value // nil for a terminator use
	what  string // terminator uses: "branch condition", "return value", ...
	index int    // operand index (user or tail-call argument)
	at    *Block // the block at whose position the operand must be available
	pos   int    // that position (endOfBlock for phi operands and terminators)
}

func (u use) String() string {
	if u.user == nil {
		if u.what == "tail-call argument" {
			return fmt.Sprintf("tail-call argument %d", u.index)
		}

		return u.what
	}

	return fmt.Sprintf("operand %d of v%d (%s)", u.index, u.user.ID, opName(u.user.Op))
}

func (vr *verifier) errAtUse(u use, format string, args ...any) *VerifyError {
	return vr.errf(u.b, u.user, "%s: %s", u, fmt.Sprintf(format, args...))
}

// checkUse checks operand a at use u: it must be a value of this function
// of an operand type, available at the use, and an OOBNaN load only in a
// ToNumber/ToBoolean context.
func (vr *verifier) checkUse(u use, a *Value) *VerifyError {
	switch {
	case a == nil:
		return vr.errAtUse(u, "nil operand")
	case !vr.local(a):
		return vr.errAtUse(u, "v%d is not a value of this function", a.ID)
	case !validValueType(a.Type):
		return vr.errAtUse(u, "v%d has type %s; operands must be number, bool or an array", a.ID, typeString(a.Type))
	case !vr.available(a, u.at, u.pos):
		return vr.errAtUse(u, "v%d (defined in b%d) does not dominate the use", a.ID, a.Block.ID)
	case a.Op == OpArrayLoad && a.OOB == OOBNaN && !numericUse(u.user, u.index):
		return vr.errf(a.Block, a, "OOBNaN load used as %s in b%d, "+
			"which is not a ToNumber/ToBoolean context; it needs OOBBail", u, u.b.ID)
	}

	return nil
}

func (vr *verifier) checkPhi(b *Block, v *Value) *VerifyError {
	if len(b.Preds) == 0 {
		return vr.errf(b, v, "phi in a block without predecessors")
	}

	if len(v.Args) != len(b.Preds) {
		return vr.errf(b, v, "%d operands for %d predecessors", len(v.Args), len(b.Preds))
	}

	if !validValueType(v.Type) {
		return vr.errf(b, v, "phi type %s; want number, bool or an array type", typeString(v.Type))
	}

	for i, a := range v.Args {
		u := use{b: b, user: v, index: i, at: b.Preds[i], pos: endOfBlock}
		if err := vr.checkUse(u, a); err != nil {
			return err
		}

		if a.Type != v.Type {
			return vr.errAtUse(u, "v%d has type %s, the phi has %s", a.ID, typeString(a.Type), typeString(v.Type))
		}
	}

	return nil
}

func (vr *verifier) checkInst(b *Block, v *Value) *VerifyError {
	switch v.Op {
	case OpCall:
		return vr.checkCall(b, v)
	case OpMath:
		return vr.checkMath(b, v)
	}

	sig := opSigs[v.Op]

	if n := Ops[v.Op].NumArgs; len(v.Args) != n {
		return vr.errf(b, v, "%d operands, want %d", len(v.Args), n)
	}

	for i, a := range v.Args {
		u := use{b: b, user: v, index: i, at: b, pos: vr.pos[v.ID]}
		if err := vr.checkUse(u, a); err != nil {
			return err
		}

		if !sig.args[i].accepts(a.Type) {
			return vr.errAtUse(u, "v%d has type %s, want %s", a.ID, typeString(a.Type), sig.args[i])
		}
	}

	if sig.res != resSpecial && !sig.res.accepts(v.Type) {
		return vr.errf(b, v, "result type %s, want %s", typeString(v.Type), sig.res)
	}

	return vr.checkOpRules(b, v)
}

// checkOpRules checks the op-specific rules beyond operand and result types.
func (vr *verifier) checkOpRules(b *Block, v *Value) *VerifyError {
	entry := b.ID == 0

	switch v.Op {
	case OpParam:
		return vr.checkParam(b, v)
	case OpConstBool:
		if v.Aux != 0 && v.Aux != 1 {
			return vr.errf(b, v, "Aux is %d, want 0 or 1", v.Aux)
		}
	case OpUndef:
		if !entry || vr.sawUndef {
			return vr.errf(b, v, "a function holds at most one undef, in the entry block")
		}

		vr.sawUndef = true
	case OpUninit:
		if !entry || vr.sawUninit {
			return vr.errf(b, v, "a function holds at most one uninit, in the entry block")
		}

		vr.sawUninit = true
	case OpArrayLoad:
		if v.OOB != OOBNaN && v.OOB != OOBBail {
			return vr.errf(b, v, "OOB mode %d is neither OOBNaN nor OOBBail", v.OOB)
		}
	}

	return nil
}

func (vr *verifier) checkParam(b *Block, v *Value) *VerifyError {
	params := vr.f.Params

	switch {
	case b.ID != 0:
		return vr.errf(b, v, "param outside the entry block")
	case v.Aux < 0 || v.Aux >= int64(len(params)):
		return vr.errf(b, v, "parameter index %d out of range [0, %d)", v.Aux, len(params))
	case params[v.Aux].Kind == KindIgnored:
		return vr.errf(b, v, "parameter %d is ignored and must not be read", v.Aux)
	case v.Type != params[v.Aux]:
		return vr.errf(b, v, "type %s, parameter %d has type %s", typeString(v.Type), v.Aux, typeString(params[v.Aux]))
	case vr.paramSeen[v.Aux]:
		return vr.errf(b, v, "parameter %d is read by more than one param", v.Aux)
	}

	vr.paramSeen[v.Aux] = true

	return nil
}

func (vr *verifier) checkMath(b *Block, v *Value) *VerifyError {
	if v.Aux <= int64(MathInvalid) || v.Aux >= int64(NumMathFns) {
		return vr.errf(b, v, "invalid MathFn %d", v.Aux)
	}

	info := MathFns[v.Aux]

	switch {
	case info.Arity < 0 && len(v.Args) < 2:
		return vr.errf(b, v, "math.%s has %d arguments, want at least 2", info.Name, len(v.Args))
	case info.Arity >= 0 && len(v.Args) != info.Arity:
		return vr.errf(b, v, "math.%s has %d arguments, want %d", info.Name, len(v.Args), info.Arity)
	}

	for i, a := range v.Args {
		u := use{b: b, user: v, index: i, at: b, pos: vr.pos[v.ID]}
		if err := vr.checkUse(u, a); err != nil {
			return err
		}

		if a.Type != Number {
			return vr.errAtUse(u, "v%d has type %s, want number", a.ID, typeString(a.Type))
		}
	}

	want := Number
	if info.ReturnsBool {
		want = Bool
	}

	if v.Type != want {
		return vr.errf(b, v, "math.%s result type %s, want %s", info.Name, typeString(v.Type), typeString(want))
	}

	return nil
}

// callee resolves a call target index.
func (vr *verifier) callee(b *Block, v *Value, idx int64) (*Func, *VerifyError) {
	m := vr.mod

	switch {
	case m == nil:
		return nil, vr.errf(b, v, "call to f%d without a module", idx)
	case idx < 0 || idx >= int64(len(m.Funcs)):
		return nil, vr.errf(b, v, "callee index %d out of range [0, %d)", idx, len(m.Funcs))
	case m.Funcs[idx] == nil:
		return nil, vr.errf(b, v, "callee Module.Funcs[%d] is nil", idx)
	case int64(m.Funcs[idx].Index) != idx:
		return nil, vr.errf(b, v, "callee Module.Funcs[%d] has Index %d", idx, m.Funcs[idx].Index)
	}

	return m.Funcs[idx], nil
}

// checkArgs checks call arguments against the callee's parameters.
func (vr *verifier) checkArgs(base use, callee *Func, args []*Value) *VerifyError {
	if len(args) != len(callee.Params) {
		return vr.errf(base.b, base.user, "%d arguments, callee f%d (%s) has %d parameters",
			len(args), callee.Index, callee.Name, len(callee.Params))
	}

	for i, p := range callee.Params {
		u := base
		u.index = i
		a := args[i]

		if p.Kind == KindIgnored {
			if a != nil {
				return vr.errAtUse(u, "the callee ignores parameter %d, so the argument must be nil", i)
			}

			continue
		}

		if err := vr.checkUse(u, a); err != nil {
			return err
		}

		if a.Type != p {
			return vr.errAtUse(u, "v%d has type %s, the callee parameter has %s", a.ID, typeString(a.Type), typeString(p))
		}
	}

	return nil
}

func (vr *verifier) checkCall(b *Block, v *Value) *VerifyError {
	callee, err := vr.callee(b, v, v.Aux)
	if err != nil {
		return err
	}

	if err := vr.checkArgs(use{b: b, user: v, at: b, pos: vr.pos[v.ID]}, callee, v.Args); err != nil {
		return err
	}

	if v.Type != callee.Result {
		return vr.errf(b, v, "result type %s, callee f%d returns %s",
			typeString(v.Type), callee.Index, typeString(callee.Result))
	}

	return nil
}

func (vr *verifier) checkTerm(b *Block) *VerifyError {
	t := &b.Term
	term := func(what string) use { return use{b: b, what: what, at: b, pos: endOfBlock} }

	switch t.Kind {
	case TermBranch:
		u := term("branch condition")
		if err := vr.checkUse(u, t.Cond); err != nil {
			return err
		}

		if t.Cond.Type != Bool {
			return vr.errAtUse(u, "v%d has type %s, want bool", t.Cond.ID, typeString(t.Cond.Type))
		}
	case TermReturn:
		return vr.checkReturn(b, term("return value"))
	case TermTailCall:
		callee, err := vr.callee(b, nil, int64(t.Callee))
		if err != nil {
			return err
		}

		if err := vr.checkArgs(term("tail-call argument"), callee, t.Args); err != nil {
			return err
		}

		if callee.Result != vr.f.Result {
			return vr.errf(b, nil, "tail call to f%d returning %s from a function returning %s",
				callee.Index, typeString(callee.Result), typeString(vr.f.Result))
		}
	case TermBail:
		if t.Bail < BailRangeError || t.Bail > BailTDZ {
			return vr.errf(b, nil, "bail code %d out of range [1, 4]", t.Bail)
		}
	}

	return nil
}

func (vr *verifier) checkReturn(b *Block, u use) *VerifyError {
	v, want := b.Term.Value, vr.f.Result

	if want == Undef {
		if v != nil {
			return vr.errf(b, nil, "return of a value from a function returning undef")
		}

		return nil
	}

	if v == nil {
		return vr.errf(b, nil, "return without a value from a function returning %s", typeString(want))
	}

	if err := vr.checkUse(u, v); err != nil {
		return err
	}

	if v.Type != want {
		return vr.errAtUse(u, "v%d has type %s, the function returns %s", v.ID, typeString(v.Type), typeString(want))
	}

	return nil
}
