package aot

import (
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/stretchr/testify/require"
)

// TestMIRO0LoopFallback checks both paths, including an in-loop miss
// after committed iterations and post-increments within the current one.
// No path may leave O0 through a deopt exit.
func TestMIRO0LoopFallback(t *testing.T) {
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
