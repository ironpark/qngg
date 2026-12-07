package qjsbc

// ClosureType values (JSClosureTypeEnum).
const (
	// ClosureLocal captures local VarIdx of the enclosing function.
	ClosureLocal ClosureType = iota
	// ClosureArg captures argument VarIdx of the enclosing function.
	ClosureArg
	// ClosureRef captures closure variable VarIdx of the enclosing function.
	ClosureRef
	// ClosureGlobalRef is a ClosureRef whose variable is a global.
	ClosureGlobalRef
	// ClosureGlobalDecl and ClosureGlobal only exist while QuickJS compiles
	// eval code and never appear in a bytecode image: Decode rejects them.
	ClosureGlobalDecl
	ClosureGlobal
	// ClosureModuleDecl and ClosureModuleImport only occur in a module
	// body (the Root of a File with IsModule set).
	ClosureModuleDecl
	ClosureModuleImport
)

// VarKind values (JSVarKindEnum).
const (
	VarNormal VarKind = iota
	VarFunctionDecl
	VarNewFunctionDecl
	VarCatch
	VarFunctionName
	VarPrivateField
	VarPrivateMethod
	VarPrivateGetter
	VarPrivateSetter
	VarPrivateGetterSetter
	VarUsing
	VarUsingMethod

	varKindCount
)

// BC_TAG_* values (BCTagEnum).
const (
	bcTagNull              = 1
	bcTagUndefined         = 2
	bcTagBoolFalse         = 3
	bcTagBoolTrue          = 4
	bcTagInt32             = 5
	bcTagFloat64           = 6
	bcTagString            = 7
	bcTagObject            = 8
	bcTagArray             = 9
	bcTagBigInt            = 10
	bcTagTemplateObject    = 11
	bcTagFunctionBytecode  = 12
	bcTagModule            = 13
	bcTagTypedArray        = 14
	bcTagArrayBuffer       = 15
	bcTagSharedArrayBuffer = 16
	bcTagRegExp            = 17
	bcTagDate              = 18
	bcTagObjectValue       = 19
	bcTagObjectReference   = 20
	bcTagMap               = 21
	bcTagSet               = 22
	bcTagSymbol            = 23
)
