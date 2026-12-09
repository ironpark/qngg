# Backlog

## TypeScript AST Type Hints for AOT Optimization

- **Status**: Proposed
- **Areas**: `typescript`, `aot`, `aot/internal/baseline`, `aot/internal/ir`

### Motivation

`qngg/typescript` already parses and strips TypeScript syntax using TypeScript 7 (`github.com/ironpark/exits`). Today those static type annotations are discarded during transpilation, forcing QuickJS and the AOT pipeline to rediscover numeric types, TypedArray kinds, object layouts, and constant enum values purely through runtime Tier 1 warm-up and IC profiling.

### Proposed Design

1. **Hint Extraction (`typescript.TranspileWithHints`)**:
   - Walk the `github.com/ironpark/exits` AST during transpilation (without requiring full type checking) to extract lightweight per-function and per-class metadata:
     - Parameter and local primitive annotations (`number`, `boolean`, `string`) and TypedArray annotations (`Float64Array`, `Float32Array`, `Int32Array`, `Uint32Array`, `Uint8Array`, etc.).
     - Class field declarations and constructor initialization order.
     - `const enum` literal values (inlined or exposed as compile-time constants).
   - Map hints to QuickJS function names / source positions so they attach cleanly to decoded `qjsbc.Func` units.

2. **Tier 1 / Tier 1.5 Static Profile Seeding (Safe Deopt Mode)**:
   - Seed baseline local/argument type inference and speculative unboxing with AST hints while keeping runtime tag/shape deopt guards intact, so TypeScript programs reach peak numeric performance on first execution without waiting for Tier 1.5 warm-up.
   - Pre-seed fixed-shape constructor layouts from class field declarations to eliminate redundant shape transitions.

3. **Tier 2 / SIMD Entry Promotion**:
   - Use TypedArray and `number` parameter annotations to recognize eligible Tier 2 / SIMD128 numeric kernels ahead of runtime call-site observation, still guarded by existing runtime buffer/bounds/aliasing checks.

4. **Optional Strict-Typed AOT Mode**:
   - Provide an opt-in configuration flag for trusted/type-checked TypeScript inputs (`tsc`-verified) that tightens boundary validation (validating annotated types once at entry) and elides redundant inner-loop type guards.

### Non-Goals & Safety Constraints

- Default mode MUST preserve exact ES2023/QuickJS runtime semantics even when TypeScript annotations are inaccurate (since `exits` runs in `isolatedModules` strip-only mode): every unverified hint must remain guarded by a safe fallback/deopt path.
- Zero runtime overhead for plain JavaScript inputs when no hints are attached.
