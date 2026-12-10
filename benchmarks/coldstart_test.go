package benchmarks

import (
	"context"
	"testing"

	"github.com/dop251/goja"
	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	v8 "github.com/tommie/v8go"
)

// Cold start: the latency until the first result in a fresh runtime, what
// a short-lived embedding (a sandbox per request, a CLI run, a serverless
// invocation) sees. Every op creates a runtime, loads a script, calls its
// run(input) from Go, converts the result to a Go string and closes
// everything again.
//
// QNGG's QuickJS module is compiled once per process; ops reuse that
// compilation unless the variant says otherwise (BenchmarkQNGGFirstRuntime
// measures the first runtime of a process).

type coldScript struct {
	name  string
	src   string // defines run(input), which returns a string
	input string
}

var coldScripts = []coldScript{
	// Marked: the ~60 KB marked library, then one render of ~2.5 KB of
	// Markdown.
	{name: "Marked", src: markedJS + "\nfunction run(md) { return marked.parse(md); }", input: genMarkdown(2)},
	// Small: a few lines of code, the fixed cost of a runtime.
	{name: "Small", src: `function run(s) {
	const words = s.split(" ");
	return words.map(w => w[0].toUpperCase() + w.slice(1)).join(" ") + "!";
}`, input: "hello cold start"},
}

func BenchmarkColdStart(b *testing.B) {
	ctx := context.Background()

	for _, cs := range coldScripts {
		b.Run(cs.name, func(b *testing.B) {
			want := coldReference(b, cs)

			check := func(b *testing.B, got string) {
				b.Helper()

				if got != want {
					checkString(b, got, want)
				}
			}

			// qnggRun calls run in rt and closes rt.
			qnggRun := func(b *testing.B, rt *qngg.Runtime) {
				b.Helper()

				fn, err := rt.Get("run")
				if err != nil {
					b.Fatal(err)
				}

				got, err := fn.CallAs[string](ctx, nil, cs.input)
				if err != nil {
					b.Fatal(err)
				}

				fn.Free()
				check(b, got)
			}

			// qnggEval evaluates the script in a new runtime, plainly if cfg is
			// nil or else with aot.EvalBaseline, and calls run. wantHit is
			// whether EvalBaseline must find its compilation in the cache.
			qnggEval := func(b *testing.B, cfg *aot.BaselineConfig, wantHit bool, opts ...qngg.Option) {
				b.Helper()

				rt, err := qngg.New(opts...)
				if err != nil {
					b.Fatal(err)
				}

				if cfg == nil {
					v, err := rt.Eval(ctx, cs.src, qngg.WithFilename("cold.js"), qngg.WithNonStrict())
					if err != nil {
						b.Fatal(err)
					}

					v.Free()
					qnggRun(b, rt)
					rt.Close()

					return
				}

				v, binding, err := aot.EvalBaseline(ctx, rt, cs.src, *cfg)
				if err != nil {
					b.Fatal(err)
				}

				v.Free()

				if hit := binding.Stats().CacheHit; hit != wantHit {
					b.Fatalf("aot cache hit %v, want %v", hit, wantHit)
				}

				qnggRun(b, rt)
				_ = binding.Close()
				rt.Close()
			}

			b.Run("qngg", func(b *testing.B) {
				for b.Loop() {
					qnggEval(b, nil, false)
				}
			})

			// A Program compiled once skips parsing.
			b.Run("qngg-program", func(b *testing.B) {
				prog, err := qngg.Compile(cs.src, qngg.WithFilename("cold.js"), qngg.WithNonStrict())
				if err != nil {
					b.Fatal(err)
				}

				for b.Loop() {
					rt, err := qngg.New()
					if err != nil {
						b.Fatal(err)
					}

					v, err := rt.Run(ctx, prog)
					if err != nil {
						b.Fatal(err)
					}

					v.Free()
					qnggRun(b, rt)
					rt.Close()
				}
			})

			// A Snapshot taken after loading the script restores the loaded
			// heap into each new runtime.
			b.Run("qngg-snapshot", func(b *testing.B) {
				snap := coldSnapshot(b, cs.src)

				for b.Loop() {
					rt, err := snap.New()
					if err != nil {
						b.Fatal(err)
					}

					qnggRun(b, rt)
					rt.Close()
				}
			})

			// A Pool with WithSnapshotReset reuses one runtime and resets its
			// heap to the snapshot before every Do: isolation without a new
			// runtime.
			b.Run("qngg-pool-reset", func(b *testing.B) {
				snap := coldSnapshot(b, cs.src)

				pool, err := qngg.NewPool(1, qngg.WithRuntimeOptions(qngg.WithSnapshot(snap)), qngg.WithSnapshotReset())
				if err != nil {
					b.Fatal(err)
				}

				b.Cleanup(func() { _ = pool.Close() })

				for b.Loop() {
					err := pool.Do(ctx, func(ctx context.Context, rt *qngg.Runtime) error {
						fn, err := rt.Get("run")
						if err != nil {
							return err
						}
						defer fn.Free()

						out, err := fn.CallAs[string](ctx, nil, cs.input)
						if err != nil {
							return err
						}

						check(b, out)

						return nil
					})
					if err != nil {
						b.Fatal(err)
					}
				}
			})

			aotCfg := &aot.BaselineConfig{Filename: "cold.js", NonStrict: true}

			// aot.EvalBaseline without a cache compiles the script to native
			// code in every op.
			b.Run("qngg-aot", func(b *testing.B) {
				for b.Loop() {
					qnggEval(b, aotCfg, false)
				}
			})

			// With a shared in-memory cache, ops after the first load the
			// compiled script. The RegExp JIT still compiles the hot patterns
			// of each new runtime, which norejit turns off.
			memcache := func(b *testing.B, cfg *aot.BaselineConfig) {
				cache := qngg.NewMemoryCache()
				qnggEval(b, cfg, false, qngg.WithCache(cache))

				for b.Loop() {
					qnggEval(b, cfg, true, qngg.WithCache(cache))
				}
			}

			b.Run("qngg-aot-memcache", func(b *testing.B) { memcache(b, aotCfg) })
			b.Run("qngg-aot-memcache-norejit", func(b *testing.B) {
				cfg := *aotCfg
				cfg.DisableRegExpJIT = true
				memcache(b, &cfg)
			})

			// The process variants model a new process each op: QuickJS's
			// module, and for aot the script's, are loaded from a warm
			// on-disk cache instead of the in-memory compilation of earlier
			// runtimes.
			process := func(b *testing.B, cfg *aot.BaselineConfig) {
				dir := b.TempDir()
				open := func() qngg.Option {
					cache, err := qngg.NewDirCache(dir)
					if err != nil {
						b.Fatal(err)
					}

					return qngg.WithCache(cache)
				}

				qnggEval(b, cfg, false, qngg.WithDisableBuildCache(), open())

				for b.Loop() {
					qnggEval(b, cfg, true, qngg.WithDisableBuildCache(), open())
				}
			}

			b.Run("qngg-process", func(b *testing.B) { process(b, nil) })
			b.Run("qngg-aot-process", func(b *testing.B) { process(b, aotCfg) })

			gojaRun := func(b *testing.B, vm *goja.Runtime) {
				b.Helper()

				run, ok := goja.AssertFunction(vm.Get("run"))
				if !ok {
					b.Fatal("run is not a function")
				}

				v, err := run(goja.Undefined(), vm.ToValue(cs.input))
				if err != nil {
					b.Fatal(err)
				}

				check(b, v.String())
			}

			b.Run("goja", func(b *testing.B) {
				for b.Loop() {
					vm := goja.New()
					if _, err := vm.RunString(cs.src); err != nil {
						b.Fatal(err)
					}

					gojaRun(b, vm)
				}
			})

			// A goja Program compiled once skips parsing.
			b.Run("goja-program", func(b *testing.B) {
				prog, err := goja.Compile("cold.js", cs.src, false)
				if err != nil {
					b.Fatal(err)
				}

				for b.Loop() {
					vm := goja.New()
					if _, err := vm.RunProgram(prog); err != nil {
						b.Fatal(err)
					}

					gojaRun(b, vm)
				}
			})

			v8Run := func(b *testing.B, iso *v8.Isolate, v8ctx *v8.Context) {
				b.Helper()

				fnVal, err := v8ctx.Global().Get("run")
				if err != nil {
					b.Fatal(err)
				}

				fn, err := fnVal.AsFunction()
				if err != nil {
					b.Fatal(err)
				}

				in, err := v8.NewValue(iso, cs.input)
				if err != nil {
					b.Fatal(err)
				}

				v, err := fn.Call(v8ctx.Global(), in)
				if err != nil {
					b.Fatal(err)
				}

				check(b, v.String())
				v.Release()
				in.Release()
				fnVal.Release()
				v8ctx.Close()
				iso.Dispose()
			}

			b.Run("v8go", func(b *testing.B) {
				for b.Loop() {
					iso := v8.NewIsolate()
					v8ctx := v8.NewContext(iso)

					v, err := v8ctx.RunScript(cs.src, "cold.js")
					if err != nil {
						b.Fatal(err)
					}

					v.Release()
					v8Run(b, iso, v8ctx)
				}
			})

			// A V8 code cache created once skips parsing and compiling.
			b.Run("v8go-codecache", func(b *testing.B) {
				iso := v8.NewIsolate()

				script, err := iso.CompileUnboundScript(cs.src, "cold.js", v8.CompileOptions{})
				if err != nil {
					b.Fatal(err)
				}

				// Run the script once so that the cache covers the functions
				// it compiled lazily.
				v8ctx := v8.NewContext(iso)
				if _, err := script.Run(v8ctx); err != nil {
					b.Fatal(err)
				}

				code := script.CreateCodeCache()
				v8ctx.Close()
				iso.Dispose()

				for b.Loop() {
					iso := v8.NewIsolate()

					script, err := iso.CompileUnboundScript(cs.src, "cold.js", v8.CompileOptions{CachedData: code})
					if err != nil {
						b.Fatal(err)
					}

					if code.Rejected {
						b.Fatal("V8 rejected the code cache")
					}

					v8ctx := v8.NewContext(iso)

					v, err := script.Run(v8ctx)
					if err != nil {
						b.Fatal(err)
					}

					v.Release()
					v8Run(b, iso, v8ctx)
				}
			})
		})
	}
}

// coldReference returns the result of run(input) on QuickJS.
func coldReference(b *testing.B, cs coldScript) string {
	b.Helper()

	rt, err := qngg.New()
	if err != nil {
		b.Fatal(err)
	}
	defer rt.Close()

	v, err := rt.Eval(context.Background(), cs.src, qngg.WithNonStrict())
	if err != nil {
		b.Fatal(err)
	}

	v.Free()

	fn, err := rt.Get("run")
	if err != nil {
		b.Fatal(err)
	}
	defer fn.Free()

	want, err := fn.CallAs[string](context.Background(), nil, cs.input)
	if err != nil {
		b.Fatal(err)
	}

	return want
}

// coldSnapshot returns a snapshot of a runtime that loaded src.
func coldSnapshot(b *testing.B, src string) *qngg.Snapshot {
	b.Helper()

	rt, err := qngg.New()
	if err != nil {
		b.Fatal(err)
	}
	defer rt.Close()

	v, err := rt.Eval(context.Background(), src, qngg.WithFilename("cold.js"), qngg.WithNonStrict())
	if err != nil {
		b.Fatal(err)
	}

	v.Free()

	snap, err := rt.Snapshot()
	if err != nil {
		b.Fatal(err)
	}

	return snap
}
