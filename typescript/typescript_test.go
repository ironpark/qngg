package typescript_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/typescript"
)

func newRuntime(t *testing.T, files map[string]string) *qngg.Runtime {
	t.Helper()

	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	rt, err := qngg.New(qngg.WithTransform(typescript.Transform), qngg.WithDir(dir))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	return rt
}

func TestModules(t *testing.T) {
	rt := newRuntime(t, map[string]string{
		"main.ts": `
import type { Shape } from "./shapes.js";
import { area, Kind } from "./shapes.js";
import { sum } from "./util";

const shapes: Shape[] = [
	{ kind: Kind.Square, size: 2 },
	{ kind: Kind.Circle, size: 1 },
];

export default sum(shapes.map(area)).toFixed(2);
`,
		"shapes.ts": `
export enum Kind { Square, Circle }

export interface Shape {
	kind: Kind;
	size: number;
}

export function area({ kind, size }: Shape): number {
	return kind === Kind.Square ? size * size : Math.PI * size ** 2;
}
`,
		"util/index.mts": `export const sum = (xs: readonly number[]): number => xs.reduce((a, b) => a + b, 0);`,
	})

	v, err := rt.EvalFile(context.Background(), "main.ts", qngg.WithModule())
	require.NoError(t, err)
	defer v.Free()

	assert.Equal(t, "7.14", v.String())
}

func TestScripts(t *testing.T) {
	rt := newRuntime(t, nil)

	v, err := rt.Eval(context.Background(), `
class Counter {
	#count: number = 0;
	constructor(private readonly step: number) {}
	next(): number { return this.#count += this.step; }
}

const c = new Counter(3);
c.next();
c.next() satisfies number;
`, qngg.WithFilename("script.ts"),
	)
	require.NoError(t, err)
	defer v.Free()

	assert.Equal(t, int64(6), v.Int64())
}

func TestDecorators(t *testing.T) {
	rt := newRuntime(t, nil)

	v, err := rt.Eval(context.Background(), `
const calls: string[] = [];

function logged<T extends (...args: any[]) => any>(fn: T, ctx: ClassMethodDecoratorContext): T {
	return function (this: unknown, ...args: any[]) {
		calls.push(String(ctx.name));
		return fn.apply(this, args);
	} as T;
}

class Greeter {
	@logged
	greet(name: string) { return "hi " + name; }
}

new Greeter().greet("ts") + " " + calls.join();
`, qngg.WithFilename("decorators.ts"),
	)
	require.NoError(t, err)
	defer v.Free()

	assert.Equal(t, "hi ts greet", v.String())
}

func TestTypeErrorsDoNotStopCode(t *testing.T) {
	rt := newRuntime(t, nil)

	v, err := rt.Eval(context.Background(), `const n: number = "not a number" as any as string; n`, qngg.WithFilename("types.ts"))
	require.NoError(t, err)
	defer v.Free()

	assert.Equal(t, "not a number", v.String())
}

func TestSyntaxErrors(t *testing.T) {
	rt := newRuntime(t, map[string]string{
		"main.ts":   `import { f } from "./broken"; f()`,
		"broken.ts": "export function f(x: number {\n\treturn x\n}",
	})

	_, err := rt.EvalFile(context.Background(), "main.ts", qngg.WithModule())

	var jsErr *qngg.Error
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "SyntaxError", jsErr.Name)
	assert.Contains(t, jsErr.Message, "broken.ts:1:29: ',' expected. (TS1005)")
}

func TestTransform(t *testing.T) {
	js := "let x: number = 1"

	out, err := typescript.Transform("a.js", js)
	require.NoError(t, err)
	assert.Equal(t, js, out, "JavaScript is left alone")

	out, err = typescript.Transform("a.d.ts", js)
	require.NoError(t, err)
	assert.Equal(t, js, out, "declaration files are left alone")

	out, err = typescript.Transform("a.ts", js)
	require.NoError(t, err)
	assert.NotContains(t, out, "number")
}

func TestTransformCache(t *testing.T) {
	src := "export const n: number = 1"

	first, err := typescript.Transform("cached.ts", src)
	require.NoError(t, err)

	again, err := typescript.Transform("cached.ts", src)
	require.NoError(t, err)
	assert.Equal(t, first, again)

	// Errors are not cached, and the same source under another name is
	// compiled for that name.
	for range 2 {
		_, err = typescript.Transform("broken.ts", "let x: = 1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "broken.ts:1:")
	}

	_, err = typescript.Transform("other.ts", "let x: = 1")
	assert.Contains(t, err.Error(), "other.ts:1:")
}
