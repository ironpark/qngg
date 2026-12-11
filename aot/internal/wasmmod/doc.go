// Package wasmmod assembles the Core WebAssembly modules that AOT code
// generators emit for qjs.wasm: an instruction buffer whose calls to runtime
// imports, shared helpers and sibling functions are resolved at encode time,
// the module layout (types, imports of qjs memory, __stack_pointer,
// __indirect_function_table and the qjs_rt_* helpers, exports, code), and the
// shared internal helper bodies.
//
// The emitted bytes depend only on the order in which functions and helpers
// are added and on rtabi.Import / HelperID order, so every code generator that
// builds a module the same way gets the same module.
package wasmmod
