// Package opt holds the MIR passes between the builder and the RC pass
// (docs/mir-plan.md §5): for O0, the type propagation of step 4
// (InferTypes), which narrows the TypeSets the RC pass and the lowering
// rely on.
package opt
