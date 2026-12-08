package qjsbc

import "testing"

func TestDecodeFunctionDetachedClosure(t *testing.T) {
	t.Parallel()

	// Root function capturing a local, arg, and outer closure ref from an
	// enclosing function not present in the serialized image, plus a nested
	// child function that captures root's closure var 0.
	child := fnSpec{
		stack:   1,
		closure: []closureVarSpec{{varIdx: 0, flags: uint32(ClosureRef)}},
		code:    wire{byte(OpReturnUndef)},
	}
	root := fnSpec{
		args:  1,
		vars:  1,
		stack: 1,
		closure: []closureVarSpec{
			{varIdx: 3, flags: uint32(ClosureLocal)},
			{varIdx: 2, flags: uint32(ClosureArg)},
			{varIdx: 5, flags: uint32(ClosureRef)},
			{varIdx: 0, flags: uint32(ClosureGlobalRef)},
		},
		cpool: []wire{child.encode()},
		code:  wire{byte(OpReturnUndef)},
	}

	raw := image(noAtoms, root.encode())

	// Standard Decode rejects closure vars on a script root.
	if _, err := Decode(raw, Limits{}); err == nil {
		t.Fatalf("Decode accepted closure vars on script root, want error")
	}

	// DecodeFunction accepts the detached root and validates its nested child.
	file, err := DecodeFunction(raw, Limits{})
	if err != nil {
		t.Fatalf("DecodeFunction: %v", err)
	}

	if got := len(file.Funcs()); got != 2 {
		t.Fatalf("len(file.Funcs()) = %d, want 2", got)
	}

	if got := len(file.Root.ClosureVars); got != 4 {
		t.Fatalf("len(Root.ClosureVars) = %d, want 4", got)
	}

	// Nested child with out-of-range closure index must still be rejected.
	badChild := fnSpec{
		stack:   1,
		closure: []closureVarSpec{{varIdx: 99, flags: uint32(ClosureRef)}},
		code:    wire{byte(OpReturnUndef)},
	}
	badRoot := root
	badRoot.cpool = []wire{badChild.encode()}

	if _, err := DecodeFunction(image(noAtoms, badRoot.encode()), Limits{}); err == nil {
		t.Fatalf("DecodeFunction accepted out-of-range closure var in nested child")
	}

	// Eval-only closure types (ClosureGlobalDecl / ClosureGlobal) must still be rejected.
	evalClosureRoot := fnSpec{
		stack:   1,
		closure: []closureVarSpec{{varIdx: 0, flags: uint32(ClosureGlobalDecl)}},
		code:    wire{byte(OpReturnUndef)},
	}

	if _, err := DecodeFunction(image(noAtoms, evalClosureRoot.encode()), Limits{}); err == nil {
		t.Fatalf("DecodeFunction accepted ClosureGlobalDecl on detached root")
	}

	// ES module root is rejected by DecodeFunction.
	rt := newTestRuntime(t)
	modBC := compileModule(t, rt, "export const x = 1;")

	if _, err := DecodeFunction(modBC, Limits{}); err == nil {
		t.Fatalf("DecodeFunction accepted ES module bytecode, want error")
	}
}
