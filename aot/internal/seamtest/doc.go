// Package seamtest holds cross-package tests of the compiler pipeline seam:
// JavaScript → qngg bytecode → qjsbc.Decode → unit.Compile → wasmgen.Emit →
// Wasmtime, executed against the irinterp reference interpreter on the same
// IR. The middle end and the back end are each tested against irinterp in
// their own packages; these tests check that what one produces, the other
// accepts and lowers faithfully.
package seamtest
