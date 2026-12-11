package aot

// o2OnlyLines, if set, limits O2 to the functions whose source starts at
// these lines (measurements of a function in O2 behind callers in Tier
// 1.5; a specManager captures it when it is made).
var o2OnlyLines map[int]bool
