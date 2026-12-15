package aot

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/stretchr/testify/require"
)

// TestMIRO0LoopFallback checks both paths, including an in-loop miss
// after committed iterations and post-increments within the current one.
// No path may leave O0 through a deopt exit.
func TestMIRO0LoopFallback(t *testing.T) {
	mirNoTier2.Store(true)
	defer mirNoTier2.Store(false)

	for _, tc := range []struct {
		name, src string
		op        mir.Op
	}{
		{"mixed", `
 function sum(a,n) {
  var i=0,s=1;
  while (--n>=0) s=(s+a[i++])|0;
  return s;
 }
 [sum([1,2,3],3),sum([1,2,0.5],3),sum([1,2,"x"],3),
  sum([1,2147483647,3],3),sum([1,2],3),sum([4,5],"2")].join()`, mir.OpLoadElemI32},
		{"store", `
 function update(a,n){
  var i=0;
  while (--n>=0) a[i++]=a[i-1]+1;
  return a.join();
 }
 update([1,2,"3",4],4)`, mir.OpStoreElem},
		{"zero", `
 function product(a,n){
  var i=0,p=1;
  while (--n>=0) p=p*a[i++];
  return p;
 }
 String(1/product([1,-2,0],3))`, mir.OpI32Arith},
		{"copy", `
 function copy(a,b,n){
  for(var i=n-1;i>=0;--i)b[i]=a[i];
  return b.join();
 }
 copy([1,"two",3],[],3)`, mir.OpArrayPreExtend},
		{"short-in-place", `
 function negate(a,n){
  for(var i=n-1;i>=0;--i)a[i]=-a[i];
  return a.join();
 }
 negate([1.5,2.5],3)`, mir.OpLoadElemNum},
		{"length", `
 function lengths(a,b,n){
  for(var i=n-1;i>=0;--i)a[i]=b.length;
  return a.join();
 }
 var a=[];lengths(a,a,4)`, mir.OpStoreElem},
		{"aliased-compound", `
 function accumulate(a,b,n){
  var k=0;
  for(var i=0;i<n;i++){
   a[k]+=1.5;
   b[k]+=a.length+b[k];
   ++k;
  }
  return a.join()+":"+b.join();
 }
 var a=[1,2,3];
 [accumulate(a,[4,5,6],3),accumulate(a,a,3)].join("|")`, mir.OpArrayDistinct},
		{"second-store-miss", `
 function update(a,b,n){
  var k=0;
  for(var i=0;i<n;i++){
   a[k]+=0.25;
   b[i*i]=i;
   ++k;
  }
  return a.join()+":"+b.join();
 }
 update([1,2,3],[4,5,6],3)`, mir.OpStoreElem},
		{"capture-on-retry", `
 function outer(width){
  function sum(a) {
   var s=0.5;
   for(var i=0;i<width;i++) s+=a[i*i];
   return s;
  }
  var a=[1,2,3];
  Object.defineProperty(Array.prototype,4,{configurable:true,get:function(){width=3;return 5;}});
  try {return String(sum(a));} finally {delete Array.prototype[4];}
 }
 outer(5)`, mir.OpF64Arith},
		{"effects", `
 function effects(a,b,n) {
  var i=0,s=0;
  while (--n>=0) {a[i]=a[i]+1; s+=b[i++];}
  return a.join()+":"+s;
 }
 effects([1,2,3],[1,2,"3"],3)`, mir.OpPutElem},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := qngg.New(qngg.WithLeakCheck())
			require.NoError(t, err)
			defer func() { require.NoError(t, rt.Close()) }()
			want, err := rt.Eval(t.Context(), tc.src, qngg.WithNonStrict())
			require.NoError(t, err)
			expected := want.String()
			want.Free()

			seen := 0
			mirTrace = func(_ string, f *mir.Func) {
				require.NoError(t, mir.Verify(f))
				for _, b := range f.Blocks {
					require.NotEqual(t, mir.TermDeopt, b.Term.Kind)
				}
				require.Zero(t, countOp(f, mir.OpDeoptIf))
				seen += countOp(f, tc.op)
				if tc.name == "effects" {
					require.Zero(t, countOp(f, mir.OpStoreElem))
				}
			}
			defer func() { mirTrace = nil }()
			v, b, err := Eval(t.Context(), rt, tc.src, EvalConfig{NonStrict: true, DisableSpeculate: true})
			require.NoError(t, err)
			actual := v.String()
			v.Free()
			require.NoError(t, b.Close())
			require.Equal(t, expected, actual)
			require.Positive(t, seen, "expected %v in O0", tc.op)
		})
	}
}

// TestMIRO0Coverage checks both execution and admission. Equal results
// alone would also pass if both compilers skipped the affected function.
func TestMIRO0Coverage(t *testing.T) {

	for _, tc := range []struct {
		name, src, o0Skip string
	}{
		{"with-get", `
function read(o) { let x=7; with(o) { return x } }
[read({x:3}), read({x:4, [Symbol.unscopables]:{x:true}})].join()`,
			"unsupported opcode with_get_var"},
		{"with-ref", `
function update(o) { with(o) { x++ } return o.x }
String(update({x:41}))`, "unsupported opcode with_make_ref"},
		{"direct-eval", `
function direct(s) { "use strict"; let n = 5; eval(s); return n }
String(direct("n += 3"))`, "unsupported opcode eval"},
		{"using", `
let log = [];
function resource() {
  using r = { [Symbol.dispose]() { log.push("disposed") } };
  log.push("body"); throw "caught";
}
try { resource() } catch (e) { log.push(e) }
log.join()`, "unsupported opcode using_check"},
		{"iterator-return", `
let log = [];
function seq(tag, fail) {
  return { [Symbol.iterator]() { return this }, next() { return {value:tag} },
    return() { log.push(tag); if(fail) throw tag; return {} } };
}
function first(fail) {
  try {
    for (let x of seq("outer", false)) for (let y of seq("inner", fail)) return x + y;
  } catch (e) { return "caught " + e }
}
log.push(first(false), first(true)); log.join()`, ""},
		{"large-frame", largeO0Frame(), ""},
		{"computed-class", `
function define(key, Base) {
  try {
    const o = { [key]: class extends Base { value() { return key } } };
    return o[key].name + ":" + String(new o[key]().value());
  } catch (e) { return e.name }
}
[define("cls", Object), define(Symbol("sym"), Object), define("bad", 0)].join()`, ""},
		{"scoped-refs", `
function make(o) {
  with (o) {
    return function refs(arg) {
      let local;
      local ||= "one"; arg &&= "two";
      return function() { local ??= "three"; arg ||= "four"; return local + arg }
    }
  }
}
const f = make({arg:9,local:8});
[f(0)(), f(1)()].join()`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := runO0Case(t, tc.src, false, "")
			require.Equal(t, want, runO0Case(t, tc.src, true, tc.o0Skip))
		})
	}
}

// More than four million local slots across the throwing instructions.
// The resumable builder limits this product. O0 needs only the stack.
func largeO0Frame() string {
	var src strings.Builder
	src.WriteString("function wide(x) { var result")
	for i := range 3000 {
		fmt.Fprintf(&src, ", v%d", i)
	}
	src.WriteString("; v2999 = x;")
	src.WriteString(strings.Repeat("result = {};", 1450))
	src.WriteString("return v2999 + Object.keys(result).length } String(wide('41'))")
	return src.String()
}

func runO0Case(t *testing.T, src string, compiled bool, skip string) string {
	t.Helper()
	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()
	if !compiled {
		v, err := rt.Eval(t.Context(), src, qngg.WithNonStrict())
		require.NoError(t, err)
		defer v.Free()
		return v.String()
	}

	before := mirCounters.MIRFuncs
	v, b, err := Eval(t.Context(), rt, src, EvalConfig{NonStrict: true, DisableSpeculate: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	defer v.Free()
	if skip == "" {
		require.Empty(t, b.Skipped())
	} else {
		require.Len(t, b.Skipped(), 1)
		require.Equal(t, skip, baselineSkipClass(b.Skipped()[0].Reason))
	}
	if compiled {
		require.Positive(t, b.Stats().CompiledFunctions)
		require.Equal(t, b.Stats().CompiledFunctions, mirCounters.MIRFuncs-before)
	}
	return v.String()
}

// TestMIRO0GridLoops checks the plain-array kernels with both automatic
// tiers disabled, including the intermediate arrays, NaN, -0, aliases,
// resize and exceptional exits. The checksum alone also passes if the
// generic loop runs every time, so check the fast versions explicitly.
func TestMIRO0GridLoops(t *testing.T) {
	mirNoTier2.Store(true)
	defer mirNoTier2.Store(false)

	for _, tc := range tier2PlainCases {
		t.Run(tc.name, func(t *testing.T) {
			compiled := map[string]*mir.Func{}
			var last *mir.Func
			mirTrace = func(_ string, f *mir.Func) { last = f }
			mirCompiled = func(label string) {
				name, _, _ := strings.Cut(label, " ")
				compiled[name] = last
			}
			defer func() { mirTrace = nil; mirCompiled = nil }()

			_, st, _, _ := runTier2PlainParity(t, tier2PlainPrelude+tc.body, "grid.js", EvalConfig{DisableSpeculate: true})
			require.Zero(t, st.Tier2Functions)
			for _, name := range []string{"lin_solve", "advect", "project", "set_bnd"} {
				f := compiled[name]
				require.NotNil(t, f, name)
				require.NoError(t, mir.Verify(f))
				for _, b := range f.Blocks {
					require.NotEqual(t, mir.TermDeopt, b.Term.Kind)
				}
				require.Zero(t, countOp(f, mir.OpDeoptIf))
			}
			solve := compiled["lin_solve"]
			require.Positive(t, countOp(solve, mir.OpF64Arith))
			require.Positive(t, countOp(solve, mir.OpLoopRangeOK))
			require.Zero(t, countOp(solve, mir.OpIndexOK))
			require.Zero(t, countOp(solve, mir.OpNumArith))
			var accumulator bool
			for _, b := range solve.Blocks {
				for _, p := range b.Phis {
					accumulator = accumulator || p.Rep == mir.RepFloat64
				}
			}
			require.True(t, accumulator)
			require.Positive(t, countOp(compiled["advect"], mir.OpF64Cmp))
			require.Zero(t, countOp(compiled["advect"], mir.OpElemIsI32))
			require.Positive(t, countOp(compiled["project"], mir.OpArrayDistinct))
			require.Zero(t, countOp(compiled["set_bnd"], mir.OpStoreElem))
		})
	}
}

// TestMIRO0BorrowedCallOperands exercises a local object passed twice,
// a consuming builtin fallback and a re-entrant call that clears the
// closure slot from which the argument was read.
func TestMIRO0BorrowedCallOperands(t *testing.T) {
	const src = `
function inspect(a, b) { return a === b && arguments[0] === a; }
function invoke(f) {
  const o = { x: 41 };
  return [f(o, o), o.x];
}
function run() {
  let slot = { x: 42 };
  function clear() { slot = null; }
  function read(o) { clear(); throw o; }
  function forward() { return read(slot); }
  let caught;
  try { forward(); } catch (e) { caught = e.x; }
  return [invoke(inspect), invoke(Object.is), caught, slot].join();
}
run()`
	require.Equal(t, runO0Case(t, src, false, ""), runO0Case(t, src, true, ""))
}
