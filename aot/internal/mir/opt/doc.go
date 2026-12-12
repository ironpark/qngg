// Package opt holds the MIR passes between the builder and the RC pass
// (docs/mir-plan.md §5): for O0, the type propagation of step 4
// (InferTypes), which narrows the TypeSets the RC pass and the lowering
// rely on, and loop versioning with generic retries. For O2
// (M4a), speculation from inline cache feedback (Speculate), global
// value numbering with guard elimination (GVN) and
// DCE; and loop versioning (Loops, M4c).
//
// # Speculation
//
// Speculate replaces IC ops with guarded concrete ops, from Feedback the
// caller decodes from the function's inline caches (aot/mir_o2_feedback.go
// reads baseline Tier 1's aot_ic; the site numbering is shared, and the
// caller checks it per function before trusting the feedback):
//
//   - get_field/get_field2 with 1..4 ways: the receiver's shape id
//     (OpShapeOf, 0 for a non-object) is compared with each way's
//     (OpWordEq) in a chain of branches; an own way loads the slot
//     (OpLoadSlot), a prototype way loads it from the holder
//     (OpLoadHolderSlot) behind the way's epoch cell (OpEpochOK: the cell
//     holds the live rt->proto_epoch, else qjs_rt_spec_revalidate redoes
//     the lookup from the receiver and refreshes it). The per-site cell
//     is plan E6's answer to stale epochs: a prototype change elsewhere
//     costs one revalidation per site, not a guard failure per call.
//   - put_field with own ways stores into the slot (OpStoreSlot); the
//     put IC only caches writable data properties that exist, so a shape
//     that matches can be written without a transition.
//   - get_var of a global constant: a lexical const is embedded with no
//     guard; a watched var behind its gconst cell (OpCellValid).
//   - call sites whose IC never saw a call are pruned (TermDeopt), only
//     with deopting guards.
//
// Megamorphic, empty and string-receiver sites, ways the ABI cannot
// express (a holder of 1, a prototype way without a cell) and the pcs in
// SpecOptions.NoSpec keep their generic op.
//
// A guard is a TermBranch on a Bool condition, not an op with a deopt
// exit, so the guards' failure edges are ordinary control flow: with
// GuardSlow a failure runs the original generic op (which stays in the
// function, on its cold path); with GuardDeopt it reaches one TermDeopt
// block per speculated instruction that resumes the interpreter at the
// instruction (its ResumeAt state). The arms join in a phi that replaces
// the generic op's result. Slow paths need no deopt support and never
// cost more than the IC they replace (E6: an always-failing guard is a
// slow path, not a deopt loop), but the generic op at the join may run
// JS, so a guard's facts do not reach past the join; deopting guards keep
// them. aot compiles O2 with GuardDeopt; GuardSlow remains for sites
// whose state no guard can resume at (an inlined frame, a resume-after
// state, an observable write of the instruction already done: the
// checkpoint invariant), which keep the generic op.
//
// Each deopt block resumes at its own copy of the instruction's frame
// state (the RC pass orders a state's users against heap borrow windows),
// and releases what the compiled code holds and the frame does not with
// ordinary Frees the RC pass puts in the block, so the exits' own free
// lists stay empty. With SpecOptions.DeoptLimit the block first counts
// the deopt (OpDeoptCount, in the bytecode's spec budget, which is 0
// while speculated code is installed); the limit-th reverts the function
// to its Tier 1 code (qjs_rt_deopt) and re-arms the budget, and aot
// recompiles it with slow-path guards at the instructions that deopted
// (SpecOptions.SlowPCs, from the runtime's per-site counts), at most three
// times (plan §6.4; the count is per function, not per site). Sites with
// three or more ways get slow-path guards from the start
// (SpecOptions.SlowWays): having seen that many shapes they are likely to
// see another, and an invalidation costs a recompile.
//
// A get whose ways are all own and whose inline cache only saw numbers
// (the value hints of qjs_rt_get_field_ic) checks the loaded value's tag
// (OpTagIn branching to a counting deopt block, then OpAssume), so type
// inference and the lowering of its uses know it is an int32 or a double,
// and a failing check counts towards invalidation like a shape guard.
//
// # Which functions O2 takes (package aot)
//
// O2 replaces Tier 1.5 only where it does not lose what Tier 1.5 has:
// a function whose Tier 1.5 feedback inlines, calls directly or uses
// intrinsics stays on Tier 1.5 (inlining is M4b), and so does one where
// baseline versions a loop (baseline.HasVersionedLoops) and Loops left a
// loop of it unversioned (M4c), and one Tier 1.5 calls directly in the
// same batch (O2 code has no fast ABI entry). Of the rest, O2 takes a
// function only when it gains over Tier 1 by Tier 1.5's measure: GVN
// removed a guard or load, two constant global reads, two
// typed numeric gets, or a pruned call. A lone speculated get is about as
// fast as Tier 1's inline cache and costs a compile. Measured with O2
// taking every function it can, Richards, DeltaBlue and Crypto ran
// several times slower than Tier 1.5.
//
// # Effects and guard elimination
//
// GVN only trusts the effect model (plan D5). A value is numbered by its
// op, aux, representation, arguments and the generation of each effect
// category it reads, a generation that every op writing the category
// bumps, along the dominator tree; a block reached by paths that write a
// category (a loop body, the join of a slow path) gets a fresh
// generation of it. So OpShapeOf (reads EShapesProto) is reused until an
// op that may change a shape runs: MayRunJS ops write everything, a
// define/delete writes EShapesProto, and OpStoreSlot and plain releases
// do not. To make this precise, releasing writes EProtoEpoch, not
// EShapesProto: a freed prototype bumps rt->proto_epoch, which only the
// epoch guards read, while the shape of a live object cannot change when
// another object dies (shape ids are never reused for another layout). An
// op that writes shapes without running JS declares it (the op table
// test checks the implication).
//
// A branch on a condition GVN has seen decided on the path (the block's
// single predecessor branched on it) folds to a jump, so a dominated
// second guard of the same receiver and shape disappears with its failure
// block. OpAssume strips to its argument when numbering, so a guard
// whose subject was narrowed still matches. GVNOptions.IgnoreRunJS is the
// mutation the aot tests use to prove they would catch a GVN that trusts
// a call.
//
// # Loops
//
// Loops versions each innermost loop whose every op has a fast form
// (arithmetic, comparisons, element accesses and lengths of loop-invariant
// arrays, speculated field ops, nothing that may run JS or resize an
// array): the preheader runs entry checks and enters either the fast
// version or a copy of the loop as it was (the generic version). A
// failing entry check runs the generic version for that entry; it never
// deopts.
//
// O0 (LoopOptions.RestartOnMiss) versions only loops whose checks
// precede every observable write of the iteration. A failed in-loop
// check branches to the generic header with this iteration's original
// phi values. The generic version repeats the iteration and runs the
// remaining ones. No interpreter state or feedback is needed. The fast
// version hoists closure loads and moves stores to the end of a latch,
// guarding against aliases with intervening loads. It keeps floating
// point arithmetic and accumulators unboxed (OpF64Arith, OpF64Cmp),
// boxing with OpBoxDouble for tagged uses including the generic retry.
// Numeric array stores skip releasing a known numeric old value.
//
// In O2, speculation that fails inside the fast version deopts through
// a counting deopt block (OpDeoptCount) like Speculate's guards, and the
// recompile that follows the limit treats the instruction as slow
// (LoopOptions.SlowPCs); an element access that deopts again after that
// (LoopOptions.AgainPCs) keeps its loop unversioned. So does a state of
// an inlined body (M4b) in the loop: the generic copy does not copy the
// callers' states.
//
// Representation selection is optimistic over the loop: every value that
// may be a number is one until an operand says otherwise; then every
// number that may be an int32 is one (phis, add/sub/mul with overflow
// checks, ++/--, element loads that integer code uses, lengths, and
// bitwise ops, whose number operands reach them through an exact
// ToInt32, OpNumToInt32). Values entering the loop are checked at the
// entry (OpTagIn on the tagged value; a failure runs the generic
// version). int32
// arithmetic is wrapping (OpI32Arith) behind a separate exactness check
// (OpI32ArithOK: overflow, and -0 for a multiplication), elided where
// value ranges of constants, masks, shifts and counts prove it. A
// product the ranges keep in int32 checks only -0 (OpI32MulZeroOK, one
// sided when a factor is not negative), and at the entry instead when a
// factor is loop-invariant (it must be positive, or not negative times a
// non-negative factor; Crypto's am3 multiplies its digits by the halves
// of its argument). The -0 check cannot be dropped for uses that cannot
// tell -0 from 0 (bitwise ops, comparisons): a deopt resumes the
// interpreter with the frame's 0, and the code it runs after (a pruned
// call, an addend that turned out -0) may tell. Number
// arithmetic and comparisons run inline on doubles (OpNumArith,
// OpNumCmp), so NaN and -0 follow the double semantics exactly. Frame
// states keep the int32s (a deopt boxes them).
//
// Elements have no type feedback: each array receiver is checked at the
// entry to be a fast array (OpArrayFastOK, false for typed arrays, which
// run the generic version), its count and element pointer read once
// there (EElemValues separates the element values an in-bounds store
// writes from the storage). An element load is an int32 load behind an
// in-loop tag check (OpElemIsI32, OpLoadElemI32) when integer code uses
// it, a number load (OpLoadElemNum) behind the array's aot_num_elems bit
// at the entry when arithmetic uses it, else a dup'd plain load; a store
// clears aot_num_elems unless the value is a number, exactly as
// baseline. A loop with number loads stores only numbers. Once a load's
// tag check has deopted (SlowPCs) on an array, a load of it that
// arithmetic uses checks tolerantly (OpElemIsI32 with Aux 1): a float64
// element holding an int32 other than -0 is rewritten in place as that
// int32 and passes (Tier 1.5's loops store such doubles: Crypto's digit
// arrays fill with them), and a load only bitwise ops use is a number
// load instead.
//
// LICM moves pure values and loads whose categories the loop does not
// write to the entry; a guard whose condition is loop-invariant and
// that dominates every latch becomes an entry check. With a trip test
// (an int32 induction variable stepping by ±1 against an invariant
// bound, which alone leads into the loop body), the bounds checks of
// accesses at the variable plus constants become one entry range check
// per array (OpLoopRangeOK), the variable's overflow checks become entry
// checks, the steps of the other induction variables a range check
// covers need none (in an iteration the trip test admits, the variable
// indexes a fast array, whose count is below 2^29, and steps by less
// than 2^7), and a countdown fill (stores at every index below the start,
// as bnpDLShiftTo and arrays built backwards do) pre-extends its array
// first (OpArrayPreExtend, the same 4096-element cap and append loop as
// baseline's loopver_bce). LoopOptions.HoistClobbered, NoOverflowCheck,
// StepsUnranged and NoZeroCheck are the mutations the aot tests prove
// they catch.
//
// Loops have no per-loop feedback yet (LoopOptions.Feedback is unset):
// a loop whose entry checks keep failing runs its generic version
// without counting.
//
// # Not yet
//
// Tag checks on arithmetic operands outside loops, which need operand
// type feedback the inline caches do not record; typed array versions;
// versioning of outer loops; escape analysis (M4d).
package opt
