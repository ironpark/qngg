// Driver appended after one Web Tooling Benchmark workload bundle
// (dist/<name>.js, which defines the global WebToolingBenchmark = {name, fn}).
// The Go side prepends `var __wtbExpected = "<summary>";` (see expected.json).
//
// run() executes exactly one upstream fn() call (one Benchmark.js "run" of the
// workload). It only keeps references to the first and the last result, so no
// verification work happens inside the timed loop. tearDown() checks that a
// cheap, engine-independent summary of the first result matches the reference
// recorded from Node.js, and that the last result summarizes the same (except
// for babel, see below). summary() returns the first result's summary. The
// driver is ES5 so it loads on every engine.
//
// babel: @babel/standalone 7.0.0-beta.32 re-inserts its (mutated, cached)
// helper functions on every transform, so its output grows by ~0.6 KB per run
// (upstream behavior, also under Benchmark.js). Only its first result is
// compared against the reference; later ones must merely summarize.
var __wtbFirst;
var __wtbLast;
var __wtbRuns = 0;

function run() {
  __wtbLast = WebToolingBenchmark.fn();
  if (__wtbRuns++ === 0) __wtbFirst = __wtbLast;
}

// FNV-1a over UTF-16 code units.
function __wtbHash(s) {
  var h = 0x811c9dc5;
  for (var i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return (h >>> 0).toString(16);
}

// Counts AST nodes (objects with a string "type") and sums their start/end
// offsets, which is enough to tell apart two parses of the same input without
// serializing multi-megabyte ASTs.
function __wtbAst(root) {
  var nodes = 0;
  var offsets = 0;
  var stack = [root];
  while (stack.length) {
    var v = stack.pop();
    if (v === null || typeof v !== "object") continue;
    if (Array.isArray(v)) {
      for (var i = 0; i < v.length; i++) stack.push(v[i]);
      continue;
    }
    if (typeof v.type === "string") {
      nodes++;
      if (typeof v.start === "number") offsets += v.start;
      if (typeof v.end === "number") offsets += v.end;
    }
    var keys = Object.keys(v);
    for (var k = 0; k < keys.length; k++) {
      if (keys[k] !== "loc") stack.push(v[keys[k]]);
    }
  }
  return "ast" + nodes + "/" + offsets;
}

function __wtbSummary(v) {
  if (v === undefined) return "undefined";
  if (v === null || typeof v === "number" || typeof v === "boolean") {
    return String(v);
  }
  if (typeof v === "string") return "str" + v.length + ":" + __wtbHash(v);
  if (Array.isArray(v)) {
    var parts = [];
    for (var i = 0; i < v.length; i++) parts.push(__wtbSummary(v[i]));
    return "[" + parts.join(",") + "]";
  }
  // terser and uglify-js report failures through result.error.
  if (v.error) throw v.error;
  if (typeof v.code === "string") {
    var s = "code:" + __wtbSummary(v.code);
    if (Array.isArray(v.warnings)) s += ":warnings" + v.warnings.length;
    return s;
  }
  if (typeof v.outputText === "string") {
    return (
      "ts:" + __wtbSummary(v.outputText) + ":diag" + (v.diagnostics || []).length
    );
  }
  if (typeof v.type === "string") return __wtbAst(v);
  throw new Error("web-tooling: unexpected result shape: " + Object.keys(v));
}

function summary() {
  if (__wtbRuns === 0) throw new Error("web-tooling: run() was never called");
  return __wtbSummary(__wtbFirst);
}

function tearDown() {
  var name = WebToolingBenchmark.name;
  var got = summary();
  if (got !== __wtbExpected) {
    throw new Error(
      "web-tooling " + name + ": first result summary " + got +
        " does not match expected " + __wtbExpected
    );
  }
  var last = __wtbSummary(__wtbLast);
  if (name !== "babel" && last !== got) {
    throw new Error(
      "web-tooling " + name + ": result summary of run " + __wtbRuns + " " +
        last + " differs from the first run's " + got
    );
  }
}
