package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// localRepStoreCases copy one local into another across a block boundary
// after the source's representation was coarsened in the final type pass (a
// numeric local used as an array index stays boxed; a repF64 local reads as
// vtNum even where it held an int32). Each used to store into an unboxed
// repF64/repI32 local from the wrong Wasm stack slot: invalid Wasm ("type
// mismatch: expected f64, found i32") or a stale value.
var localRepStoreCases = []struct {
	name string
	src  string // defines f; run() returns a JSON string of results
}{
	{
		// lodash's composeArgsRight (blocked jshint and other Web Tooling
		// workloads with invalid Wasm).
		name: "composeArgsRight",
		src: `
function f(args, holders, isCurried) {
  var argsIndex = -1, argsLength = args.length, holdersIndex = -1,
      holdersLength = holders.length, result = [], isUncurried = !isCurried;
  while (++argsIndex < 1) {}
  var offset = argsIndex;
  while (++holdersIndex < holdersLength) {
    if (isUncurried || argsIndex < argsLength) {
      result[offset + holders[holdersIndex]] = args[argsIndex++];
    }
  }
  return result;
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) {
    out.push(f([1, 2, 3], [0], false), f([1, 2, 3], [0, 1], true), f([4], [1, 0], i & 1));
  }
  return JSON.stringify(out);
}`,
	},
	{
		name: "postfixIncLoopThenCopy",
		src: `
function f(a) {
  var k = 0;
  while (k++ < 1) {}
  var off = k;
  var r = [];
  for (var t = 0; t < 2; t++) { r[off + t] = a[k++]; }
  return [r, off];
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) out.push(f([7, 8, 9, 10]));
  return JSON.stringify(out);
}`,
	},
	{
		name: "addAssignLoopThenCopy",
		src: `
function f(a) {
  var k = 0;
  while ((k += 1) < 1) {}
  var off = k;
  var r = [];
  for (var t = 0; t < 2; t++) { r[off + t] = a[k]; k = k + 1; }
  return [r, off];
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) out.push(f([7, 8, 9, 10]));
  return JSON.stringify(out);
}`,
	},
	{
		// int32 copy of a local later widened to float (repF64): the copy
		// is int32 in the first pass but reads as vtNum in the final one.
		name: "int32CopyOfWidenedLocal",
		src: `
function f(n, c) {
  var i = 3;
  if (c) n = n + 1;
  var z = 7;
  var j = i;
  i = i + 0.5;
  return [j * 1000 + i + n + z, typeof j];
}
function run() {
  var out = [];
  for (var x = 0; x < 40; x++) out.push(f(5, x & 1));
  return JSON.stringify(out);
}`,
	},
	{
		// The same, with the source widened to float inside a later loop
		// (its loop-header merge joins int32 and float into vtNum).
		name: "int32CopyBeforeWideningLoop",
		src: `
function f(n) {
  var i = 3;
  if (n > 2) n = n + 1;
  var z = 7;
  var j = i;
  var s = 0;
  for (var t = 0; t < n; t++) {
    s = s + i + j + z;
    i = i / 2;
  }
  return [s, j];
}
function run() {
  var out = [];
  for (var x = 0; x < 40; x++) out.push(f(x % 5));
  return JSON.stringify(out);
}`,
	},
	{
		// s += k (OpAddLoc) into a float local from an array-index local
		// that stays boxed.
		name: "addAssignFromArrayKeyLocal",
		src: `
function f(a, c) {
  var k = 0;
  while (++k < 1) {}
  var s = 0.5;
  if (c) s += k;
  for (var t = 0; t < 2; t++) { s += k; s = s * 2; k++; }
  return [s + a[k]];
}
function run() {
  var out = [];
  for (var x = 0; x < 40; x++) out.push(f([1, 2, 3, 4, 5], x & 1));
  return JSON.stringify(out);
}`,
	},
}

func TestBaselineLocalRepStoreConsistency(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	configs := []struct {
		name string
		cfg  aot.BaselineConfig
	}{
		{"tier1", aot.BaselineConfig{NonStrict: true, DisableSpeculate: true}},
		{"tier1.5", aot.BaselineConfig{NonStrict: true, SpeculateThreshold: 4, SyncSpeculate: true}},
	}

	for _, tc := range localRepStoreCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rtRef, err := qngg.New()
			require.NoError(t, err)
			defer func() { require.NoError(t, rtRef.Close()) }()

			v, err := rtRef.Eval(ctx, tc.src, qngg.WithFilename("ref.js"), qngg.WithNonStrict())
			require.NoError(t, err)
			v.Free()

			want, err := rtRef.EvalAs[string](ctx, `run()`)
			require.NoError(t, err)

			for _, c := range configs {
				t.Run(c.name, func(t *testing.T) {
					rt, err := qngg.New(qngg.WithLeakCheck())
					require.NoError(t, err)
					defer func() { require.NoError(t, rt.Close()) }()

					cfg := c.cfg
					cfg.Filename = tc.name + ".js"

					v, binding, err := aot.EvalBaseline(ctx, rt, tc.src, cfg)
					require.NoError(t, err)
					v.Free()
					defer func() { require.NoError(t, binding.Close()) }()

					assert.Positive(t, binding.Stats().CompiledFunctions)

					got, err := rt.EvalAs[string](ctx, `run()`)
					require.NoError(t, err)
					assert.Equal(t, want, got)
				})
			}
		})
	}
}
