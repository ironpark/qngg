package rtabi

import (
	"crypto/sha256"
	"encoding/binary"
)

// ValType is a WebAssembly value type.
type ValType uint8

const (
	I32 ValType = iota + 1
	I64
	F32
	F64
)

// FuncSig describes a WebAssembly function signature.
type FuncSig struct {
	Params  []ValType
	Results []ValType
}

// AOTFuncSig returns the uniform JSAOTFunc Wasm signature:
// (ctx i32, funcObj i64, thisVal i64, argc i32, argv i32, icData i32) -> i64.
func AOTFuncSig() FuncSig {
	return FuncSig{
		Params:  []ValType{I32, I64, I64, I32, I32, I32},
		Results: []ValType{I64},
	}
}

// Import identifies one imported C runtime helper exported by qjs.wasm. The
// order of the constants is part of the emitted code: a module imports the
// helpers it uses in this order.
type Import uint16

const (
	// DupValue through CatchException: refcount, stack, interrupts, exceptions.
	DupValue Import = iota
	FreeValue
	CheckStack
	PollInterrupt
	Throw
	ThrowError
	CatchException

	// Add through ToPropkey: arithmetic, bitwise, comparisons, coercions
	// (all consume JSValue inputs).
	Add
	BinaryArith
	BinaryBit
	Unary
	PostInc
	Cmp
	InstanceofIC
	ToBool
	Typeof
	TypeofIs
	ToObject
	ToPropkey

	// GetFieldIC through GetNewTarget: properties, fields, globals, arrays, objects, classes.
	GetFieldIC
	PutFieldIC
	GetArrayEl
	PutArrayEl
	DefineField
	DefineArrayEl
	Delete
	DeleteVar
	GetVar
	GetVarIC
	PutVar
	PutVarIC
	DefineVar
	DefineFunc
	GetRefValue
	PutRefValue
	MakeVarRef
	MakeLocalRef
	NewObject
	NewLitObj
	NewArray
	ArrayFrom
	AtomToValue
	PrivateSymbol
	PushThis
	SpecialObject
	Rest
	Regexp
	SetName
	SetNameComputed
	SetProto
	SetHomeObject
	DefineMethod
	DefineMethodComputed
	Append
	CopyDataProperties
	DefineClass
	GetSuper
	GetSuperValue
	PutSuperValue
	GetPrivateField
	PutPrivateField
	DefinePrivateField
	CheckBrand
	AddBrand
	InitCtor
	GetNewTarget

	// Fclosure through CloseLoc: closures and captured locals.
	Fclosure
	NewVarRef
	CloseLoc

	// OnCallException through Apply: calls.
	OnCallException
	Call
	Call0
	Call1
	Call2
	Call3
	RecordCallIC
	CallCtor
	Apply

	// ForInStart through IteratorCall: loops and iterators.
	ForInStart
	ForInNext
	ForOfStart
	ForOfNext
	IteratorGetValueDone
	IteratorClose
	IteratorCall

	// Speculate through SpecRevalidate: speculative Tier 1.5 recompilation,
	// deopt, and epoch cell revalidation (baseline epoch_cell.go).
	Speculate
	Deopt
	SpecRevalidate
	// ArrReserve: room for an inlined Array.prototype.push.
	ArrReserve
	// GetStrEl: obj[string] inside an inlined body.
	GetStrEl
	// Fmod: % of two numbers inside an inlined body.
	Fmod
	// StrEq: content equality of two strings inside an inlined body.
	StrEq
	// StrConcat: + of two strings inside an inlined body.
	StrConcat

	// NewObjectProto: escape analysis.
	NewObjectProto

	// DeoptStressCheck through DeoptResume: deopt stress mode only (see
	// baseline deopt_stress.go). They come last and stay out of
	// RuntimeManifestHash, so code compiled without the mode, and its cache
	// keys, do not change with them.
	DeoptStressCheck
	DeoptResume

	// AllocObj through SpecRevalidateVirtual: MIR O2's allocations and
	// virtual objects (M4d). After the stress imports, so that they stay
	// out of RuntimeManifestHash: only O2 code, which is not cached,
	// imports them.
	AllocObj
	CtorRevalidate
	SpecRevalidateVirtual

	ImportCount
)

// FirstStressImport is the first import only the deopt stress mode uses.
const FirstStressImport = DeoptStressCheck

// funcSpec defines the export name and Wasm signature of one qjs_rt_* helper.
type funcSpec struct {
	name string
	sig  FuncSig
}

var (
	sigVoidI     = FuncSig{Params: []ValType{I32}}
	sigVoidII    = FuncSig{Params: []ValType{I32, I32}}
	sigVoidL     = FuncSig{Params: []ValType{I64}}
	sigVoidIL    = FuncSig{Params: []ValType{I32, I64}}
	sigVoidILI   = FuncSig{Params: []ValType{I32, I64, I32}}
	sigVoidILL   = FuncSig{Params: []ValType{I32, I64, I64}}
	sigIntI      = FuncSig{Params: []ValType{I32}, Results: []ValType{I32}}
	sigIntIL     = FuncSig{Params: []ValType{I32, I64}, Results: []ValType{I32}}
	sigIntILI    = FuncSig{Params: []ValType{I32, I64, I32}, Results: []ValType{I32}}
	sigIntILIL   = FuncSig{Params: []ValType{I32, I64, I32, I64}, Results: []ValType{I32}}
	sigIntILILI  = FuncSig{Params: []ValType{I32, I64, I32, I64, I32}, Results: []ValType{I32}}
	sigIntILL    = FuncSig{Params: []ValType{I32, I64, I64}, Results: []ValType{I32}}
	sigIntILLL   = FuncSig{Params: []ValType{I32, I64, I64, I64}, Results: []ValType{I32}}
	sigIntILLLI  = FuncSig{Params: []ValType{I32, I64, I64, I64, I32}, Results: []ValType{I32}}
	sigIntILLLL  = FuncSig{Params: []ValType{I32, I64, I64, I64, I64}, Results: []ValType{I32}}
	sigIntII     = FuncSig{Params: []ValType{I32, I32}, Results: []ValType{I32}}
	sigIntIIL    = FuncSig{Params: []ValType{I32, I32, I64}, Results: []ValType{I32}}
	sigIntIILI   = FuncSig{Params: []ValType{I32, I32, I64, I32}, Results: []ValType{I32}}
	sigIntIILII  = FuncSig{Params: []ValType{I32, I32, I64, I32, I32}, Results: []ValType{I32}}
	sigIntIIII   = FuncSig{Params: []ValType{I32, I32, I32, I32}, Results: []ValType{I32}}
	sigIntIIIII  = FuncSig{Params: []ValType{I32, I32, I32, I32, I32}, Results: []ValType{I32}}
	sigValI      = FuncSig{Params: []ValType{I32}, Results: []ValType{I64}}
	sigValII     = FuncSig{Params: []ValType{I32, I32}, Results: []ValType{I64}}
	sigValIII    = FuncSig{Params: []ValType{I32, I32, I32}, Results: []ValType{I64}}
	sigValIIII   = FuncSig{Params: []ValType{I32, I32, I32, I32}, Results: []ValType{I64}}
	sigValIIIII  = FuncSig{Params: []ValType{I32, I32, I32, I32, I32}, Results: []ValType{I64}}
	sigValIL     = FuncSig{Params: []ValType{I32, I64}, Results: []ValType{I64}}
	sigValILI    = FuncSig{Params: []ValType{I32, I64, I32}, Results: []ValType{I64}}
	sigValILII   = FuncSig{Params: []ValType{I32, I64, I32, I32}, Results: []ValType{I64}}
	sigValILL    = FuncSig{Params: []ValType{I32, I64, I64}, Results: []ValType{I64}}
	sigValILLI   = FuncSig{Params: []ValType{I32, I64, I64, I32}, Results: []ValType{I64}}
	sigValILLII  = FuncSig{Params: []ValType{I32, I64, I64, I32, I32}, Results: []ValType{I64}}
	sigValILLL   = FuncSig{Params: []ValType{I32, I64, I64, I64}, Results: []ValType{I64}}
	sigValILLLI  = FuncSig{Params: []ValType{I32, I64, I64, I64, I32}, Results: []ValType{I64}}
	sigValILLLL  = FuncSig{Params: []ValType{I32, I64, I64, I64, I64}, Results: []ValType{I64}}
	sigValILLLLL = FuncSig{Params: []ValType{I32, I64, I64, I64, I64, I64}, Results: []ValType{I64}}
	sigValIIL    = FuncSig{Params: []ValType{I32, I32, I64}, Results: []ValType{I64}}
	sigValIILI   = FuncSig{Params: []ValType{I32, I32, I64, I32}, Results: []ValType{I64}}
	sigValIILL   = FuncSig{Params: []ValType{I32, I32, I64, I64}, Results: []ValType{I64}}
	sigF64FF     = FuncSig{Params: []ValType{F64, F64}, Results: []ValType{F64}}
	sigIntLL     = FuncSig{Params: []ValType{I64, I64}, Results: []ValType{I32}}

	// qjs_rt_spec_revalidate(ctx, cell, v, bc, pc, holder, slot_off,
	// expected_func, callee_bc) -> int32.
	sigSpecRevalidate = FuncSig{Params: []ValType{I32, I32, I64, I32, I32, I32, I32, I64, I32}, Results: []ValType{I32}}
)

var specs = [ImportCount]funcSpec{
	DupValue:             {name: "qjs_rt_dup_value", sig: sigVoidL},
	FreeValue:            {name: "qjs_rt_free_value", sig: sigVoidIL},
	CheckStack:           {name: "qjs_rt_check_stack", sig: sigIntI},
	PollInterrupt:        {name: "qjs_rt_poll_interrupt", sig: sigIntI},
	Throw:                {name: "qjs_rt_throw", sig: sigValIL},
	ThrowError:           {name: "qjs_rt_throw_error", sig: sigValIII},
	CatchException:       {name: "qjs_rt_catch_exception", sig: sigValI},
	Add:                  {name: "qjs_rt_add", sig: sigValILL},
	BinaryArith:          {name: "qjs_rt_binary_arith", sig: sigValIILL},
	BinaryBit:            {name: "qjs_rt_binary_bit", sig: sigValIILL},
	Unary:                {name: "qjs_rt_unary", sig: sigValIIL},
	PostInc:              {name: "qjs_rt_post_inc", sig: sigValIILI},
	Cmp:                  {name: "qjs_rt_cmp", sig: sigValIILL},
	InstanceofIC:         {name: "qjs_rt_instanceof_ic", sig: sigValILLI},
	ToBool:               {name: "qjs_rt_to_bool", sig: sigIntIL},
	Typeof:               {name: "qjs_rt_typeof", sig: sigValIL},
	TypeofIs:             {name: "qjs_rt_typeof_is", sig: sigValILI},
	ToObject:             {name: "qjs_rt_to_object", sig: sigValIL},
	ToPropkey:            {name: "qjs_rt_to_propkey", sig: sigValIL},
	GetFieldIC:           {name: "qjs_rt_get_field_ic", sig: sigValILII},
	PutFieldIC:           {name: "qjs_rt_put_field_ic", sig: sigIntILILI},
	GetArrayEl:           {name: "qjs_rt_get_array_el", sig: sigValILL},
	PutArrayEl:           {name: "qjs_rt_put_array_el", sig: sigIntILLL},
	DefineField:          {name: "qjs_rt_define_field", sig: sigIntILIL},
	DefineArrayEl:        {name: "qjs_rt_define_array_el", sig: sigIntILLL},
	Delete:               {name: "qjs_rt_delete", sig: sigValILL},
	DeleteVar:            {name: "qjs_rt_delete_var", sig: sigValII},
	GetVar:               {name: "qjs_rt_get_var", sig: sigValIII},
	GetVarIC:             {name: "qjs_rt_get_var_ic", sig: sigValIIII},
	PutVar:               {name: "qjs_rt_put_var", sig: sigIntIILI},
	PutVarIC:             {name: "qjs_rt_put_var_ic", sig: sigIntIILII},
	DefineVar:            {name: "qjs_rt_define_var", sig: sigIntIIII},
	DefineFunc:           {name: "qjs_rt_define_func", sig: sigIntIILI},
	GetRefValue:          {name: "qjs_rt_get_ref_value", sig: sigValILL},
	PutRefValue:          {name: "qjs_rt_put_ref_value", sig: sigIntILLL},
	MakeVarRef:           {name: "qjs_rt_make_var_ref", sig: sigValIII},
	MakeLocalRef:         {name: "qjs_rt_make_local_ref", sig: sigValIIIII},
	NewObject:            {name: "qjs_rt_new_object", sig: sigValI},
	NewObjectProto:       {name: "qjs_rt_new_object_proto", sig: sigValIL},
	NewLitObj:            {name: "qjs_rt_new_lit_obj", sig: sigValIIII},
	NewArray:             {name: "qjs_rt_new_array", sig: sigValI},
	ArrayFrom:            {name: "qjs_rt_array_from", sig: sigValIII},
	AtomToValue:          {name: "qjs_rt_atom_to_value", sig: sigValII},
	PrivateSymbol:        {name: "qjs_rt_private_symbol", sig: sigValII},
	PushThis:             {name: "qjs_rt_push_this", sig: sigValIL},
	SpecialObject:        {name: "qjs_rt_special_object", sig: sigValIIII},
	Rest:                 {name: "qjs_rt_rest", sig: sigValIIII},
	Regexp:               {name: "qjs_rt_regexp", sig: sigValILL},
	SetName:              {name: "qjs_rt_set_name", sig: sigIntILI},
	SetNameComputed:      {name: "qjs_rt_set_name_computed", sig: sigIntILL},
	SetProto:             {name: "qjs_rt_set_proto", sig: sigIntILL},
	SetHomeObject:        {name: "qjs_rt_set_home_object", sig: sigVoidILL},
	DefineMethod:         {name: "qjs_rt_define_method", sig: sigIntILILI},
	DefineMethodComputed: {name: "qjs_rt_define_method_computed", sig: sigIntILLLI},
	Append:               {name: "qjs_rt_append", sig: sigIntII},
	CopyDataProperties:   {name: "qjs_rt_copy_data_properties", sig: sigIntILLL},
	DefineClass:          {name: "qjs_rt_define_class", sig: sigIntIIIII},
	GetSuper:             {name: "qjs_rt_get_super", sig: sigValIL},
	GetSuperValue:        {name: "qjs_rt_get_super_value", sig: sigValILLL},
	PutSuperValue:        {name: "qjs_rt_put_super_value", sig: sigIntILLLL},
	GetPrivateField:      {name: "qjs_rt_get_private_field", sig: sigValILL},
	PutPrivateField:      {name: "qjs_rt_put_private_field", sig: sigIntILLL},
	DefinePrivateField:   {name: "qjs_rt_define_private_field", sig: sigIntILLL},
	CheckBrand:           {name: "qjs_rt_check_brand", sig: sigIntILL},
	AddBrand:             {name: "qjs_rt_add_brand", sig: sigIntILL},
	InitCtor:             {name: "qjs_rt_init_ctor", sig: sigValILII},
	GetNewTarget:         {name: "qjs_rt_get_new_target", sig: sigValI},
	Fclosure:             {name: "qjs_rt_fclosure", sig: sigValII},
	NewVarRef:            {name: "qjs_rt_new_var_ref", sig: sigIntIIL},
	CloseLoc:             {name: "qjs_rt_close_loc", sig: sigIntII},
	OnCallException:      {name: "qjs_rt_on_call_exception", sig: sigVoidI},
	Call:                 {name: "qjs_rt_call", sig: sigValILLII},
	Call0:                {name: "qjs_rt_call0", sig: sigValILL},
	Call1:                {name: "qjs_rt_call1", sig: sigValILLL},
	Call2:                {name: "qjs_rt_call2", sig: sigValILLLL},
	Call3:                {name: "qjs_rt_call3", sig: sigValILLLLL},
	RecordCallIC:         {name: "qjs_rt_record_call_ic", sig: sigVoidILI},
	CallCtor:             {name: "qjs_rt_call_ctor", sig: sigValILLII},
	Apply:                {name: "qjs_rt_apply", sig: sigValILLLI},
	ForInStart:           {name: "qjs_rt_for_in_start", sig: sigValIL},
	ForInNext:            {name: "qjs_rt_for_in_next", sig: sigValILI},
	ForOfStart:           {name: "qjs_rt_for_of_start", sig: sigValILI},
	ForOfNext:            {name: "qjs_rt_for_of_next", sig: sigValIII},
	IteratorGetValueDone: {name: "qjs_rt_iterator_get_value_done", sig: sigValILI},
	IteratorClose:        {name: "qjs_rt_iterator_close", sig: sigIntILI},
	IteratorCall:         {name: "qjs_rt_iterator_call", sig: sigValILLII},
	Speculate:            {name: "qjs_rt_speculate", sig: sigVoidII},
	Deopt:                {name: "qjs_rt_deopt", sig: sigVoidIL},
	SpecRevalidate:       {name: "qjs_rt_spec_revalidate", sig: sigSpecRevalidate},
	ArrReserve:           {name: "qjs_rt_arr_reserve", sig: sigIntIL},
	GetStrEl:             {name: "qjs_rt_get_str_el", sig: sigValILL},
	Fmod:                 {name: "qjs_rt_fmod", sig: sigF64FF},
	StrEq:                {name: "qjs_rt_str_eq", sig: sigIntLL},
	StrConcat:            {name: "qjs_rt_str_concat", sig: sigValILL},
	DeoptStressCheck:     {name: "qjs_rt_deopt_stress_check", sig: sigIntII},
	DeoptResume: {name: "qjs_rt_deopt_resume", sig: FuncSig{
		Params:  []ValType{I32, I64, I64, I64, I32, I32, I32, I32, I32, I32, I32},
		Results: []ValType{I64},
	}},
	AllocObj: {name: "qjs_rt_alloc_obj", sig: FuncSig{
		Params: []ValType{I32, I32, I32, I32}, Results: []ValType{I64},
	}},
	CtorRevalidate: {name: "qjs_rt_ctor_revalidate", sig: FuncSig{
		Params: []ValType{I32, I32, I64, I32, I32, I32, I32, I32}, Results: []ValType{I32},
	}},
	SpecRevalidateVirtual: {name: "qjs_rt_spec_revalidate_virtual", sig: FuncSig{
		Params: []ValType{I32, I64, I32, I32, I32}, Results: []ValType{I32},
	}},
}

// Name returns the qjs.wasm export name of the helper.
func (i Import) Name() string { return specs[i].name }

// Sig returns the Wasm signature of the helper.
func (i Import) Sig() FuncSig { return specs[i].sig }

// RuntimeManifestHash returns a deterministic SHA-256 digest covering
// compilerVersion, the qjs import module/memory/stack-pointer names,
// AOTFuncSig, and every ordered qjs_rt_* import name and Wasm signature up to
// FirstStressImport.
func RuntimeManifestHash(compilerVersion string) [sha256.Size]byte {
	h := sha256.New()
	writeBytes := func(b []byte) {
		var lenBuf [8]byte
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(b)))
		h.Write(lenBuf[:])
		h.Write(b)
	}
	writeSig := func(sig FuncSig) {
		var lenBuf [8]byte
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(sig.Params)))
		h.Write(lenBuf[:])

		for _, p := range sig.Params {
			h.Write([]byte{byte(p)})
		}

		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(sig.Results)))
		h.Write(lenBuf[:])

		for _, r := range sig.Results {
			h.Write([]byte{byte(r)})
		}
	}

	writeBytes([]byte("qngg-baseline-manifest-v1"))
	writeBytes([]byte(compilerVersion))
	writeBytes([]byte(ImportModule))
	writeBytes([]byte(ImportMemory))
	writeBytes([]byte(ImportStackPointer))
	writeBytes([]byte(ImportTable))
	writeSig(AOTFuncSig())

	var countBuf [8]byte
	binary.LittleEndian.PutUint64(countBuf[:], uint64(FirstStressImport))
	h.Write(countBuf[:])

	for _, spec := range specs[:FirstStressImport] {
		writeBytes([]byte(spec.name))
		writeSig(spec.sig)
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])

	return sum
}

// DeoptStressManifestHash covers the names and signatures of the imports
// only the deopt stress mode uses, for cache keys of code compiled with it.
func DeoptStressManifestHash() [sha256.Size]byte {
	h := sha256.New()

	for _, spec := range specs[FirstStressImport:] {
		var n [8]byte

		binary.LittleEndian.PutUint64(n[:], uint64(len(spec.name)))
		h.Write(n[:])
		h.Write([]byte(spec.name))

		for _, p := range spec.sig.Params {
			h.Write([]byte{byte(p)})
		}

		h.Write([]byte{0xff})

		for _, r := range spec.sig.Results {
			h.Write([]byte{byte(r)})
		}
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])

	return sum
}
