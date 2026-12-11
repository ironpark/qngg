// Package mir is the optimizing IR of docs/mir-plan.md: SSA values with
// use lists, an op table that carries every op's signature, effects and
// ownership, frame states for deopt and exception edges, the CFG analyses
// (Finalize, dominators, loops, liveness), a printer, a pass manager and
// Verify (plan §4).
package mir
