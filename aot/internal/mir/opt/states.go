package opt

import "github.com/ironpark/qngg/aot/internal/mir"

// DropStateValues makes every value and constant slot of f's frame states
// dead. O0 code never resumes at a state (it has no deopt exits), so the
// states' uses would only keep values alive: the RC pass would hold or
// dup a reference for each (most of them heap borrows, a closure variable
// read before a call, promoted to a Dup that only the state uses), and DCE
// would keep pure values only states read. The states themselves stay,
// with their slot kinds otherwise intact (Verify still checks them); run
// it before DCE. A pipeline that takes deopt exits (deopt stress, O2) must
// not run it.
func DropStateValues(f *mir.Func) {
	for _, s := range f.States {
		for i := range s.NumSlots() {
			if sl := s.Slot(i); sl.Kind == mir.SlotValue || sl.Kind == mir.SlotConst {
				s.KillSlot(i)
			}
		}
	}
}

// DropStateValuesPass is DropStateValues as a pass.
var DropStateValuesPass = mir.Pass{Name: "dropstates", Run: func(f *mir.Func) error {
	DropStateValues(f)

	return nil
}}
