package aot

import (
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
	mirOverride.Store(mirO0)
	defer mirOverride.Store(0)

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
			v, b, err := EvalBaseline(t.Context(), rt, tc.src, BaselineConfig{NonStrict: true, DisableSpeculate: true})
			require.NoError(t, err)
			actual := v.String()
			v.Free()
			require.NoError(t, b.Close())
			require.Equal(t, expected, actual)
			require.Positive(t, seen, "expected %v in O0", tc.op)
		})
	}
}

// TestMIRO0GridLoops checks the plain-array kernels with both automatic
// tiers disabled, including the intermediate arrays, NaN, -0, aliases,
// resize and exceptional exits. The checksum alone also passes if the
// generic loop runs every time, so check the fast versions explicitly.
func TestMIRO0GridLoops(t *testing.T) {
	mirNoTier2.Store(true)
	defer mirNoTier2.Store(false)
	mirOverride.Store(mirO0)
	defer mirOverride.Store(0)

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

			_, st, _, _ := runTier2PlainParity(t, tier2PlainPrelude+tc.body, "grid.js", BaselineConfig{DisableSpeculate: true})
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
