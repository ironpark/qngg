package opt

import (
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/rc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

var escapeSrc = `
function Point(x, y) { this.x = x; this.y = y; }
function Line(a, b) { this.a = a; this.b = b; }
Point.prototype.dot = function (o) { return this.x * o.x + this.y * o.y; };
function local(a, b) {
	var p = new Point(a, b);
	var q = new Point(b, a);
	p.x = p.x + q.y;
	return p.x + q.y;
}
function state(a, b) {
	var p = new Point(a, b);
	g();
	return p.x;
}
function nested(a, b) {
	var l = new Line(new Point(a, b), new Point(b, a));
	g();
	return l.a.x + l.b.y;
}
function escapes(a, b) {
	var p = new Point(a, b);
	g(p);
	return p.x;
}
function method(a, b) {
	var p = new Point(a, b);
	return p.dot;
}
function g() {}
function names(o) { return o.x + o.y + o.a + o.b + o.dot; }
function many(a) {
	var s = 0;
` + strings.Repeat("\ts += new Point(a, a).x + g();\n", MaxVirtualObjects+6) + `	return s;
}
`

// escapeFeedback gives the property sites of f one way each: own x, y, a
// and b at their offsets in the layouts of escapeTemplate (shape 7),
// prototype dot on the holder escapeProto, and atoms (the file's, here).
func escapeFeedback(f *mir.Func, atoms map[string]uint32) *Feedback {
	fb := &Feedback{Sites: make([]SiteFeedback, f.ICCount)}
	off := map[uint32]uint32{atoms["x"]: 0, atoms["y"]: 8, atoms["a"]: 0, atoms["b"]: 8}

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.Site < 0 || v.Op != mir.OpGetField && v.Op != mir.OpPutField {
				continue
			}

			a := uint32(v.Aux)
			w := Way{Shape: 7, SlotOff: off[a]}

			if a == atoms["dot"] {
				w = Way{Shape: 7, SlotOff: 24, Holder: escapeProto, EpochCell: 64}
			}

			fb.Sites[v.Site] = SiteFeedback{State: SiteWays, Ways: []Way{w}, Atom: a}
		}
	}

	return fb
}

const escapeProto = 0x5000

// escapeTemplate returns the template of new Point or new Line.
func escapeTemplate(atoms map[string]uint32, fields ...string) *CtorTemplate {
	t := &CtorTemplate{Guard: mir.CtorGuard{
		Expected: rtabi.ObjectTagThreshold | 0x4000, Proto: rtabi.ObjectTagThreshold | escapeProto,
		Cell: 32, ShapeID: 3,
	}}

	for i, n := range fields {
		t.Atoms = append(t.Atoms, atoms[n])
		t.Fields = append(t.Fields, CtorField{Kind: FieldArg, Arg: i})
	}

	return t
}

func escapeAtoms(f *mir.Func) map[string]uint32 {
	atoms := map[string]uint32{}

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.Op == mir.OpGetField || v.Op == mir.OpPutField {
				atoms[f.AtomName(uint32(v.Aux))] = uint32(v.Aux)
			}
		}
	}

	return atoms
}

func runEscape(t *testing.T, name string, stress bool) (*mir.Func, EscapeStats) {
	t.Helper()

	nf, _ := buildFunc(t, escapeSrc, "names")
	atoms := escapeAtoms(nf)
	f, fn := buildFunc(t, escapeSrc, name)
	fb := escapeFeedback(f, atoms)

	if err := Speculate(f, fb, SpecOptions{Mode: GuardDeopt}); err != nil {
		t.Fatalf("speculate: %v", err)
	}

	err := CtorTemplates(f, CtorOptions{Template: func(v *mir.Value) *CtorTemplate {
		if v.Args[0].Op != mir.OpGetGlobal {
			return nil
		}

		if len(v.Args) == 4 && v.Args[2].Op == mir.OpAllocObj {
			return escapeTemplate(atoms, "a", "b")
		}

		return escapeTemplate(atoms, "x", "y")
	}})
	if err != nil {
		t.Fatalf("ctor: %v", err)
	}

	if err := mir.Verify(f); err != nil {
		t.Fatalf("verify after ctor: %v\n%s", err, mir.Format(f))
	}

	if err := GVN(f, GVNOptions{}); err != nil {
		t.Fatal(err)
	}

	var st EscapeStats
	if err := EscapeAnalysis(f, EscapeOptions{Stats: &st}); err != nil {
		t.Fatalf("escape: %v\n%s", err, mir.Format(f))
	}

	if err := mir.Verify(f); err != nil {
		t.Fatalf("verify after escape: %v\n%s", err, mir.Format(f))
	}

	if err := DCE(f); err != nil {
		t.Fatal(err)
	}

	InferTypes(f, fn)

	if stress {
		if err := mir.DeoptStressPass(mir.DeoptStressOptions{Terminators: true, Inlined: true}).Run(f); err != nil {
			t.Fatalf("stress: %v", err)
		}
	}

	res, err := rc.Insert(f)
	if err != nil {
		t.Fatalf("rc: %v\n%s", err, mir.Format(f))
	}

	if err := rc.VerifyOwnership(f, res); err != nil {
		t.Fatalf("ownership: %v\n%s", err, mir.Format(f))
	}

	if err := mir.Verify(f); err != nil {
		t.Fatalf("verify after rc: %v\n%s", err, mir.Format(f))
	}

	return f, st
}

func virtualStates(f *mir.Func) (states, objects int) {
	for _, s := range f.States {
		if len(s.Objects) > 0 {
			states++
			objects += len(s.Objects)
		}
	}

	return states, objects
}

func TestEscapeScalarReplace(t *testing.T) {
	for _, stress := range []bool{false, true} {
		f, st := runEscape(t, "local", stress)
		if st.Virtual != 2 || count(f, mir.OpAllocObj) != 0 || count(f, mir.OpLoadSlot) != 0 ||
			count(f, mir.OpStoreSlot) != 0 {
			t.Errorf("local: %+v\n%s", st, mir.Format(f))
		}

		f, st = runEscape(t, "state", stress)
		if n, _ := virtualStates(f); st.Virtual != 1 || n == 0 || count(f, mir.OpAllocObj) != 0 {
			t.Errorf("state: %+v, %d states with objects\n%s", st, n, mir.Format(f))
		}

		f, st = runEscape(t, "nested", stress)
		if _, n := virtualStates(f); st.Virtual != 3 || n == 0 || count(f, mir.OpLoadSlot) != 0 {
			t.Errorf("nested: %+v, %d objects in states\n%s", st, n, mir.Format(f))
		}

		f, st = runEscape(t, "escapes", stress)
		if st.Virtual != 0 || count(f, mir.OpAllocObj) != 1 {
			t.Errorf("escapes: %+v\n%s", st, mir.Format(f))
		}

		// Past the bound, allocations stay.
		f, st = runEscape(t, "many", stress)
		if st.Virtual != MaxVirtualObjects || count(f, mir.OpAllocObj) != 6 || st.Escapes["too many"] != 6 {
			t.Errorf("many: %+v", st)
		}

		f, st = runEscape(t, "method", stress)
		if st.Virtual != 1 || count(f, mir.OpAllocObj) != 0 || count(f, mir.OpLoadHolderSlot) != 1 {
			t.Errorf("method: %+v\n%s", st, mir.Format(f))
		}
	}
}
