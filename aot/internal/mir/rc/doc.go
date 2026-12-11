// Package rc is the reference-counting pass of MIR (docs/mir-plan.md D4,
// §5 step 11): Insert puts the Dup and Free ops into a function, Perceus
// style (liveness-based: a reference is released at its last use, and
// consumed for free there), and returns the exit annotations the code
// generator needs; VerifyOwnership checks the result independently.
//
// # Ownership model
//
// The op table (mir.OpInfo.Own, ResOwn) says how each op treats each
// operand on every exit, normal or exceptional, and what its result is;
// it mirrors the runtime helpers (see mir.Own and the M2b-1 paragraph of
// package mir's documentation for the entries this milestone corrected).
// On top of it:
//
//   - Tracked values. Only Tagged values whose TypeSet has a refcounted
//     member (RCTypes: string, symbol, bigint, object) are tracked; the
//     rest need no Dup or Free however they are used. Types are upper
//     bounds, so this is sound; an untracked phi with a tracked operand
//     is rejected.
//   - Kinds (KindOf). Owned results (ResOwned, phis, projections, Catch,
//     Dup) hold one reference. Parameters, this, new_target and the
//     function object are borrowed from the caller for the whole call:
//     qjs_aot_dispatch passes argv, this_obj and func_obj as JSValueConst
//     and the AOT entry points keep the JS_CallInternal convention, which
//     is why baseline's read-only arguments (argReadOnly) and borrowed
//     this are never dup'd or freed; MIR has no argument slots to own (a
//     put_arg is an SSA definition), so every parameter is borrowed and
//     the function never frees one. Constants are borrowed from the
//     function too (constant pool entries live as long as the function
//     object). LoadLocalRef and LoadClosure borrow from a var_ref.
//     CheckInit and CheckTag return an alias of their operand: the same
//     reference, whose holder is the alias's root.
//   - Uses. Operands; phi operands, consumed on their edge; the operands
//     of Return, Throw and TailCall, all consumed (qjs_rt_throw and the
//     call helpers take them; a tail call has no later point to release
//     them at); frame-state slots, which borrow the value at the op
//     carrying the state (plan D4: they extend liveness, and a deopt
//     there dups them). A projection's operand names the op whose result
//     it reads and is no use; each refcounted extra result has exactly one
//     projection, placed with the op's (Insert adds a missing one, which
//     DCE may have removed: the helper still returned the reference).
//   - Aliases. Using an alias needs its holder held. Consuming an alias
//     consumes the holder's reference (the bits are the same), so a
//     CheckInit result consumed at the last use of its checked value
//     costs nothing.
//   - Heap borrows (plan D4). A value borrowed from a var_ref is valid
//     from its definition until the first op that writes a category it
//     reads or may run JavaScript (Clobbers), in its block and blocks that
//     continue it over an edge into a single-predecessor block; the
//     clobbering op itself may not borrow it (a getter could reassign the
//     variable and free the receiver mid-call). Insert keeps every use
//     inside the window: a use past it (after the clobber, a borrowed
//     operand of the clobber, a phi operand, a use in another block, a
//     state of a later op) is renamed to a Dup taken just before the
//     window ends, which is owned from then on.
//
// # Insertion
//
// After the heap promotion, Insert computes the liveness of the owned
// values over the uses above (an alias's use is its holder's) and walks
// each block forward:
//
//   - Before an op, each Consume operand gets a reference: the holder's
//     own if this is its last use and the op does not also borrow it (a
//     move), else a new Dup of the operand; a borrowed operand that is
//     consumed is always dup'd. Borrowing operands need nothing.
//   - After an op (after the projections that follow it), the holders it
//     used for the last time without consuming them are freed, and so is
//     its result if nothing uses it.
//   - The trying op of a TermTry block stays last: what dies at it is
//     freed on its edges, at the start of the normal successor (after the
//     op's projections) and in the landing pad after its Catch (mir.Verify
//     allows Dup and Free there).
//   - On each edge, a phi operand moves the reference it names when the
//     successor does not need it and no other phi took it, else it gets a
//     Dup; what the predecessor holds and the successor does not need is
//     freed. The code goes at the end of a predecessor with one successor,
//     at the start of a successor with one predecessor and no phis, or in
//     a new block that splits the (critical) edge.
//   - A return frees whatever is still held before it.
//
// By construction no Dup and Free cancel: a Dup is only made for a
// consume of a value still needed afterwards (or borrowed), a Free only
// where a held value dies without being consumed, so values only passed
// to borrowing operands are never dup'd and a consume at a last use is a
// move. Insert still removes a Dup whose only use is a Free (Stats
// counts none over the corpus). The result is Finalize'd.
//
// # Exits
//
// Outside try regions an op that may throw leaves the function
// implicitly; inside them, uncatchable exceptions (interrupts) still do,
// from the op or from the landing pad's Catch. Result.UnwindSet gives,
// for every op that may throw (and every Catch), the owned values held at
// that exit: what the frame holds before the op minus its Consume
// operands (the helpers free them on error too). TermUnwindSet does the
// same for a throw without a landing pad (after the thrown value is
// taken) and a tail call (released before the call). The lists are
// ordered latest definition first, so the code generator can build one
// cleanup chain per function and enter it at different points (baseline's
// waterfall, plan §7).
//
// Deopt exits (plan §6.1) are not taken in O0 but the deopt stress mode
// (mir.DeoptStressPass) and O2 take them at frame states: DeoptExitAt and TermDeoptExit
// say, for the state of an op or terminator, which slots take the frame's
// reference (Move: the first slot naming a held value) and which are
// dup'd into the spill buffer (borrowed values, constants, repeated
// values), and which held values no slot names (Free). The exit is taken
// just before the op, after the Dups Insert placed before it.
//
// # Verification
//
// VerifyOwnership is an abstract interpretation of the final function
// that tracks the held references and valid heap borrows forward; it
// computes no liveness and shares with Insert only the reading of the op
// table (own.go). See its documentation for the checks.
package rc
