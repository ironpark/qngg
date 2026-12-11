// Package rtabi describes the contract between AOT-compiled Wasm code and the
// qjs.wasm runtime it links against: the qjs_rt_* runtime imports and their
// signatures (with the manifest hash that keys cached native code on them),
// the QuickJS-NG struct layout reported by QJS_GetABIOffsets (ABI) and the
// fast paths it permits, the NaN-boxing constants, and the layout of the
// 64-byte inline cache entries (QJSAOTPropIC) and their feedback bits.
//
// Every code generator that emits JSAOTFunc code (the baseline compiler and
// its successors) shares these definitions.
package rtabi
