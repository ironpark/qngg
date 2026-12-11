// Package codegen lowers MIR to WebAssembly: MIR O0, the M2 replacement
// of baseline's Tier 1 code generator (docs/mir-plan.md).
//
// # Input and ABI
//
// Compile takes a Finalize'd function after the RC pass, that is with the
// explicit Dup and Free ops of the ownership contract (op table: a
// consumed operand belongs to the op after it runs, a ResOwned result to
// the code using it), and emits one function of the JSAOTFunc ABI
//
//	(ctx i32, funcObj i64, this i64, argc i32, argv i32, icData i32) -> i64
//
// into the module baseline is filling, using baseline's runtime helpers
// (rtabi) with their argument and ownership conventions. Where a helper's
// ownership differs from the op table's (a helper that borrows an operand
// the table says is consumed, or the reverse), lower.go reconciles the two
// around the call (prep/post), so the RC pass only ever sees the table.
// The frame (sf.arg_buf, var_refs, cur_pc) and var refs are those
// baseline uses: the dispatcher sets up the frame, cur_pc is stored before
// each op that observes frames (FObservesFrames), closure var refs live in
// locals (16 or fewer) or a spill array on the C stack.
//
// # Exceptions
//
// A throwing op not covered by a try branches to an exit: a block that
// frees the owned values the Unwind interface names for the op and
// returns JS_EXCEPTION. The exits of a function form a trie of nested
// Wasm blocks keyed by the values to free, most frequently freed values
// nearest the root, so exits sharing a suffix share their frees (the
// implicit-throw cleanup chain). Unwind is an interface so that the RC
// pass (mir/rc) can supply the sets it computes; OwnershipUnwind derives
// them from the Dup/Free ops by forward dataflow, which is what is used
// while no other implementation is given.
//
// An op ending in TermTry branches on an exception to its landing pad. A
// pad is lowered as a unit: first its IteratorCloseThrow ops and their
// constants (iterator_close with the exception still pending), then, for
// a pad that catches, catch_exception, which returns JS_EXCEPTION for an
// uncatchable exception (interrupts, out of memory); that goes to the
// exit with the pad's unwind set. A pad ending in a throw rethrows: it
// skips its Free ops and leaves by the exit, whose set covers them.
// TermThrow calls JS_Throw (or throw_error) and leaves by its exit.
//
// # Back end
//
// Out of SSA: phi operands are copied on the edges with parallel moves
// (moves.go, adapted from ir), sequentialized per value class through a
// scratch local; edges with moves into a block with several predecessors
// get their moves in the predecessor's arm (critical edges are split by
// the structurizer, not in the MIR). Values get Wasm locals by greedy
// coloring of the SSA interference graph in dominator-tree preorder
// (linear-scan-like, using block liveness), with phi coalescing; this
// interference is chordal, so it is optimal per class. Constants that
// own no reference (ints, floats, undefined, ...) are rematerialized at
// each use and take no local. Projections take their locals with their
// op, so frees scheduled between the op and its Proj cannot clobber them.
//
// Control flow is structured as "Beyond Relooper" (Ramsey 2022, as in
// wasmgen/structure.go): blocks are placed in reverse postorder, each
// block's dominator-tree children with several forward predecessors
// become Wasm blocks it ends, loop headers become loops. Irreducible
// control flow does not occur (the builder rejects it).
//
// Loop headers start with InterruptPoll, lowered as baseline's interrupt
// countdown (a counter stepping 64 per iteration, js_aot_interrupt when it
// runs out); the prologue checks the stack (StackCheck). Functions are
// limited as baseline's are (45,000 locals; locals x control constructs
// below 1<<24): a larger one is rejected with ErrTooLarge and goes to
// baseline.
//
// # Inline caches and speculation
//
// IC ops call the IC slow-path helpers with &b->aot_ic[site], so the
// feedback Tier 1.5 reads is recorded exactly as baseline records it, at
// the same site indices (the builder numbers sites as baseline's
// assignICSites does). Calls record their call IC and the function counts
// down the speculation budget (spec budget check in the prologue, poll
// acceleration in loops) as baseline does, so a function compiled by MIR
// stays eligible for Tier 1.5, which recompiles it from bytecode with
// baseline. One divergence: NewObject ignores the object-literal IC (no
// helper takes it at O0), so literal sites gather no shape feedback.
//
// No inline fast paths are emitted at O0 (property and arithmetic fast
// paths are M5's): every op that is not a constant, a move, a Dup or a
// Free, a branch or a tag test is a helper call.
//
// # Not supported
//
// CheckTag and Deopt (speculation, M3) are rejected with ErrUnsupported,
// as is NewTarget when the runtime has no new_target slot. A rejected
// function is compiled by baseline.
package codegen
