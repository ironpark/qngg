// Package spec maps runtime IC feedback to MIR O2 inline candidates,
// constructor templates and direct calls. It plans speculative batches,
// reserves fast entries and emits their guarded dispatch helpers. The
// caller supplies MIR lowering for exports and both kinds of fast body.
package spec
