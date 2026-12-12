package wasmmod

// HelperID identifies an internal non-exported Wasm helper function emitted
// once per compiled module (shared by all functions in the module).
type HelperID uint8

// The order of the helpers is part of the emitted code: Encode places the
// helpers a module uses in this order.
const (
	HelperTAGet HelperID = iota
	HelperTAPut
	HelperArrAppend
	HelperCall0
	HelperCall1
	HelperCall2
	HelperCall3
	HelperCallN
	HelperIntrArrPush
	HelperIntrArrPop
	HelperIntrArrPushOK
	HelperIntrArrPopOK
	helperCount
)

// helperNames name the internal helpers in the function names Encode returns.
var helperNames = [helperCount]string{
	HelperTAGet:       "$ta_get",
	HelperTAPut:       "$ta_put",
	HelperArrAppend:   "$arr_append",
	HelperCall0:       "$call0",
	HelperCall1:       "$call1",
	HelperCall2:       "$call2",
	HelperCall3:       "$call3",
	HelperCallN:       "$callN",
	HelperIntrArrPush: "$intr_arr_push",
	HelperIntrArrPop:  "$intr_arr_pop",
	// MIR O2's push and pop intrinsics (mir/codegen spec_call_intr.go).
	HelperIntrArrPushOK: "$intr_arr_push_ok",
	HelperIntrArrPopOK:  "$intr_arr_pop_ok",
}
