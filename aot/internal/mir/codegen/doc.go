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
// With Input.Fast, the same function is emitted as baseline's fast-ABI
// entry instead (O2 code that its batch calls directly, spec_call_fast.go):
// the arguments are parameters, the function polls interrupts, checks the
// stack and makes its frame lazily itself, and its deopt exit resumes
// nested.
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
// baseline. A fused object literal (the builder marks its NewObject with
// the literal's site and each DefineField with its slot) is created by
// qjs_rt_new_lit_obj with its final shape, cached through the site, and
// its fields are stored into their slots, as baseline does.
//
// # Inline fast paths (M2c)
//
// The fast paths are baseline's, read from the same runtime state and
// falling back to the same helpers (fast.go, fast_arith.go, fast_ic.go,
// fast_array.go):
//
//   - Arithmetic, bitwise, comparisons, increments and ToBool on int32
//     and float64 operands, with baseline's results (int32 overflow to
//     float64, -0, NaN, js_number normalization of quotients, the < 2^52
//     float to int32 conversion of bitwise operands). A comparison whose
//     only use is the ToBool after it leaves the truth value in a local.
//     Types from opt.InferTypes drop the tag checks they make redundant.
//   - Property caches: GetField, GetLength, PutField and the global
//     variable ops read the 4-way aot_ic entries (own and prototype data
//     properties, String.prototype for primitive strings, the global
//     objects with their TDZ check), and Instanceof reads its constructor's
//     prototype through its cache and walks the chain inline; the helpers
//     fill the caches on a miss, so feedback stays baseline's.
//   - Elements (EnableArrayFastPath): dense JS_CLASS_ARRAY reads and in
//     bounds writes inline, appends and typed arrays through the module's
//     $arr_append, $ta_get and $ta_put, array and string lengths inline. A
//     store that may not be a number clears aot_num_elems first.
//
// Calls first try baseline's direct AOT -> AOT call (wasmmod's
// $call0..$call3 and $callN helpers, which borrow their operands and
// decline with JS_UNINITIALIZED), then qjs_rt_call*. This is needed for
// behavior, not only speed: JS_CallInternal polls interrupts and resets
// ctx->interrupt_counter on every call, so with all calls through
// qjs_rt_call* a loop that calls never reaches its own poll and its Tier
// 1.5 acceleration (baseline's tier15_loop_spec_acceleration test).
//
// A frame operand duplicated just for a direct call can stay borrowed
// until the helper declines. Only the slow path takes a new reference.
//
// O0 and O2 share the fast loop operations, including array range checks,
// int32 arithmetic and exactness tests. O0's misses branch to the generic
// version in the same function (opt.LoopOptions.RestartOnMiss).
//
// # Deopt exits
//
// Guards (CheckTag, DeoptIf, TermDeopt) leave the code at their frame
// state through an inline exit that spills the state into a packed buffer
// and branches to one shared exit per function, which calls
// qjs_rt_deopt_resume (deopt.go has the layout and the measurements
// behind the encoding). The helper returns the call's result, or, when the
// function was entered by qjs_aot_dispatch, a sentinel with which the
// calling JS_CallInternal resumes the call in its own frame; the function
// returns either unchanged. A function entered by a direct AOT call
// ($call0..$callN, which bypass JS_CallInternal) resumes nested under the
// helper instead, and its caller gets the result as from any call. Only
// states of non-inlined frames without virtual objects, resumed at their
// instruction, are supported: the RC pass's exits (rc.Result) give the
// slots' ownership.
//
// # Not supported
//
// Guards whose state is inlined, has virtual objects or resumes after its
// instruction are rejected with ErrUnsupported (O2), as is NewTarget when
// the runtime has no new_target slot. A rejected function is compiled by
// baseline.
package codegen
