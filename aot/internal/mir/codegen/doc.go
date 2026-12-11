// Package codegen lowers MIR to WebAssembly: MIR O0, the M2 replacement
// of baseline's Tier 1 code generator (docs/mir-plan.md).
//
// # Input and ABI
//
// Compile takes a Finalize'd function after the RC pass (mir/rc.Insert),
// with the explicit Dup and Free ops of the ownership contract (op table:
// a Consume operand belongs to the op, which its helper frees on every
// exit; a ResOwned result to the code using it; constants, parameters,
// this, new_target and the function object are borrowed and never freed),
// and the RC pass's exit annotations (Input.Unwind, implemented by
// *rc.Result). It emits one function of the JSAOTFunc ABI
//
//	(ctx i32, funcObj i64, this i64, argc i32, argv i32, icData i32) -> i64
//
// into the module baseline is filling, using baseline's runtime helpers
// (rtabi) with their argument and ownership conventions. Where a helper
// still differs from the op table (the Pure ops that cannot throw borrow
// their operand but reach consuming helpers), lower.go reconciles the two
// around the call (prep/post), mechanically from a consume mask per
// helper. Constants are borrowed: a constant pool entry is loaded as is,
// the empty string's reference is dropped at once (its atom holds it).
// The frame (sf.arg_buf, var_refs, cur_pc) and var refs are those
// baseline uses: the dispatcher sets up the frame, cur_pc is stored before
// each op that observes frames (FObservesFrames), closure var refs live in
// locals (16 or fewer) or a spill array on the C stack.
//
// # Exceptions
//
// A throwing op not covered by a try branches to an exit: a block that
// frees the values of the op's UnwindSet and returns JS_EXCEPTION. The
// exits of a function form a trie of nested Wasm blocks keyed by the
// locals to free, most frequently freed nearest the root, so exits
// sharing a suffix share their frees (the implicit-throw cleanup chain,
// baseline's waterfall). A TermThrow without a landing pad frees its
// TermUnwindSet on its exit; a TermTailCall frees it before the call, and
// the call's exit frees nothing.
//
// An op ending in TermTry branches on an exception to its landing pad.
// The RC pass puts Dups and Frees right after the pad's Catch; the code
// generator runs the pad's ops in order with the exception still pending
// (iterator_close(ctx, it, 1) for each IteratorCloseThrow needs that),
// except the ops reading the Catch value. Then a pad that rethrows
// branches to its exit (TermUnwindSet) with the exception still pending
// (a pad rethrowing into another pad does not occur and is rejected); a
// pad entering a handler calls
// catch_exception, which returns JS_EXCEPTION for an uncatchable
// exception (interrupts, out of memory): that exit frees the Catch's
// UnwindSet as updated by the ops already run (padExit). Otherwise the
// Catch value is set and the remaining ops run.
//
// # Back end
//
// Out of SSA: phi operands are copied on the edges with parallel moves
// (moves.go, adapted from ir), sequentialized per value class through a
// scratch local. A conditional branch's moves go in the arm of its if, so
// a critical edge is split in the emitted code only (the RC pass splits
// in the MIR the edges it puts Dups and Frees on). Values get Wasm locals by greedy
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
// Free, a branch or a tag test is a helper call. The one exception is the
// call: Call, CallMethod and TailCall first try baseline's direct AOT ->
// AOT call (wasmmod's $call0..$call3 and $callN helpers, which borrow
// their operands and decline with JS_UNINITIALIZED), then qjs_rt_call*.
// This is needed for behavior, not only speed: JS_CallInternal polls
// interrupts and resets ctx->interrupt_counter on every call, so with all
// calls through qjs_rt_call* a loop that calls never reaches its own poll
// and its Tier 1.5 acceleration (baseline's
// tier15_loop_spec_acceleration test).
//
// # Not supported
//
// CheckTag and Deopt (speculation, M3) are rejected with ErrUnsupported,
// as is NewTarget when the runtime has no new_target slot. A rejected
// function is compiled by baseline.
package codegen
