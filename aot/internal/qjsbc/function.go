package qjsbc

// funcScope says where a function bytecode object sits in the file, which
// decides the closure-variable types it may hold.
type funcScope uint8

const (
	scopeNested   funcScope = iota // constant-pool entry of another function
	scopeScript                    // root of a script
	scopeModule                    // body of a module
	scopeDetached                  // standalone serialized function bytecode (e.g. hot closure on tier-up)
)

// Function flag bits (JS_WriteFunctionTag, bc_set_flags order).
const (
	funcHasPrototype     = 1 << 0
	funcSimpleParams     = 1 << 1
	funcDerivedCtor      = 1 << 2
	funcNeedHomeObject   = 1 << 3
	funcKindShift        = 4 // 2 bits
	funcNewTargetAllowed = 1 << 6
	funcSuperCallAllowed = 1 << 7
	funcSuperAllowed     = 1 << 8
	funcArgumentsAllowed = 1 << 9
	funcBacktraceBarrier = 1 << 10
	funcHasDebug         = 1 << 11
	funcKnownFlags       = 1<<12 - 1
)

// funcHeader holds the wire fields of a function that size what follows.
type funcHeader struct {
	closureVarCount int
	cpoolCount      int
	codeLen         uint32
	localCount      int
	hasDebug        bool
}

// Minimum wire sizes of repeated records, used to reject counts the
// remaining input cannot hold before allocating for them.
const (
	minVarDefWire     = 4 // atom, scope_level, scope_next, flags
	minClosureVarWire = 3 // atom, var_idx, flags
)

// readFunction decodes a BC_TAG_FUNCTION_BYTECODE object (its tag has been
// read). parent is the function whose constant pool holds it (nil for the
// root).
func (r *reader) readFunction(parent *Func, scope funcScope) (*Func, error) {
	if err := r.enter(); err != nil {
		return nil, err
	}
	defer r.leave()

	if r.nfuncs >= r.lim.MaxFunctions {
		return nil, r.malformedLimit("function count exceeds the limit of %d", r.lim.MaxFunctions)
	}

	r.nfuncs++

	f := &Func{}
	r.file.funcs = append(r.file.funcs, f)

	h, err := r.readFuncHeader(f)
	if err != nil {
		return nil, err
	}

	if err := r.readVarDefs(f, h.localCount); err != nil {
		return nil, err
	}

	if err := r.readClosureVars(f, h.closureVarCount, parent, scope); err != nil {
		return nil, err
	}

	if err := r.addObjects(h.cpoolCount); err != nil {
		return nil, err
	}

	if h.cpoolCount > 0 {
		f.CPool = make([]Const, h.cpoolCount)
		for i := range f.CPool {
			if f.CPool[i], err = r.readConst(f); err != nil {
				return nil, err
			}
		}
	}

	codeStart := r.pos

	code, err := r.bytes(h.codeLen, "bytecode")
	if err != nil {
		return nil, err
	}

	if f.Insts, err = r.decodeInsts(f, code, codeStart); err != nil {
		return nil, err
	}

	if h.hasDebug {
		if err := r.readDebugInfo(f); err != nil {
			return nil, err
		}
	}

	return f, nil
}

// readFuncHeader decodes the flags, name and counts of a function.
func (r *reader) readFuncHeader(f *Func) (funcHeader, error) {
	var h funcHeader

	start := r.pos

	flags, err := r.u16("function flags")
	if err != nil {
		return h, err
	}

	if flags&^funcKnownFlags != 0 {
		return h, r.errAt(start, ErrMalformed, "unknown function flags %#x", flags)
	}

	f.HasPrototype = flags&funcHasPrototype != 0
	f.HasSimpleParams = flags&funcSimpleParams != 0
	f.IsDerivedCtor = flags&funcDerivedCtor != 0
	f.NeedHomeObject = flags&funcNeedHomeObject != 0
	f.Kind = FuncKind(flags>>funcKindShift) & 3
	f.NewTargetAllowed = flags&funcNewTargetAllowed != 0
	f.SuperCallAllowed = flags&funcSuperCallAllowed != 0
	f.SuperAllowed = flags&funcSuperAllowed != 0
	f.ArgumentsAllowed = flags&funcArgumentsAllowed != 0
	h.hasDebug = flags&funcHasDebug != 0

	start = r.pos

	strict, err := r.u8("strict flag")
	if err != nil {
		return h, err
	}

	if strict > 1 {
		return h, r.errAt(start, ErrMalformed, "strict flag %d is not 0 or 1", strict)
	}

	f.Strict = strict == 1

	if f.Name, err = r.atom("function name"); err != nil {
		return h, err
	}

	for _, fld := range []struct {
		p    *int
		name string
	}{
		{&f.ArgCount, "arg_count"},
		{&f.VarCount, "var_count"},
		{&f.DefinedArgCount, "defined_arg_count"},
		{&f.StackSize, "stack_size"},
		{&f.VarRefCount, "var_ref_count"},
		{&h.closureVarCount, "closure_var_count"},
	} {
		if *fld.p, err = r.leb16(fld.name); err != nil {
			return h, err
		}
	}

	if h.cpoolCount, err = r.count(1, r.objectBudget(), "cpool_count"); err != nil {
		return h, err
	}

	start = r.pos

	if h.codeLen, err = r.uleb32("byte_code_len"); err != nil {
		return h, err
	}

	if uint64(h.codeLen) > uint64(r.remaining()) {
		return h, r.errAt(start, ErrMalformed, "byte_code_len %d exceeds the remaining input", h.codeLen)
	}

	start = r.pos

	local, err := r.uleb32("local_count")
	if err != nil {
		return h, err
	}

	if local != 0 && uint64(local) != uint64(f.ArgCount+f.VarCount) {
		return h, r.errAt(start, ErrMalformed, "local_count %d is neither 0 nor arg_count+var_count %d",
			local, f.ArgCount+f.VarCount)
	}

	if err := r.checkCount(start, uint64(local), minVarDefWire, f.ArgCount+f.VarCount, "local_count"); err != nil {
		return h, err
	}

	h.localCount = int(local)

	return h, nil
}

// VarDef flag bits (JS_WriteFunctionTag).
const (
	varDefKindMask  = 0x0F
	varDefConst     = 1 << 4
	varDefLexical   = 1 << 5
	varDefCaptured  = 1 << 6
	varDefKnownBits = 1<<7 - 1
)

func (r *reader) readVarDefs(f *Func, n int) error {
	if n == 0 {
		return nil
	}

	f.VarDefs = make([]VarDef, n)

	for i := range f.VarDefs {
		vd := &f.VarDefs[i]

		var err error
		if vd.Name, err = r.atom("variable name"); err != nil {
			return err
		}

		if vd.ScopeLevel, err = r.lebNonNeg("scope_level"); err != nil {
			return err
		}

		start := r.pos

		next, err := r.lebInt("scope_next")
		if err != nil {
			return err
		}

		// The wire holds scope_next+1. For a local, scope_next is the
		// index of the next local of the enclosing scope chain, -1 at its
		// end, or ARG_SCOPE_END (-2) at the end of the parameter scope.
		// Arguments belong to no chain and are always written with
		// scope_level 0 and scope_next 0 (add_arg zeroes them). ScopeNext
		// is reported as an index into VarDefs, -1 for either chain end.
		scopeNext := int(next) - 1
		if i < f.ArgCount && (vd.ScopeLevel != 0 || scopeNext != 0) ||
			i >= f.ArgCount && (scopeNext < -2 || scopeNext >= f.VarCount) {
			return r.errAt(start, ErrMalformed, "scope_level %d / scope_next %d invalid for variable %d",
				vd.ScopeLevel, scopeNext, i)
		}

		vd.ScopeNext = -1
		if i >= f.ArgCount && scopeNext >= 0 {
			vd.ScopeNext = f.ArgCount + scopeNext
		}

		if err := r.readVarDefFlags(f, vd); err != nil {
			return err
		}
	}

	return nil
}

func (r *reader) readVarDefFlags(f *Func, vd *VarDef) error {
	start := r.pos

	flags, err := r.u8("variable flags")
	if err != nil {
		return err
	}

	if flags&^varDefKnownBits != 0 || flags&varDefKindMask >= byte(varKindCount) {
		return r.errAt(start, ErrMalformed, "invalid variable flags %#x", flags)
	}

	vd.Kind = VarKind(flags & varDefKindMask)
	vd.IsConst = flags&varDefConst != 0
	vd.IsLexical = flags&varDefLexical != 0
	vd.IsCaptured = flags&varDefCaptured != 0

	if !vd.IsCaptured {
		return nil
	}

	start = r.pos

	if vd.VarRefIdx, err = r.leb16("var_ref_idx"); err != nil {
		return err
	}

	if vd.VarRefIdx >= f.VarRefCount {
		return r.errAt(start, ErrMalformed, "var_ref_idx %d not below var_ref_count %d", vd.VarRefIdx, f.VarRefCount)
	}

	return nil
}

// ClosureVar flag bits (JS_WriteFunctionTag).
const (
	closureTypeMask   = 0x7
	closureConst      = 1 << 3
	closureLexical    = 1 << 4
	closureKindShift  = 5 // 4 bits
	closureKnownFlags = 1<<9 - 1
)

func (r *reader) readClosureVars(f *Func, n int, parent *Func, scope funcScope) error {
	if n == 0 {
		return nil
	}

	if err := r.checkCount(r.pos, uint64(n), minClosureVarWire, maxDeclared, "closure_var_count"); err != nil {
		return err
	}

	f.ClosureVars = make([]ClosureVar, n)

	for i := range f.ClosureVars {
		cv := &f.ClosureVars[i]

		var err error
		if cv.Name, err = r.atom("closure variable name"); err != nil {
			return err
		}

		start := r.pos

		idx, err := r.uleb32("closure var_idx")
		if err != nil {
			return err
		}

		if idx > maxDeclared {
			return r.errAt(start, ErrMalformed, "closure var_idx %d exceeds %d", idx, maxDeclared)
		}

		cv.VarIdx = int(idx)
		start = r.pos

		flags, err := r.uleb32("closure variable flags")
		if err != nil {
			return err
		}

		kind := (flags >> closureKindShift) & varDefKindMask
		if flags&^closureKnownFlags != 0 || kind >= uint32(varKindCount) {
			return r.errAt(start, ErrMalformed, "invalid closure variable flags %#x", flags)
		}

		cv.Type = ClosureType(flags & closureTypeMask)
		cv.IsConst = flags&closureConst != 0
		cv.IsLexical = flags&closureLexical != 0
		cv.VarKind = VarKind(kind)

		if err := r.checkClosureVar(start, cv, parent, scope); err != nil {
			return err
		}
	}

	return nil
}

// checkClosureVar validates a closure variable against the function that
// creates the closure (js_closure2 aborts on any other type, and indexes
// the parent's frame or var_refs with VarIdx).
func (r *reader) checkClosureVar(start int, cv *ClosureVar, parent *Func, scope funcScope) error {
	var limit int

	switch {
	case scope == scopeModule:
		if cv.Type == ClosureModuleDecl || cv.Type == ClosureModuleImport {
			return nil
		}
	case scope == scopeDetached:
		if cv.Type <= ClosureGlobalRef || cv.Type == ClosureModuleDecl || cv.Type == ClosureModuleImport {
			return nil
		}
	case scope == scopeScript:
		return r.errAt(start, ErrMalformed, "closure variable of type %d in a script body", cv.Type)
	case cv.Type == ClosureLocal:
		limit = parent.VarCount
	case cv.Type == ClosureArg:
		limit = parent.ArgCount
	case cv.Type == ClosureRef, cv.Type == ClosureGlobalRef:
		limit = len(parent.ClosureVars)
	}

	if scope != scopeNested || cv.Type > ClosureGlobalRef {
		return r.errAt(start, ErrMalformed, "closure variable of type %d not allowed here", cv.Type)
	}

	if cv.VarIdx >= limit {
		return r.errAt(start, ErrMalformed, "closure variable index %d of type %d out of range (%d)",
			cv.VarIdx, cv.Type, limit)
	}

	return nil
}

// readDebugInfo reads the source location of the optional debug section and
// skips the rest: filename, line, column, pc2line table and source text.
func (r *reader) readDebugInfo(f *Func) error {
	file, err := r.atom("filename")
	if err != nil {
		return err
	}

	line, err := r.uleb32("line_num")
	if err != nil {
		return err
	}

	col, err := r.uleb32("col_num")
	if err != nil {
		return err
	}

	f.FileName, f.Line, f.Col = file, int(line), int(col)

	for _, what := range []string{"pc2line", "source"} {
		n, err := r.uleb32(what + " length")
		if err != nil {
			return err
		}

		if _, err := r.bytes(n, what); err != nil {
			return err
		}
	}

	return nil
}
