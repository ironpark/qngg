package qngg_test

import (
	"context"
	"fmt"
	"log"

	"github.com/ironpark/qngg"
)

func ExampleRuntime_Snapshot() {
	ctx := context.Background()

	// Initialize a JavaScript library once and capture a snapshot.
	base, err := qngg.New()
	if err != nil {
		log.Fatal(err)
	}

	v, err := base.Eval(ctx, `
		globalThis.count = 0;
		globalThis.greet = (name) => {
			globalThis.count++;
			return prefix() + " " + name + " (#" + globalThis.count + ")";
		};
	`, qngg.WithFilename("bundle.js"),
	)
	if err != nil {
		log.Fatal(err)
	}
	v.Free()

	snap, err := base.Snapshot()
	if err != nil {
		log.Fatal(err)
	}
	base.Close()

	// Restore isolated runtimes from the snapshot and bind per-runtime Go functions.
	for _, label := range []string{"TenantA", "TenantB"} {
		rt, err := snap.New()
		if err != nil {
			log.Fatal(err)
		}

		if err := rt.Set("prefix", func() string { return "[" + label + "]" }); err != nil {
			log.Fatal(err)
		}

		msg, err := rt.EvalAs[string](ctx, `greet("Alice")`, qngg.WithFilename("req.js"))
		if err != nil {
			log.Fatal(err)
		}

		fmt.Println(msg)
		rt.Close()
	}

	// Output:
	// [TenantA] Alice (#1)
	// [TenantB] Alice (#1)
}

func ExampleSnapshot_pool() {
	ctx := context.Background()

	base, err := qngg.New()
	if err != nil {
		log.Fatal(err)
	}

	v, err := base.Eval(ctx, `globalThis.double = (n) => n * 2;`, qngg.WithFilename("math.js"))
	if err != nil {
		log.Fatal(err)
	}
	v.Free()

	snap, err := base.Snapshot()
	if err != nil {
		log.Fatal(err)
	}
	base.Close()

	pool, err := qngg.NewPool(4, qngg.WithRuntimeOptions(qngg.WithSnapshot(snap)), qngg.WithSetup(func(rt *qngg.Runtime) error {
		return rt.Set("offset", 1)
	}))
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	out, err := pool.DoAs[int](ctx, func(ctx context.Context, rt *qngg.Runtime) (int, error) {
		return rt.EvalAs[int](ctx, `double(20) + offset`, qngg.WithFilename("calc.js"))
	})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(out)
	// Output:
	// 41
}
