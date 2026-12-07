package qjsbc

// Default Limits values (see the Limits field comments).
const (
	defaultMaxBytecodeBytes = 16 << 20
	defaultMaxAtoms         = 1_000_000
	defaultMaxObjects       = 100_000
	defaultMaxFunctions     = 65_535
	defaultMaxInstructions  = 1_000_000
	defaultMaxNesting       = 128
)

// WithDefaults returns l with every zero field replaced by its default.
func (l Limits) WithDefaults() Limits {
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}

	def(&l.MaxBytecodeBytes, defaultMaxBytecodeBytes)
	def(&l.MaxAtoms, defaultMaxAtoms)
	def(&l.MaxObjects, defaultMaxObjects)
	def(&l.MaxFunctions, defaultMaxFunctions)
	def(&l.MaxInstructions, defaultMaxInstructions)
	def(&l.MaxNesting, defaultMaxNesting)

	return l
}
