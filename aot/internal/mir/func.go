package mir

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Value is one SSA definition (plan §4.1).
//
// Args, the terminators' Args and the frame states' slots are tracked in
// use lists: change them only through the helpers of this package
// (Block.NewValue, Value.SetArg, Block.SetTerm, Func.NewState, ...), which
// keep Uses exact. Verify checks that they are.
type Value struct {
	ID    int
	Op    Op
	Type  TypeSet
	Rep   Rep
	Args  []*Value
	Block *Block
	// Aux is the op's immediate (see OpInfo.Aux).
	Aux int64
	// Site is the IC site number (an index into aot_ic and Func.Sites),
	// -1 if none.
	Site int32
	// PC is the bytecode offset of the start of the instruction the value
	// comes from, -1 if none (parameters, constants).
	PC int32
	// State is the frame state of an op that may throw or deopt.
	State *FrameState

	uses []Use
}

// Use is one use of a value: operand Index of User, operand Index of
// Block's terminator, or slot Index of State (see FrameState.slotAt).
type Use struct {
	User  *Value
	Block *Block
	State *FrameState
	Index int
}

// Info returns the metadata of v's op.
func (v *Value) Info() *OpInfo { return v.Op.Info() }

// Uses returns v's uses. The slice must not be modified.
func (v *Value) Uses() []Use { return v.uses }

// NumUses returns the number of uses of v.
func (v *Value) NumUses() int { return len(v.uses) }

func (v *Value) String() string {
	if v == nil {
		return "<nil>"
	}

	return fmt.Sprintf("v%d", v.ID)
}

// SetArg replaces operand i of v by x.
func (v *Value) SetArg(i int, x *Value) {
	u := Use{User: v, Index: i}
	v.Args[i].removeUse(u)
	v.Args[i] = x
	x.addUse(u)
}

// AddArg appends operand x to v.
func (v *Value) AddArg(x *Value) {
	v.Args = append(v.Args, x)
	x.addUse(Use{User: v, Index: len(v.Args) - 1})
}

// RemoveArg removes operand i of v (renumbering the later operands' uses).
func (v *Value) RemoveArg(i int) {
	for k := i; k < len(v.Args); k++ {
		v.Args[k].removeUse(Use{User: v, Index: k})
	}

	v.Args = slices.Delete(v.Args, i, i+1)

	for k := i; k < len(v.Args); k++ {
		v.Args[k].addUse(Use{User: v, Index: k})
	}
}

// ReplaceAllUsesWith makes every use of v use w instead (RAUW).
func (v *Value) ReplaceAllUsesWith(w *Value) {
	if v == w {
		return
	}

	uses := v.uses
	v.uses = nil

	for _, u := range uses {
		switch {
		case u.User != nil:
			u.User.Args[u.Index] = w
		case u.Block != nil:
			u.Block.Term.Args[u.Index] = w
		case u.State != nil:
			u.State.slotAt(u.Index).V = w
		}

		w.addUse(u)
	}
}

func (v *Value) addUse(u Use) {
	if v != nil {
		v.uses = append(v.uses, u)
	}
}

func (v *Value) removeUse(u Use) {
	if v == nil {
		return
	}

	for i, x := range v.uses {
		if x == u {
			last := len(v.uses) - 1
			v.uses[i] = v.uses[last]
			v.uses = v.uses[:last]

			return
		}
	}
}

// dropArgs removes every operand use of v.
func (v *Value) dropArgs() {
	for i, a := range v.Args {
		a.removeUse(Use{User: v, Index: i})
	}

	v.Args = nil
}

// TermKind is the kind of a block terminator.
type TermKind uint8

// Terminators.
const (
	TermInvalid TermKind = iota
	// TermJump: continue at Succs[0].
	TermJump
	// TermBranch: Args[0] (RepBool) true -> Succs[0], false -> Succs[1].
	TermBranch
	// TermReturn: return Args[0].
	TermReturn
	// TermThrow: throw Args[0], or with no Args the error Aux describes
	// (throw_error: atom | type<<32). With one successor, a catchable
	// exception goes to that landing pad; with none it leaves the function.
	TermThrow
	// TermTry: the block's last instruction may throw: on normal completion
	// continue at Succs[0], on a catchable exception at the landing pad
	// Succs[1] (plan D3).
	TermTry
	// TermDeopt: resume in the interpreter at State.
	TermDeopt
	// TermTailCall: return the result of calling Args[0] with the rest of
	// Args; Aux is argc | 1<<32 for a method call (Args[1] is this).
	TermTailCall
)

var termNames = [...]string{"invalid", "jump", "branch", "return", "throw", "try", "deopt", "tailcall"}

func (k TermKind) String() string {
	if int(k) < len(termNames) {
		return termNames[k]
	}

	return "term?"
}

// Term is a block terminator.
type Term struct {
	Kind  TermKind
	Args  []*Value
	Aux   int64
	Site  int32
	PC    int32
	State *FrameState // TermDeopt, TermThrow, TermTailCall
}

// Block is a basic block.
type Block struct {
	ID    int
	Phis  []*Value // OpPhi values; their Args are positional over Preds
	Insts []*Value // non-phi values in execution order
	Term  Term
	Preds []*Block
	Succs []*Block
	// PC is the bytecode offset of the block's first instruction, -1 if
	// the block has none (entry and landing pads).
	PC int32

	f *Func
}

func (b *Block) String() string {
	if b == nil {
		return "<nil>"
	}

	return fmt.Sprintf("b%d", b.ID)
}

// Func returns the function b belongs to.
func (b *Block) Func() *Func { return b.f }

// FrameLayout is the interpreter frame of the function (plan §6.3).
type FrameLayout struct {
	NumArgs   int
	NumVars   int
	StackSize int
	// Captured[i] reports whether frame slot i (arguments, then variables)
	// lives in a var_ref while the function runs.
	Captured []bool
}

// ParamThis and the following are the indexes of Func.Params.
const (
	ParamThis = iota
	ParamNewTarget
	ParamFuncObj
	ParamArgCount
	// ParamArg0 is the first argument; argument i is Params[ParamArg0+i].
	ParamArg0
)

// SiteKind is the kind of an IC site: rtabi's kinds, which baseline's
// feedback extraction uses, plus the two aot_ic entries rtabi does not
// classify (get_length and fused object literals).
type SiteKind = rtabi.SiteKind

// IC site kinds.
const (
	SiteGetField   = rtabi.SiteGetField
	SiteGetField2  = rtabi.SiteGetField2
	SitePutField   = rtabi.SitePutField
	SiteGetVar     = rtabi.SiteGetVar
	SitePutVar     = rtabi.SitePutVar
	SiteInstanceof = rtabi.SiteInstanceof
	SiteCall       = rtabi.SiteCall
	// SiteGetLength is a get_length site (aot_ic entry, no rtabi kind).
	SiteGetLength = rtabi.SiteCall + 1
	// SiteObjectLiteral is a fused object literal's shape cache.
	SiteObjectLiteral = rtabi.SiteCall + 2
)

var siteKindNames = [...]string{"", "getfield", "getfield2", "putfield", "getvar", "putvar", "instanceof", "call",
	"getlength", "objlit"}

// SiteKindName names an IC site kind for the printer.
func SiteKindName(k SiteKind) string {
	if int(k) < len(siteKindNames) {
		return siteKindNames[k]
	}

	return "site?"
}

// ICSite is one feedback site: aot_ic entry Index.
type ICSite struct {
	Index  int
	Kind   SiteKind
	PC     int32
	CopyID int32
	// InstIdx is the instruction's index in the finally-specialized
	// instruction stream (baseline's cfg index).
	InstIdx int
}

// EpochGuard is the epoch cell guard of a speculated prototype property
// load (OpEpochOK, O2): the load reads the prototype Holder found from
// receivers of one shape, valid while the epoch cell at Cell holds
// rt->proto_epoch; when the epoch moved, qjs_rt_spec_revalidate redoes
// the lookup from the receiver (the property is named by the atom of the
// get_field instruction at PC of the compiled function) and refreshes the
// cell (aot/internal/mir/spec/epoch_cell.go, aot_rt_ops.c "Epoch cells").
type EpochGuard struct {
	Cell    uint32
	Holder  uint32
	SlotOff uint32
	PC      int32
	// BC, if not 0, is the bytecode of the lookup at PC: an inlined
	// callee's (M4b); 0 is the function's own.
	BC uint32
	// Expected and CalleeBC, if not 0, make the guard a function identity
	// guard (an inlined callee): the cell holds while the function object
	// Expected, of bytecode CalleeBC, lives; Holder is 0 and Args[0] is
	// not read.
	Expected uint64
	CalleeBC uint32
	// Atom is the runtime atom of the property a prototype way loads (0 if
	// unknown), which escape analysis matches against layouts (M4d).
	Atom uint32
	// Virtual marks a copy of a prototype way's guard whose receiver is a
	// virtual object (M4d): Args[0] is the object's prototype, which is
	// Holder, and revalidation checks Holder alone without refreshing the
	// cell (qjs_rt_spec_revalidate_holder).
	Virtual bool
}

// Func is one function in MIR form.
type Func struct {
	Name string
	// Blocks are in reverse postorder after Finalize; Blocks[0] is the
	// entry block and has no predecessors.
	Blocks []*Block
	// Params are the entry block's this, new_target, function object,
	// argument count and arguments (see ParamThis).
	Params    []*Value
	NumValues int
	// States are the frame states the function's values and terminators
	// use, by ID.
	States []*FrameState
	// Sites are the IC sites, sorted by Index; ICCount is the aot_ic size,
	// which exceeds len(Sites) when a site's instruction was dropped (an
	// unreachable catch handler).
	Sites   []ICSite
	ICCount int
	Frame   FrameLayout
	// PCDepth is the static operand stack depth before the instruction
	// starting at each bytecode offset (-1: not unique). Verify checks
	// ResumeAt states against it.
	PCDepth map[int32]int32
	// AtomName, if set, names atoms for the printer.
	AtomName func(atom uint32) string
	// EpochGuards are the immediates of the OpEpochOK values (O2).
	EpochGuards []EpochGuard
	// CallInst maps the call values (OpCall, OpCallMethod, OpConstruct)
	// the builder made to the index of their instruction in the
	// finally-specialized instruction stream (baseline's cfg index, which
	// keys Tier 1.5's call feedback).
	CallInst map[*Value]int
	// TailCallInst maps the blocks ending in a TermTailCall, as built, to
	// the call's instruction index (opt.Untail makes calls of them).
	TailCallInst map[*Block]int
	// Layouts are the object layouts of OpAllocObj values and virtual
	// objects (M4d); Ctors the immediates of the OpCtorOK values.
	Layouts []ObjLayout
	Ctors   []CtorGuard

	nextBlock int
}

// NewFunc returns an empty function.
func NewFunc(name string) *Func {
	return &Func{Name: name}
}

// NewBlock appends a new block to f.
func (f *Func) NewBlock() *Block {
	b := &Block{ID: f.nextBlock, PC: -1, f: f}
	f.nextBlock++
	f.Blocks = append(f.Blocks, b)

	return b
}

// NewValue appends a value of op with operands args to b's instructions.
// Its Type and Rep are the op's defaults.
func (b *Block) NewValue(op Op, aux int64, args ...*Value) *Value {
	v := b.f.newValue(b, op, args)
	v.Aux = aux
	b.Insts = append(b.Insts, v)

	return v
}

// NewPhi appends a phi with operands args to b.
func (b *Block) NewPhi(rep Rep, args ...*Value) *Value {
	v := b.f.newValue(b, OpPhi, args)
	v.Rep = rep
	b.Phis = append(b.Phis, v)

	return v
}

// InsertValueAt inserts a new value of op at position i of b's
// instructions.
func (b *Block) InsertValueAt(i int, op Op, aux int64, args ...*Value) *Value {
	v := b.f.newValue(b, op, args)
	v.Aux = aux
	b.Insts = slices.Insert(b.Insts, i, v)

	return v
}

// RemoveValue removes v, which must have no uses, from its block and drops
// its operand and state uses.
func (f *Func) RemoveValue(v *Value) error {
	if len(v.uses) != 0 {
		return fmt.Errorf("mir: remove %v: %d uses left", v, len(v.uses))
	}

	b := v.Block
	if v.Op == OpPhi {
		b.Phis = slices.DeleteFunc(b.Phis, func(x *Value) bool { return x == v })
	} else {
		b.Insts = slices.DeleteFunc(b.Insts, func(x *Value) bool { return x == v })
	}

	v.dropArgs()
	v.State = nil
	v.Block = nil

	return nil
}

// AddEdge links from -> to, appending to both lists. Phi operands of to are
// not touched.
func AddEdge(from, to *Block) {
	from.Succs = append(from.Succs, to)
	to.Preds = append(to.Preds, from)
}

// SetTerm sets b's terminator, tracking the uses of its operands. Succs are
// not touched (use AddEdge).
func (b *Block) SetTerm(t Term) {
	for i, a := range b.Term.Args {
		a.removeUse(Use{Block: b, Index: i})
	}

	b.Term = t
	b.Term.Args = slices.Clone(t.Args)

	for i, a := range b.Term.Args {
		a.addUse(Use{Block: b, Index: i})
	}
}

// ResumeMode says where a deopt at a frame state resumes.
type ResumeMode uint8

const (
	// ResumeAt re-executes the instruction at PC.
	ResumeAt ResumeMode = iota
	// ResumeAfter pushes the result and continues after the instruction at
	// PC (inlined callee frames' callers).
	ResumeAfter
)

func (m ResumeMode) String() string {
	if m == ResumeAfter {
		return "after"
	}

	return "at"
}

// SlotKind is how a frame slot's value is reconstructed (plan §4.3, §6.3).
type SlotKind uint8

// Slot kinds.
const (
	// SlotDead: not live (bytecode liveness); filled with undefined.
	SlotDead SlotKind = iota
	// SlotValue: the SSA value V, boxed.
	SlotValue
	// SlotConst: the constant V (a constant op), rematerialized.
	SlotConst
	// SlotVirtual: a scalar-replaced object (O2, M4d): Aux is the ID of a
	// VirtualObject of the state the chain belongs to (the innermost).
	SlotVirtual
	// SlotInVarRef: the value lives in the frame's var_ref of this slot.
	SlotInVarRef
	// SlotCatchOffset: a JS_TAG_CATCH_OFFSET marker; Aux is the handler's
	// bytecode offset, 0 for a for-of iterator marker.
	SlotCatchOffset
	// SlotRetPC: a finally block's return address (an int the
	// interpreter's gosub pushed); Aux is the bytecode offset it returns to.
	SlotRetPC
)

var slotKindNames = [...]string{"dead", "value", "const", "virtual", "varref", "catch", "ret"}

func (k SlotKind) String() string {
	if int(k) < len(slotKindNames) {
		return slotKindNames[k]
	}

	return "slot?"
}

// Slot is one slot of a frame state.
type Slot struct {
	Kind SlotKind
	V    *Value
	Aux  int64
}

// FrameState is the interpreter frame at an instruction boundary (plan
// §4.3).
type FrameState struct {
	ID int
	// PC is the bytecode offset of the start of the instruction.
	PC   int32
	Mode ResumeMode
	// CopyID distinguishes the finally-specialized copies of one pc: 0 for
	// code outside any finally block, else the interned finally return
	// stack the copy was cloned for.
	CopyID int32
	// Entry marks the state at function entry, before the frame's var_refs
	// exist: captured slots hold their initial values instead of
	// SlotInVarRef.
	Entry bool
	// StackOnly marks an O0 state. No interpreter resume is possible, so
	// Args and Vars are omitted. Only the operand stack's shape and
	// markers are needed for exception handling and loop versioning.
	StackOnly bool
	Args      []Slot
	Vars      []Slot
	Stack     []Slot
	This      Slot
	NewTarget Slot
	Outer     *FrameState
	// Callee is the inlined function object of an inlined callee's frame
	// (M4b, opt.Inline; not in use lists: the caller's state, Outer, holds
	// it on its operand stack). Such a state's Args and Vars are the
	// callee's, and Outer is its caller's state at the call, ResumeAfter.
	Callee *Value
	// Objects are the virtual objects the SlotVirtual slots of the chain
	// starting at s name, with their contents at the op s belongs to
	// (M4d): only the innermost state of a chain, the one an op or
	// terminator holds, has them. Their slots follow This and NewTarget in
	// the order of NumAllSlots.
	Objects []VirtualObject
}

// VirtualObject is an object escape analysis scalar-replaced (O2, M4d), as
// a frame state holds it: a deopt at the state materializes it
// (internal/qjswasm/aot_rt_escape.c) before resuming, once however many
// slots name it.
type VirtualObject struct {
	// ID is the object's allocation: SlotVirtual slots name it by ID, in
	// every state of the function.
	ID int
	// Layout is the index of its layout in Func.Layouts.
	Layout int
	// Proto is its prototype, a reference the virtual object holds
	// while it lives.
	Proto Slot
	// Fields are the values of its properties in layout order: values,
	// constants, or SlotVirtual for a nested virtual object.
	Fields []Slot
}

// Object returns the virtual object id of s, or nil.
func (s *FrameState) Object(id int) *VirtualObject {
	for i := range s.Objects {
		if s.Objects[i].ID == id {
			return &s.Objects[i]
		}
	}

	return nil
}

// ObjLayout is the layout of the plain objects O2 allocates (OpAllocObj)
// and of virtual objects (M4d): prototype Proto and an own configurable,
// writable, enumerable data property per atom of Atoms (runtime atoms),
// in that order, as a constructor template's assignments create them.
type ObjLayout struct {
	Proto uint64
	Atoms []uint32
}

// Field returns the index of atom in l, or -1.
func (l *ObjLayout) Field(atom uint32) int {
	if atom == 0 {
		return -1
	}

	return slices.Index(l.Atoms, atom)
}

// CtorGuard is the immediate of an OpCtorOK (M4d): what a constructor must
// still be for new to create an object of Layout from its template
// without running it. Expected is its bits and CtorBC its bytecode; its
// shape_id ShapeID, whose prototype property, at ProtoSlotOff of its
// properties, holds Proto; a delegated constructor (Class.create's
// this.initialize.apply(this, arguments)) also finds the initializer Init
// of bytecode InitBC at InitSlotOff of InitHolder, of shape InitShapeID,
// and Function.prototype.apply (Apply) at ApplySlotOff of FnProto. The
// rest (the prototype chain lets each assignment create its property)
// holds while the epoch cell Cell holds rt->proto_epoch, which
// qjs_rt_ctor_revalidate refreshes.
type CtorGuard struct {
	Expected     uint64
	CtorBC       uint32
	ShapeID      uint32
	ProtoSlotOff uint32
	Proto        uint64
	Cell         uint32
	Layout       int
	Delegated    bool
	InitBC       uint32
	InitHolder   uint32
	InitSlotOff  uint32
	Init         uint64
	InitShapeID  uint32
	FnProto      uint32
	ApplySlotOff uint32
	Apply        uint64
}

// NumSlots returns the number of slots of s: Args, Vars, Stack, This and
// NewTarget, in that order.
func (s *FrameState) NumSlots() int { return len(s.Args) + len(s.Vars) + len(s.Stack) + 2 }

// NumAllSlots returns NumSlots plus the slots of s's virtual objects: each
// object's Proto, then its Fields, in the order of Objects.
func (s *FrameState) NumAllSlots() int {
	n := s.NumSlots()

	for i := range s.Objects {
		n += 1 + len(s.Objects[i].Fields)
	}

	return n
}

// Slot returns slot i in the order of NumSlots.
func (s *FrameState) Slot(i int) Slot { return *s.slotAt(i) }

// SetSlot replaces the value of slot i (in the order of NumSlots) by v,
// keeping the use lists exact; the slot keeps its kind.
func (s *FrameState) SetSlot(i int, v *Value) {
	sl := s.slotAt(i)
	sl.V.removeUse(Use{State: s, Index: i})
	sl.V = v
	v.addUse(Use{State: s, Index: i})
}

// KillSlot makes slot i (in the order of NumSlots) dead, dropping its
// value's use: for pipelines that never resume at the state (O0), so the
// value need not be kept alive for it.
func (s *FrameState) KillSlot(i int) {
	sl := s.slotAt(i)
	if sl.V != nil {
		sl.V.removeUse(Use{State: s, Index: i})
	}

	*sl = Slot{Kind: SlotDead}
}

// MakeVirtual makes slot i (in the order of NumAllSlots) name virtual
// object id, dropping its value's use.
func (s *FrameState) MakeVirtual(i, id int) {
	sl := s.slotAt(i)
	if sl.V != nil {
		sl.V.removeUse(Use{State: s, Index: i})
	}

	*sl = Slot{Kind: SlotVirtual, Aux: int64(id)}
}

// SetObjects replaces the virtual objects of s, a registered state, keeping
// the use lists exact.
func (s *FrameState) SetObjects(objs []VirtualObject) {
	n := s.NumSlots()

	for i := n; i < s.NumAllSlots(); i++ {
		if sl := s.slotAt(i); sl.V != nil {
			sl.V.removeUse(Use{State: s, Index: i})
		}
	}

	s.Objects = objs

	for i := n; i < s.NumAllSlots(); i++ {
		if sl := s.slotAt(i); sl.V != nil {
			sl.V.addUse(Use{State: s, Index: i})
		}
	}
}

func (s *FrameState) slotAt(i int) *Slot {
	switch {
	case i < len(s.Args):
		return &s.Args[i]
	case i < len(s.Args)+len(s.Vars):
		return &s.Vars[i-len(s.Args)]
	case i < len(s.Args)+len(s.Vars)+len(s.Stack):
		return &s.Stack[i-len(s.Args)-len(s.Vars)]
	case i == s.NumSlots()-2:
		return &s.This
	case i == s.NumSlots()-1:
		return &s.NewTarget
	default:
		k := i - s.NumSlots()

		for j := range s.Objects {
			o := &s.Objects[j]
			if k == 0 {
				return &o.Proto
			}

			if k <= len(o.Fields) {
				return &o.Fields[k-1]
			}

			k -= 1 + len(o.Fields)
		}

		panic(fmt.Sprintf("mir: s%d has no slot %d", s.ID, i))
	}
}

// NewState registers s in f (assigning its ID) and records the uses of its
// slots' values. The slots must not be changed afterwards except through
// Value.ReplaceAllUsesWith.
func (f *Func) NewState(s *FrameState) *FrameState {
	s.ID = len(f.States)
	f.States = append(f.States, s)

	for i := range s.NumAllSlots() {
		if sl := s.slotAt(i); sl.V != nil {
			sl.V.addUse(Use{State: s, Index: i})
		}
	}

	return s
}

func (f *Func) newValue(b *Block, op Op, args []*Value) *Value {
	in := op.Info()
	v := &Value{
		ID:    f.NumValues,
		Op:    op,
		Type:  in.Type,
		Rep:   in.Result,
		Block: b,
		Site:  -1,
		PC:    -1,
	}
	f.NumValues++

	for _, a := range args {
		v.AddArg(a)
	}

	return v
}
