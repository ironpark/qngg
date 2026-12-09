package typescript_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/typescript"
)

const benchSource = `
export enum Kind { Square, Circle }

export interface Shape {
	kind: Kind;
	size: number;
}

export class Registry<T extends Shape> {
	#items: T[] = [];
	constructor(private readonly name: string) {}
	add(item: T): this { this.#items.push(item); return this; }
	total(fn: (s: T) => number): number { return this.#items.reduce((a, s) => a + fn(s), 0); }
}

export function area({ kind, size }: Shape): number {
	return kind === Kind.Square ? size * size : Math.PI * size ** 2;
}

export default new Registry<Shape>("shapes").add({ kind: Kind.Square, size: 2 }).total(area);
`

func BenchmarkTranspile(b *testing.B) {
	for b.Loop() {
		if _, err := typescript.Transpile("shapes.ts", benchSource); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEvalFile runs a TypeScript module in a new runtime each time, as
// a Pool does.
func BenchmarkEvalFile(b *testing.B) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shapes.ts"), []byte(benchSource), 0o644); err != nil {
		b.Fatal(err)
	}

	ctx := context.Background()

	for b.Loop() {
		rt, err := qngg.New(qngg.WithTransform(typescript.Transform), qngg.WithDir(dir))
		if err != nil {
			b.Fatal(err)
		}

		v, err := rt.EvalFile(ctx, "shapes.ts", qngg.WithModule())
		if err != nil {
			b.Fatal(err)
		}

		v.Free()
		rt.Close()
	}
}
