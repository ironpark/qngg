package jsmath_test

import (
	"os"
	"os/exec"
	"regexp"
	"testing"
)

// TestNoFusedMultiplyAdd compiles the package for every architecture on
// which Go fuses x*y + z into a fused multiply-add, and fails if the
// generated code contains one: the C sources are compiled for WebAssembly,
// which has none, and fusing changes results. Every product in the package
// is converted to float64 explicitly to prevent it; this checks that none
// was missed, including on code paths the differential tests cannot reach
// on the machine running them.
func TestNoFusedMultiplyAdd(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the package for six architectures")
	}

	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go command not found")
	}

	fused := regexp.MustCompile(`\bV?FN?M(ADD|SUB)[A-Z0-9]*\b`)

	for _, target := range []struct {
		goarch, env, mul string
	}{
		{"arm64", "", "FMULD"},
		{"amd64", "GOAMD64=v3", "MULSD"},
		{"ppc64le", "GOPPC64=power9", "FMUL"},
		{"s390x", "", "FMUL"},
		{"riscv64", "", "FMULD"},
		{"loong64", "", "MULD"},
	} {
		cmd := exec.Command(goBin, "build", "-gcflags=-S", ".")
		cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+target.goarch, "CGO_ENABLED=0")

		if target.env != "" {
			cmd.Env = append(cmd.Env, target.env)
		}

		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: go build: %v\n%s", target.goarch, err, out)
		}

		muls := regexp.MustCompile(`\s`+target.mul+`\s`).FindAll(out, -1)
		if len(muls) == 0 {
			t.Fatalf("%s: no %s in the assembly listing: the check sees no code", target.goarch, target.mul)
		}

		if m := fused.FindAll(out, -1); len(m) > 0 {
			t.Errorf("%s: %d fused multiply-adds, such as %s", target.goarch, len(m), m[0])
		}

		t.Logf("%s: %d %s, no fused multiply-add", target.goarch, len(muls), target.mul)
	}
}
