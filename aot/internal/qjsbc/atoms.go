package qjsbc

import (
	"strconv"
)

// QuickJS JS_ATOM_TYPE_* values that may appear in an atom table.
const (
	atomTypeString       = 1
	atomTypeGlobalSymbol = 2
	atomTypeSymbol       = 3
	atomTypePrivate      = 4 // rejected by JS_ReadObjectAtoms
)

// Names of the predefined atoms that delimit the atom kinds.
const (
	privateBrandName = "<brand>"
	firstSymbolName  = "Symbol.toPrimitive"
)

// predefinedAtoms classifies the predefined atoms (JS_InitAtoms):
// [1, privateBrand) are string atoms, privateBrand is the private "<brand>"
// symbol and [firstSymbol, jsAtomEnd) are well-known symbols.
type predefinedAtoms struct {
	privateBrand AtomID
	firstSymbol  AtomID
	// strings maps the text of every predefined string atom to it.
	strings map[string]AtomID
}

var predefined = newPredefinedAtoms()

func newPredefinedAtoms() predefinedAtoms {
	p := predefinedAtoms{strings: make(map[string]AtomID, jsAtomEnd)}

	for id := AtomID(1); id < jsAtomEnd; id++ {
		switch builtinAtoms[id] {
		case privateBrandName:
			p.privateBrand = id
		case firstSymbolName:
			p.firstSymbol = id
		}
	}

	// TestPredefinedAtomBoundaries asserts that the generated table holds
	// both delimiters in order. Were it ever regenerated without them,
	// privateBrand stays 0, so no predefined atom counts as a string
	// (isPredefinedString is false): AtomName then refuses every
	// predefined name, which fails closed instead of panicking.
	if p.privateBrand == 0 || p.firstSymbol <= p.privateBrand {
		return predefinedAtoms{strings: map[string]AtomID{}}
	}

	for id := p.privateBrand - 1; id >= 1; id-- {
		p.strings[builtinAtoms[id]] = id
	}

	return p
}

// isPredefinedString reports whether id is a predefined string atom.
func isPredefinedString(id AtomID) bool { return id >= 1 && id < predefined.privateBrand }

// readAtomTable decodes the atom table that follows the header (see
// JS_ReadObjectAtoms) and assigns every entry its canonical AtomID:
//
//   - a const entry (0x80 | id, or 0xC0 | id&0x3F followed by LEB128 id>>6)
//     aliases predefined atom id, which must be in [1, jsAtomEnd);
//   - a string entry equal to a predefined string atom, or to an earlier
//     string entry, resolves to that atom (QuickJS interns string and
//     global-symbol atoms by contents); likewise for global symbols;
//   - a symbol entry is always a distinct atom.
//
// Symbol entries are stored as "Symbol(desc)"/"Symbol.for(desc)" with
// wellFormed false, since a symbol is never a public name.
func (r *reader) readAtomTable() error {
	n, err := r.count(1, r.lim.MaxAtoms, "atom count")
	if err != nil {
		return err
	}

	f := r.file
	f.atoms = make([]string, n)
	f.wellFormed = make([]bool, n)
	r.atomIDs = make([]AtomID, n)
	interned := make(map[string]AtomID)

	for i := range n {
		start := r.pos

		typ, err := r.u8("atom type")
		if err != nil {
			return err
		}

		if typ&0x80 != 0 {
			id, err := r.readConstAtom(start, typ)
			if err != nil {
				return err
			}

			r.atomIDs[i] = id
			f.atoms[i] = builtinAtoms[id]
			f.wellFormed[i] = isPredefinedString(id)

			continue
		}

		if typ < atomTypeString || typ >= atomTypePrivate {
			return r.errAt(start, ErrMalformed, "invalid atom type %d", typ)
		}

		s, err := r.readString("atom string")
		if err != nil {
			return err
		}

		id := FirstLocalAtom + AtomID(i)

		switch typ {
		case atomTypeString:
			f.atoms[i], f.wellFormed[i] = s.text, s.wellFormed

			if pre, ok := predefined.strings[s.key]; ok {
				id = pre
			} else if prev, ok := interned["s"+s.key]; ok {
				id = prev
			} else {
				interned["s"+s.key] = id
			}
		case atomTypeGlobalSymbol:
			f.atoms[i] = "Symbol.for(" + s.text + ")"

			if prev, ok := interned["g"+s.key]; ok {
				id = prev
			} else {
				interned["g"+s.key] = id
			}
		default: // atomTypeSymbol
			f.atoms[i] = "Symbol(" + s.text + ")"
		}

		r.atomIDs[i] = id
	}

	return nil
}

// readConstAtom decodes the remainder of a const atom-table entry whose
// first byte typ has the 0x80 bit set.
func (r *reader) readConstAtom(start int, typ byte) (AtomID, error) {
	v := uint64(typ & 0x3F)

	if typ&0x40 != 0 {
		hi, err := r.uleb32("const atom")
		if err != nil {
			return 0, err
		}

		v |= uint64(hi) << 6
	}

	if v == 0 || v >= uint64(jsAtomEnd) {
		return 0, r.errAt(start, ErrMalformed, "const atom %d out of range", v)
	}

	return AtomID(v), nil
}

// atomFromIndex resolves an atom index as stored in instruction operands
// (bc_idx_to_atom): a tagged integer, a predefined atom (including
// AtomNull) or an atom-table index offset by FirstLocalAtom.
func (r *reader) atomFromIndex(start int, idx uint32) (AtomID, error) {
	switch {
	case idx&uint32(AtomTagInt) != 0, idx < uint32(FirstLocalAtom):
		return AtomID(idx), nil
	case uint64(idx-uint32(FirstLocalAtom)) < uint64(len(r.atomIDs)):
		return r.atomIDs[idx-uint32(FirstLocalAtom)], nil
	default:
		return 0, r.errAt(start, ErrMalformed, "atom index %d outside the atom table of %d entries", idx, len(r.atomIDs))
	}
}

// atom reads a LEB128-encoded atom reference (bc_get_atom).
func (r *reader) atom(what string) (AtomID, error) {
	start := r.pos

	v, err := r.uleb32(what)
	if err != nil {
		return 0, err
	}

	if v&1 != 0 {
		return AtomTagInt | AtomID(v>>1), nil
	}

	return r.atomFromIndex(start, v>>1)
}

// AtomString returns a printable rendering of a, for diagnostics. It never
// fails: unknown atoms render as "<invalid atom N>".
func (f *File) AtomString(a AtomID) string {
	switch {
	case a == AtomNull:
		return "<null atom>"
	case a&AtomTagInt != 0:
		return strconv.FormatUint(uint64(a&^AtomTagInt), 10)
	case a < FirstLocalAtom:
		return builtinAtoms[a]
	case f != nil && uint64(a-FirstLocalAtom) < uint64(len(f.atoms)):
		return f.atoms[a-FirstLocalAtom]
	default:
		return "<invalid atom " + strconv.FormatUint(uint64(a), 10) + ">"
	}
}

// AtomName returns the identifier text of a when it may be exposed as a
// public name: ok is false for AtomNull, integer atoms, atoms outside the
// file, and atoms whose UTF-16 contents hold a lone surrogate. Symbol atoms
// (predefined well-known symbols, the private brand, and symbol entries of
// the atom table) are not names either and also report ok false.
func (f *File) AtomName(a AtomID) (name string, ok bool) {
	switch {
	case a&AtomTagInt != 0:
		return "", false
	case a < FirstLocalAtom:
		if !isPredefinedString(a) {
			return "", false
		}

		return builtinAtoms[a], true
	case f != nil && uint64(a-FirstLocalAtom) < uint64(len(f.atoms)):
		i := a - FirstLocalAtom
		if !f.wellFormed[i] {
			return "", false
		}

		return f.atoms[i], true
	default:
		return "", false
	}
}

// LookupAtom returns the AtomID whose well-formed text equals name, searching
// the predefined atoms and the file's atom table. ok is false when the file
// cannot refer to that name. Only string atoms are found, never symbols.
func (f *File) LookupAtom(name string) (id AtomID, ok bool) {
	if id, ok := predefined.strings[name]; ok {
		return id, true
	}

	if f == nil {
		return 0, false
	}

	for i, s := range f.atoms {
		if f.wellFormed[i] && s == name {
			// The first match is the canonical entry: later duplicates
			// were folded into it by readAtomTable.
			return FirstLocalAtom + AtomID(i), true
		}
	}

	return 0, false
}
