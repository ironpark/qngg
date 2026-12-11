// Package opt holds the MIR passes between the builder and the RC pass
// (docs/mir-plan.md §5): for O0, the type propagation of step 4
// (InferTypes), which narrows the TypeSets the RC pass and the lowering
// rely on; for O2 (M4a), speculation from inline cache feedback
// (Speculate), global value numbering with guard elimination (GVN) and
// DCE.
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
// baseline versions a loop (baseline.HasVersionedLoops; M4c). Of the
// rest, O2 takes a function only when it gains over Tier 1 by Tier 1.5's
// measure: GVN removed a guard or load, two constant global reads, two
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
// # Not yet
//
// int32 representation selection (checked int32 arithmetic and loop
// counters kept unboxed) and tag checks on arithmetic operands, which
// need operand type feedback the inline caches do not record. Inlining
// (M4b), loop optimizations (M4c) and escape analysis (M4d) are later
// milestones.
package opt
