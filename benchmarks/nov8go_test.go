//go:build !v8go

package benchmarks

import "testing"

// Without the v8go tag the v8go rows are left out, and v8go is not linked;
// see v8go_test.go.

func v8goNewRuntime(b *testing.B) {}

func v8goCompute(b *testing.B, w computeWorkload, want float64, approx bool) {}

func v8goGoCall(b *testing.B) {}

func v8goConvert(b *testing.B) {}

func v8goColdStart(b *testing.B, cs coldScript, check func(*testing.B, string)) {}

func v8goOctane(b *testing.B, src string) {}

func v8goStringScenario(b *testing.B, src, fnName string, arg any, want string) {}

func v8goRequestHandler(b *testing.B, run func(*testing.B, func(*httpRequest) httpResponse)) {}

func v8goCheckRunAll(b *testing.B, js string, got int) {}
