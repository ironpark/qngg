package aot

import "github.com/ironpark/qngg"

// Option configures automatic AOT acceleration enabled via WithAOT.
type Option func(*TieredConfig)

// WithAOT returns a qngg.Option that enables automatic hot-function AOT
// compilation (MIR O0 -> O2 speculation + RegExp Wasm JIT) on a Runtime.
//
// The runtime automatically manages the AOT controller's lifecycle: it cleans
// up on Runtime.Close, re-attaches after Runtime.Restore (including in a Pool
// with WithSnapshotReset), and inherits any qngg.WithCache configured on the
// Runtime unless overridden via aot.WithCache or aot.WithCacheDir.
//
//	rt, err := qngg.New(
//		qngg.WithCache(qngg.NewMemoryCache()),
//		aot.WithAOT(),
//	)
//	defer rt.Close()
func WithAOT(opts ...Option) qngg.Option {
	var cfg TieredConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return qngg.WithExtension(func(rt *qngg.Runtime) (func() error, error) {
		ctrl, err := EnableTierUp(rt, cfg)
		if err != nil {
			return nil, err
		}

		return ctrl.Close, nil
	})
}

// WithLegacyBaseline restores baseline Tier 1 and Tier 1.5 speculation,
// overriding QNGG_AOT_MIR for this controller.
//
// Deprecated: This escape hatch will be removed after one release.
func WithLegacyBaseline() Option {
	return func(c *TieredConfig) { c.LegacyBaseline = true }
}

// WithThreshold sets the per-function call count at which QuickJS triggers
// automatic Baseline AOT compilation (default DefaultTierUpThreshold).
func WithThreshold(calls uint16) Option {
	return func(c *TieredConfig) { c.Threshold = calls }
}

// WithCache sets an explicit Cache for AOT-compiled native modules, overriding
// any Cache inherited from qngg.WithCache.
func WithCache(cache Cache) Option {
	return func(c *TieredConfig) { c.Cache = cache }
}

// WithCacheDir sets an on-disk directory cache for AOT-compiled native modules
// when WithCache is not set.
func WithCacheDir(dir string) Option {
	return func(c *TieredConfig) { c.CacheDir = dir }
}

// WithSpeculateThreshold sets the per-function Tier 1 call budget before
// triggering Tier 1.5 speculative recompilation.
func WithSpeculateThreshold(calls uint32) Option {
	return func(c *TieredConfig) { c.SpeculateThreshold = calls }
}

// WithDisableSpeculate disables automatic Tier 1 -> Tier 1.5 speculative
// recompilation.
func WithDisableSpeculate() Option {
	return func(c *TieredConfig) { c.DisableSpeculate = true }
}

// WithSyncSpeculate runs Tier 1.5 speculative recompilation synchronously on
// the Runtime goroutine instead of in a background goroutine.
func WithSyncSpeculate() Option {
	return func(c *TieredConfig) { c.SyncSpeculate = true }
}

// WithRegExpThreshold sets the per-pattern execution count before compiling a
// hot RegExp to WebAssembly.
func WithRegExpThreshold(calls uint16) Option {
	return func(c *TieredConfig) { c.RegExpThreshold = calls }
}

// WithSyncRegExpJIT compiles cold RegExp patterns on the Runtime goroutine
// instead of in the background.
func WithSyncRegExpJIT() Option {
	return func(c *TieredConfig) { c.SyncRegExpJIT = true }
}

// WithDisableRegExpJIT disables dedicated WebAssembly JIT compilation for hot
// RegExp patterns.
func WithDisableRegExpJIT() Option {
	return func(c *TieredConfig) { c.DisableRegExpJIT = true }
}

// WithDisableInterrupts omits loop-backedge interrupt checks in compiled Wasm.
func WithDisableInterrupts() Option {
	return func(c *TieredConfig) { c.DisableInterrupts = true }
}

// WithDisableStackCheck omits the prologue stack check in compiled Wasm.
func WithDisableStackCheck() Option {
	return func(c *TieredConfig) { c.DisableStackCheck = true }
}

// WithFastMath enables opt-in fast pure-Wasm approximations for transcendental
// Math functions (sin, cos, tan, exp, log, pow) instead of exact 0-ULP libm
// calls.
func WithFastMath() Option {
	return func(c *TieredConfig) { c.FastMath = true }
}

// WithLimits bounds QuickJS bytecode decoding resources.
func WithLimits(limits CompileLimits) Option {
	return func(c *TieredConfig) { c.Limits = limits }
}
