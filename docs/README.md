# Documentation

## Using qngg

| Document | Contents |
|---|---|
| [aot-reference.md](aot-reference.md) ([한국어](aot-reference.ko.md)) | `aot` package reference: options, binding, skip codes, semantics, cache |
| [building.md](building.md) | Rebuilding and verifying `qjs.wasm`, `libm.wasm` and the Wasmtime libraries |
| [wasmtime-library.md](wasmtime-library.md) ([한국어](wasmtime-library.ko.md)) | Supplying your own Wasmtime library |
| [profiling.md](profiling.md) | Guest and native profiling, categories, reports |
| [FORK.md](FORK.md) | How qngg differs from fastschema/qjs |

## Internals and plans

| Document | Contents |
|---|---|
| [aot.md](aot.md) | AOT compiler architecture and source layout |
| [mir-plan.md](mir-plan.md) | MIR design and the M0–M7 migration record (complete) |
| [perf-v3-roadmap.md](perf-v3-roadmap.md) | Current performance roadmap. P0 is done. |
| [backlog.md](backlog.md) | Proposed work not yet scheduled |

## Research notes

Measurements behind design decisions live in [research/](research):

- **`mir-inventory-*`, `mir-m0*`:** pre-MIR surveys and spikes.
- **`mir-m4*` through `mir-m7b`:** per-milestone results for the MIR migration.
- **`perf-v3-octane`, `perf-v3-webtooling`:** profiles behind the v3 roadmap.
- **Other `perf-v3-*` notes:** results for each item.

## Archive

[archive/](archive) holds superseded plans:

- **[aot-v2-plan.md](archive/aot-v2-plan.md):** the original shared-memory baseline compiler. MIR replaced it.
- **[perf-v2-roadmap.md](archive/perf-v2-roadmap.md):** the baseline-era roadmap.
- **[webassembly-plan.md](archive/webassembly-plan.md):** design of the `webassembly` package, now implemented.
