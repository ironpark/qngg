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
| [perf-v3-roadmap.md](perf-v3-roadmap.md) | Current performance roadmap. P0 and P1 are done. |
| [backlog.md](backlog.md) | Proposed work not yet scheduled |

## Research notes

[research/](research) holds the measurements behind design decisions:

| Document | Contents |
|---|---|
| [mir-milestones.md](research/mir-milestones.md) | Per-milestone MIR migration results, M0–M7b |
| [perf-v3-octane.md](research/perf-v3-octane.md) | Octane profile behind the v3 roadmap |
| [perf-v3-webtooling.md](research/perf-v3-webtooling.md) | Web Tooling profile behind the v3 roadmap |
| [perf-v3-p0.md](research/perf-v3-p0.md), [perf-v3-p1.md](research/perf-v3-p1.md) | Results for each v3 P0 and P1 item |

Superseded baseline-era plans and surveys were removed. They remain in git history before `80bb750`.
