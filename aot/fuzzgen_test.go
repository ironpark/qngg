package aot

import (
	"encoding/binary"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// ─────────────────────────────────────────────────────────────────────────
// A structure-aware mutator of QuickJS bytecode images (FuzzCompileMutated)
//
// bcScan walks the wire format of an image tolerantly, the way
// internal/qjsbc reads it, and records where each function's header
// counts, variable and closure tables, constant-pool values and
// instruction bytes are. Instruction boundaries come from qjsbc.Decode
// (Inst.PC), whose Funcs are in the same pre-order as the walk. Mutations
// then hit those regions, keep the image's framing consistent where that
// is the point (byte_code_len follows an insertion), and the checksum is
// recomputed afterwards so that every mutant reaches the decoder's
// semantic checks and, when those pass, the compiler.
// ─────────────────────────────────────────────────────────────────────────

// bcSpan is the half-open byte range [start, end) of an image.
type bcSpan struct{ start, end int }

func (s bcSpan) len() int { return s.end - s.start }

// bcFuncWire is where the parts of one function bytecode object are.
type bcFuncWire struct {
	header  bcSpan    // flags through local_count
	counts  [6]bcSpan // arg_count, var_count, defined_arg_count, stack_size, var_ref_count, closure_var_count
	codeLen bcSpan    // the byte_code_len LEB128
	tables  bcSpan    // variable definitions and closure variables
	code    bcSpan    // the instructions
}

// bcWire is the layout of an image.
type bcWire struct {
	atoms  bcSpan
	funcs  []bcFuncWire // pre-order, like qjsbc.File.Funcs
	values []bcSpan     // constant-pool values other than functions
}

// bcWalker reads an image without validating more than it needs to stay
// in bounds. Any inconsistency sets bad.
type bcWalker struct {
	buf   []byte
	pos   int
	bad   bool
	depth int
	w     bcWire
}

func (r *bcWalker) u8() byte {
	if r.bad || r.pos >= len(r.buf) {
		r.bad = true

		return 0
	}

	r.pos++

	return r.buf[r.pos-1]
}

func (r *bcWalker) uleb() uint32 {
	var v uint32

	for i := range 5 {
		b := r.u8()
		v |= uint32(b&0x7F) << (7 * i)

		if b&0x80 == 0 {
			return v
		}
	}

	r.bad = true

	return 0
}

func (r *bcWalker) skip(n uint64) {
	if r.bad || n > uint64(len(r.buf)-r.pos) {
		r.bad = true

		return
	}

	r.pos += int(n)
}

func (r *bcWalker) str() {
	hdr := r.uleb()
	n := uint64(hdr >> 1)

	if hdr&1 != 0 {
		n *= 2
	}

	r.skip(n)
}

// scanBytecode returns the layout of img, or false if img is not an image
// the walk understands (most mutants of the fuzzer's own are not).
func scanBytecode(img []byte) (bcWire, bool) {
	r := &bcWalker{buf: img, pos: 5}
	if len(img) < 6 {
		return bcWire{}, false
	}

	n := r.uleb()
	for i := uint32(0); i < n && !r.bad; i++ {
		typ := r.u8()

		switch {
		case typ&0xC0 == 0xC0:
			r.uleb()
		case typ&0x80 != 0:
		default:
			r.str()
		}
	}

	r.w.atoms = bcSpan{5, r.pos}

	switch r.u8() {
	case 12:
		r.function()
	case 13:
		r.module()
	default:
		r.bad = true
	}

	return r.w, !r.bad && r.pos == len(img)
}

func (r *bcWalker) module() {
	r.uleb() // name

	for range r.uleb() { // required modules
		if r.bad {
			return
		}

		r.uleb()
	}

	for range r.uleb() { // exports
		if r.bad {
			return
		}

		if r.u8() == 0 {
			r.uleb() // var_idx
		} else {
			r.uleb() // req_module_idx
			r.uleb() // local name
		}

		r.uleb() // export name
	}

	for range r.uleb() { // star exports
		if r.bad {
			return
		}

		r.uleb()
	}

	for range r.uleb() { // imports
		if r.bad {
			return
		}

		r.uleb()
		r.uleb()
		r.uleb()
	}

	r.u8() // has_tla

	if r.u8() != 12 {
		r.bad = true

		return
	}

	r.function()
}

func (r *bcWalker) function() {
	r.depth++
	defer func() { r.depth-- }()

	if r.depth > 64 {
		r.bad = true

		return
	}

	k := len(r.w.funcs)
	r.w.funcs = append(r.w.funcs, bcFuncWire{})
	fw := bcFuncWire{header: bcSpan{start: r.pos}}

	flags := uint16(r.u8()) | uint16(r.u8())<<8
	r.u8()   // strict
	r.uleb() // name

	for i := range fw.counts {
		start := r.pos
		r.uleb()
		fw.counts[i] = bcSpan{start, r.pos}
	}

	cpool := r.uleb()
	fw.codeLen.start = r.pos
	codeLen := r.uleb()
	fw.codeLen.end = r.pos
	locals := r.uleb()
	fw.header.end = r.pos

	closureVars := uint32(0)
	if !r.bad {
		closureVars = r.lebAt(fw.counts[5])
	}

	fw.tables.start = r.pos

	for i := uint32(0); i < locals && !r.bad; i++ {
		r.uleb() // name
		r.uleb() // scope_level
		r.uleb() // scope_next

		if r.u8()&0x40 != 0 {
			r.uleb() // var_ref_idx
		}
	}

	for i := uint32(0); i < closureVars && !r.bad; i++ {
		r.uleb()
		r.uleb()
		r.uleb()
	}

	fw.tables.end = r.pos

	for i := uint32(0); i < cpool && !r.bad; i++ {
		if tag := r.u8(); tag == 12 {
			r.function()
		} else {
			start := r.pos - 1
			r.value(tag)
			r.w.values = append(r.w.values, bcSpan{start, r.pos})
		}
	}

	fw.code.start = r.pos
	r.skip(uint64(codeLen))
	fw.code.end = r.pos

	if flags&(1<<11) != 0 { // debug information
		r.uleb()
		r.uleb()
		r.uleb()
		r.skip(uint64(r.uleb()))
		r.skip(uint64(r.uleb()))
	}

	r.w.funcs[k] = fw
}

// lebAt decodes the LEB128 already read at s.
func (r *bcWalker) lebAt(s bcSpan) uint32 {
	var v uint32
	for i, b := range r.buf[s.start:s.end] {
		v |= uint32(b&0x7F) << (7 * i)
	}

	return v
}

func (r *bcWalker) value(tag byte) {
	r.depth++
	defer func() { r.depth-- }()

	if r.depth > 64 {
		r.bad = true

		return
	}

	switch tag {
	case 1, 2, 3, 4: // null, undefined, false, true
	case 5: // int32
		r.uleb()
	case 6: // float64
		r.skip(8)
	case 7: // string
		r.str()
	case 8: // object
		for range r.uleb() {
			if r.bad {
				return
			}

			r.uleb()
			r.value(r.u8())
		}
	case 9, 11: // array, template object (followed by its raw strings)
		n := uint64(r.uleb())
		if tag == 11 {
			n++
		}

		for range n {
			if r.bad {
				return
			}

			r.value(r.u8())
		}
	case 10: // BigInt
		r.skip(uint64(r.uleb()))
	case 17: // RegExp
		r.str()
		r.skip(uint64(r.uleb() >> 1))
	default:
		r.bad = true
	}
}

// sealBytecode stores the checksum of img's payload in its header, as
// QuickJS's bc_csum computes it: the loop runs while more than four bytes
// remain, so a final group of exactly four bytes does not contribute.
func sealBytecode(img []byte) []byte {
	if len(img) < 5 {
		return img
	}

	const k = 0x9e370001

	p := img[5:]

	var h uint32

	i := 0
	for ; i+4 < len(p); i += 4 {
		h += binary.LittleEndian.Uint32(p[i:])
		h *= k
	}

	var tail uint32

	switch len(p) - i {
	case 3:
		tail |= uint32(p[i+2]) << 16

		fallthrough
	case 2:
		tail |= uint32(p[i+1]) << 8

		fallthrough
	case 1:
		tail |= uint32(p[i])
	}

	h += tail
	h *= k

	binary.LittleEndian.PutUint32(img[1:5], h)

	return img
}

func appendUleb(dst []byte, v uint32) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}

	return append(dst, byte(v))
}

// bcInst is one raw instruction: its absolute offset in the image and its
// size in bytes.
type bcInst struct {
	fn, at, size int
}

// bcOpPool maps an instruction size to the raw opcodes of that size seen in
// real images, so that an opcode can be replaced without breaking the
// instruction stream.
type bcOpPool map[int][]byte

func (p bcOpPool) learn(img []byte) {
	for _, in := range instructionsOf(img) {
		op := img[in.at]
		if !slices.Contains(p[in.size], op) {
			p[in.size] = append(p[in.size], op)
		}
	}
}

// instructionsOf lists the raw instructions of a decodable image, or
// returns nil.
func instructionsOf(img []byte) []bcInst {
	w, ok := scanBytecode(img)
	if !ok {
		return nil
	}

	file, err := qjsbc.Decode(sealBytecode(slices.Clone(img)), qjsbc.Limits{})
	if err != nil || len(file.Funcs()) != len(w.funcs) {
		return nil
	}

	var out []bcInst

	for fi, fn := range file.Funcs() {
		code := w.funcs[fi].code

		var pcs []int

		for _, in := range fn.Insts {
			if len(pcs) == 0 || pcs[len(pcs)-1] != in.PC {
				pcs = append(pcs, in.PC)
			}
		}

		for i, pc := range pcs {
			end := code.len()
			if i+1 < len(pcs) {
				end = pcs[i+1]
			}

			out = append(out, bcInst{fn: fi, at: code.start + pc, size: end - pc})
		}
	}

	return out
}

// bcMutator applies a stream of mutation commands to an image.
type bcMutator struct {
	img  []byte
	pool bcOpPool
	ops  []byte
	pos  int

	wire   bcWire
	wireOK bool
	insts  []bcInst
	fresh  bool // wire and insts describe img

	applied []string
}

func (m *bcMutator) next() int {
	if m.pos >= len(m.ops) {
		return 0
	}

	m.pos++

	return int(m.ops[m.pos-1])
}

// pick returns an index below n from two command bytes.
func (m *bcMutator) pick(n int) int {
	if n <= 0 {
		return 0
	}

	return (m.next()<<8 | m.next()) % n
}

func (m *bcMutator) refresh() {
	if m.fresh {
		return
	}

	m.wire, m.wireOK = scanBytecode(m.img)
	m.insts = nil

	if m.wireOK {
		m.insts = instructionsOf(m.img)
	}

	m.fresh = true
}

// interestingBytes are the byte values most likely to cross a range check.
var interestingBytes = []byte{0, 1, 2, 0x7F, 0x80, 0xFE, 0xFF, 0x3F, 0x40, 0x10}

// interestingFloats replace numeric constants.
var interestingFloats = []float64{
	0, math.Copysign(0, -1), -1, 0.5, 1 << 31, 1 << 32, 1<<52 + 1, 1e20, math.Inf(1), math.Inf(-1), math.NaN(),
	536870913, -2147483648, math.MaxFloat64,
}

// mutate applies the commands until they run out (at most 16) and returns
// the sealed result.
func (m *bcMutator) mutate() []byte {
	for n := 0; n < 16 && m.pos < len(m.ops); n++ {
		m.refresh()
		m.step()
	}

	return sealBytecode(m.img)
}

func (m *bcMutator) note(s string) { m.applied = append(m.applied, s) }

// step applies one command.
func (m *bcMutator) step() {
	// Every command may change the layout or the instruction boundaries.
	defer func() { m.fresh = false }()

	kind := m.next() % 12
	if !m.wireOK {
		kind = 11 // an image the walk does not understand: bytes anywhere
	}

	switch kind {
	case 0: // flip a bit of an instruction byte
		if c, ok := m.codeSpan(); ok {
			at := c.start + m.pick(c.len())
			m.img[at] ^= 1 << (m.next() & 7)
			m.note("flip")
		}
	case 1: // replace an opcode by one of the same size
		if in, ok := m.inst(); ok {
			if ops := m.pool[in.size]; len(ops) > 0 {
				m.img[in.at] = ops[m.pick(len(ops))]
				m.note("opcode")
			}
		}
	case 2: // overwrite an operand byte
		if in, ok := m.inst(); ok && in.size > 1 {
			at := in.at + 1 + m.pick(in.size-1)
			m.img[at] = m.byteValue()
			m.note("operand")
		}
	case 3: // swap two instructions of the same size
		if a, ok := m.inst(); ok {
			if b, ok := m.inst(); ok && a.size == b.size && a.at != b.at {
				for i := range a.size {
					m.img[a.at+i], m.img[b.at+i] = m.img[b.at+i], m.img[a.at+i]
				}

				m.note("swap")
			}
		}
	case 4: // turn an instruction into nops
		if in, ok := m.inst(); ok {
			for i := range in.size {
				m.img[in.at+i] = byte(qjsbc.OpNop)
			}

			m.note("nop")
		}
	case 5: // retarget a branch to another instruction start
		m.retarget()
	case 6: // insert or delete an instruction byte, keeping byte_code_len right
		m.resize()
	case 7: // rewrite a header count
		m.recount()
	case 8: // overwrite a byte of the variable and closure tables
		if len(m.wire.funcs) > 0 {
			t := m.wire.funcs[m.pick(len(m.wire.funcs))].tables
			if t.len() > 0 {
				m.img[t.start+m.pick(t.len())] = m.byteValue()
				m.note("table")
			}
		}
	case 9: // replace a numeric constant
		m.reconst()
	case 10: // copy an instruction over another one of the same size
		if a, ok := m.inst(); ok {
			if b, ok := m.inst(); ok && a.size == b.size {
				copy(m.img[a.at:a.at+a.size], m.img[b.at:b.at+b.size])
				m.note("copy")
			}
		}
	default: // overwrite any byte after the header
		if len(m.img) > 5 {
			m.img[5+m.pick(len(m.img)-5)] = m.byteValue()
			m.note("anywhere")
		}
	}
}

func (m *bcMutator) byteValue() byte {
	v := m.next()
	if v&1 == 0 {
		return interestingBytes[(v>>1)%len(interestingBytes)]
	}

	return byte(v >> 1)
}

// codeSpan picks the instructions of a function.
func (m *bcMutator) codeSpan() (bcSpan, bool) {
	if len(m.wire.funcs) == 0 {
		return bcSpan{}, false
	}

	c := m.wire.funcs[m.pick(len(m.wire.funcs))].code

	return c, c.len() > 0
}

// inst picks an instruction.
func (m *bcMutator) inst() (bcInst, bool) {
	if len(m.insts) == 0 {
		return bcInst{}, false
	}

	return m.insts[m.pick(len(m.insts))], true
}

// branch opcodes and the size of their relative offset.
var branchOffsetBytes = map[byte]int{
	byte(qjsbc.OpIfFalse8): 1, byte(qjsbc.OpIfTrue8): 1, byte(qjsbc.OpGoto8): 1, byte(qjsbc.OpGoto16): 2,
	byte(qjsbc.OpIfFalse): 4, byte(qjsbc.OpIfTrue): 4, byte(qjsbc.OpGoto): 4,
}

// retarget points a branch at another instruction of its function: valid
// bytecode with arbitrary control flow (irreducible loops, merges of
// unequal stacks, unreachable blocks).
func (m *bcMutator) retarget() {
	var branches []bcInst

	for _, in := range m.insts {
		if _, ok := branchOffsetBytes[m.img[in.at]]; ok {
			branches = append(branches, in)
		}
	}

	if len(branches) == 0 {
		return
	}

	br := branches[m.pick(len(branches))]

	var targets []int

	for _, in := range m.insts {
		if in.fn == br.fn {
			targets = append(targets, in.at)
		}
	}

	to := targets[m.pick(len(targets))]
	off := to - (br.at + 1)

	switch branchOffsetBytes[m.img[br.at]] {
	case 1:
		if off < math.MinInt8 || off > math.MaxInt8 {
			return
		}

		m.img[br.at+1] = byte(int8(off))
	case 2:
		if off < math.MinInt16 || off > math.MaxInt16 {
			return
		}

		binary.LittleEndian.PutUint16(m.img[br.at+1:], uint16(int16(off)))
	default:
		binary.LittleEndian.PutUint32(m.img[br.at+1:], uint32(int32(off)))
	}

	m.note("retarget")
}

// splice replaces img[s.start:s.end] by repl.
func (m *bcMutator) splice(s bcSpan, repl []byte) {
	out := make([]byte, 0, len(m.img)-s.len()+len(repl))
	out = append(out, m.img[:s.start]...)
	out = append(out, repl...)
	out = append(out, m.img[s.end:]...)
	m.img = out
	m.fresh = false
}

// resize inserts or deletes one instruction byte and rewrites
// byte_code_len to match, so that the rest of the image stays in frame.
func (m *bcMutator) resize() {
	if len(m.wire.funcs) == 0 {
		return
	}

	fw := m.wire.funcs[m.pick(len(m.wire.funcs))]
	n := uint32(fw.code.len())
	del := m.next()&1 == 1 && n > 0
	at := fw.code.start + m.pick(int(n)+1)

	if del {
		if at == fw.code.end {
			at--
		}

		m.splice(bcSpan{at, at + 1}, nil)

		n--
	} else {
		m.splice(bcSpan{at, at}, []byte{m.byteValue()})

		n++
	}

	// The length field precedes the code: its offset is unchanged.
	m.splice(fw.codeLen, appendUleb(nil, n))
	m.note("resize")
}

// recount rewrites one of the LEB128 counts of a function header.
func (m *bcMutator) recount() {
	if len(m.wire.funcs) == 0 {
		return
	}

	fw := m.wire.funcs[m.pick(len(m.wire.funcs))]
	field := fw.counts[m.pick(len(fw.counts))]

	r := &bcWalker{buf: m.img}
	old := r.lebAt(field)

	var v uint32

	switch m.next() % 6 {
	case 0:
		v = old + 1
	case 1:
		v = old - 1
	case 2:
		v = 0
	case 3:
		v = 65535
	case 4:
		v = 65536
	default:
		v = uint32(m.next())
	}

	m.splice(field, appendUleb(nil, v))
	m.note("recount")
}

// reconst overwrites an int32 or float64 constant-pool value in place.
func (m *bcMutator) reconst() {
	var nums []bcSpan

	for _, v := range m.wire.values {
		if tag := m.img[v.start]; (tag == 5 || tag == 6) && v.len() > 1 {
			nums = append(nums, v)
		}
	}

	if len(nums) == 0 {
		return
	}

	v := nums[m.pick(len(nums))]
	x := interestingFloats[m.pick(len(interestingFloats))]

	if m.img[v.start] == 6 {
		binary.LittleEndian.PutUint64(m.img[v.start+1:], math.Float64bits(x))
	} else {
		i := int32(x)
		if math.IsNaN(x) || math.IsInf(x, 0) || x != math.Trunc(x) || x > math.MaxInt32 || x < math.MinInt32 {
			i = math.MinInt32
		}

		m.splice(bcSpan{v.start + 1, v.end}, appendUleb(nil, uint32(i<<1)^uint32(i>>31)))
	}

	m.note("const")
}

// ─────────────────────────────────────────────────────────────────────────
// A type-aware JavaScript program generator (FuzzDifferential)
//
// jsGen turns fuzz entropy into a small script: a few global constants,
// helper functions, sometimes a (mutually) recursive pair, and the entry
// function f. Every value has a known kind (number, boolean, Float64Array
// or another TypedArray), so the programs are mostly within what the
// compiler handles, with deliberate excursions (type mixing, an
// uninitialized var, a binding read in its temporal dead zone, a mixed
// return, out-of-bounds and fractional indexes, invalid lengths).
//
// The choices come from the input bytes; once they run out every choice is
// the first alternative, which is always a leaf, so any input yields a
// finite program. Loop trip counts, recursion depths and allocation sizes
// never depend on argument values: loops are bounded by small literals or
// array lengths, while loops burn fuel, and depths and lengths are masked.
// ─────────────────────────────────────────────────────────────────────────

// jsChooser hands out choices from a byte stream.
type jsChooser struct {
	data []byte
	pos  int
}

// n returns a choice in [0, k); 0 once the stream is exhausted.
func (c *jsChooser) n(k int) int {
	if c.pos >= len(c.data) || k <= 1 {
		return 0
	}

	c.pos++

	return int(c.data[c.pos-1]) % k
}

// chance is true with probability pct percent; false once exhausted.
func (c *jsChooser) chance(pct int) bool {
	if c.pos >= len(c.data) {
		return false
	}

	return c.n(100) >= 100-pct
}

type jsKind uint8

const (
	jsNumber jsKind = iota
	jsBool
	jsArray
	jsUndef
	jsOut // a Float64Array parameter f stores its variables into
)

// jsOutLen is the length of the output array of a benign call.
const jsOutLen = 16

// jsVar is a variable in scope.
type jsVar struct {
	name string
	kind jsKind
	elem string // the constructor of an array
	ro   bool   // a const or a loop counter: never assigned
}

// jsFn is a function the code generated later may call.
type jsFn struct {
	name   string
	params []jsKind
	ret    jsKind
	depth  int // index of the parameter that bounds the recursion, -1 if none
	cost   int // an upper bound of the statements one call executes
}

// Work budgets, in executed statements: a call is only generated where it
// keeps its caller within jsFnCost, and where the loops around it do not
// multiply it beyond jsCallCost. Without them nested calls in loops grow
// exponentially.
const (
	jsCallCost = 2000
	jsFnCost   = 8000
)

// typedArrayCtors are the element kinds of local arrays.
var typedArrayCtors = []string{
	"Float64Array", "Float32Array", "Int8Array", "Uint8Array", "Uint8ClampedArray", "Int16Array", "Uint16Array",
	"Int32Array", "Uint32Array",
}

type jsGen struct {
	c      jsChooser
	b      strings.Builder
	ind    int
	fns    []jsFn
	consts []string
	vars   []jsVar
	labels []string // labels of the enclosing loops, innermost last ("" if unlabeled)
	inSw   int      // enclosing switch statements
	depth  int      // expression depth
	nest   int      // statement nesting
	id     int
	ret    jsKind
	budget int  // statements left in the function
	mixes  int  // deliberate type excursions left in the function
	bad    int  // deliberately invalid indexes left in the function
	entry  bool // generating the entry function
	mult   int  // how many times the current statement can run per call
	cost   int  // the statements the function runs, at most, so far

	callingAll bool // in callAll: fresh array arguments are long enough
}

func (g *jsGen) fresh(prefix string) string {
	g.id++

	return prefix + strconv.Itoa(g.id)
}

func (g *jsGen) line(s string) {
	g.b.WriteString(strings.Repeat("\t", g.ind))
	g.b.WriteString(s)
	g.b.WriteByte('\n')
}

func (g *jsGen) pick(xs ...string) string { return xs[g.c.n(len(xs))] }

// jsLiterals are the ordinary number literals of generated code, and
// jsEdgeLiterals the edges, chosen a quarter of the time: values that make
// everything NaN or Infinity would hide what the rest of the program
// computes.
var (
	jsLiterals = []string{
		"1", "0", "2", "3", "7", "-1", "0.5", "1.5", "2.5", "-3", "10", "0.25", "5", "-0.5", "100", "13",
	}
	jsEdgeLiterals = []string{
		"-0", "255", "65536", "4294967296", "2147483648", "1e21", "NaN", "Infinity", "-Infinity", "0.1",
		"-2147483648", "1e-7", "0.49999999999999994", "4503599627370497", "1e308", "-2147483649",
	}
)

// literal is a number literal; a negative one is parenthesized, as the
// left operand of ** must be.
func (g *jsGen) literal() string {
	l := jsLiterals[g.c.n(len(jsLiterals))]
	if g.c.n(4) == 3 {
		l = jsEdgeLiterals[g.c.n(len(jsEdgeLiterals))]
	}

	if strings.HasPrefix(l, "-") {
		return "(" + l + ")"
	}

	return l
}

func (g *jsGen) varsOf(kind jsKind, elem string, writable bool) []jsVar {
	var out []jsVar

	for _, v := range g.vars {
		if v.kind == kind && (elem == "" || v.elem == elem) && (!writable || !v.ro) {
			out = append(out, v)
		}
	}

	return out
}

func (g *jsGen) pickVar(kind jsKind, elem string, writable bool) (jsVar, bool) {
	vs := g.varsOf(kind, elem, writable)
	if len(vs) == 0 {
		return jsVar{}, false
	}

	return vs[g.c.n(len(vs))], true
}

// numLeaf is a number variable, constant or literal.
func (g *jsGen) numLeaf() string {
	if v, ok := g.pickVar(jsNumber, "", false); ok && g.c.n(4) != 3 {
		return v.name
	}

	if len(g.consts) > 0 && g.c.n(3) == 2 {
		return g.consts[g.c.n(len(g.consts))]
	}

	return g.literal()
}

// num generates an expression that evaluates to a number.
func (g *jsGen) num() string {
	g.depth++
	defer func() { g.depth-- }()

	if g.depth > 4 {
		return g.numLeaf()
	}

	switch g.c.n(20) {
	case 1, 2:
		return "(" + g.num() + " " + g.pick("+", "-", "*", "/", "%", "**") + " " + g.num() + ")"
	case 3:
		return "(" + g.num() + " " + g.pick("&", "|", "^", "<<", ">>", ">>>") + " " + g.num() + ")"
	case 4:
		return "(" + g.pick("-", "~", "+") + "(" + g.num() + "))"
	case 5:
		return "Math." + g.pick("sqrt", "floor", "ceil", "trunc", "abs", "round", "sign", "fround", "clz32") +
			"(" + g.num() + ")"
	case 6:
		return "Math." + g.pick("sin", "cos", "tan", "asin", "acos", "atan", "exp", "log", "log2", "log10", "cbrt") +
			"(" + g.num() + ")"
	case 7:
		switch g.c.n(3) {
		case 0:
			return "Math." + g.pick("atan2", "hypot", "imul", "pow") + "(" + g.num() + ", " + g.num() + ")"
		case 1:
			return "Math." + g.pick("min", "max") + "(" + g.num() + ")"
		default:
			return "Math." + g.pick("min", "max") + "(" + g.num() + ", " + g.num() + ", " + g.num() + ")"
		}
	case 8:
		return "(" + g.cond() + " ? " + g.num() + " : " + g.num() + ")"
	case 9, 10:
		if a, ok := g.pickVar(jsArray, "", false); ok {
			return a.name + "[" + g.index() + "]"
		}
	case 11:
		if a, ok := g.pickVar(jsArray, "", false); ok {
			return a.name + ".length"
		}
	case 12, 13:
		if call, ok := g.call(jsNumber); ok {
			return call
		}
	case 14:
		return "(" + g.num() + " " + g.pick("||", "&&", "??") + " " + g.num() + ")"
	case 15:
		return "((" + g.cond() + ") " + g.pick("+", "*", "-", "|") + " " + g.num() + ")"
	case 16:
		return g.pick("Math.PI", "Math.E", "Math.LN2", "Math.SQRT2", "Number.EPSILON", "Number.MAX_SAFE_INTEGER")
	case 17:
		if v, ok := g.pickVar(jsNumber, "", true); ok {
			return "(" + v.name + " " + g.pick("=", "+=", "*=") + " " + g.num() + ")"
		}
	}

	return g.numLeaf()
}

// cond generates an expression that evaluates to a boolean.
func (g *jsGen) cond() string {
	g.depth++
	defer func() { g.depth-- }()

	if g.depth > 4 {
		return g.numLeaf() + " < " + g.literal()
	}

	switch g.c.n(12) {
	case 1, 2:
		return g.num() + " " + g.pick("<", "<=", ">", ">=", "===", "!==", "==", "!=") + " " + g.num()
	case 3:
		if v, ok := g.pickVar(jsBool, "", false); ok {
			return v.name
		}
	case 4:
		return "!(" + g.cond() + ")"
	case 5:
		return "(" + g.cond() + " " + g.pick("&&", "||") + " " + g.cond() + ")"
	case 6:
		return "Number." + g.pick("isNaN", "isFinite") + "(" + g.num() + ")"
	case 7:
		if a, ok := g.pickVar(jsArray, "", false); ok {
			return a.name + "[" + g.index() + "] " + g.pick("===", "!==") + " undefined"
		}
	case 8:
		if call, ok := g.call(jsBool); ok {
			return call
		}
	case 9:
		return g.pick("true", "false")
	}

	return g.numLeaf() + " " + g.pick("<", ">", "===") + " " + g.literal()
}

// index generates an array index: mostly in bounds, sometimes not, and
// sometimes not an integer at all.
func (g *jsGen) index() string {
	loopVar := func() (string, bool) {
		for _, v := range slices.Backward(g.vars) {
			if v.ro && v.kind == jsNumber && strings.HasPrefix(v.name, "i") {
				return v.name, true
			}
		}

		return "", false
	}

	switch g.c.n(14) {
	case 1, 2, 3:
		if i, ok := loopVar(); ok {
			return i
		}
	case 4:
		if i, ok := loopVar(); ok {
			return i + g.pick(" + 1", " - 1", " * 2")
		}
	case 5:
		if a, ok := g.pickVar(jsArray, "", false); ok {
			return a.name + ".length - 1"
		}
	case 6:
		return "(" + g.num() + " & 7)"
	case 7, 8:
		if g.bad == 0 {
			break
		}

		g.bad--

		if a, ok := g.pickVar(jsArray, "", false); g.c.n(3) == 1 && ok {
			return a.name + ".length"
		}

		if g.c.n(2) == 1 {
			return g.num()
		}

		return g.pick("-1", "0.5", "NaN", "8", "1e10", "-0", "Infinity")
	}

	return g.pick("0", "1", "2", "3")
}

// arrayArg is a Float64Array for a call: a variable or a fresh one.
func (g *jsGen) arrayArg() string {
	if v, ok := g.pickVar(jsArray, "Float64Array", false); ok && g.c.n(5) != 4 {
		return v.name
	}

	if g.callingAll {
		return "new Float64Array(8)"
	}

	return "new Float64Array(" + g.pick("8", "4", "1", "0", "3") + ")"
}

// call generates a call of an earlier function returning kind.
func (g *jsGen) call(kind jsKind) (string, bool) {
	var cands []jsFn

	for _, f := range g.fns {
		if f.ret == kind {
			cands = append(cands, f)
		}
	}

	if len(cands) == 0 {
		return "", false
	}

	f := cands[g.c.n(len(cands))]
	if work := g.mult * (f.cost + 1); work > jsCallCost || g.cost+work > jsFnCost {
		return "", false
	}

	g.cost += g.mult * (f.cost + 1)
	args := make([]string, len(f.params))

	for i, p := range f.params {
		switch {
		case i == f.depth:
			args[i] = g.pick("3", "0", "1", "5", "7") // a literal: depth never depends on arguments
			if g.c.n(2) == 1 {
				args[i] = "(" + g.num() + " & 7)"
			}
		case p == jsArray:
			args[i] = g.arrayArg()
		default:
			args[i] = g.num()
		}
	}

	return f.name + "(" + strings.Join(args, ", ") + ")", true
}

// scoped runs body in a block scope.
func (g *jsGen) scoped(body func()) {
	n := len(g.vars)
	g.ind++
	g.nest++

	body()

	g.nest--
	g.ind--
	g.vars = g.vars[:n]
}

// block generates up to n statements.
func (g *jsGen) block(n int) {
	for range 1 + g.c.n(n) {
		g.stmt()
	}
}

func (g *jsGen) retExpr() string {
	switch g.ret {
	case jsBool:
		return " " + g.cond()
	case jsUndef:
		return ""
	default:
		return " " + g.num()
	}
}

// stmt generates one statement.
func (g *jsGen) stmt() {
	if g.budget <= 0 {
		return
	}

	g.budget--
	g.cost += g.mult

	deep := g.nest >= 3

	switch g.c.n(21) {
	case 1, 2:
		if v, ok := g.pickVar(jsNumber, "", true); ok {
			g.line(v.name + " " + g.pick("=", "+=", "-=", "*=", "|=", "/=") + " " + g.num() + ";")

			return
		}
	case 3:
		if v, ok := g.pickVar(jsNumber, "", true); ok {
			g.line(v.name + g.pick("++", "--") + ";")

			return
		}
	case 4, 5:
		if a, ok := g.pickVar(jsArray, "", false); ok {
			g.line(a.name + "[" + g.index() + "] " + g.pick("=", "=", "+=", "*=") + " " + g.num() + ";")

			return
		}
	case 6:
		if !deep {
			g.ifStmt()

			return
		}
	case 7:
		if !deep && len(g.labels) < 2 {
			g.forStmt()

			return
		}
	case 8:
		if !deep && len(g.labels) < 2 {
			g.whileStmt()

			return
		}
	case 9:
		if !deep {
			g.switchStmt()

			return
		}
	case 10:
		g.alloc()

		return
	case 11:
		if g.selectArray() {
			return
		}
	case 12:
		if a, ok := g.pickVar(jsArray, "", false); ok {
			name := g.fresh("b")
			kw := g.pick("const", "let")
			g.line(kw + " " + name + " = " + a.name + ";")
			g.vars = append(g.vars, jsVar{name: name, kind: jsArray, elem: a.elem, ro: kw == "const"})

			return
		}
	case 13:
		if call, ok := g.call(jsNumber); ok {
			g.line(call + ";")

			return
		}

		if call, ok := g.call(jsUndef); ok {
			g.line(call + ";")

			return
		}
	case 14:
		if g.nest > 0 {
			g.line("if (" + g.cond() + ") return" + g.retExpr() + ";")

			return
		}
	case 15:
		if len(g.labels) > 0 {
			kw := g.pick("break", "continue")
			if l := g.labels[g.c.n(len(g.labels))]; l != "" {
				kw += " " + l
			} else if kw == "break" && g.inSw > 0 {
				kw = "continue" // a plain break would leave the switch, not the loop
			}

			g.line("if (" + g.cond() + ") " + kw + ";")

			return
		}
	case 16:
		name := g.fresh("c")
		g.line("let " + name + " = " + g.cond() + ";")
		g.vars = append(g.vars, jsVar{name: name, kind: jsBool})

		return
	case 17:
		if g.reassignCall() {
			return
		}
	case 18:
		if g.mixes > 0 && g.c.chance(80) {
			g.mixes--
			g.typeMix()

			return
		}
	case 19:
		if !deep && len(g.labels) < 2 {
			g.allocLoop()

			return
		}
	case 20:
		if a, ok := g.pickVar(jsArray, "", true); ok {
			if b, ok := g.pickVar(jsArray, a.elem, false); ok {
				g.line(a.name + " = " + b.name + ";")

				return
			}
		}
	}

	name := g.fresh("v")
	kw := g.pick("let", "const", "var")
	g.line(kw + " " + name + " = " + g.num() + ";")
	g.vars = append(g.vars, jsVar{name: name, kind: jsNumber, ro: kw == "const"})
}

func (g *jsGen) ifStmt() {
	g.line("if (" + g.cond() + ") {")
	g.scoped(func() { g.block(3) })

	if g.c.n(2) == 1 {
		g.line("} else {")
		g.scoped(func() { g.block(3) })
	}

	g.line("}")
}

// loopBound is the trip count of a loop: never an argument value.
// loopBound is the trip count of a loop, never an argument value, and the
// most it can be (arrays are at most jsOutLen long).
func (g *jsGen) loopBound() (string, int) {
	if a, ok := g.pickVar(jsArray, "", false); ok && g.c.n(2) == 1 {
		if g.c.n(2) == 1 {
			return "Math.min(" + a.name + ".length, 5)", 5
		}

		return a.name + ".length", jsOutLen
	}

	n := g.pick("4", "1", "2", "3", "6", "0")
	m, _ := strconv.Atoi(n)

	return n, m
}

// times runs body with the statements it generates counted n times.
func (g *jsGen) times(n int, body func()) {
	mult := g.mult
	g.mult *= max(n, 1)

	body()

	g.mult = mult
}

func (g *jsGen) label() string {
	if g.c.n(3) == 2 {
		return g.fresh("L")
	}

	return ""
}

func (g *jsGen) loopBody(label string) {
	g.labels = append(g.labels, label)
	sw := g.inSw
	g.inSw = 0

	g.scoped(func() { g.block(4) })

	g.inSw = sw
	g.labels = g.labels[:len(g.labels)-1]
}

func (g *jsGen) forStmt() {
	label := g.label()
	i := g.fresh("i")

	prefix := ""
	if label != "" {
		prefix = label + ": "
	}

	bound, n := g.loopBound()
	g.line(prefix + "for (let " + i + " = 0; " + i + " < " + bound + "; " + i + "++) {")
	g.vars = append(g.vars, jsVar{name: i, kind: jsNumber, ro: true})
	g.times(n, func() { g.loopBody(label) })
	g.vars = g.vars[:len(g.vars)-1]
	g.line("}")
}

func (g *jsGen) whileStmt() {
	label := g.label()
	w := g.fresh("w")

	prefix := ""
	if label != "" {
		prefix = label + ": "
	}

	fuel := g.pick("3", "1", "5")
	n, _ := strconv.Atoi(fuel)

	g.line("let " + w + " = 0;")

	g.times(n+1, func() {
		if g.c.n(2) == 0 {
			g.line(prefix + "while (" + w + "++ < " + fuel + " && " + g.cond() + ") {")
			g.loopBody(label)
			g.line("}")
		} else {
			g.line(prefix + "do {")
			g.loopBody(label)
			g.line("} while (++" + w + " < " + fuel + " && " + g.cond() + ");")
		}
	})

	g.vars = append(g.vars, jsVar{name: w, kind: jsNumber, ro: true})
}

func (g *jsGen) switchStmt() {
	g.line("switch ((" + g.num() + ") & 3) {")
	g.ind++
	g.inSw++

	for k := range 1 + g.c.n(4) {
		if k == 3 {
			g.line("default: {")
		} else {
			g.line("case " + strconv.Itoa(k) + ": {")
		}

		g.scoped(func() { g.block(2) })

		if g.c.n(3) != 2 {
			g.line("} break;")
		} else {
			g.line("}") // fall through
		}
	}

	g.inSw--
	g.ind--
	g.line("}")
}

// allocLength is the length of a new array: small, masked, or (rarely)
// deliberately invalid.
func (g *jsGen) allocLength() string {
	switch g.c.n(8) {
	case 1:
		return "(" + g.num() + " & 7)"
	case 2:
		return "((" + g.num() + " | 0) % 8)"
	case 3:
		if a, ok := g.pickVar(jsArray, "", false); ok {
			return a.name + ".length"
		}
	case 4:
		if g.c.chance(30) {
			return g.pick("-1", "1.5", "NaN", "Infinity", "-0", "-4294967296")
		}
	}

	return g.pick("8", "4", "16", "8", "2", "1", "0")
}

func (g *jsGen) alloc() {
	name := g.fresh("a")
	elem := "Float64Array"

	if g.c.n(2) == 1 {
		elem = typedArrayCtors[g.c.n(len(typedArrayCtors))]
	}

	kw := g.pick("const", "let")
	g.line(kw + " " + name + " = new " + elem + "(" + g.allocLength() + ");")
	g.vars = append(g.vars, jsVar{name: name, kind: jsArray, elem: elem, ro: kw == "const"})
}

// allocLoop allocates a short-lived array in every iteration of a loop.
func (g *jsGen) allocLoop() {
	i := g.fresh("i")
	t := g.fresh("t")
	elem := typedArrayCtors[g.c.n(len(typedArrayCtors))]

	n := g.pick("4", "8", "2")
	trips, _ := strconv.Atoi(n)

	g.line("for (let " + i + " = 0; " + i + " < " + n + "; " + i + "++) {")
	g.labels = append(g.labels, "")
	g.times(trips, func() {
		g.scoped(func() {
			g.vars = append(g.vars, jsVar{name: i, kind: jsNumber, ro: true})
			g.line("const " + t + " = new " + elem + "(" + g.pick("8", "4", "16") + ");")
			g.vars = append(g.vars, jsVar{name: t, kind: jsArray, elem: elem, ro: true})
			g.block(3)
		})
	})
	g.labels = g.labels[:len(g.labels)-1]
	g.line("}")
}

// selectArray picks one of two arrays of one kind at run time.
func (g *jsGen) selectArray() bool {
	a, ok := g.pickVar(jsArray, "", false)
	if !ok {
		return false
	}

	b, _ := g.pickVar(jsArray, a.elem, false)
	name := g.fresh("s")

	g.line("const " + name + " = " + g.cond() + " ? " + a.name + " : " + b.name + ";")
	g.vars = append(g.vars, jsVar{name: name, kind: jsArray, elem: a.elem, ro: true})

	return true
}

// reassignCall generates g(a, (a = b)): the first argument is the array a
// held before the assignment in the second one.
func (g *jsGen) reassignCall() bool {
	var callee *jsFn

	for i := range g.fns {
		f := &g.fns[i]
		if len(f.params) >= 2 && f.params[0] == jsArray && f.params[1] == jsArray && f.ret == jsNumber {
			callee = f
		}
	}

	if callee == nil {
		return false
	}

	la := g.fresh("r")
	g.line("let " + la + " = " + g.arrayArg() + ";")

	args := []string{la, "(" + la + " = " + g.arrayArg() + ")"}

	for _, p := range callee.params[2:] {
		if p == jsArray {
			args = append(args, g.arrayArg())
		} else {
			args = append(args, g.num())
		}
	}

	v := g.fresh("v")
	g.line("let " + v + " = " + callee.name + "(" + strings.Join(args, ", ") + ") + " + la + ".length;")
	g.vars = append(g.vars,
		jsVar{name: la, kind: jsArray, elem: "Float64Array"}, jsVar{name: v, kind: jsNumber})

	return true
}

// typeMix is a deliberate excursion out of the compiled subset.
func (g *jsGen) typeMix() {
	switch g.c.n(4) {
	case 0: // a var read before it is (maybe) assigned
		u, v := g.fresh("u"), g.fresh("v")
		g.line("var " + u + ";")
		g.line("if (" + g.cond() + ") " + u + " = " + g.num() + ";")
		g.line("let " + v + " = " + u + " " + g.pick("+ 1", "=== undefined ? 1 : 2", "* 2") + ";")
		g.vars = append(g.vars, jsVar{name: v, kind: jsNumber})
	case 1: // a variable that is a number or a boolean
		w, v := g.fresh("m"), g.fresh("v")
		g.line("let " + w + " = " + g.num() + ";")
		g.line("if (" + g.cond() + ") " + w + " = " + g.cond() + ";")
		g.line("let " + v + " = " + w + " * 2;")
		g.vars = append(g.vars, jsVar{name: v, kind: jsNumber})
	case 2: // a lexical binding read in its temporal dead zone
		v, z := g.fresh("v"), g.fresh("z")
		g.line("let " + v + " = 0;")
		g.line("{")
		g.ind++
		g.line("if (" + g.cond() + ") " + v + " += " + z + ";")
		g.line("let " + z + " = " + g.num() + ";")
		g.line(v + " += " + z + ";")
		g.ind--
		g.line("}")
		g.vars = append(g.vars, jsVar{name: v, kind: jsNumber})
	default: // a return of another kind
		var other string

		switch g.ret {
		case jsNumber:
			other = g.pick(" true", "", " undefined")
		case jsBool:
			other = g.pick(" 1", "")
		default:
			other = g.pick(" 0", " false")
		}

		g.line("if (" + g.cond() + ") return" + other + ";")
	}
}

// function generates one function declaration and makes it callable.
func (g *jsGen) function(name string, entry bool) jsFn {
	fn := jsFn{name: name, depth: -1}

	if !entry && g.c.chance(20) {
		// Two arrays first, for g(a, (a = b)).
		fn.params = []jsKind{jsArray, jsArray}
		if g.c.n(2) == 1 {
			fn.params = append(fn.params, jsNumber)
		}
	} else {
		for range 1 + g.c.n(3) {
			kind := jsNumber
			if g.c.chance(35) {
				kind = jsArray
			}

			fn.params = append(fn.params, kind)
		}
	}

	switch g.c.n(10) {
	case 7, 8:
		fn.ret = jsBool
	case 9:
		fn.ret = jsUndef
	}

	if entry && g.c.n(10) < 7 {
		// An output array the values of f's variables are stored into
		// before it returns: they are all observed, not just the result.
		fn.params = append(fn.params, jsOut)
	}

	g.body(&fn, entry, nil, 3+g.c.n(10))
	g.fns = append(g.fns, fn)

	return fn
}

// body writes the declaration of fn with up to budget statements.
// recurse, if set, writes the recursive tail of a recursive function, whose
// depth parameter stays read-only.
func (g *jsGen) body(fn *jsFn, entry bool, recurse func(), budget int) {
	g.vars, g.labels, g.ret, g.entry = nil, nil, fn.ret, entry
	g.budget = budget
	g.mixes, g.bad = 0, 0
	g.mult, g.cost = 1, 0

	if g.c.chance(40) {
		g.bad = 1 + g.c.n(2)
	}

	switch {
	case entry && g.c.chance(45):
		g.mixes = 1
	case !entry && g.c.chance(5):
		g.mixes = 1
	}

	names := make([]string, len(fn.params))
	out := ""

	for i, k := range fn.params {
		names[i] = "p" + strconv.Itoa(i)
		elem := ""

		if k == jsOut {
			k, out = jsArray, names[i]
		}

		if k == jsArray {
			elem = "Float64Array"
		}

		g.vars = append(g.vars, jsVar{name: names[i], kind: k, elem: elem, ro: i == fn.depth})
	}

	g.line("function " + fn.name + "(" + strings.Join(names, ", ") + ") {")
	g.ind++

	if recurse != nil {
		recurse()
	}

	for g.budget > 0 {
		g.stmt()
	}

	if entry {
		g.callAll()
	}

	if out != "" {
		g.dump(out)
	}

	if recurse == nil && (fn.ret != jsUndef || g.c.n(2) == 1) {
		g.line("return" + g.retExpr() + ";")
	}

	g.ind--
	g.line("}")

	fn.cost = g.cost + 1
}

// callAll calls every earlier function once more from the top level of f,
// keeping the results: code that f never reaches observes nothing.
func (g *jsGen) callAll() {
	fns := g.fns
	g.callingAll = true

	defer func() { g.callingAll = false }()

	for i := range fns {
		g.fns = fns[i : i+1]

		call, ok := g.call(fns[i].ret)
		if !ok {
			continue
		}

		switch fns[i].ret {
		case jsNumber:
			name := g.fresh("v")
			g.line("let " + name + " = " + call + ";")
			g.vars = append(g.vars, jsVar{name: name, kind: jsNumber})
		case jsBool:
			name := g.fresh("c")
			g.line("let " + name + " = " + call + ";")
			g.vars = append(g.vars, jsVar{name: name, kind: jsBool})
		default:
			g.line(call + ";")
		}
	}

	g.fns = fns
}

// dump stores every number and boolean variable in scope into out.
func (g *jsGen) dump(out string) {
	k := 0

	for _, v := range g.vars {
		if k == jsOutLen {
			return
		}

		switch v.kind {
		case jsNumber:
			g.line(out + "[" + strconv.Itoa(k) + "] = " + v.name + ";")
		case jsBool:
			g.line(out + "[" + strconv.Itoa(k) + "] = " + v.name + " ? 1 : 0;")
		default:
			continue
		}

		k++
	}
}

// recursive generates a self-recursive function or a mutually recursive
// pair whose depth parameter p0 is decremented to zero.
func (g *jsGen) recursive() {
	pair := g.c.n(2) == 1
	a := jsFn{name: g.fresh("rec"), params: []jsKind{jsNumber, jsNumber}, ret: jsNumber, depth: 0}
	b := a

	if pair {
		b.name = g.fresh("rec")
	}

	tail := func(callee string) func() {
		return func() {
			g.line("if (!(p0 > 0)) return " + g.num() + ";")
			g.line("p1 = " + g.num() + ";")
			g.line("return " + callee + "(p0 - 1, " + g.num() + ") " + g.pick("+ p1", "* 0.5", "- 1") + ";")
		}
	}

	g.body(&a, false, tail(b.name), 0)

	if pair {
		g.body(&b, false, tail(a.name), 0)
	}

	// Up to eight levels, each running either body.
	a.cost = 9 * (a.cost + b.cost)
	b.cost = a.cost

	g.fns = append(g.fns, a)
	if pair {
		g.fns = append(g.fns, b)
	}
}

// jsProgram is a generated script, the parameters of its entry f and the
// calls of f to observe.
type jsProgram struct {
	src    string
	params []jsKind
	calls  []jsCall
}

// generateProgram derives a program and its calls from data.
func generateProgram(data []byte) jsProgram {
	g := &jsGen{c: jsChooser{data: data}}

	for range g.c.n(3) {
		name := g.fresh("K")
		g.line("const " + name + " = " + g.literal() + ";")
		g.consts = append(g.consts, name)
	}

	if g.c.chance(15) {
		name := g.fresh("sq")
		g.line("const " + name + " = (x) => x * x" + g.pick(" + 1", "", " * 0.5") + ";")
		g.fns = append(g.fns, jsFn{name: name, params: []jsKind{jsNumber}, ret: jsNumber, depth: -1})
	}

	for range g.c.n(4) {
		g.function(g.fresh("h"), false)
	}

	if g.c.chance(30) {
		g.recursive()
	}

	f := g.function("f", true)

	return jsProgram{src: g.b.String(), params: f.params, calls: generateCalls(&g.c, f.params)}
}

// ─────────────────────────────────────────────────────────────────────────
// Arguments
// ─────────────────────────────────────────────────────────────────────────

type jsArgKind uint8

const (
	argNum   jsArgKind = iota
	argView            // a Float64Array over (part of) one of the call's buffers
	argOther           // any other JavaScript value
)

// jsArg is one argument of a call of f.
type jsArg struct {
	kind        jsArgKind
	num         float64
	buf, off, n int    // argView: elements [off, off+n) of buffer buf
	js          string // argOther
}

// jsCall is one call of f: its buffers and arguments. Views of one buffer
// alias, in JavaScript and in Go.
type jsCall struct {
	bufs [][]float64
	args []jsArg
}

var (
	benignNums   = []float64{3, 1, 2, 0.5, 7, -1, 2.5, 0, 4}
	boundaryNums = []float64{
		0, math.Copysign(0, -1), math.NaN(), math.Inf(1), math.Inf(-1), -0.5, 0.49999999999999994, 1.5,
		1 << 31, 1 << 32, 1<<52 + 1, 1 << 63, 1e20, 1e22, 3, -7, 0.1, math.SmallestNonzeroFloat64, 1<<31 - 1,
		-(1 << 31), 2.5, 1,
	}
	// otherNumArgs replace a number: values of every other type, and an
	// object whose valueOf is a number.
	otherNumArgs = []string{
		`"3"`, `"abc"`, `undefined`, `null`, `true`, `[2]`, `({ valueOf() { return 3; } })`, `new Float64Array(2)`, `1n`,
		`""`,
	}
	// otherArrayArgs replace a Float64Array: plain arrays, TypedArrays of
	// other kinds, spoofs, a proxy, a detached view, a view at an offset.
	otherArrayArgs = []string{
		`[1, 2, 3]`, `new Float32Array([1, 2, 3])`, `new Int32Array(3)`, `({ length: 3, 0: 1, 1: 2, 2: 3 })`,
		`Object.create(Float64Array.prototype)`, `new Proxy(new Float64Array([1, 2]), {})`,
		`new DataView(new ArrayBuffer(8))`, `5`, `undefined`, `"abc"`,
		`({ __proto__: Float64Array.prototype, constructor: Float64Array, length: 2, 0: 1, 1: 2 })`,
		`(() => { const b = new ArrayBuffer(16); const t = new Float64Array(b); b.transfer(); return t; })()`,
		`new Float64Array(new Int32Array([1, 2, 3, 4, 5, 6]).buffer, 8, 2)`,
	}
)

// generateCalls derives the calls of f: the first one benign and well
// typed, the others from the boundary pools, with aliasing views, type
// violations and wrong argument counts.
func generateCalls(c *jsChooser, params []jsKind) []jsCall {
	n := 2 + c.n(3)
	calls := make([]jsCall, 0, 1+n)
	calls = append(calls, benignCall(c, params))

	for range n {
		calls = append(calls, boundaryCall(c, params))
	}

	return calls
}

func benignCall(c *jsChooser, params []jsKind) jsCall {
	var call jsCall

	for _, p := range params {
		if p == jsNumber {
			call.args = append(call.args, jsArg{kind: argNum, num: benignNums[c.n(len(benignNums))]})

			continue
		}

		buf := make([]float64, 8+c.n(3))
		if p == jsOut {
			buf = make([]float64, jsOutLen)
		}

		for i := range buf {
			buf[i] = benignNums[c.n(len(benignNums))]
		}

		call.bufs = append(call.bufs, buf)
		call.args = append(call.args, jsArg{kind: argView, buf: len(call.bufs) - 1, n: len(buf)})
	}

	return call
}

func boundaryCall(c *jsChooser, params []jsKind) jsCall {
	var call jsCall

	value := func() float64 {
		if c.n(3) == 2 {
			return benignNums[c.n(len(benignNums))]
		}

		return boundaryNums[c.n(len(boundaryNums))]
	}

	fresh := func(out bool) jsArg {
		buf := make([]float64, c.n(7))
		if out && c.n(4) != 3 {
			buf = make([]float64, jsOutLen)
		}

		for i := range buf {
			buf[i] = value()
		}

		call.bufs = append(call.bufs, buf)

		return jsArg{kind: argView, buf: len(call.bufs) - 1, n: len(buf)}
	}

	for _, p := range params {
		if p == jsNumber {
			if c.chance(12) {
				call.args = append(call.args, jsArg{kind: argOther, js: otherNumArgs[c.n(len(otherNumArgs))]})
			} else {
				call.args = append(call.args, jsArg{kind: argNum, num: value()})
			}

			continue
		}

		var views []jsArg

		for _, a := range call.args {
			if a.kind == argView {
				views = append(views, a)
			}
		}

		switch c.n(7) {
		case 1, 2: // the very same view as an earlier argument
			if len(views) > 0 {
				call.args = append(call.args, views[c.n(len(views))])

				continue
			}
		case 3: // another view overlapping an earlier one
			if len(views) > 0 {
				v := views[c.n(len(views))]
				size := len(call.bufs[v.buf])
				off := c.n(size + 1)
				call.args = append(call.args, jsArg{kind: argView, buf: v.buf, off: off, n: c.n(size - off + 1)})

				continue
			}
		case 4: // a view at an offset of a fresh buffer
			a := fresh(p == jsOut)
			if a.n > 0 {
				a.off, a.n = 1, a.n-1
			}

			call.args = append(call.args, a)

			continue
		case 5:
			if c.chance(60) {
				call.args = append(call.args, jsArg{kind: argOther, js: otherArrayArgs[c.n(len(otherArrayArgs))]})

				continue
			}
		}

		call.args = append(call.args, fresh(p == jsOut))
	}

	switch c.n(10) {
	case 8:
		if len(call.args) > 0 {
			call.args = call.args[:len(call.args)-1]
		}
	case 9:
		call.args = append(call.args, jsArg{kind: argNum, num: 7})
	}

	return call
}

// jsNumber formats x as a JavaScript literal that evaluates to x exactly.
func jsNumberText(x float64) string {
	switch {
	case math.IsNaN(x):
		return "NaN"
	case math.IsInf(x, 1):
		return "Infinity"
	case math.IsInf(x, -1):
		return "-Infinity"
	case x == 0 && math.Signbit(x):
		return "-0"
	}

	return strconv.FormatFloat(x, 'g', -1, 64)
}

// setup is the JavaScript that creates the call's buffers (__b) and
// arguments (__a); expr is the call; watch lists the arguments that are not
// numbers, whose state is observed afterwards.
func (c *jsCall) setup() (setup, expr string, watch []string) {
	var b strings.Builder

	b.WriteString("globalThis.__b = [")

	for _, buf := range c.bufs {
		nums := make([]string, len(buf))
		for i, x := range buf {
			nums[i] = jsNumberText(x)
		}

		b.WriteString("new Float64Array([" + strings.Join(nums, ", ") + "]), ")
	}

	b.WriteString("];\nglobalThis.__a = [")

	refs := make([]string, len(c.args))

	for i, a := range c.args {
		switch a.kind {
		case argNum:
			b.WriteString(jsNumberText(a.num))
		case argView:
			if a.off == 0 && a.n == len(c.bufs[a.buf]) {
				b.WriteString("__b[" + strconv.Itoa(a.buf) + "]")
			} else {
				b.WriteString("__b[" + strconv.Itoa(a.buf) + "].subarray(" + strconv.Itoa(a.off) + ", " +
					strconv.Itoa(a.off+a.n) + ")")
			}
		default:
			b.WriteString(a.js)
		}

		b.WriteString(", ")

		refs[i] = "__a[" + strconv.Itoa(i) + "]"
		if a.kind != argNum {
			watch = append(watch, refs[i])
		}
	}

	b.WriteString("];")

	return b.String(), "f(" + strings.Join(refs, ", ") + ")", watch
}

// directArgs returns the call's arguments for Func.Call, over fresh copies
// of its buffers, or false if they do not fit the compiled signature.
func (c *jsCall) directArgs(params []ParamInfo) ([]Arg, bool) {
	if len(c.args) != len(params) {
		return nil, false
	}

	bufs := make([][]float64, len(c.bufs))
	for i, b := range c.bufs {
		bufs[i] = slices.Clone(b)
	}

	out := make([]Arg, len(c.args))

	for i, a := range c.args {
		switch {
		case a.kind == argNum && params[i].Kind != ParamFloat64Array:
			out[i] = Num(a.num)
		case a.kind == argView && params[i].Kind != ParamNumber:
			out[i] = Float64s(bufs[a.buf][a.off : a.off+a.n])
		default:
			return nil, false
		}
	}

	return out, true
}
