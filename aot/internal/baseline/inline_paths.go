package baseline

import "sync/atomic"

// InlinePath names a path an inlined body takes instead of aborting, for
// tests to check that the code they run compiled it.
type InlinePath int

// The inline paths counted by InlinePathSites.
const (
	InlinePathOwnLength         InlinePath = iota // get_length of an own `length`
	InlinePathStringTruthy                        // to-boolean of a string or symbol
	InlinePathPushGrow                            // Array.prototype.push growing a full array
	InlinePathStringKeyGet                        // obj[string] of an ordinary object
	InlinePathPolyOwnField                        // a field load of 2-4 receiver shapes
	InlinePathPolyOwnFieldSlots                   // ... whose slots differ by shape
	InlinePathFloatMod                            // % of two numbers by fmod
	InlinePathStringEq                            // ==, ===, != or !== of two strings by contents
	InlinePathStringConcat                        // + of two strings
	inlinePathCount
)

var inlinePathSites [inlinePathCount]atomic.Int64

func countInlinePath(p InlinePath) { inlinePathSites[p].Add(1) }

// InlinePathSites returns the number of sites compiled with path p so far in
// this process.
func InlinePathSites(p InlinePath) int64 { return inlinePathSites[p].Load() }
