package workload

import (
	"context"
	"fmt"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/benchmarks/webtooling"
)

// WebTooling lists the 18 V8 Web Tooling Benchmark workloads, evaluated under
// AOT (aot.EvalBaseline) as BenchmarkWebTooling/*/qngg-aot does. An iteration
// is one run of the workload. The bundles are built by
// scripts/fetch-web-tooling.sh; Start fails if they are missing.
func WebTooling() []Workload {
	out := make([]Workload, len(webtooling.Workloads))

	for i, name := range webtooling.Workloads {
		out[i] = Workload{
			Set:  "webtooling",
			Name: name,
			Start: func(ctx context.Context, opts ...qngg.Option) (Session, error) {
				src, err := webtooling.Script(name)
				if err != nil {
					return nil, fmt.Errorf("load: %w", err)
				}

				opts = append([]qngg.Option{qngg.WithMaxStackSize(webtooling.StackSize)}, opts...)

				return startScript(ctx, src, aot.BaselineConfig{
					Filename:  name + ".js",
					NonStrict: true,
					Limits:    webtooling.AOTLimits,
				}, opts)
			},
		}
	}

	return out
}
