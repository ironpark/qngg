package unit

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// dumpFunc renders the decoded bytecode of fn and its nested functions.
func dumpFunc(sb *strings.Builder, f *qjsbc.File, fn *qjsbc.Func, indent string) {
	fmt.Fprintf(sb, "%sfunc %s kind=%d args=%d vars=%d defargs=%d stack=%d simple=%v\n", indent,
		f.AtomString(fn.Name), fn.Kind, fn.ArgCount, fn.VarCount, fn.DefinedArgCount, fn.StackSize, fn.HasSimpleParams)

	for i, v := range fn.VarDefs {
		fmt.Fprintf(sb, "%s  var[%d] %s scope=%d const=%v lex=%v cap=%v\n", indent, i,
			f.AtomString(v.Name), v.ScopeLevel, v.IsConst, v.IsLexical, v.IsCaptured)
	}

	for i, v := range fn.ClosureVars {
		fmt.Fprintf(sb, "%s  cv[%d] %s idx=%d type=%d const=%v lex=%v\n", indent, i,
			f.AtomString(v.Name), v.VarIdx, v.Type, v.IsConst, v.IsLexical)
	}

	for i, in := range fn.Insts {
		fmt.Fprintf(sb, "%s  %3d pc=%-3d %-22s A=%d B=%d", indent, i, in.PC, in.Op, in.A, in.B)

		if in.Atom != 0 {
			fmt.Fprintf(sb, " atom=%s", f.AtomString(in.Atom))
		}

		if in.Target >= 0 {
			fmt.Fprintf(sb, " ->%d", in.Target)
		}

		sb.WriteString("\n")
	}

	for i, c := range fn.CPool {
		if c.Kind == qjsbc.ConstFunc {
			fmt.Fprintf(sb, "%s  cpool[%d]:\n", indent, i)
			dumpFunc(sb, f, c.Func, indent+"    ")
		} else {
			fmt.Fprintf(sb, "%s  cpool[%d] kind=%d int=%d num=%v str=%q\n", indent, i, c.Kind, c.Int, c.Num, c.Str)
		}
	}
}

// TestDump is a debugging aid: UNIT_DUMP=file.js (or .mjs) prints the
// decoded bytecode, the compile outcome and the IR of that file.
func TestDump(t *testing.T) {
	path := os.Getenv("UNIT_DUMP")
	if path == "" {
		t.Skip("set UNIT_DUMP to a JavaScript file")
	}

	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	rt, err := qngg.New(qngg.WithModuleLoader(func(context.Context, string) (string, error) { return "export const k = 1;", nil }))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = rt.Close() }()

	opts := []qngg.EvalOption{qngg.WithFilename("t.js")}
	if strings.HasSuffix(path, ".mjs") {
		opts = append(opts, qngg.WithModule())
	}

	prog, err := rt.Compile(string(src), opts...)
	if err != nil {
		t.Fatal(err)
	}

	f, err := qjsbc.Decode(prog.Bytes(), qjsbc.Limits{})
	if err != nil {
		t.Fatal(err)
	}

	var sb strings.Builder

	if os.Getenv("UNIT_DUMP_BC") != "" {
		dumpFunc(&sb, f, f.Root, "")
	}

	res, err := Compile(f, Options{})
	if err != nil {
		t.Fatalf("Compile: %v\n%s", err, sb.String())
	}

	for i, m := range res.Funcs {
		fmt.Fprintf(&sb, "COMPILED %+v\n%s\n", m, ir.Format(res.Module.Funcs[i]))
	}

	for _, s := range res.Skipped {
		fmt.Fprintf(&sb, "SKIPPED %+v\n", s)
	}

	t.Log("\n" + sb.String())
}
