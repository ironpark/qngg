package wasmmod

import (
	"slices"
	"testing"

	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"

	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// TestModuleUsesEveryHelper assembles a module with one exported function that
// calls a runtime import, plus every shared helper and an extra helper, and checks
// the import and function order and that the module validates.
func TestModuleUsesEveryHelper(t *testing.T) {
	t.Parallel()

	abi := rtabi.DefaultABI()
	m := &Module{}

	builders := map[HelperID]func() Func{
		HelperTAGet:         func() Func { return BuildTAGet(&abi) },
		HelperTAPut:         func() Func { return BuildTAPut(&abi) },
		HelperArrAppend:     func() Func { return BuildArrAppend(&abi) },
		HelperCall0:         func() Func { return BuildDirectCallFixed(m, &abi, 0) },
		HelperCall1:         func() Func { return BuildDirectCallFixed(m, &abi, 1) },
		HelperCall2:         func() Func { return BuildDirectCallFixed(m, &abi, 2) },
		HelperCall3:         func() Func { return BuildDirectCallFixed(m, &abi, 3) },
		HelperCallN:         func() Func { return BuildDirectCallVar(m, &abi) },
		HelperIntrArrPush:   func() Func { return BuildIntrArrPush(&abi) },
		HelperIntrArrPop:    func() Func { return BuildIntrArrPop(&abi) },
		HelperIntrArrPushOK: func() Func { return BuildIntrArrPushOK(&abi) },
		HelperIntrArrPopOK:  func() Func { return BuildIntrArrPopOK(&abi) },
	}

	// Register the helpers in reverse to check that Encode orders them by ID.
	for h := helperCount - 1; ; h-- {
		m.UseHelper(h, builders[h])

		if h == 0 {
			break
		}
	}

	lazy := BuildLazyFrameEnter(m, &abi)
	lazy.Debug = "$lazy_frame_enter"
	lazyIdx := m.AddExtraHelper(lazy)

	// f0 calls qjs_rt_free_value (through a fixup) behind a branch that is
	// always taken, and returns JS_UNDEFINED.
	body := &Code{}
	body.Block(wasmenc.TypeVoid)
	body.I32Const(0)
	body.BrIf(0)
	body.LocalGet(0)
	body.U64Const(rtabi.JSUndefined)
	body.CallRT(rtabi.FreeValue)
	body.End()
	body.U64Const(rtabi.JSUndefined)

	m.UseRT(rtabi.FreeValue)
	m.Funcs = append(m.Funcs, Func{Name: "f0", Body: body})

	wasm, imports, names := m.Encode()

	if !slices.IsSorted(importOrder(t, imports)) {
		t.Fatalf("imports %v are not in rtabi.Import order", imports)
	}

	wantNames := []string{"f0"}
	for h := range helperCount {
		wantNames = append(wantNames, helperNames[h])
	}

	wantNames = append(wantNames, "$lazy_frame_enter")
	if !slices.Equal(names, wantNames) {
		t.Fatalf("function names = %v, want %v", names, wantNames)
	}

	if lazyIdx != 0 {
		t.Fatalf("extra helper index = %d, want 0", lazyIdx)
	}

	if err := wasmtime.LoadError(); err != nil {
		t.Fatalf("wasmtime load: %v", err)
	}

	engine := wasmengine.NewEngine()
	defer engine.Close()

	mod, err := wasmtime.NewModule(engine, wasm)
	if err != nil {
		t.Fatalf("module does not validate: %v", err)
	}

	mod.Close()
}

func importOrder(t *testing.T, names []string) []rtabi.Import {
	t.Helper()

	out := make([]rtabi.Import, 0, len(names))

	for _, name := range names {
		found := false

		for i := range rtabi.ImportCount {
			if i.Name() == name {
				out = append(out, i)
				found = true

				break
			}
		}

		if !found {
			t.Fatalf("unknown import %q", name)
		}
	}

	return out
}
