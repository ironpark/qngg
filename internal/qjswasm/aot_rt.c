/*
 * AOT v2 runtime support compiled as part of quickjs.c so that struct offsets,
 * bitfields, and internal QuickJS slow paths stay in sync without bloating
 * patches/quickjs.patch.
 *
 * Split into focused modules included in order:
 *   - aot_rt_abi.c    : ABI offset discovery, shape-ID cache, dispatch, binding, tier-up
 *   - aot_rt_ops.c    : Phase 0/1 slow-path runtime helpers, property/global/instanceof ICs
 *   - aot_rt_ctor.c   : Constructor cache, direct-fill/delegated ctor, fused literal alloc
 *   - aot_rt_regexp.c : RegExp Wasm JIT runtime cache/dispatcher and RegExp.prototype fast paths
 *   - aot_rt_deopt.c  : Mid-function deopt: resume a compiled call in the interpreter
 */

#include "aot_rt_abi.c"
#include "aot_rt_ops.c"
#include "aot_rt_ctor.c"
#include "aot_rt_regexp.c"
#include "aot_rt_deopt.c"
#include "aot_rt_escape.c"
