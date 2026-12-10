//go:build v8go

package benchmarks

import (
	"encoding/json"
	"testing"

	v8 "github.com/tommie/v8go"
)

// The v8go rows of the benchmarks. They only build with the v8go tag, because
// linking v8go changes how every other engine in the process performs: its
// allocator shim (PartitionAlloc) takes over malloc for the whole process,
// and Wasmtime's parallel Cranelift compilation then contends on its locks,
// so QNGG's compile and cold-start numbers get many times slower. Run v8go
// with -tags v8go -bench '/v8go' and the other engines without the tag.

func init() {
	webToolingEngines = append(webToolingEngines, webToolingEngine{"v8go", func(tb testing.TB, _, src string) (func() error, func() error) {
		iso := v8.NewIsolate()
		v8ctx := v8.NewContext(iso)
		tb.Cleanup(func() {
			v8ctx.Close()
			iso.Dispose()
		})
		v, err := v8ctx.RunScript(src, "webtooling.js")
		if err != nil {
			tb.Fatal(err)
		}
		v.Release()
		fn := func(name string) func() error {
			fv, err := v8ctx.Global().Get(name)
			if err != nil {
				tb.Fatal(err)
			}
			f, err := fv.AsFunction()
			if err != nil {
				tb.Fatal(err)
			}
			return func() error {
				v, err := f.Call(v8ctx.Global())
				if err == nil {
					v.Release()
				}
				return err
			}
		}
		return fn("run"), fn("tearDown")
	}})
}

func v8goNewRuntime(b *testing.B) {
	b.Run("v8go", func(b *testing.B) {
		for b.Loop() {
			iso := v8.NewIsolate()
			v8ctx := v8.NewContext(iso)

			v, err := v8ctx.RunScript(`1 + 1`, "new.js")
			if err != nil {
				b.Fatal(err)
			}

			v.Release()
			v8ctx.Close()
			iso.Dispose()
		}
	})
}

func v8goCompute(b *testing.B, w computeWorkload, want float64, approx bool) {
	b.Run("v8go", func(b *testing.B) {
		v8ctx, fn := v8FuncNamed(b, nil, w.src, w.fnName)
		iso := v8ctx.Isolate()

		v8Args := make([]v8.Valuer, len(w.args))
		for i, a := range w.args {
			v, err := v8.NewValue(iso, a)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(v.Release)
			v8Args[i] = v
		}

		for b.Loop() {
			v, err := fn.Call(v8ctx.Global(), v8Args...)
			if err != nil {
				b.Fatal(err)
			}

			checkFloat(b, v.Number(), want, approx)
			v.Release()
		}
	})
}

func v8goGoCall(b *testing.B) {
	b.Run("v8go", func(b *testing.B) {
		v8ctx, run := v8Func(b, func(iso *v8.Isolate, global *v8.ObjectTemplate) error {
			add := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
				args := info.Args()
				v, _ := v8.NewValue(iso, int32(args[0].Int32()+args[1].Int32()))

				return v
			})

			return global.Set("add", add)
		}, goCallJS)

		for b.Loop() {
			v, err := run.Call(v8ctx.Global())
			if err != nil {
				b.Fatal(err)
			}

			check(b, v.Integer(), goCallResult)
			v.Release()
		}
	})
}

func v8goConvert(b *testing.B) {
	b.Run("v8go", func(b *testing.B) {
		v8ctx, run := v8Func(b, nil, convertJS)

		for b.Loop() {
			in, err := json.Marshal(sampleOrder)
			if err != nil {
				b.Fatal(err)
			}

			arg, err := v8.JSONParse(v8ctx, string(in))
			if err != nil {
				b.Fatal(err)
			}

			v, err := run.Call(v8ctx.Global(), arg)
			if err != nil {
				b.Fatal(err)
			}

			s, err := v8.JSONStringify(v8ctx, v)
			if err != nil {
				b.Fatal(err)
			}

			var out map[string]any
			if err := json.Unmarshal([]byte(s), &out); err != nil {
				b.Fatal(err)
			}

			arg.Release()
			v.Release()
			checkOrder(b, out)
		}
	})
}

func v8goColdStart(b *testing.B, cs coldScript, check func(*testing.B, string)) {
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
}

func v8goOctane(b *testing.B, src string) {
	b.Run("v8go", func(b *testing.B) {
		v8ctx, run := v8Func(b, nil, src)
		tdVal, err := v8ctx.Global().Get("tearDown")
		if err != nil {
			b.Fatal(err)
		}
		tearDown, err := tdVal.AsFunction()
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() {
			v, err := tearDown.Call(v8ctx.Global())
			if err != nil {
				b.Errorf("tearDown: %v", err)
			} else {
				v.Release()
			}
			tdVal.Release()
		})

		for b.Loop() {
			v, err := run.Call(v8ctx.Global())
			if err != nil {
				b.Fatal(err)
			}
			v.Release()
		}
	})
}

func v8goStringScenario(b *testing.B, src, fnName string, arg any, want string) {
	b.Run("v8go", func(b *testing.B) {
		v8ctx, fn := v8FuncNamed(b, nil, src, fnName)
		iso := v8ctx.Isolate()
		call := func() string {
			var (
				in  *v8.Value
				err error
			)

			if s, ok := arg.(string); ok {
				in, err = v8.NewValue(iso, s)
			} else {
				var raw []byte
				if raw, err = json.Marshal(arg); err == nil {
					in, err = v8.JSONParse(v8ctx, string(raw))
				}
			}

			if err != nil {
				b.Fatal(err)
			}

			v, err := fn.Call(v8ctx.Global(), in)
			if err != nil {
				b.Fatal(err)
			}

			s := v.String()
			v.Release()
			in.Release()

			return s
		}

		scenarioWarmup(func() { checkString(b, call(), want) })

		for b.Loop() {
			if s := call(); len(s) != len(want) {
				checkString(b, s, want)
			}
		}
	})
}

func v8goRequestHandler(b *testing.B, run func(*testing.B, func(*httpRequest) httpResponse)) {
	b.Run("v8go", func(b *testing.B) {
		be := newAPIBackend()
		v8ctx, handle := v8FuncNamed(b, func(iso *v8.Isolate, global *v8.ObjectTemplate) error {
			lookup := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
				u := be.lookupUser(int(info.Args()[0].Int32()))
				if u == nil {
					return v8.Null(iso)
				}

				raw, _ := json.Marshal(u)
				v, _ := v8.JSONParse(info.Context(), string(raw))

				return v
			})

			logFn := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
				args := info.Args()
				be.log(args[0].String(), args[1].String())

				return nil
			})

			rate := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
				v, _ := v8.NewValue(iso, be.checkRate(info.Args()[0].String()))

				return v
			})

			for name, fn := range map[string]*v8.FunctionTemplate{"lookupUser": lookup, "log": logFn, "checkRate": rate} {
				if err := global.Set(name, fn); err != nil {
					return err
				}
			}

			return nil
		}, requestHandlerJS, "handle")

		run(b, func(req *httpRequest) httpResponse {
			raw, err := json.Marshal(req)
			if err != nil {
				b.Fatal(err)
			}

			in, err := v8.JSONParse(v8ctx, string(raw))
			if err != nil {
				b.Fatal(err)
			}

			v, err := handle.Call(v8ctx.Global(), in)
			if err != nil {
				b.Fatal(err)
			}

			out, err := v8.JSONStringify(v8ctx, v)
			if err != nil {
				b.Fatal(err)
			}

			in.Release()
			v.Release()

			var resp httpResponse
			if err := json.Unmarshal([]byte(out), &resp); err != nil {
				b.Fatal(err)
			}

			return resp
		})
	})
}

// v8Func returns a new context, set up with setup, and the function run
// that src defines in it.
func v8Func(
	b *testing.B, setup func(*v8.Isolate, *v8.ObjectTemplate) error, src string,
) (*v8.Context, *v8.Function) {
	b.Helper()

	return v8FuncNamed(b, setup, src, "run")
}

func v8FuncNamed(
	b *testing.B, setup func(*v8.Isolate, *v8.ObjectTemplate) error, src, fnName string,
) (*v8.Context, *v8.Function) {
	b.Helper()

	iso := v8.NewIsolate()
	global := v8.NewObjectTemplate(iso)

	if setup != nil {
		if err := setup(iso, global); err != nil {
			b.Fatal(err)
		}
	}

	v8ctx := v8.NewContext(iso, global)
	b.Cleanup(func() {
		v8ctx.Close()
		iso.Dispose()
	})

	v, err := v8ctx.RunScript(src+"\n"+fnName, "bench.js")
	if err != nil {
		b.Fatal(err)
	}

	run, err := v.AsFunction()
	if err != nil {
		b.Fatal(err)
	}

	return v8ctx, run
}

// v8goCheckRunAll checks that runAll in js returns got on V8 as well.
func v8goCheckRunAll(b *testing.B, js string, got int) {
	b.Helper()

	v8ctx, runAll := v8FuncNamed(b, nil, js, "runAll")

	v, err := runAll.Call(v8ctx.Global())
	if err != nil {
		b.Fatal(err)
	}
	defer v.Release()

	if want := int(v.Integer()); got != want {
		b.Fatalf("runAll() = %d on QuickJS, %d on V8", got, want)
	}
}
