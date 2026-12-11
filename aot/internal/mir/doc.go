// Package mir is the optimizing IR of docs/mir-plan.md: SSA values with
// use lists, an op table that carries every op's signature, effects and
// ownership, frame states for deopt and exception edges, the CFG analyses
// (Finalize, dominators, loops, liveness), a printer, a pass manager and
// Verify (plan §4). Package mir/build translates bytecode into it.
//
// # Decisions where the plan was silent or had to give
//
// These refine docs/mir-plan.md (D1-D10, §4) for M2a; each is enforced by
// Verify or by the builder's tests.
//
// Frame states. Every op that may throw or deopt carries the state at its
// instruction's start (plan §4.1 asks for states on throwing ops only in
// try regions; the task asked for every boundary that could throw, and a
// throwing op outside a try region still observes the frame for cur_pc
// and backtraces). Loop headers start with an InterruptPoll that carries
// the state of the header's first instruction. The builder makes states
// only at those boundaries, not at every instruction (plan §4.3): other
// boundaries have no user. A state is shared by the ops of one cloned
// instruction, so (CopyID, PC) identifies a ResumeAt state; the corpus
// has no two states with the same pair.
//
// Slot kinds. Besides Value, Const, Dead, Virtual and InVarRef (§4.3),
// SlotCatchOffset is a JS_TAG_CATCH_OFFSET marker (Aux = the handler's
// pc, 0 for a for-of iterator frame) and SlotRetPC a finally block's
// return address (Aux = the pc OP_ret returns to; the slot is where the
// gosub's placeholder push put it, per M0's finding). Neither is an SSA
// value: the builder tracks them as sentinels that must never become
// operands, and Verify only allows them in stack slots. Dead slots come
// from baseline's deopt liveness (deopt_stress.go deoptLiveVars), with
// init_ctor added to the instructions that make every argument live
// (it passes the frame's arguments to the parent constructor).
//
// Entry. The entry block holds the parameters (This is the raw this
// argument: a sloppy function's push_this is a ToThis op each time, as in
// the interpreter, so the This slot of states is the parameter), the stack
// check and an InitLocalRef per captured argument or variable, which
// creates its var_ref eagerly as baseline does. Their state is the Entry
// state: before the var_refs exist, so captured slots hold their initial
// values. The entry block has no predecessors; the first bytecode block
// follows it.
//
// Copy ids. CopyID is the interned finally return stack ((return pc, slot)
// pairs) of the gosub clone a state belongs to, 0 outside finally blocks:
// what distinguishes the clones of one pc when resuming.
//
// Exceptions (D3). An op that may throw a catchable exception while any
// catch marker is on the stack (a try block or a for-of loop) ends its
// block with TermTry{Normal, Pad}; a throw instruction there is a
// TermThrow with the pad as its single successor. The pad is a landing
// pad of that one site: it starts with Catch, closes the iterators of the
// for-of frames above the innermost try block (IteratorCloseThrow,
// innermost first), then jumps to the bytecode handler block with the
// exception in the catch marker's slot (a phi there), or rethrows with a
// TermThrow that carries no state when no try block encloses the site.
// Results of the trying op are defined only on the normal edge, so the
// handler sees the frame before the instruction. for_of_next retires its
// own iterator on an exception (the interpreter stores undefined there),
// so its pad closes undefined in its place. iterator_close pops its frame
// before closing: its state is ResumeAfter (the stack after the pops,
// continue after the instruction), and its exceptions only see the
// frames below. Handler blocks no pad reaches are dropped with their IC
// sites (Func.ICCount still counts them). Uncatchable exceptions
// (InterruptPoll, FUncatchable) never take pads.
//
// Checkpoints (§4.3). Verify checks the checkpoint invariant for guards
// (MayDeopt ops and TermDeopt) only: the states of ops that can only throw
// are never resumed at. O0 has no guards, so the check has nothing to do
// yet; the builder's corpus test checks the stronger property that no
// state follows an observable write of its own instruction, so O0 states
// can serve as guard states. §4.4 rule 4 (no reuse of guard facts across
// MayRunJS) waits for the first heap-fact guards.
//
// Calls. A tail call becomes TermTailCall outside try blocks and for-of
// loops; inside them it is a Call and a Return, since the frames must see
// the callee's exceptions. InitCtor (init_ctor) passes the frame's
// arguments to the parent constructor implicitly, like the interpreter;
// M2b lowers it with the function's argc/argv.
//
// Ops. Multi-result instructions are one effectful op whose extra results
// are read with Proj (for_in_next, for_of_start, for_of_next,
// define_class, post_inc/post_dec). Each instruction emits at most one op
// that may throw. Object literals stay unfused (NewObject and DefineField),
// but a literal baseline fuses keeps its aot_ic index on the NewObject so
// the site numbering stays baseline's (SiteObjectLiteral). MIR does not
// carry the fused literal's property slot numbers or baseline's call
// pairing (which global or field lookup feeds which call): M2b recomputes
// them where it needs them, as feedback readers do from the IC layout.
// Site kinds are
// rtabi's, plus SiteGetLength and SiteObjectLiteral, which rtabi does not
// classify.
//
// Ownership (M2b-1). OpInfo.Own and ResOwn mirror the runtime helper an op
// lowers to, on every exit (see Own). M2a's entries defaulted to Borrow;
// checked against aot_rt_ops.c and aot_rt_ctor.c, these became Consume:
// binary, compare, stricteq, unary, postincdec, typeof, topropkey,
// toobject, in, instanceof, delete, privatein, getsuper, regexp,
// forinstart, forofstart, apply, call, callmethod and construct (every
// operand: callee, this or new_target, arguments; qjs_rt_call*,
// qjs_rt_call_ctor, qjs_rt_apply free them all), getprivatefield and
// putprivatefield (all operands), addbrand (both), putfield's and
// putelem's receiver and key (qjs_rt_put_field_ic and qjs_rt_put_array_el
// free them), getelem's key, topropkey2's key, append's iterable (its
// position is an int the helper overwrites), setproto's prototype,
// definemethodcomputed's key, defineprivatefield's symbol and defineclass's
// parent (js_op_define_class frees it on both paths). The constants are
// ResBorrowFrame instead of ResOwned: a constant pool entry lives as long
// as the function object and an atom's string as long as the runtime, so
// a constant is never freed and only a consuming use dups it. The Pure
// ops that cannot throw (tobool, lnot, typetest) keep Borrow; their
// lowering dups on a path that reaches a consuming helper. Package
// mir/rc inserts Dup and Free from this table and checks the result.
//
// M2c made the ops with inline fast paths borrow what the fast path only
// reads: compare, stricteq and instanceof (all operands), getelem (both),
// putelem's receiver and key and putfield's receiver; their slow paths
// dup the operands the helper consumes (codegen's prep), so the cost of
// the helper's convention moved from every execution to the slow one.
// The table gained getsupervalue, putsupervalue (consuming, as their
// helpers) and copydataproperties (borrowing).
//
// Rejections. As baseline: generators, async functions, with, eval and
// the other opcodes baseline does not lower, its size limits, and the
// stack uses its CFG analysis rejects (reason "cfg", for example an
// iterator_close its catch-stack model does not match). Baseline's limit
// on the size of its emitted Wasm (locals times control constructs,
// maxBaselineSSACost) is a code generation limit: MIR builds those
// functions (two in the corpus) and M2b must impose its own. Beyond
// baseline:
// sloppy-mode mapped arguments objects unless build.Options.MappedArguments
// is set (the arguments object aliases the arguments, which the bytecode
// then captures: O0 sets it, a pipeline that resumes frames in the
// interpreter must not), the opcodes the builder does not translate yet
// (make_*_ref, get/put_ref_value, define_class_computed,
// iterator_next/call/get_value_done), irreducible control flow and
// backward catch edges, and functions whose liveness or frame states
// would be too large.
package mir
