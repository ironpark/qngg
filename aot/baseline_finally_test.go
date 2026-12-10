package aot_test

import "testing"

// TestBaselineNestedFinallyUnreachableHandler covers catch handlers that the
// type dataflow never reaches because their try body cannot throw: the inner
// handler of `try {} finally { try {} finally {} }`, which Babel emits for
// every for-of loop (`sliceIterator` and friends). The baseline compiler used
// to panic with "slice bounds out of range" in emitTransfer on such blocks.
func TestBaselineNestedFinallyUnreachableHandler(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{"empty", `function f() {
			try {} finally { try {} finally {} }
			return 2;
		}
		f();`},
		{"throwing", `function f(d) {
			try {} finally { try {} finally { if (d) throw new Error("x"); } }
			return 2;
		}
		var r = [f(false)];
		try { f(true); } catch (e) { r.push(e.message); }
		JSON.stringify(r);`},
		{"babel-for-of", `function sliceIterator(arr, i) {
			var _arr = [], _n = true, _d = false, _e = undefined;
			try {
				for (var _i = arr[Symbol.iterator](), _s; !(_n = (_s = _i.next()).done); _n = true) {
					_arr.push(_s.value);
					if (i && _arr.length === i) break;
				}
			} catch (err) {
				_d = true;
				_e = err;
			} finally {
				try {
					if (!_n && _i["return"]) _i["return"]();
				} finally {
					if (_d) throw _e;
				}
			}
			return _arr;
		}
		JSON.stringify([sliceIterator(new Set([1, 2, 3]), 2), sliceIterator("abc")]);`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			evalBaselineParity(t, tc.name+".js", tc.src, true)
		})
	}
}
