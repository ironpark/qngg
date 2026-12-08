/*
 * The functions compiled code imports (wasmgen.Hosts), built into libm.wasm
 * from the wasi-libc of the wasi-sdk that builds qjs.wasm, so that they run
 * the very code QuickJS-NG's Math functions and operators run. WebAssembly
 * floating point is deterministic except for NaN payloads, so the results
 * are bit-identical to the interpreter's. See libm.go.
 */
#include <math.h>
#include <stdint.h>

#define EXPORT(name) __attribute__((export_name(#name)))

#define UNARY(name) \
    EXPORT(name) double qngg_##name(double x) { return name(x); }

UNARY(sin)
UNARY(cos)
UNARY(tan)
UNARY(asin)
UNARY(acos)
UNARY(atan)
UNARY(exp)
UNARY(log)
UNARY(log2)
UNARY(log10)
UNARY(cbrt)

EXPORT(atan2) double qngg_atan2(double y, double x) { return atan2(y, x); }

/* Math.hypot(a, b) calls hypot(a, b). */
EXPORT(hypot) double qngg_hypot(double x, double y) { return hypot(x, y); }

/* The % operator. */
EXPORT(fmod) double qngg_fmod(double x, double y) { return fmod(x, y); }

/* js_math_pow in quickjs.c: Math.pow and the ** operator. */
EXPORT(pow) double qngg_pow(double a, double b)
{
    if (!isfinite(b) && fabs(a) == 1)
        return NAN; /* not compatible with IEEE 754 */
    return pow(a, b);
}

/* ECMAScript ToInt32 of any number; generated code inlines |x| < 2^63. */
EXPORT(to_int32_slow) int32_t qngg_to_int32_slow(double x)
{
    if (!isfinite(x))
        return 0;
    double m = fmod(trunc(x), 4294967296.0);
    if (m < 0)
        m += 4294967296.0;
    return (int32_t)(uint32_t)m;
}
