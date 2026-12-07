// Package jsmath computes JavaScript Math functions bit-identically to
// QuickJS-NG as embedded in qjs.wasm.
//
// QuickJS-NG implements Math.sin, Math.pow, the % and ** operators and the
// rest by calling the C library, which in qjs.wasm is wasi-libc as shipped
// in wasi-sdk 34 (wasi-libc commit 2e6fb9d8ee0cdf9e431fbcabe8af3115de000a13,
// tag wasi-sdk-34). Its libm is musl's: FreeBSD msun for the trigonometric
// functions, their inverses, cbrt and log10; ARM optimized-routines for exp,
// log, log2 and pow; musl's own hypot and fmod. Go's math package uses other
// algorithms, whose results differ in the last bits.
//
// This package is a line-by-line port of exactly those sources, data tables
// included, following the code paths they take when compiled for
// WebAssembly: no fused multiply-add (__FP_FAST_FMA unset), FLT_EVAL_METHOD
// 0, no TOINT_INTRINSICS, and WANT_ROUNDING 0 because WebAssembly has only
// round-to-nearest. Each function returns, for every input, the float64
// QuickJS-NG computes, bit for bit, on every GOARCH; NaN results are NaN,
// with an unspecified payload, as in JavaScript.
//
// Go may fuse x*y + z into one fused multiply-add on several architectures,
// which rounds once instead of twice and so changes results. The port
// prevents it by converting every product to float64 explicitly, which the
// Go specification guarantees rounds it: every float64(a*b) below is
// load-bearing and must not be removed.
//
// The ported sources are under the MIT license of musl and its
// permissively licensed upstreams; see the NOTICE file in this directory.
package jsmath
