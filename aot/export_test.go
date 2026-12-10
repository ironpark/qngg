package aot

// EscapeStats exposes Tier 1.5 escape-analysis diagnostic counters to
// external package aot_test tests without exporting process-global state in
// the public package API.
type EscapeStats = escapeStats

// SpecEscapeStats returns cumulative Tier 1.5 escape-analysis diagnostics.
func SpecEscapeStats() EscapeStats {
	return specEscapeStats()
}
