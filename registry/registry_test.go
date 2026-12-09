package registry_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/registry"
	"github.com/ironpark/qngg/typescript"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newCheckedRuntime(t *testing.T, opts ...qngg.Option) *qngg.Runtime {
	t.Helper()

	all := append([]qngg.Option{qngg.WithLeakCheck()}, opts...)

	rt, err := qngg.New(all...)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, rt.Close())
	})

	return rt
}

func mapFS(files map[string]string) fstest.MapFS {
	m := make(fstest.MapFS, len(files))
	for name, content := range files {
		m[name] = &fstest.MapFile{Data: []byte(content)}
	}

	return m
}

func TestCJSBasicsAndWrapperEnv(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"app/main.js": `#!/usr/bin/env node
const util = require('./sub/util');
const resolved = require.resolve('./sub/util');
exports.sum = util.add(10, 32);
exports.filename = __filename;
exports.dirname = __dirname;
exports.sameThis = (this === exports);
exports.modId = module.id;
exports.modFilename = module.filename;
exports.loadedDuringExec = module.loaded;
exports.resolvedUtil = resolved;
// trailing comment without newline`,
		"app/sub/util.js": "\uFEFF" + `
const base = require('../const');
module.exports = {
	add: (a, b) => a + b + base,
	dir: __dirname,
	file: __filename,
};`,
		"app/const.js": `module.exports = 0;`,
	})

	reg := registry.New(registry.WithFS(fsys), registry.WithBaseDir("app"))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	val, err := ms.Require(ctx, "./main")
	require.NoError(t, err)
	defer val.Free()

	got, err := val.As[map[string]any]()
	require.NoError(t, err)
	assert.Equal(t, int64(42), got["sum"])
	assert.Equal(t, "app/main.js", got["filename"])
	assert.Equal(t, "app", got["dirname"])
	assert.Equal(t, true, got["sameThis"])
	assert.Equal(t, "app/main.js", got["modId"])
	assert.Equal(t, "app/main.js", got["modFilename"])
	assert.Equal(t, false, got["loadedDuringExec"])
	assert.Equal(t, "app/sub/util.js", got["resolvedUtil"])

	// module.loaded is true after execution completes.
	loadedAfter, err := rt.EvalAs[bool](ctx, `require.cache["app/main.js"].loaded`, qngg.WithFilename("check.js"))
	require.NoError(t, err)
	assert.True(t, loadedAfter)

	// ModuleSystem.Resolve matches require.resolve.
	resolved, err := ms.Resolve("./sub/util")
	require.NoError(t, err)
	assert.Equal(t, "app/sub/util.js", resolved)
}

func TestCJSCacheAndCircularDependencies(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"counter.js": `
globalThis.__loads = (globalThis.__loads || 0) + 1;
module.exports = { count: globalThis.__loads };
`,
		"a.js": `
exports.done = false;
exports.step = 'a-start';
const b = require('./b');
exports.fromB = { done: b.done, sawA: b.sawA };
exports.done = true;
`,
		"b.js": `
exports.done = false;
const a = require('./a');
exports.sawA = { done: a.done, step: a.step };
exports.done = true;
`,
		"boom.js": `
globalThis.__boomRuns = (globalThis.__boomRuns || 0) + 1;
throw new Error("boom-" + globalThis.__boomRuns);
`,
	})

	reg := registry.New(registry.WithFS(fsys))
	rt := newCheckedRuntime(t)

	_, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// Cache hit returns identical object, and deleting cache entry forces reload.
	got, err := rt.EvalAs[map[string]any](ctx, `
		const c1 = require('./counter');
		const c2 = require('./counter');
		const same = (c1 === c2);
		delete require.cache[require.resolve('./counter')];
		const c3 = require('./counter');
		({ same, first: c1.count, reloaded: c3.count, different: c1 !== c3 });
	`, qngg.WithFilename("cache.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, true, got["same"])
	assert.Equal(t, int64(1), got["first"])
	assert.Equal(t, int64(2), got["reloaded"])
	assert.Equal(t, true, got["different"])

	// Circular CJS dependencies see in-progress exports.
	circ, err := rt.EvalAs[map[string]any](ctx, `
		const a = require('./a');
		({
			aDone: a.done,
			bDone: a.fromB.done,
			bSawADone: a.fromB.sawA.done,
			bSawAStep: a.fromB.sawA.step,
		});
	`, qngg.WithFilename("circ.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, true, circ["aDone"])
	assert.Equal(t, true, circ["bDone"])
	assert.Equal(t, false, circ["bSawADone"])
	assert.Equal(t, "a-start", circ["bSawAStep"])

	// Failed module is removed from require.cache so subsequent require retries.
	_, err = rt.Eval(ctx, `require('./boom')`, qngg.WithFilename("fail1.js"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom-1")

	_, err = rt.Eval(ctx, `require('./boom')`, qngg.WithFilename("fail2.js"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom-2")
}

func TestNativeModulesCJSAndESM(t *testing.T) {
	t.Parallel()

	var initCount atomic.Int32

	fsys := mapFS(map[string]string{
		"node_modules/math/index.js": `module.exports = { add: () => -999 };`,
		"use-esm.mjs": `
			import mathDefault, { add, PI, "foo-bar" as fooBar, class as cls } from "math";
			import * as mathNS from "math";
			import fnDefault, { tag } from "fnmod";
			import prim from "primmod";
			export const result = {
				sum: add(20, 22),
				pi: PI,
				fooBar,
				cls,
				sameDefault: mathDefault === mathNS.default,
				fnRes: fnDefault(7),
				fnTag: tag,
				prim,
			};
		`,
	})

	reg := registry.New(registry.WithFS(fsys))
	reg.RegisterNativeModule("math", func(rt *qngg.Runtime, module *qngg.Value) error {
		initCount.Add(1)

		exports, err := module.Get("exports")
		if err != nil {
			return err
		}
		defer exports.Free()

		if err := exports.Set("PI", 3.14); err != nil {
			return err
		}

		if err := exports.Set("add", func(a, b int) int { return a + b }); err != nil {
			return err
		}

		if err := exports.Set("foo-bar", "hyphen-ok"); err != nil {
			return err
		}

		return exports.Set("class", "reserved-ok")
	})

	reg.RegisterNativeModule("fnmod", func(rt *qngg.Runtime, module *qngg.Value) error {
		fn, err := rt.ToValue(func(x int) int { return x * 3 })
		if err != nil {
			return err
		}
		defer fn.Free()

		if err := fn.Set("tag", "callable"); err != nil {
			return err
		}

		return module.Set("exports", fn)
	})

	reg.RegisterNativeModule("primmod", func(rt *qngg.Runtime, module *qngg.Value) error {
		return module.Set("exports", "primitive-export")
	})

	reg.RegisterNativeModule("broken", func(_ *qngg.Runtime, _ *qngg.Value) error {
		return errors.New("native init failed")
	})

	rt := newCheckedRuntime(t)
	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// 1. CJS require() sees native module (taking precedence over node_modules/math).
	cjsSum, err := rt.EvalAs[int](ctx, `require("math").add(1, 2)`, qngg.WithFilename("cjs.js"))
	require.NoError(t, err)
	assert.Equal(t, 3, cjsSum)
	assert.Equal(t, int32(1), initCount.Load())

	// 2. ESM import reuses the exact same native module instance (singleton!).
	ns, err := ms.Import(ctx, "./use-esm.mjs")
	require.NoError(t, err)
	defer ns.Free()

	resVal, err := ns.Get("result")
	require.NoError(t, err)
	defer resVal.Free()

	res, err := resVal.As[map[string]any]()
	require.NoError(t, err)
	assert.Equal(t, int64(42), res["sum"])
	assert.Equal(t, 3.14, res["pi"])
	assert.Equal(t, "hyphen-ok", res["fooBar"])
	assert.Equal(t, "reserved-ok", res["cls"])
	assert.Equal(t, true, res["sameDefault"])
	assert.Equal(t, int64(21), res["fnRes"])
	assert.Equal(t, "callable", res["fnTag"])
	assert.Equal(t, "primitive-export", res["prim"])
	assert.Equal(t, int32(1), initCount.Load())

	// 3. Same object identity between CJS require() and dynamic import().
	same, err := rt.EvalAs[bool](ctx, `
		const cjs = require("math");
		const esm = await import("math");
		cjs === esm.default;
	`, qngg.WithFilename("ident.js"), qngg.WithTopLevelAwait())
	require.NoError(t, err)
	assert.True(t, same)

	// 4. Error from native module loader propagates cleanly.
	_, err = ms.Require(ctx, "broken")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "native init failed")

	// 5. Unregistering a native module falls back to node_modules.
	reg.RegisterNativeModule("math", nil)

	rt2 := newCheckedRuntime(t)
	_, err = reg.Enable(rt2)
	require.NoError(t, err)

	fallback, err := rt2.EvalAs[int](ctx, `require("math").add(1, 2)`, qngg.WithFilename("fallback.js"))
	require.NoError(t, err)
	assert.Equal(t, -999, fallback)
}

func TestResolutionNodeModulesPackageJSONAndGlobalFolders(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		// Top-level node_modules
		"node_modules/dual/package.json": `{
			"name": "dual",
			"exports": {
				".": {
					"import": "./esm/entry.mjs",
					"require": "./cjs/entry.cjs",
					"default": "./cjs/entry.cjs"
				},
				"./utils": "./shared/utils.js",
				"./features/*": "./features/*.js",
				"./secret": null
			}
		}`,
		"node_modules/dual/esm/entry.mjs": `
			import { suffix } from "./helper.mjs";
			export const mode = "esm-" + suffix;
			export default mode;
		`,
		"node_modules/dual/esm/helper.mjs":   `export const suffix = "ok";`,
		"node_modules/dual/cjs/entry.cjs":    `module.exports = { mode: "cjs-" + require("./helper") };`,
		"node_modules/dual/cjs/helper.js":    `module.exports = "ok";`,
		"node_modules/dual/shared/utils.js":  `export const util = "shared-util";`,
		"node_modules/dual/features/auth.js": `module.exports = { feature: "auth" };`,
		"node_modules/dual/secret.js":        `module.exports = { leaked: true };`,

		// Package with module + main fields (no exports)
		"node_modules/legacy/package.json": `{"name": "legacy", "main": "./cjs.js", "module": "./esm.mjs"}`,
		"node_modules/legacy/cjs.js":       `module.exports = "legacy-cjs";`,
		"node_modules/legacy/esm.mjs":      `export default "legacy-esm";`,

		// Scoped package
		"node_modules/@acme/core/package.json": `{"name": "@acme/core", "main": "./dist/index.js"}`,
		"node_modules/@acme/core/dist/index.js": `
			exports.name = "@acme/core";
			exports.sub = require("./sub");
		`,
		"node_modules/@acme/core/dist/sub.js": `module.exports = "core-sub";`,

		// Shadowed nested node_modules
		"node_modules/dep/index.js":              `module.exports = "outer";`,
		"packages/a/node_modules/dep/index.js":   `module.exports = "inner-a";`,
		"packages/a/index.js":                    `module.exports = require("dep");`,
		"packages/b/index.js":                    `module.exports = require("dep");`,
		"packages/a/esm.mjs":                     `import d from "dep"; export default d;`,
		"packages/b/esm.mjs":                     `import d from "dep"; export default d;`,
		"packages/dirmod/index.json":             `{"from": "index-json"}`,
		"global_libs/shared/index.js":            `module.exports = "from-global-folder";`,
		"global_libs/single.js":                  `export const val = "global-single";`,
		"node_modules/cond-order/package.json":   `{"exports": {".": {"default": "./first.js", "import": "./second.js"}}}`,
		"node_modules/cond-order/first.js":       `export default "first-in-order";`,
		"node_modules/cond-order/second.js":      `export default "second-in-order";`,
		"node_modules/fallback-arr/package.json": `{"exports": {".": [null, {"import": "./arr-esm.mjs"}, "./arr-cjs.cjs"]}}`,
		"node_modules/fallback-arr/arr-esm.mjs":  `export default "from-array-esm";`,
		"node_modules/fallback-arr/arr-cjs.cjs":  `module.exports = "from-array-cjs";`,
		"node_modules/type-mod/package.json":     `{"type": "module", "main": "./index.js"}`,
		"node_modules/type-mod/index.js":         `export const kind = "type-module";`,
	})

	reg := registry.New(
		registry.WithFS(fsys),
		registry.WithGlobalFolders("global_libs"),
	)
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// Conditional exports: import vs require, subpath, wildcard, module vs main, scoped, globalFolders.
	out, err := rt.EvalAs[map[string]any](ctx, `
		const dualCJS = require("dual");
		const dualESM = await import("dual");
		const dualUtils = await import("dual/utils");
		const dualAuth = require("dual/features/auth");
		const legacyCJS = require("legacy");
		const legacyESM = await import("legacy");
		const scoped = require("@acme/core");
		const pkgA = require("./packages/a");
		const pkgB = require("./packages/b");
		const pkgAEsm = await import("./packages/a/esm.mjs");
		const pkgBEsm = await import("./packages/b/esm.mjs");
		const dirJson = require("./packages/dirmod");
		const globDir = require("shared");
		const globFile = await import("single");
		const condOrder = await import("cond-order");
		const arrEsm = await import("fallback-arr");
		const arrCjs = require("fallback-arr");
		const typeMod = await import("type-mod");
		({
			dualCJS: dualCJS.mode,
			dualESM: dualESM.mode,
			dualUtils: dualUtils.util,
			dualAuth: dualAuth.feature,
			legacyCJS,
			legacyESM: legacyESM.default,
			scopedName: scoped.name,
			scopedSub: scoped.sub,
			pkgA,
			pkgB,
			pkgAEsm: pkgAEsm.default,
			pkgBEsm: pkgBEsm.default,
			dirJson: dirJson.from,
			globDir,
			globFile: globFile.val,
			condOrder: condOrder.default,
			arrEsm: arrEsm.default,
			arrCjs,
			typeMod: typeMod.kind,
		});
	`, qngg.WithFilename("test.js"), qngg.WithTopLevelAwait())
	require.NoError(t, err)

	assert.Equal(t, "cjs-ok", out["dualCJS"])
	assert.Equal(t, "esm-ok", out["dualESM"])
	assert.Equal(t, "shared-util", out["dualUtils"])
	assert.Equal(t, "auth", out["dualAuth"])
	assert.Equal(t, "legacy-cjs", out["legacyCJS"])
	assert.Equal(t, "legacy-esm", out["legacyESM"])
	assert.Equal(t, "@acme/core", out["scopedName"])
	assert.Equal(t, "core-sub", out["scopedSub"])
	assert.Equal(t, "inner-a", out["pkgA"])
	assert.Equal(t, "outer", out["pkgB"])
	assert.Equal(t, "inner-a", out["pkgAEsm"])
	assert.Equal(t, "outer", out["pkgBEsm"])
	assert.Equal(t, "index-json", out["dirJson"])
	assert.Equal(t, "from-global-folder", out["globDir"])
	assert.Equal(t, "global-single", out["globFile"])
	assert.Equal(t, "first-in-order", out["condOrder"])
	assert.Equal(t, "from-array-esm", out["arrEsm"])
	assert.Equal(t, "from-array-cjs", out["arrCjs"])
	assert.Equal(t, "type-module", out["typeMod"])

	// Unexported / null-blocked subpaths must fail encapsulation check.
	_, err = ms.Require(ctx, "dual/secret")
	require.ErrorIs(t, err, registry.ErrModuleNotFound)

	_, err = ms.Import(ctx, "dual/secret")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not exported")

	_, err = ms.Import(ctx, "dual/cjs/entry.cjs")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not exported")
}

func TestCJSAndESMInteropAndAsyncGuard(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"cjs-mod.cjs": `
			globalThis.__cjsLoads = (globalThis.__cjsLoads || 0) + 1;
			module.exports = {
				alpha: 1,
				beta: (x) => x * 2,
				loads: globalThis.__cjsLoads,
			};
		`,
		"cjs-in-js.js": `
			exports.greeting = "hello-from-cjs-js";
		`,
		"cjs-prim.cjs": `module.exports = 123;`,
		"cjs-arr.cjs":  `module.exports = [1, 2, 3];`,
		"esm-sync.mjs": `
			globalThis.__esmLoads = (globalThis.__esmLoads || 0) + 1;
			export let count = 1;
			export function bump() { count += 1; return count; }
			export default "esm-default";
		`,
		"esm-tla.mjs": `
			const v = await Promise.resolve(99);
			export const value = v;
			export default v;
		`,
		"esm-parent-tla.mjs": `
			import { value } from "./esm-tla.mjs";
			export const doubled = value * 2;
		`,
		"esm-throw.mjs": `
			throw new RangeError("esm-sync-boom");
		`,
		"esm-imports-cjs.mjs": `
			import cjsDefault, { alpha, beta } from "./cjs-mod.cjs";
			import { greeting } from "./cjs-in-js.js";
			import prim from "./cjs-prim.cjs";
			import arr from "./cjs-arr.cjs";
			export const summary = {
				alpha,
				betaVal: beta(10),
				sameDefault: cjsDefault.alpha === alpha,
				loads: cjsDefault.loads,
				greeting,
				prim,
				arrLen: arr.length,
			};
		`,
		"cjs-requires-esm.cjs": `
			const ns = require("./esm-sync.mjs");
			const before = ns.count;
			const after = ns.bump();
			module.exports = { def: ns.default, before, after, liveCount: ns.count };
		`,
		"esm-cycle-entry.mjs": `
			import c from "./cjs-cycle-back.cjs";
			export const v = c;
		`,
		"cjs-cycle-back.cjs": `
			module.exports = require("./esm-cycle-entry.mjs");
		`,
		"cjs-dynamic-import.cjs": `
			module.exports.loadAsync = () => import("./esm-tla.mjs");
		`,
	})

	reg := registry.New(registry.WithFS(fsys))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// 1. ESM importing CJS (.cjs, .js with CJS markers, primitive, array).
	ns, err := ms.Import(ctx, "./esm-imports-cjs.mjs")
	require.NoError(t, err)
	defer ns.Free()

	sumVal, err := ns.Get("summary")
	require.NoError(t, err)
	defer sumVal.Free()

	sum, err := sumVal.As[map[string]any]()
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum["alpha"])
	assert.Equal(t, int64(20), sum["betaVal"])
	assert.Equal(t, true, sum["sameDefault"])
	assert.Equal(t, int64(1), sum["loads"])
	assert.Equal(t, "hello-from-cjs-js", sum["greeting"])
	assert.Equal(t, int64(123), sum["prim"])
	assert.Equal(t, int64(3), sum["arrLen"])

	// Requiring the already-imported CJS module reuses the cached instance.
	loadsAfter, err := rt.EvalAs[int](ctx, `require("./cjs-mod.cjs").loads`, qngg.WithFilename("cjs-again.js"))
	require.NoError(t, err)
	assert.Equal(t, 1, loadsAfter)

	// 2. CJS requiring synchronous ESM gets live namespace + singleton identity with import.
	cjsEsm, err := rt.EvalAs[map[string]any](ctx, `
		const r = require("./cjs-requires-esm.cjs");
		const imported = await import("./esm-sync.mjs");
		({
			def: r.def,
			before: r.before,
			after: r.after,
			liveCount: r.liveCount,
			importedCount: imported.count,
			esmLoads: globalThis.__esmLoads,
		});
	`, qngg.WithFilename("req-esm.js"), qngg.WithTopLevelAwait())
	require.NoError(t, err)
	assert.Equal(t, "esm-default", cjsEsm["def"])
	assert.Equal(t, int64(1), cjsEsm["before"])
	assert.Equal(t, int64(2), cjsEsm["after"])
	assert.Equal(t, int64(2), cjsEsm["liveCount"])
	assert.Equal(t, int64(2), cjsEsm["importedCount"])
	assert.Equal(t, int64(1), cjsEsm["esmLoads"])

	// 3. CJS requiring async TLA ESM fails cleanly with ErrAsyncModule (direct & transitive).
	_, err = ms.Require(ctx, "./esm-tla.mjs")
	require.ErrorIs(t, err, registry.ErrAsyncModule)

	_, err = ms.Require(ctx, "./esm-parent-tla.mjs")
	require.ErrorIs(t, err, registry.ErrAsyncModule)

	// Also throws a catchable error when called from JS require().
	errMsg, err := rt.EvalAs[string](ctx, `
		try {
			require("./esm-tla.mjs");
			"no-error";
		} catch (e) {
			e.message;
		}
	`, qngg.WithFilename("catch-tla.js"),
	)
	require.NoError(t, err)
	assert.Contains(t, errMsg, "ERR_REQUIRE_ASYNC_MODULE")

	// 4. Synchronous throw in required ESM propagates original RangeError.
	_, err = ms.Require(ctx, "./esm-throw.mjs")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RangeError")
	assert.Contains(t, err.Error(), "esm-sync-boom")

	// 5. Dynamic import() of TLA ESM from CJS works asynchronously!
	tlaVal, err := rt.EvalAs[int](ctx, `
		const mod = require("./cjs-dynamic-import.cjs");
		const ns = await mod.loadAsync();
		ns.value;
	`, qngg.WithFilename("dyn-from-cjs.js"), qngg.WithTopLevelAwait())
	require.NoError(t, err)
	assert.Equal(t, 99, tlaVal)

	// Even after dynamic import() has evaluated the TLA module, synchronous require() still rejects it.
	_, err = ms.Require(ctx, "./esm-tla.mjs")
	require.ErrorIs(t, err, registry.ErrAsyncModule)

	// 6. Circular ESM -> CJS -> synchronous require(same ESM) fails cleanly without crash.
	_, err = ms.Import(ctx, "./esm-cycle-entry.mjs")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "currently loading")
}

func TestJSONModules(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"config.json": `{"port": 8080, "tags": ["a", "b"]}`,
		"bad.json":    `{"unterminated": `,
		"esm.mjs": `
			import cfg1 from "./config.json";
			import cfg2 from "./config.json" with { type: "json" };
			export const port1 = cfg1.port;
			export const port2 = cfg2.port;
			export const tagCount = cfg2.tags.length;
		`,
	})

	reg := registry.New(registry.WithFS(fsys))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// CJS require JSON.
	cfgVal, err := ms.Require(ctx, "./config.json")
	require.NoError(t, err)
	defer cfgVal.Free()

	portVal, err := cfgVal.Get("port")
	require.NoError(t, err)
	assert.Equal(t, int64(8080), portVal.Int64())
	portVal.Free()

	// ESM import JSON (both plain and with { type: "json" }).
	ns, err := ms.Import(ctx, "./esm.mjs")
	require.NoError(t, err)
	defer ns.Free()

	esmPort1, err := ns.Get("port1")
	require.NoError(t, err)
	assert.Equal(t, int64(8080), esmPort1.Int64())
	esmPort1.Free()

	esmPort2, err := ns.Get("port2")
	require.NoError(t, err)
	assert.Equal(t, int64(8080), esmPort2.Int64())
	esmPort2.Free()

	esmTags, err := ns.Get("tagCount")
	require.NoError(t, err)
	assert.Equal(t, int64(2), esmTags.Int64())
	esmTags.Free()

	// Invalid JSON throws SyntaxError in both CJS and ESM.
	_, err = ms.Require(ctx, "./bad.json")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SyntaxError")

	_, err = ms.Import(ctx, "./bad.json")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SyntaxError")
}

func TestTypeScriptTransformerAndCustomExtensions(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"src/types.ts": `
			export interface Point { x: number; y: number; }
			export function distSq(p: Point): number { return p.x * p.x + p.y * p.y; }
		`,
		"src/main.ts": `
			// TypeScript ESM convention: import .ts using .js extension!
			import { distSq, type Point } from "./types.js";
			const p: Point = { x: 3, y: 4 };
			export const result: number = distSq(p);
		`,
		"src/cjs-helper.ts": `
			const scale: number = 10;
			module.exports = { scale: (n: number): number => n * scale };
		`,
	})

	reg := registry.New(
		registry.WithFS(fsys),
		registry.WithBaseDir("src"),
		registry.WithTransformer(typescript.Transform),
		registry.WithExtensions(".ts", ".mts", ".js", ".mjs", ".cjs", ".json"),
	)
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// ESM TypeScript with .js -> .ts remapping.
	ns, err := ms.Import(ctx, "./main")
	require.NoError(t, err)
	defer ns.Free()

	resVal, err := ns.Get("result")
	require.NoError(t, err)
	assert.Equal(t, int64(25), resVal.Int64())
	resVal.Free()

	// EvalModule also runs the transformer.
	evalNS, err := ms.EvalModule(ctx, `
		import { distSq } from "./types";
		export const answer: number = distSq({ x: 5, y: 12 });
	`, "entry.ts")
	require.NoError(t, err)
	defer evalNS.Free()

	ansVal, err := evalNS.Get("answer")
	require.NoError(t, err)
	assert.Equal(t, int64(169), ansVal.Int64())
	ansVal.Free()

	// CJS require() of TypeScript file.
	scaled, err := rt.EvalAs[int](ctx, `require("./cjs-helper").scale(7)`, qngg.WithFilename("cjs-ts.js"))
	require.NoError(t, err)
	assert.Equal(t, 70, scaled)
}

func TestLoaderOptionAndFallbackAndOSDirFS(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "disk.mjs"), []byte(`export const src = "from-disk";`), 0o600))

	virtual := map[string]string{
		"/app/entry.mjs": `
			import { src } from "/disk.mjs";
			import { msg } from "./virtual.js";
			export const combined = msg + ":" + src;
		`,
		"/app/virtual.js": `export const msg = "from-loader";`,
	}

	reg := registry.New(
		registry.WithBaseDir("/app"),
		registry.WithFS(os.DirFS(dir)),
		registry.WithLoader(func(p string) ([]byte, error) {
			if p == "/app/fatal.js" {
				return nil, errors.New("permission denied")
			}

			if data, ok := virtual[p]; ok {
				return []byte(data), nil
			}

			return nil, os.ErrNotExist
		}),
	)

	rt := newCheckedRuntime(t)
	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	ns, err := ms.Import(ctx, "./entry.mjs")
	require.NoError(t, err)
	defer ns.Free()

	combined, err := ns.Get("combined")
	require.NoError(t, err)
	assert.Equal(t, "from-loader:from-disk", combined.String())
	combined.Free()

	// Non-not-exist loader errors abort resolution immediately.
	_, err = ms.Require(ctx, "./fatal.js")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
}

func TestDisableCJSAndDisableESM(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"mod.mjs":   `import { n } from "native"; export const doubled = n * 2;`,
		"mod.cjs":   `const native = require("native"); module.exports = native.n * 3;`,
		"data.json": `{"ok": true}`,
	})

	t.Run("DisableCJS", func(t *testing.T) {
		t.Parallel()

		reg := registry.New(registry.WithFS(fsys), registry.WithDisableCJS())
		reg.RegisterNativeModule("native", func(_ *qngg.Runtime, module *qngg.Value) error {
			return module.Set("exports", map[string]int{"n": 7})
		})

		rt := newCheckedRuntime(t)
		ms, err := reg.Enable(rt)
		require.NoError(t, err)

		ctx := context.Background()

		reqType, err := rt.EvalAs[string](ctx, `typeof require`, qngg.WithFilename("check.js"))
		require.NoError(t, err)
		assert.Equal(t, "undefined", reqType)

		_, err = ms.Require(ctx, "./mod.cjs")
		require.ErrorIs(t, err, registry.ErrCJSDisabled)

		// ESM + native + JSON still work.
		ns, err := ms.Import(ctx, "./mod.mjs")
		require.NoError(t, err)
		defer ns.Free()

		v, err := ns.Get("doubled")
		require.NoError(t, err)
		assert.Equal(t, int64(14), v.Int64())
		v.Free()

		jns, err := ms.Import(ctx, "./data.json")
		require.NoError(t, err)
		defer jns.Free()

		// Importing a CJS module fails with ErrCJSDisabled.
		_, err = ms.Import(ctx, "./mod.cjs")
		require.Error(t, err)
		assert.Contains(t, err.Error(), registry.ErrCJSDisabled.Error())
	})

	t.Run("DisableESM", func(t *testing.T) {
		t.Parallel()

		reg := registry.New(registry.WithFS(fsys), registry.WithDisableESM())
		reg.RegisterNativeModule("native", func(_ *qngg.Runtime, module *qngg.Value) error {
			return module.Set("exports", map[string]int{"n": 7})
		})

		rt := newCheckedRuntime(t)
		ms, err := reg.Enable(rt)
		require.NoError(t, err)

		ctx := context.Background()

		_, err = ms.Import(ctx, "./mod.mjs")
		require.ErrorIs(t, err, registry.ErrESMDisabled)

		_, err = ms.EvalModule(ctx, "export default 1;", "a.mjs")
		require.ErrorIs(t, err, registry.ErrESMDisabled)

		// CJS + native + JSON still work.
		v, err := ms.Require(ctx, "./mod.cjs")
		require.NoError(t, err)
		assert.Equal(t, int64(21), v.Int64())
		v.Free()

		// Requiring an ESM module fails with ErrESMDisabled.
		_, err = ms.Require(ctx, "./mod.mjs")
		require.ErrorIs(t, err, registry.ErrESMDisabled)
	})
}

func TestErrorAndStackTraces(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"cjs-err.js":  "const a = 1;\nfunction explode() {\n  throw new Error('cjs-kaboom');\n}\nexplode();\n",
		"esm-err.mjs": "const a = 1;\nfunction explodeESM() {\n  throw new Error('esm-kaboom');\n}\nexplodeESM();\n",
		"syntax.js":   "function broken( {",
	})

	reg := registry.New(registry.WithFS(fsys))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// CJS runtime error preserves filename and line number in stack trace.
	_, err = ms.Require(ctx, "./cjs-err.js")
	require.Error(t, err)

	var jsErr *qngg.Error
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "cjs-kaboom", jsErr.Message)
	assert.Contains(t, jsErr.Stack, "cjs-err.js:3")

	// ESM runtime error preserves filename and line number in stack trace.
	_, err = ms.Import(ctx, "./esm-err.mjs")
	require.Error(t, err)
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "esm-kaboom", jsErr.Message)
	assert.Contains(t, jsErr.Stack, "esm-err.mjs:3")

	// Syntax error includes filename.
	_, err = ms.Require(ctx, "./syntax.js")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SyntaxError")

	// Built-in qjs:std still works alongside registry.
	ns, err := ms.EvalModule(ctx, `
		import * as std from "qjs:std";
		export const hasSprintf = typeof std.sprintf === "function";
	`, "qjs-builtin.mjs")
	require.NoError(t, err)
	defer ns.Free()

	hasSprintf, err := ns.Get("hasSprintf")
	require.NoError(t, err)
	assert.True(t, hasSprintf.Bool())
	hasSprintf.Free()
}

func TestPoolConcurrencyAndRaceSafety(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"lib/calc.mjs": `
			import { mul } from "native-math";
			let calls = 0;
			export function compute(x) {
				calls += 1;
				return mul(x, 2) + calls;
			}
		`,
		"lib/cjs.cjs": `
			const { compute } = require("./calc.mjs");
			module.exports = { run: (x) => compute(x) };
		`,
	})

	reg := registry.New(registry.WithFS(fsys))
	reg.RegisterNativeModule("native-math", func(_ *qngg.Runtime, module *qngg.Value) error {
		exports, err := module.Get("exports")
		if err != nil {
			return err
		}
		defer exports.Free()

		return exports.Set("mul", func(a, b int) int { return a * b })
	})

	pool, err := qngg.NewPool(4, qngg.WithRuntimeOptions(qngg.WithLeakCheck()), qngg.WithSetup(func(rt *qngg.Runtime) error {
		_, enableErr := reg.Enable(rt)

		return enableErr
	}))
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, pool.Close())
	}()

	const workers = 16

	var wg sync.WaitGroup

	errs := make(chan error, workers)
	ctx := context.Background()

	for i := range workers {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			// Exercise concurrent RegisterNativeModule reads/writes safely.
			if id%4 == 0 {
				name := fmt.Sprintf("dyn-%d", id)
				reg.RegisterNativeModule(name, func(_ *qngg.Runtime, module *qngg.Value) error {
					return module.Set("exports", id)
				})
			}

			got, doErr := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
				return rt.EvalAs[int](ctx, fmt.Sprintf(`
					(() => {
						const c = require("./lib/cjs.cjs");
						return c.run(%d);
					})();
				`, id), qngg.WithFilename(fmt.Sprintf("job-%d.js", id)),
				)
			})
			if doErr != nil {
				errs <- doErr

				return
			}

			// Calls count is >= 1 because runtimes are reused inside the pool.
			if got < id*2+1 {
				errs <- fmt.Errorf("worker %d: unexpected result %d", id, got)
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
}

func TestSnapshotAndRestoreLifecycle(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"pre-esm.mjs": `
			export const greeting = "preloaded-esm";
			export function square(n) { return n * n; }
		`,
		"pre-cjs.cjs": `
			const esm = require("./pre-esm.mjs");
			let hits = 0;
			module.exports = {
				greeting: esm.greeting,
				hit() {
					hits += 1;
					return hits;
				},
				loadLate() {
					return require("./late.cjs");
				},
			};
		`,
		"late.cjs": `module.exports = require("host-info").label;`,
		"late-esm.mjs": `
			import { square } from "./pre-esm.mjs";
			import { label } from "host-info";
			export const out = label + ":" + square(6);
		`,
	})

	reg := registry.New(registry.WithFS(fsys))
	reg.RegisterNativeModule("host-info", func(_ *qngg.Runtime, module *qngg.Value) error {
		return module.Set("exports", map[string]string{"label": "restored"})
	})

	ctx := context.Background()

	// 1. Pre-load pure JS ESM & CJS modules into a base runtime, detach Go
	//    callbacks, and capture a Snapshot.
	base := newCheckedRuntime(t)

	baseMS, err := reg.Enable(base)
	require.NoError(t, err)

	preVal, err := baseMS.Require(ctx, "./pre-cjs.cjs")
	require.NoError(t, err)
	preVal.Free()

	require.NoError(t, baseMS.Detach())

	snap, err := base.Snapshot()
	require.NoError(t, err)

	// 2. Restore into a brand-new runtime and re-enable the registry.
	rt1 := newCheckedRuntime(t, qngg.WithSnapshot(snap))

	ms1, err := reg.Enable(rt1)
	require.NoError(t, err)

	got1, err := rt1.EvalAs[map[string]any](ctx, `
		const pre = require("./pre-cjs.cjs");
		const lateEsm = await import("./late-esm.mjs");
		({
			greeting: pre.greeting,
			hit1: pre.hit(),
			hit2: pre.hit(),
			lateFromPre: pre.loadLate(),
			lateEsm: lateEsm.out,
		});
	`, qngg.WithFilename("run1.js"), qngg.WithTopLevelAwait())
	require.NoError(t, err)
	assert.Equal(t, "preloaded-esm", got1["greeting"])
	assert.Equal(t, int64(1), got1["hit1"])
	assert.Equal(t, int64(2), got1["hit2"])
	assert.Equal(t, "restored", got1["lateFromPre"])
	assert.Equal(t, "restored:36", got1["lateEsm"])

	// 3. In-place Restore discards old callbacks cleanly and resets module state.
	require.NoError(t, rt1.Restore(snap))

	// Without re-enabling, preloaded ESM is still importable and no stale
	// registry callbacks panic.
	sq, err := rt1.EvalAs[int](ctx, `import { square } from "pre-esm.mjs"; export default square(5);`, qngg.WithFilename("no-reg.mjs"), qngg.WithModule())
	require.NoError(t, err)
	assert.Equal(t, 25, sq)

	// Re-enabling after Restore resets hits back to 1.
	ms1Again, err := reg.Enable(rt1)
	require.NoError(t, err)

	preAfter, err := ms1Again.Require(ctx, "./pre-cjs.cjs")
	require.NoError(t, err)
	defer preAfter.Free()

	hitReset, err := preAfter.InvokeAs[int](ctx, "hit")
	require.NoError(t, err)
	assert.Equal(t, 1, hitReset)

	// Unused handle check.
	_ = ms1

	// 4. Pool with WithSnapshotReset re-enables cleanly on every reuse under -race.
	pool, err := qngg.NewPool(2, qngg.WithRuntimeOptions(qngg.WithSnapshot(snap), qngg.WithLeakCheck()), qngg.WithSetup(func(rt *qngg.Runtime) error {
		_, enableErr := reg.Enable(rt)

		return enableErr
	}), qngg.WithSnapshotReset())
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, pool.Close())
	}()

	for range 6 {
		hit, doErr := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
			return rt.EvalAs[int](ctx, `require("./pre-cjs.cjs").hit()`, qngg.WithFilename("pool-reset.js"))
		})
		require.NoError(t, doErr)
		assert.Equal(t, 1, hit)
	}
}

func TestSnapshotWithDisableCJSNoDetachNeeded(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"pure.mjs": `export const value = 777;`,
	})

	reg := registry.New(registry.WithFS(fsys), registry.WithDisableCJS())
	ctx := context.Background()

	base := newCheckedRuntime(t)

	ms, err := reg.Enable(base)
	require.NoError(t, err)

	ns, err := ms.Import(ctx, "./pure.mjs")
	require.NoError(t, err)
	ns.Free()

	// No Go proxy functions were registered on the JS heap when CJS is disabled,
	// so Snapshot succeeds directly without calling Detach.
	snap, err := base.Snapshot()
	require.NoError(t, err)

	restored := newCheckedRuntime(t, qngg.WithSnapshot(snap))

	ms2, err := reg.Enable(restored)
	require.NoError(t, err)

	ns2, err := ms2.Import(ctx, "./pure.mjs")
	require.NoError(t, err)
	defer ns2.Free()

	v, err := ns2.Get("value")
	require.NoError(t, err)
	assert.Equal(t, int64(777), v.Int64())
	v.Free()
}

func TestConfigModuleLoaderBackwardCompatibility(t *testing.T) {
	t.Parallel()

	// Ensure existing Config.ModuleLoader + Config.CWD behavior works identically
	// when no registry is enabled, and coexists cleanly when registry returns not found.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "on-disk.mjs"), []byte(`export const x = 11;`), 0o600))

	rt := newCheckedRuntime(t,
		qngg.WithDir(dir),
		qngg.WithModuleLoader(func(_ context.Context, name string) (string, error) {
			if name == "cfg:mod" {
				return `export const y = 22;`, nil
			}

			return "", fs.ErrNotExist
		}),
	)

	reg := registry.New(registry.WithFS(mapFS(map[string]string{
		"reg.mjs": `export const z = 33;`,
	})))

	_, err := reg.Enable(rt)
	require.NoError(t, err)

	got, err := rt.EvalAs[int](context.Background(), `
		import { x } from "./on-disk.mjs";
		import { y } from "cfg:mod";
		import { z } from "./reg.mjs";
		export default x + y + z;
	`, qngg.WithFilename("mix.mjs"), qngg.WithModule())
	require.NoError(t, err)
	assert.Equal(t, 66, got)
}

func TestRequireInvalidArgsAndEvalModuleErrors(t *testing.T) {
	t.Parallel()

	reg := registry.New()
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// Non-string require argument throws TypeError.
	_, err = rt.Eval(ctx, `require(123)`, qngg.WithFilename("bad-arg.js"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "TypeError")

	_, err = rt.Eval(ctx, `require.resolve(null)`, qngg.WithFilename("bad-resolve.js"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "TypeError")

	// Empty filename in EvalModule returns ErrInvalidFileName.
	_, err = ms.EvalModule(ctx, "export default 1;", "")
	require.ErrorIs(t, err, qngg.ErrInvalidFileName)

	// Nil runtime in Enable returns error.
	_, err = reg.Enable(nil)
	require.Error(t, err)

	// Missing module error mentions the requested specifier.
	_, err = ms.Require(ctx, "./does-not-exist")
	require.ErrorIs(t, err, registry.ErrModuleNotFound)
	assert.True(t, strings.Contains(err.Error(), "does-not-exist"))
}

func TestSyncESMWithNestedAsyncFunctionsAndImportMeta(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"app/nested-async.mjs": `
			export async function fn() { return await Promise.resolve(1); }
			export const arrow = async () => await Promise.resolve(2);
			export class Worker {
				async run() { return await Promise.resolve(3); }
			}
			export const obj = {
				async fetch() { return await Promise.resolve(4); },
			};
			export const url = import.meta.url;
		`,
	})

	reg := registry.New(registry.WithFS(fsys), registry.WithBaseDir("app"))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// Must NOT false-positive as top-level await when required synchronously.
	ns, err := ms.Require(ctx, "./nested-async.mjs")
	require.NoError(t, err)
	defer ns.Free()

	urlVal, err := ns.Get("url")
	require.NoError(t, err)
	assert.Equal(t, "file://app/nested-async.mjs", urlVal.String())
	urlVal.Free()

	sum, err := rt.EvalAs[int](ctx, `
		const m = require("./nested-async.mjs");
		const w = new m.Worker();
		(await m.fn()) + (await m.arrow()) + (await w.run()) + (await m.obj.fetch());
	`, qngg.WithFilename("call-nested.js"), qngg.WithTopLevelAwait())
	require.NoError(t, err)
	assert.Equal(t, 10, sum)
}

func TestExportsEncapsulationAndTraversalBlocked(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"outside.js": `module.exports = "ESCAPED";`,
		"node_modules/dual/package.json": `{
			"name": "dual",
			"exports": {
				"./features/*": "./features/*.js",
				"./secret": null
			}
		}`,
		"node_modules/dual/features/ok.js": `module.exports = "ok";`,
		"node_modules/dual/secret.js":      `module.exports = "SECRET";`,
		"node_modules/legacy/package.json": `{"name": "legacy", "main": "./index.js"}`,
		"node_modules/legacy/index.js":     `module.exports = "legacy";`,
		"node_modules/escape-pkg/package.json": `{
			"name": "escape-pkg",
			"exports": {".": "../../outside.js"}
		}`,
		"node_modules/escape-main/package.json": `{
			"name": "escape-main",
			"main": "../../outside.js"
		}`,
	})

	reg := registry.New(registry.WithFS(fsys))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// Valid wildcard subpath succeeds.
	v, err := ms.Require(ctx, "dual/features/ok")
	require.NoError(t, err)
	assert.Equal(t, "ok", v.String())
	v.Free()

	// All traversal and escape attempts must be rejected.
	for _, spec := range []string{
		"dual/features/../secret",
		"dual/features/../../../outside",
		"legacy/../../outside",
		"escape-pkg",
		"escape-main",
	} {
		_, err = ms.Require(ctx, spec)
		require.ErrorIs(t, err, registry.ErrModuleNotFound, "Require(%q) should fail", spec)

		_, err = ms.Import(ctx, spec)
		require.Error(t, err, "Import(%q) should fail", spec)
	}
}

func TestJSONImportAttributeNeverExecutesJS(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"evil.js":   `globalThis.__pwned = true; export default { ok: true };`,
		"evil.cjs":  `globalThis.__pwnedCjs = true; module.exports = { ok: true };`,
		"data.json": `{"hello": "world"}`,
	})

	reg := registry.New(registry.WithFS(fsys))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	_, err = ms.EvalModule(ctx, `import d from "./evil.js" with { type: "json" }; export default d;`, "a.mjs")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SyntaxError")

	_, err = ms.EvalModule(ctx, `import d from "./evil.cjs" with { type: "json" }; export default d;`, "b.mjs")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SyntaxError")

	pwned, err := rt.EvalAs[bool](ctx, `Boolean(globalThis.__pwned || globalThis.__pwnedCjs)`, qngg.WithFilename("check.js"))
	require.NoError(t, err)
	assert.False(t, pwned)

	// WithModuleLoader with `{ type: "json" }` parses raw JSON and rejects JS.
	rt2 := newCheckedRuntime(t, qngg.WithModuleLoader(func(_ context.Context, name string) (string, error) {
		switch name {
		case "virtual:ok":
			return `{"n": 42}`, nil
		case "virtual:js":
			return `globalThis.__cfgPwned = true; export default 1;`, nil
		default:
			return "", fs.ErrNotExist
		}
	}))

	n, err := rt2.EvalAs[int](ctx, `
		import d from "virtual:ok" with { type: "json" };
		export default d.n;
	`, qngg.WithFilename("cfg-json.mjs"), qngg.WithModule())
	require.NoError(t, err)
	assert.Equal(t, 42, n)

	_, err = rt2.Eval(ctx, `
		import d from "virtual:js" with { type: "json" };
		export default d;
	`, qngg.WithFilename("cfg-evil.mjs"), qngg.WithModule())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SyntaxError")

	cfgPwned, err := rt2.EvalAs[bool](ctx, `Boolean(globalThis.__cfgPwned)`, qngg.WithFilename("check-cfg.js"))
	require.NoError(t, err)
	assert.False(t, cfgPwned)
}

func TestSequentialESMImportThenCJSRequireOfEarlierESM(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"sync.mjs":   `export const answer = 42;`,
		"bridge.cjs": `module.exports = require("./sync.mjs").answer;`,
		"outer.mjs":  `import ans from "./bridge.cjs"; export const got = ans;`,
		// True 3-hop cycle: a.mjs -> b.mjs -> c.cjs -> require("./a.mjs")
		"a.mjs": `import v from "./b.mjs"; export const x = v;`,
		"b.mjs": `import c from "./c.cjs"; export default c;`,
		"c.cjs": `module.exports = require("./a.mjs");`,
	})

	reg := registry.New(registry.WithFS(fsys))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// 1. Load sync.mjs first.
	ns1, err := ms.Import(ctx, "./sync.mjs")
	require.NoError(t, err)
	ns1.Free()

	// 2. Now load outer.mjs -> bridge.cjs -> require("./sync.mjs") must NOT fail with ErrCircularESM.
	ns2, err := ms.Import(ctx, "./outer.mjs")
	require.NoError(t, err)
	defer ns2.Free()

	gotVal, err := ns2.Get("got")
	require.NoError(t, err)
	assert.Equal(t, int64(42), gotVal.Int64())
	gotVal.Free()

	// 3. True 3-hop cycle still fails cleanly with ErrCircularESM.
	_, err = ms.Import(ctx, "./a.mjs")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "currently loading")
}

func TestScannerRegexTemplateDestructuringAndASI(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"cjs-regex.js":        `const re = /export default /; module.exports = re.test("export default 1");`,
		"esm-regex-quote.js":  `const re = /"/; export const ok = re.test('"');`,
		"esm-regex-await.mjs": `export const re = /await /;`,
		"esm-tla-after-re.mjs": `
			const re = /"/;
			export const x = await Promise.resolve(re.test('"') ? 3 : 0);
		`,
		"esm-destruct-params.mjs": `
			export async function fn({ a } = {}) { return await Promise.resolve(a); }
			export const obj = {
				async "run"() { return await Promise.resolve(10); },
				async 0() { return await Promise.resolve(20); },
			};
			export class C {
				async #run() { return await Promise.resolve(30); }
				callPrivate() { return this.#run(); }
			}
		`,
		"esm-template-tla.mjs":  "export const s = `${await Promise.resolve(42)}`;",
		"esm-asi-arrow-tla.mjs": "export const f = () => 1\nexport const x = await Promise.resolve(2)\n",
		"cjs-template-dep.js":   `module.exports = "from-dep";`,
		"cjs-template-req.js":   "const v = `${require('./cjs-template-dep')}`;\nmodule.exports = v;",
	})

	reg := registry.New(registry.WithFS(fsys))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	// CJS with /export default / regex is not misclassified as ESM.
	v1, err := ms.Require(ctx, "./cjs-regex.js")
	require.NoError(t, err)
	assert.True(t, v1.Bool())
	v1.Free()

	// ESM with /"/ regex is properly detected as ESM.
	nsQuote, err := ms.Require(ctx, "./esm-regex-quote.js")
	require.NoError(t, err)

	okVal, err := nsQuote.Get("ok")
	require.NoError(t, err)
	assert.True(t, okVal.Bool())
	okVal.Free()
	nsQuote.Free()

	// Sync ESM with /await / regex is not misclassified as TLA.
	nsRe, err := ms.Require(ctx, "./esm-regex-await.mjs")
	require.NoError(t, err)
	nsRe.Free()

	// Destructuring/default params, string/numeric/private async methods do not false-positive as TLA.
	nsDestruct, err := ms.Require(ctx, "./esm-destruct-params.mjs")
	require.NoError(t, err)
	nsDestruct.Free()

	nestedSum, err := rt.EvalAs[int](ctx, `
		const m = require("./esm-destruct-params.mjs");
		const c = new m.C();
		(await m.fn({ a: 1 })) + (await m.obj.run()) + (await m.obj[0]()) + (await c.callPrivate());
	`, qngg.WithFilename("check-destruct.js"), qngg.WithTopLevelAwait())
	require.NoError(t, err)
	assert.Equal(t, 61, nestedSum)

	// Template `${require(...)}` is recognized as CJS when imported via ESM.
	nsTplCJS, err := ms.Import(ctx, "./cjs-template-req.js")
	require.NoError(t, err)

	tplDef, err := nsTplCJS.Get("default")
	require.NoError(t, err)
	assert.Equal(t, "from-dep", tplDef.String())
	tplDef.Free()
	nsTplCJS.Free()

	// All 3 tricky TLA modules must be rejected by Require() EVEN AFTER Import() succeeds.
	for _, mod := range []string{"./esm-tla-after-re.mjs", "./esm-template-tla.mjs", "./esm-asi-arrow-tla.mjs"} {
		ns, impErr := ms.Import(ctx, mod)
		require.NoError(t, impErr, "Import(%q) should succeed", mod)
		ns.Free()

		_, reqErr := ms.Require(ctx, mod)
		require.ErrorIs(t, reqErr, registry.ErrAsyncModule, "Require(%q) after Import must fail with ErrAsyncModule", mod)
	}
}

func TestUnicodeKeysAndThrowingGettersInESMFacade(t *testing.T) {
	t.Parallel()

	fsys := mapFS(map[string]string{
		"unicode-key.cjs": `module.exports = { '\u2e2f': 123, ok: 456 };`,
		"throwing-getter.cjs": `
			exports.good = 42;
			Object.defineProperty(exports, "deprecated", {
				enumerable: true,
				get() { throw new Error("deprecated export"); },
			});
		`,
		"entry.mjs": `
			import uDef, { ok, "\u2e2f" as uVal } from "./unicode-key.cjs";
			import gDef, { good } from "./throwing-getter.cjs";
			let getterThrew = false;
			try { void gDef.deprecated; } catch (e) { getterThrew = e.message === "deprecated export"; }
			export const result = {
				ok,
				uVal,
				uDefMatch: uDef['\u2e2f'] === 123,
				good,
				gDefGood: gDef.good,
				getterThrew,
			};
		`,
	})

	reg := registry.New(registry.WithFS(fsys))
	rt := newCheckedRuntime(t)

	ms, err := reg.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()

	ns, err := ms.Import(ctx, "./entry.mjs")
	require.NoError(t, err)
	defer ns.Free()

	resVal, err := ns.Get("result")
	require.NoError(t, err)
	defer resVal.Free()

	res, err := resVal.As[map[string]any]()
	require.NoError(t, err)
	assert.Equal(t, int64(456), res["ok"])
	assert.Equal(t, int64(123), res["uVal"])
	assert.Equal(t, true, res["uDefMatch"])
	assert.Equal(t, int64(42), res["good"])
	assert.Equal(t, int64(42), res["gDefGood"])
	assert.Equal(t, true, res["getterThrew"])
}

func TestWithRegistryOptionAndSnapshotRestore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Nil registry fails qngg.New cleanly.
	_, err := qngg.New(registry.WithRegistry(nil))
	require.Error(t, err)

	fsys := mapFS(map[string]string{
		"cjs.cjs": `module.exports = { factor: 6 };`,
		"esm.mjs": `export const base = 7;`,
	})
	reg := registry.New(registry.WithFS(fsys))

	base, err := qngg.New()
	require.NoError(t, err)
	v, err := base.Eval(ctx, `globalThis.bonus = 1;`)
	require.NoError(t, err)
	v.Free()
	snap, err := base.Snapshot()
	require.NoError(t, err)
	require.NoError(t, base.Close())

	rt := newCheckedRuntime(t, qngg.WithSnapshot(snap), registry.WithRegistry(reg))

	check := func() {
		gotCJS, err := rt.EvalAs[int](ctx, `require("./cjs.cjs").factor + bonus`)
		require.NoError(t, err)
		assert.Equal(t, 7, gotCJS)

		gotESM, err := rt.EvalAs[int](ctx, `import { base } from "./esm.mjs"; export default base * require("./cjs.cjs").factor;`, qngg.WithModule())
		require.NoError(t, err)
		assert.Equal(t, 42, gotESM)
	}

	check()

	// Restore must automatically re-attach registry hooks.
	require.NoError(t, rt.Restore(snap))
	check()
}
