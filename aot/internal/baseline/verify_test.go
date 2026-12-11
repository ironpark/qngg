package baseline

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

func TestVerifyRefcountRejectsMalformedCFG(t *testing.T) {
	t.Parallel()

	t.Run("nil_cfg", func(t *testing.T) {
		t.Parallel()

		if err := VerifyRefcount(nil); err == nil {
			t.Fatal("expected error for nil CFG")
		}
	})

	t.Run("depth_mismatch_at_merge", func(t *testing.T) {
		t.Parallel()

		fn := &qjsbc.Func{
			VarCount:  1,
			StackSize: 2,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpPushI32, PC: 0, A: 1, Target: -1},
				{Op: qjsbc.OpIfFalse, PC: 1, Target: 3},
				{Op: qjsbc.OpPushI32, PC: 6, A: 2, Target: -1},
				{Op: qjsbc.OpReturn, PC: 7, Target: -1},
			},
		}

		if _, err := buildCFG(fn); err == nil {
			t.Fatal("expected buildCFG to reject stack depth mismatch at merge")
		}
	})

	t.Run("corrupted_cfg_after_depth", func(t *testing.T) {
		t.Parallel()

		fn := &qjsbc.Func{
			StackSize: 2,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpPushI32, PC: 0, A: 42, Target: -1},
				{Op: qjsbc.OpReturn, PC: 5, Target: -1},
			},
		}

		cfg, err := buildCFG(fn)
		if err != nil {
			t.Fatalf("unexpected buildCFG error: %v", err)
		}

		if err := VerifyRefcount(cfg); err != nil {
			t.Fatalf("expected valid CFG to pass VerifyRefcount: %v", err)
		}

		// Corrupt post-instruction depth to ensure VerifyRefcount catches invariant breaks.
		cfg.insts[0].afterDepth = 2
		if err := VerifyRefcount(cfg); err == nil {
			t.Fatal("expected VerifyRefcount to reject corrupted afterDepth")
		}
	})
}
