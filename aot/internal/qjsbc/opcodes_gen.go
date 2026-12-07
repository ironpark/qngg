// Code generated from qjswasm/quickjs/quickjs-opcode.h and quickjs-atom.h; DO NOT EDIT.

package qjsbc

const bcVersion = 29

type opFmt uint8

const (
	fmtNone opFmt = iota
	fmtNoneInt
	fmtNoneLoc
	fmtNoneArg
	fmtNoneVarRef
	fmtU8
	fmtI8
	fmtLoc8
	fmtConst8
	fmtLabel8
	fmtU16
	fmtI16
	fmtLabel16
	fmtNpop
	fmtNpopx
	fmtNpopU16
	fmtLoc
	fmtArg
	fmtVarRef
	fmtU32
	fmtU32x2
	fmtI32
	fmtConst
	fmtLabel
	fmtAtom
	fmtAtomU8
	fmtAtomU16
	fmtAtomLabelU8
	fmtAtomLabelU16
	fmtLabelU16
)

type Op uint8

const (
	OpInvalid Op = iota
	OpPushI32
	OpPushConst
	OpFclosure
	OpPushAtomValue
	OpPrivateSymbol
	OpUndefined
	OpNull
	OpPushThis
	OpPushFalse
	OpPushTrue
	OpObject
	OpSpecialObject
	OpRest
	OpDrop
	OpNip
	OpNip1
	OpDup
	OpDup1
	OpDup2
	OpDup3
	OpInsert2
	OpInsert3
	OpInsert4
	OpPerm3
	OpPerm4
	OpPerm5
	OpSwap
	OpSwap2
	OpRot3l
	OpRot3r
	OpRot4l
	OpRot5l
	OpCallConstructor
	OpCall
	OpTailCall
	OpCallMethod
	OpTailCallMethod
	OpArrayFrom
	OpApply
	OpReturn
	OpReturnUndef
	OpCheckCtorReturn
	OpCheckCtor
	OpInitCtor
	OpCheckBrand
	OpAddBrand
	OpReturnAsync
	OpThrow
	OpThrowError
	OpEval
	OpApplyEval
	OpRegexp
	OpGetSuper
	OpImport
	OpGetVarUndef
	OpGetVar
	OpPutVar
	OpPutVarInit
	OpGetRefValue
	OpPutRefValue
	OpDefineVar
	OpCheckDefineVar
	OpDefineFunc
	OpGetField
	OpGetField2
	OpPutField
	OpGetPrivateField
	OpPutPrivateField
	OpDefinePrivateField
	OpGetArrayEl
	OpGetArrayEl2
	OpPutArrayEl
	OpGetSuperValue
	OpPutSuperValue
	OpDefineField
	OpSetName
	OpSetNameComputed
	OpSetProto
	OpSetHomeObject
	OpDefineArrayEl
	OpAppend
	OpCopyDataProperties
	OpDefineMethod
	OpDefineMethodComputed
	OpDefineClass
	OpDefineClassComputed
	OpGetLoc
	OpPutLoc
	OpSetLoc
	OpGetArg
	OpPutArg
	OpSetArg
	OpGetVarRef
	OpPutVarRef
	OpSetVarRef
	OpSetLocUninitialized
	OpGetLocCheck
	OpPutLocCheck
	OpPutLocCheckInit
	OpGetVarRefCheck
	OpPutVarRefCheck
	OpPutVarRefCheckInit
	OpCloseLoc
	OpIfFalse
	OpIfTrue
	OpGoto
	OpCatch
	OpGosub
	OpRet
	OpNipCatch
	OpCheckObject
	OpToObject
	OpToPropkey
	OpToPropkey2
	OpWithGetVar
	OpWithPutVar
	OpWithDeleteVar
	OpWithMakeRef
	OpWithGetRef
	OpWithGetRefUndef
	OpMakeLocRef
	OpMakeArgRef
	OpMakeVarRefRef
	OpMakeVarRef
	OpForInStart
	OpForOfStart
	OpForAwaitOfStart
	OpForInNext
	OpForOfNext
	OpIteratorGetValueDone
	OpIteratorClose
	OpIteratorNext
	OpIteratorCall
	OpInitialYield
	OpYield
	OpYieldStar
	OpAsyncYieldStar
	OpAwait
	OpNeg
	OpPlus
	OpDec
	OpInc
	OpPostDec
	OpPostInc
	OpDecLoc
	OpIncLoc
	OpAddLoc
	OpNot
	OpLnot
	OpTypeof
	OpDelete
	OpDeleteVar
	OpMul
	OpDiv
	OpMod
	OpAdd
	OpSub
	OpShl
	OpSar
	OpShr
	OpAnd
	OpXor
	OpOr
	OpPow
	OpLt
	OpLte
	OpGt
	OpGte
	OpInstanceof
	OpIn
	OpEq
	OpNeq
	OpStrictEq
	OpStrictNeq
	OpIsUndefinedOrNull
	OpPrivateIn
	OpPushBigintI32
	OpUsingDisposeInit
	OpUsingDispose
	OpUsingDisposeAsync
	OpUsingDisposeMerge
	OpUsingDisposeEnd
	OpUsingCheck
	OpNop
	OpPushMinus1
	OpPush0
	OpPush1
	OpPush2
	OpPush3
	OpPush4
	OpPush5
	OpPush6
	OpPush7
	OpPushI8
	OpPushI16
	OpPushConst8
	OpFclosure8
	OpPushEmptyString
	OpGetLoc8
	OpPutLoc8
	OpSetLoc8
	OpGetLoc0Loc1
	OpGetLoc0
	OpGetLoc1
	OpGetLoc2
	OpGetLoc3
	OpPutLoc0
	OpPutLoc1
	OpPutLoc2
	OpPutLoc3
	OpSetLoc0
	OpSetLoc1
	OpSetLoc2
	OpSetLoc3
	OpGetArg0
	OpGetArg1
	OpGetArg2
	OpGetArg3
	OpPutArg0
	OpPutArg1
	OpPutArg2
	OpPutArg3
	OpSetArg0
	OpSetArg1
	OpSetArg2
	OpSetArg3
	OpGetVarRef0
	OpGetVarRef1
	OpGetVarRef2
	OpGetVarRef3
	OpPutVarRef0
	OpPutVarRef1
	OpPutVarRef2
	OpPutVarRef3
	OpSetVarRef0
	OpSetVarRef1
	OpSetVarRef2
	OpSetVarRef3
	OpGetLength
	OpIfFalse8
	OpIfTrue8
	OpGoto8
	OpGoto16
	OpCall0
	OpCall1
	OpCall2
	OpCall3
	OpIsUndefined
	OpIsNull
	OpTypeofIsUndefined
	OpTypeofIsFunction
	OpCount
)

type opInfo struct {
	name  string
	size  uint8
	npop  uint8
	npush uint8
	fmt   opFmt
}

var opTable = [OpCount]opInfo{
	OpInvalid:              {name: "invalid", size: 1, npop: 0, npush: 0, fmt: fmtNone},
	OpPushI32:              {name: "push_i32", size: 5, npop: 0, npush: 1, fmt: fmtI32},
	OpPushConst:            {name: "push_const", size: 5, npop: 0, npush: 1, fmt: fmtConst},
	OpFclosure:             {name: "fclosure", size: 5, npop: 0, npush: 1, fmt: fmtConst},
	OpPushAtomValue:        {name: "push_atom_value", size: 5, npop: 0, npush: 1, fmt: fmtAtom},
	OpPrivateSymbol:        {name: "private_symbol", size: 5, npop: 0, npush: 1, fmt: fmtAtom},
	OpUndefined:            {name: "undefined", size: 1, npop: 0, npush: 1, fmt: fmtNone},
	OpNull:                 {name: "null", size: 1, npop: 0, npush: 1, fmt: fmtNone},
	OpPushThis:             {name: "push_this", size: 1, npop: 0, npush: 1, fmt: fmtNone},
	OpPushFalse:            {name: "push_false", size: 1, npop: 0, npush: 1, fmt: fmtNone},
	OpPushTrue:             {name: "push_true", size: 1, npop: 0, npush: 1, fmt: fmtNone},
	OpObject:               {name: "object", size: 1, npop: 0, npush: 1, fmt: fmtNone},
	OpSpecialObject:        {name: "special_object", size: 2, npop: 0, npush: 1, fmt: fmtU8},
	OpRest:                 {name: "rest", size: 3, npop: 0, npush: 1, fmt: fmtU16},
	OpDrop:                 {name: "drop", size: 1, npop: 1, npush: 0, fmt: fmtNone},
	OpNip:                  {name: "nip", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpNip1:                 {name: "nip1", size: 1, npop: 3, npush: 2, fmt: fmtNone},
	OpDup:                  {name: "dup", size: 1, npop: 1, npush: 2, fmt: fmtNone},
	OpDup1:                 {name: "dup1", size: 1, npop: 2, npush: 3, fmt: fmtNone},
	OpDup2:                 {name: "dup2", size: 1, npop: 2, npush: 4, fmt: fmtNone},
	OpDup3:                 {name: "dup3", size: 1, npop: 3, npush: 6, fmt: fmtNone},
	OpInsert2:              {name: "insert2", size: 1, npop: 2, npush: 3, fmt: fmtNone},
	OpInsert3:              {name: "insert3", size: 1, npop: 3, npush: 4, fmt: fmtNone},
	OpInsert4:              {name: "insert4", size: 1, npop: 4, npush: 5, fmt: fmtNone},
	OpPerm3:                {name: "perm3", size: 1, npop: 3, npush: 3, fmt: fmtNone},
	OpPerm4:                {name: "perm4", size: 1, npop: 4, npush: 4, fmt: fmtNone},
	OpPerm5:                {name: "perm5", size: 1, npop: 5, npush: 5, fmt: fmtNone},
	OpSwap:                 {name: "swap", size: 1, npop: 2, npush: 2, fmt: fmtNone},
	OpSwap2:                {name: "swap2", size: 1, npop: 4, npush: 4, fmt: fmtNone},
	OpRot3l:                {name: "rot3l", size: 1, npop: 3, npush: 3, fmt: fmtNone},
	OpRot3r:                {name: "rot3r", size: 1, npop: 3, npush: 3, fmt: fmtNone},
	OpRot4l:                {name: "rot4l", size: 1, npop: 4, npush: 4, fmt: fmtNone},
	OpRot5l:                {name: "rot5l", size: 1, npop: 5, npush: 5, fmt: fmtNone},
	OpCallConstructor:      {name: "call_constructor", size: 3, npop: 2, npush: 1, fmt: fmtNpop},
	OpCall:                 {name: "call", size: 3, npop: 1, npush: 1, fmt: fmtNpop},
	OpTailCall:             {name: "tail_call", size: 3, npop: 1, npush: 0, fmt: fmtNpop},
	OpCallMethod:           {name: "call_method", size: 3, npop: 2, npush: 1, fmt: fmtNpop},
	OpTailCallMethod:       {name: "tail_call_method", size: 3, npop: 2, npush: 0, fmt: fmtNpop},
	OpArrayFrom:            {name: "array_from", size: 3, npop: 0, npush: 1, fmt: fmtNpop},
	OpApply:                {name: "apply", size: 3, npop: 3, npush: 1, fmt: fmtU16},
	OpReturn:               {name: "return", size: 1, npop: 1, npush: 0, fmt: fmtNone},
	OpReturnUndef:          {name: "return_undef", size: 1, npop: 0, npush: 0, fmt: fmtNone},
	OpCheckCtorReturn:      {name: "check_ctor_return", size: 1, npop: 1, npush: 2, fmt: fmtNone},
	OpCheckCtor:            {name: "check_ctor", size: 1, npop: 0, npush: 0, fmt: fmtNone},
	OpInitCtor:             {name: "init_ctor", size: 1, npop: 0, npush: 1, fmt: fmtNone},
	OpCheckBrand:           {name: "check_brand", size: 1, npop: 2, npush: 2, fmt: fmtNone},
	OpAddBrand:             {name: "add_brand", size: 1, npop: 2, npush: 0, fmt: fmtNone},
	OpReturnAsync:          {name: "return_async", size: 1, npop: 1, npush: 0, fmt: fmtNone},
	OpThrow:                {name: "throw", size: 1, npop: 1, npush: 0, fmt: fmtNone},
	OpThrowError:           {name: "throw_error", size: 6, npop: 0, npush: 0, fmt: fmtAtomU8},
	OpEval:                 {name: "eval", size: 5, npop: 1, npush: 1, fmt: fmtNpopU16},
	OpApplyEval:            {name: "apply_eval", size: 3, npop: 2, npush: 1, fmt: fmtU16},
	OpRegexp:               {name: "regexp", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpGetSuper:             {name: "get_super", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpImport:               {name: "import", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpGetVarUndef:          {name: "get_var_undef", size: 5, npop: 0, npush: 1, fmt: fmtAtom},
	OpGetVar:               {name: "get_var", size: 5, npop: 0, npush: 1, fmt: fmtAtom},
	OpPutVar:               {name: "put_var", size: 5, npop: 1, npush: 0, fmt: fmtAtom},
	OpPutVarInit:           {name: "put_var_init", size: 5, npop: 1, npush: 0, fmt: fmtAtom},
	OpGetRefValue:          {name: "get_ref_value", size: 1, npop: 2, npush: 3, fmt: fmtNone},
	OpPutRefValue:          {name: "put_ref_value", size: 1, npop: 3, npush: 0, fmt: fmtNone},
	OpDefineVar:            {name: "define_var", size: 6, npop: 0, npush: 0, fmt: fmtAtomU8},
	OpCheckDefineVar:       {name: "check_define_var", size: 6, npop: 0, npush: 0, fmt: fmtAtomU8},
	OpDefineFunc:           {name: "define_func", size: 6, npop: 1, npush: 0, fmt: fmtAtomU8},
	OpGetField:             {name: "get_field", size: 5, npop: 1, npush: 1, fmt: fmtAtom},
	OpGetField2:            {name: "get_field2", size: 5, npop: 1, npush: 2, fmt: fmtAtom},
	OpPutField:             {name: "put_field", size: 5, npop: 2, npush: 0, fmt: fmtAtom},
	OpGetPrivateField:      {name: "get_private_field", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpPutPrivateField:      {name: "put_private_field", size: 1, npop: 3, npush: 0, fmt: fmtNone},
	OpDefinePrivateField:   {name: "define_private_field", size: 1, npop: 3, npush: 1, fmt: fmtNone},
	OpGetArrayEl:           {name: "get_array_el", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpGetArrayEl2:          {name: "get_array_el2", size: 1, npop: 2, npush: 2, fmt: fmtNone},
	OpPutArrayEl:           {name: "put_array_el", size: 1, npop: 3, npush: 0, fmt: fmtNone},
	OpGetSuperValue:        {name: "get_super_value", size: 1, npop: 3, npush: 1, fmt: fmtNone},
	OpPutSuperValue:        {name: "put_super_value", size: 1, npop: 4, npush: 0, fmt: fmtNone},
	OpDefineField:          {name: "define_field", size: 5, npop: 2, npush: 1, fmt: fmtAtom},
	OpSetName:              {name: "set_name", size: 5, npop: 1, npush: 1, fmt: fmtAtom},
	OpSetNameComputed:      {name: "set_name_computed", size: 1, npop: 2, npush: 2, fmt: fmtNone},
	OpSetProto:             {name: "set_proto", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpSetHomeObject:        {name: "set_home_object", size: 1, npop: 2, npush: 2, fmt: fmtNone},
	OpDefineArrayEl:        {name: "define_array_el", size: 1, npop: 3, npush: 2, fmt: fmtNone},
	OpAppend:               {name: "append", size: 1, npop: 3, npush: 2, fmt: fmtNone},
	OpCopyDataProperties:   {name: "copy_data_properties", size: 2, npop: 3, npush: 3, fmt: fmtU8},
	OpDefineMethod:         {name: "define_method", size: 6, npop: 2, npush: 1, fmt: fmtAtomU8},
	OpDefineMethodComputed: {name: "define_method_computed", size: 2, npop: 3, npush: 1, fmt: fmtU8},
	OpDefineClass:          {name: "define_class", size: 6, npop: 2, npush: 2, fmt: fmtAtomU8},
	OpDefineClassComputed:  {name: "define_class_computed", size: 6, npop: 3, npush: 3, fmt: fmtAtomU8},
	OpGetLoc:               {name: "get_loc", size: 3, npop: 0, npush: 1, fmt: fmtLoc},
	OpPutLoc:               {name: "put_loc", size: 3, npop: 1, npush: 0, fmt: fmtLoc},
	OpSetLoc:               {name: "set_loc", size: 3, npop: 1, npush: 1, fmt: fmtLoc},
	OpGetArg:               {name: "get_arg", size: 3, npop: 0, npush: 1, fmt: fmtArg},
	OpPutArg:               {name: "put_arg", size: 3, npop: 1, npush: 0, fmt: fmtArg},
	OpSetArg:               {name: "set_arg", size: 3, npop: 1, npush: 1, fmt: fmtArg},
	OpGetVarRef:            {name: "get_var_ref", size: 3, npop: 0, npush: 1, fmt: fmtVarRef},
	OpPutVarRef:            {name: "put_var_ref", size: 3, npop: 1, npush: 0, fmt: fmtVarRef},
	OpSetVarRef:            {name: "set_var_ref", size: 3, npop: 1, npush: 1, fmt: fmtVarRef},
	OpSetLocUninitialized:  {name: "set_loc_uninitialized", size: 3, npop: 0, npush: 0, fmt: fmtLoc},
	OpGetLocCheck:          {name: "get_loc_check", size: 3, npop: 0, npush: 1, fmt: fmtLoc},
	OpPutLocCheck:          {name: "put_loc_check", size: 3, npop: 1, npush: 0, fmt: fmtLoc},
	OpPutLocCheckInit:      {name: "put_loc_check_init", size: 3, npop: 1, npush: 0, fmt: fmtLoc},
	OpGetVarRefCheck:       {name: "get_var_ref_check", size: 3, npop: 0, npush: 1, fmt: fmtVarRef},
	OpPutVarRefCheck:       {name: "put_var_ref_check", size: 3, npop: 1, npush: 0, fmt: fmtVarRef},
	OpPutVarRefCheckInit:   {name: "put_var_ref_check_init", size: 3, npop: 1, npush: 0, fmt: fmtVarRef},
	OpCloseLoc:             {name: "close_loc", size: 3, npop: 0, npush: 0, fmt: fmtLoc},
	OpIfFalse:              {name: "if_false", size: 5, npop: 1, npush: 0, fmt: fmtLabel},
	OpIfTrue:               {name: "if_true", size: 5, npop: 1, npush: 0, fmt: fmtLabel},
	OpGoto:                 {name: "goto", size: 5, npop: 0, npush: 0, fmt: fmtLabel},
	OpCatch:                {name: "catch", size: 5, npop: 0, npush: 1, fmt: fmtLabel},
	OpGosub:                {name: "gosub", size: 5, npop: 0, npush: 0, fmt: fmtLabel},
	OpRet:                  {name: "ret", size: 1, npop: 1, npush: 0, fmt: fmtNone},
	OpNipCatch:             {name: "nip_catch", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpCheckObject:          {name: "check_object", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpToObject:             {name: "to_object", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpToPropkey:            {name: "to_propkey", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpToPropkey2:           {name: "to_propkey2", size: 1, npop: 2, npush: 2, fmt: fmtNone},
	OpWithGetVar:           {name: "with_get_var", size: 10, npop: 1, npush: 0, fmt: fmtAtomLabelU8},
	OpWithPutVar:           {name: "with_put_var", size: 10, npop: 2, npush: 1, fmt: fmtAtomLabelU8},
	OpWithDeleteVar:        {name: "with_delete_var", size: 10, npop: 1, npush: 0, fmt: fmtAtomLabelU8},
	OpWithMakeRef:          {name: "with_make_ref", size: 10, npop: 1, npush: 0, fmt: fmtAtomLabelU8},
	OpWithGetRef:           {name: "with_get_ref", size: 10, npop: 1, npush: 0, fmt: fmtAtomLabelU8},
	OpWithGetRefUndef:      {name: "with_get_ref_undef", size: 10, npop: 1, npush: 0, fmt: fmtAtomLabelU8},
	OpMakeLocRef:           {name: "make_loc_ref", size: 7, npop: 0, npush: 2, fmt: fmtAtomU16},
	OpMakeArgRef:           {name: "make_arg_ref", size: 7, npop: 0, npush: 2, fmt: fmtAtomU16},
	OpMakeVarRefRef:        {name: "make_var_ref_ref", size: 7, npop: 0, npush: 2, fmt: fmtAtomU16},
	OpMakeVarRef:           {name: "make_var_ref", size: 5, npop: 0, npush: 2, fmt: fmtAtom},
	OpForInStart:           {name: "for_in_start", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpForOfStart:           {name: "for_of_start", size: 1, npop: 1, npush: 3, fmt: fmtNone},
	OpForAwaitOfStart:      {name: "for_await_of_start", size: 1, npop: 1, npush: 3, fmt: fmtNone},
	OpForInNext:            {name: "for_in_next", size: 1, npop: 1, npush: 3, fmt: fmtNone},
	OpForOfNext:            {name: "for_of_next", size: 2, npop: 3, npush: 5, fmt: fmtU8},
	OpIteratorGetValueDone: {name: "iterator_get_value_done", size: 1, npop: 1, npush: 2, fmt: fmtNone},
	OpIteratorClose:        {name: "iterator_close", size: 1, npop: 3, npush: 0, fmt: fmtNone},
	OpIteratorNext:         {name: "iterator_next", size: 1, npop: 4, npush: 4, fmt: fmtNone},
	OpIteratorCall:         {name: "iterator_call", size: 2, npop: 4, npush: 5, fmt: fmtU8},
	OpInitialYield:         {name: "initial_yield", size: 1, npop: 0, npush: 0, fmt: fmtNone},
	OpYield:                {name: "yield", size: 1, npop: 1, npush: 2, fmt: fmtNone},
	OpYieldStar:            {name: "yield_star", size: 1, npop: 1, npush: 2, fmt: fmtNone},
	OpAsyncYieldStar:       {name: "async_yield_star", size: 1, npop: 1, npush: 2, fmt: fmtNone},
	OpAwait:                {name: "await", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpNeg:                  {name: "neg", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpPlus:                 {name: "plus", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpDec:                  {name: "dec", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpInc:                  {name: "inc", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpPostDec:              {name: "post_dec", size: 1, npop: 1, npush: 2, fmt: fmtNone},
	OpPostInc:              {name: "post_inc", size: 1, npop: 1, npush: 2, fmt: fmtNone},
	OpDecLoc:               {name: "dec_loc", size: 2, npop: 0, npush: 0, fmt: fmtLoc8},
	OpIncLoc:               {name: "inc_loc", size: 2, npop: 0, npush: 0, fmt: fmtLoc8},
	OpAddLoc:               {name: "add_loc", size: 2, npop: 1, npush: 0, fmt: fmtLoc8},
	OpNot:                  {name: "not", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpLnot:                 {name: "lnot", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpTypeof:               {name: "typeof", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpDelete:               {name: "delete", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpDeleteVar:            {name: "delete_var", size: 5, npop: 0, npush: 1, fmt: fmtAtom},
	OpMul:                  {name: "mul", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpDiv:                  {name: "div", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpMod:                  {name: "mod", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpAdd:                  {name: "add", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpSub:                  {name: "sub", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpShl:                  {name: "shl", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpSar:                  {name: "sar", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpShr:                  {name: "shr", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpAnd:                  {name: "and", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpXor:                  {name: "xor", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpOr:                   {name: "or", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpPow:                  {name: "pow", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpLt:                   {name: "lt", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpLte:                  {name: "lte", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpGt:                   {name: "gt", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpGte:                  {name: "gte", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpInstanceof:           {name: "instanceof", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpIn:                   {name: "in", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpEq:                   {name: "eq", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpNeq:                  {name: "neq", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpStrictEq:             {name: "strict_eq", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpStrictNeq:            {name: "strict_neq", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpIsUndefinedOrNull:    {name: "is_undefined_or_null", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpPrivateIn:            {name: "private_in", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpPushBigintI32:        {name: "push_bigint_i32", size: 5, npop: 0, npush: 1, fmt: fmtI32},
	OpUsingDisposeInit:     {name: "using_dispose_init", size: 1, npop: 0, npush: 1, fmt: fmtNone},
	OpUsingDispose:         {name: "using_dispose", size: 3, npop: 1, npush: 1, fmt: fmtLoc},
	OpUsingDisposeAsync:    {name: "using_dispose_async", size: 3, npop: 0, npush: 1, fmt: fmtLoc},
	OpUsingDisposeMerge:    {name: "using_dispose_merge", size: 1, npop: 2, npush: 1, fmt: fmtNone},
	OpUsingDisposeEnd:      {name: "using_dispose_end", size: 1, npop: 1, npush: 0, fmt: fmtNone},
	OpUsingCheck:           {name: "using_check", size: 2, npop: 1, npush: 2, fmt: fmtU8},
	OpNop:                  {name: "nop", size: 1, npop: 0, npush: 0, fmt: fmtNone},
	OpPushMinus1:           {name: "push_minus1", size: 1, npop: 0, npush: 1, fmt: fmtNoneInt},
	OpPush0:                {name: "push_0", size: 1, npop: 0, npush: 1, fmt: fmtNoneInt},
	OpPush1:                {name: "push_1", size: 1, npop: 0, npush: 1, fmt: fmtNoneInt},
	OpPush2:                {name: "push_2", size: 1, npop: 0, npush: 1, fmt: fmtNoneInt},
	OpPush3:                {name: "push_3", size: 1, npop: 0, npush: 1, fmt: fmtNoneInt},
	OpPush4:                {name: "push_4", size: 1, npop: 0, npush: 1, fmt: fmtNoneInt},
	OpPush5:                {name: "push_5", size: 1, npop: 0, npush: 1, fmt: fmtNoneInt},
	OpPush6:                {name: "push_6", size: 1, npop: 0, npush: 1, fmt: fmtNoneInt},
	OpPush7:                {name: "push_7", size: 1, npop: 0, npush: 1, fmt: fmtNoneInt},
	OpPushI8:               {name: "push_i8", size: 2, npop: 0, npush: 1, fmt: fmtI8},
	OpPushI16:              {name: "push_i16", size: 3, npop: 0, npush: 1, fmt: fmtI16},
	OpPushConst8:           {name: "push_const8", size: 2, npop: 0, npush: 1, fmt: fmtConst8},
	OpFclosure8:            {name: "fclosure8", size: 2, npop: 0, npush: 1, fmt: fmtConst8},
	OpPushEmptyString:      {name: "push_empty_string", size: 1, npop: 0, npush: 1, fmt: fmtNone},
	OpGetLoc8:              {name: "get_loc8", size: 2, npop: 0, npush: 1, fmt: fmtLoc8},
	OpPutLoc8:              {name: "put_loc8", size: 2, npop: 1, npush: 0, fmt: fmtLoc8},
	OpSetLoc8:              {name: "set_loc8", size: 2, npop: 1, npush: 1, fmt: fmtLoc8},
	OpGetLoc0Loc1:          {name: "get_loc0_loc1", size: 1, npop: 0, npush: 2, fmt: fmtNoneLoc},
	OpGetLoc0:              {name: "get_loc0", size: 1, npop: 0, npush: 1, fmt: fmtNoneLoc},
	OpGetLoc1:              {name: "get_loc1", size: 1, npop: 0, npush: 1, fmt: fmtNoneLoc},
	OpGetLoc2:              {name: "get_loc2", size: 1, npop: 0, npush: 1, fmt: fmtNoneLoc},
	OpGetLoc3:              {name: "get_loc3", size: 1, npop: 0, npush: 1, fmt: fmtNoneLoc},
	OpPutLoc0:              {name: "put_loc0", size: 1, npop: 1, npush: 0, fmt: fmtNoneLoc},
	OpPutLoc1:              {name: "put_loc1", size: 1, npop: 1, npush: 0, fmt: fmtNoneLoc},
	OpPutLoc2:              {name: "put_loc2", size: 1, npop: 1, npush: 0, fmt: fmtNoneLoc},
	OpPutLoc3:              {name: "put_loc3", size: 1, npop: 1, npush: 0, fmt: fmtNoneLoc},
	OpSetLoc0:              {name: "set_loc0", size: 1, npop: 1, npush: 1, fmt: fmtNoneLoc},
	OpSetLoc1:              {name: "set_loc1", size: 1, npop: 1, npush: 1, fmt: fmtNoneLoc},
	OpSetLoc2:              {name: "set_loc2", size: 1, npop: 1, npush: 1, fmt: fmtNoneLoc},
	OpSetLoc3:              {name: "set_loc3", size: 1, npop: 1, npush: 1, fmt: fmtNoneLoc},
	OpGetArg0:              {name: "get_arg0", size: 1, npop: 0, npush: 1, fmt: fmtNoneArg},
	OpGetArg1:              {name: "get_arg1", size: 1, npop: 0, npush: 1, fmt: fmtNoneArg},
	OpGetArg2:              {name: "get_arg2", size: 1, npop: 0, npush: 1, fmt: fmtNoneArg},
	OpGetArg3:              {name: "get_arg3", size: 1, npop: 0, npush: 1, fmt: fmtNoneArg},
	OpPutArg0:              {name: "put_arg0", size: 1, npop: 1, npush: 0, fmt: fmtNoneArg},
	OpPutArg1:              {name: "put_arg1", size: 1, npop: 1, npush: 0, fmt: fmtNoneArg},
	OpPutArg2:              {name: "put_arg2", size: 1, npop: 1, npush: 0, fmt: fmtNoneArg},
	OpPutArg3:              {name: "put_arg3", size: 1, npop: 1, npush: 0, fmt: fmtNoneArg},
	OpSetArg0:              {name: "set_arg0", size: 1, npop: 1, npush: 1, fmt: fmtNoneArg},
	OpSetArg1:              {name: "set_arg1", size: 1, npop: 1, npush: 1, fmt: fmtNoneArg},
	OpSetArg2:              {name: "set_arg2", size: 1, npop: 1, npush: 1, fmt: fmtNoneArg},
	OpSetArg3:              {name: "set_arg3", size: 1, npop: 1, npush: 1, fmt: fmtNoneArg},
	OpGetVarRef0:           {name: "get_var_ref0", size: 1, npop: 0, npush: 1, fmt: fmtNoneVarRef},
	OpGetVarRef1:           {name: "get_var_ref1", size: 1, npop: 0, npush: 1, fmt: fmtNoneVarRef},
	OpGetVarRef2:           {name: "get_var_ref2", size: 1, npop: 0, npush: 1, fmt: fmtNoneVarRef},
	OpGetVarRef3:           {name: "get_var_ref3", size: 1, npop: 0, npush: 1, fmt: fmtNoneVarRef},
	OpPutVarRef0:           {name: "put_var_ref0", size: 1, npop: 1, npush: 0, fmt: fmtNoneVarRef},
	OpPutVarRef1:           {name: "put_var_ref1", size: 1, npop: 1, npush: 0, fmt: fmtNoneVarRef},
	OpPutVarRef2:           {name: "put_var_ref2", size: 1, npop: 1, npush: 0, fmt: fmtNoneVarRef},
	OpPutVarRef3:           {name: "put_var_ref3", size: 1, npop: 1, npush: 0, fmt: fmtNoneVarRef},
	OpSetVarRef0:           {name: "set_var_ref0", size: 1, npop: 1, npush: 1, fmt: fmtNoneVarRef},
	OpSetVarRef1:           {name: "set_var_ref1", size: 1, npop: 1, npush: 1, fmt: fmtNoneVarRef},
	OpSetVarRef2:           {name: "set_var_ref2", size: 1, npop: 1, npush: 1, fmt: fmtNoneVarRef},
	OpSetVarRef3:           {name: "set_var_ref3", size: 1, npop: 1, npush: 1, fmt: fmtNoneVarRef},
	OpGetLength:            {name: "get_length", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpIfFalse8:             {name: "if_false8", size: 2, npop: 1, npush: 0, fmt: fmtLabel8},
	OpIfTrue8:              {name: "if_true8", size: 2, npop: 1, npush: 0, fmt: fmtLabel8},
	OpGoto8:                {name: "goto8", size: 2, npop: 0, npush: 0, fmt: fmtLabel8},
	OpGoto16:               {name: "goto16", size: 3, npop: 0, npush: 0, fmt: fmtLabel16},
	OpCall0:                {name: "call0", size: 1, npop: 1, npush: 1, fmt: fmtNpopx},
	OpCall1:                {name: "call1", size: 1, npop: 1, npush: 1, fmt: fmtNpopx},
	OpCall2:                {name: "call2", size: 1, npop: 1, npush: 1, fmt: fmtNpopx},
	OpCall3:                {name: "call3", size: 1, npop: 1, npush: 1, fmt: fmtNpopx},
	OpIsUndefined:          {name: "is_undefined", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpIsNull:               {name: "is_null", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpTypeofIsUndefined:    {name: "typeof_is_undefined", size: 1, npop: 1, npush: 1, fmt: fmtNone},
	OpTypeofIsFunction:     {name: "typeof_is_function", size: 1, npop: 1, npush: 1, fmt: fmtNone},
}

const jsAtomEnd = 241

// builtinAtoms maps QuickJS predefined atom IDs (1..jsAtomEnd-1) to their names.
var builtinAtoms = [jsAtomEnd]string{
	1:   "null",
	2:   "false",
	3:   "true",
	4:   "if",
	5:   "else",
	6:   "return",
	7:   "var",
	8:   "this",
	9:   "delete",
	10:  "void",
	11:  "typeof",
	12:  "new",
	13:  "in",
	14:  "instanceof",
	15:  "do",
	16:  "while",
	17:  "for",
	18:  "break",
	19:  "continue",
	20:  "switch",
	21:  "case",
	22:  "default",
	23:  "throw",
	24:  "try",
	25:  "catch",
	26:  "finally",
	27:  "function",
	28:  "debugger",
	29:  "with",
	30:  "class",
	31:  "const",
	32:  "enum",
	33:  "export",
	34:  "extends",
	35:  "import",
	36:  "super",
	37:  "using",
	38:  "implements",
	39:  "interface",
	40:  "let",
	41:  "package",
	42:  "private",
	43:  "protected",
	44:  "public",
	45:  "static",
	46:  "yield",
	47:  "await",
	48:  "",
	49:  "keys",
	50:  "size",
	51:  "length",
	52:  "message",
	53:  "cause",
	54:  "errors",
	55:  "error",
	56:  "suppressed",
	57:  "stack",
	58:  "name",
	59:  "toString",
	60:  "toLocaleString",
	61:  "valueOf",
	62:  "eval",
	63:  "prototype",
	64:  "constructor",
	65:  "configurable",
	66:  "writable",
	67:  "enumerable",
	68:  "value",
	69:  "get",
	70:  "set",
	71:  "of",
	72:  "__proto__",
	73:  "undefined",
	74:  "number",
	75:  "boolean",
	76:  "string",
	77:  "object",
	78:  "symbol",
	79:  "integer",
	80:  "unknown",
	81:  "arguments",
	82:  "callee",
	83:  "caller",
	84:  "<eval>",
	85:  "<ret>",
	86:  "<var>",
	87:  "<arg_var>",
	88:  "<with>",
	89:  "<using_dispose>",
	90:  "use",
	91:  "dispose",
	92:  "disposeAsync",
	93:  "lastIndex",
	94:  "target",
	95:  "index",
	96:  "input",
	97:  "defineProperties",
	98:  "apply",
	99:  "join",
	100: "split",
	101: "construct",
	102: "getPrototypeOf",
	103: "setPrototypeOf",
	104: "isExtensible",
	105: "preventExtensions",
	106: "has",
	107: "deleteProperty",
	108: "defineProperty",
	109: "getOwnPropertyDescriptor",
	110: "ownKeys",
	111: "add",
	112: "done",
	113: "next",
	114: "values",
	115: "source",
	116: "flags",
	117: "global",
	118: "unicode",
	119: "raw",
	120: "rawJSON",
	121: "new.target",
	122: "this.active_func",
	123: "<home_object>",
	124: "<computed_field>",
	125: "<static_computed_field>",
	126: "<class_fields_init>",
	127: "<brand>",
	128: "#constructor",
	129: "as",
	130: "from",
	131: "fromAsync",
	132: "meta",
	133: "*default*",
	134: "*",
	135: "Module",
	136: "then",
	137: "resolve",
	138: "reject",
	139: "promise",
	140: "proxy",
	141: "revoke",
	142: "async",
	143: "exec",
	144: "groups",
	145: "indices",
	146: "status",
	147: "reason",
	148: "globalThis",
	149: "bigint",
	150: "not-equal",
	151: "timed-out",
	152: "ok",
	153: "toJSON",
	154: "maxByteLength",
	155: "zip",
	156: "zipKeyed",
	157: "Object",
	158: "Array",
	159: "Error",
	160: "Number",
	161: "String",
	162: "Boolean",
	163: "Symbol",
	164: "Arguments",
	165: "Math",
	166: "JSON",
	167: "Date",
	168: "Function",
	169: "GeneratorFunction",
	170: "ForInIterator",
	171: "RegExp",
	172: "ArrayBuffer",
	173: "SharedArrayBuffer",
	174: "Uint8ClampedArray",
	175: "Int8Array",
	176: "Uint8Array",
	177: "Int16Array",
	178: "Uint16Array",
	179: "Int32Array",
	180: "Uint32Array",
	181: "BigInt64Array",
	182: "BigUint64Array",
	183: "Float16Array",
	184: "Float32Array",
	185: "Float64Array",
	186: "DataView",
	187: "BigInt",
	188: "WeakRef",
	189: "FinalizationRegistry",
	190: "Map",
	191: "Set",
	192: "WeakMap",
	193: "WeakSet",
	194: "Iterator",
	195: "Iterator Concat",
	196: "Iterator Helper",
	197: "Iterator Wrap",
	198: "Map Iterator",
	199: "Set Iterator",
	200: "Array Iterator",
	201: "String Iterator",
	202: "RegExp String Iterator",
	203: "Generator",
	204: "Proxy",
	205: "Promise",
	206: "PromiseResolveFunction",
	207: "PromiseRejectFunction",
	208: "AsyncFunction",
	209: "AsyncFunctionResolve",
	210: "AsyncFunctionReject",
	211: "AsyncGeneratorFunction",
	212: "AsyncGenerator",
	213: "EvalError",
	214: "RangeError",
	215: "ReferenceError",
	216: "SyntaxError",
	217: "TypeError",
	218: "URIError",
	219: "InternalError",
	220: "DOMException",
	221: "CallSite",
	222: "DisposableStack",
	223: "AsyncDisposableStack",
	224: "SuppressedError",
	225: "<brand>",
	226: "Symbol.toPrimitive",
	227: "Symbol.iterator",
	228: "Symbol.match",
	229: "Symbol.matchAll",
	230: "Symbol.replace",
	231: "Symbol.search",
	232: "Symbol.split",
	233: "Symbol.toStringTag",
	234: "Symbol.isConcatSpreadable",
	235: "Symbol.hasInstance",
	236: "Symbol.species",
	237: "Symbol.unscopables",
	238: "Symbol.asyncIterator",
	239: "Symbol.dispose",
	240: "Symbol.asyncDispose",
}
