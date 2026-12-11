package mir

import "strings"

// TypeSet is the set of JavaScript values a MIR value may hold (plan D6).
// It is an upper bound: the value is always one of the members. Uninit is
// the TDZ marker of an uninitialized lexical binding, which is not a
// JavaScript value but can sit in a variable.
type TypeSet uint16

// TypeSet members.
const (
	TUndefined TypeSet = 1 << iota
	TNull
	TBool
	TInt32
	TDouble
	TString
	TSymbol
	TBigInt
	TObject
	TUninit
)

// Common unions.
const (
	TNone    TypeSet = 0
	TNumber          = TInt32 | TDouble
	TNumeric         = TNumber | TBigInt
	TNullish         = TUndefined | TNull
	// TJS is every JavaScript value.
	TJS = TUndefined | TNull | TBool | TInt32 | TDouble | TString | TSymbol | TBigInt | TObject
	// TAny is every value a frame slot may hold.
	TAny = TJS | TUninit
	// TPropKey is what ToPropertyKey returns.
	TPropKey = TString | TSymbol | TInt32
)

var typeNames = [...]string{
	"undef", "null", "bool", "int32", "double", "string", "symbol", "bigint", "object", "uninit",
}

// String prints the set as "any", "js", "none" or a "|"-joined member list.
func (t TypeSet) String() string {
	switch t {
	case TNone:
		return "none"
	case TAny:
		return "any"
	case TJS:
		return "js"
	}

	var b strings.Builder

	for i, n := range typeNames {
		if t&(1<<i) == 0 {
			continue
		}

		if b.Len() > 0 {
			b.WriteByte('|')
		}

		b.WriteString(n)
	}

	if rest := t &^ TAny; rest != 0 {
		if b.Len() > 0 {
			b.WriteByte('|')
		}

		b.WriteString("?")
	}

	return b.String()
}

// Rep is the machine representation of a value (plan D6).
type Rep uint8

// Representations.
const (
	// RepNone: the op has no result.
	RepNone Rep = iota
	// RepTagged: a NaN-boxed JSValue (Wasm i64).
	RepTagged
	// RepInt32: an untagged int32 (Wasm i32).
	RepInt32
	// RepFloat64: an untagged double (Wasm f64).
	RepFloat64
	// RepBool: an untagged boolean 0/1 (Wasm i32).
	RepBool
	// RepPtr: a linear-memory address (Wasm i32); never a JS value.
	RepPtr
	numReps
)

var repNames = [numReps]string{"none", "tagged", "i32", "f64", "bool", "ptr"}

func (r Rep) String() string {
	if r < numReps {
		return repNames[r]
	}

	return "rep?"
}

// repTypes is the widest TypeSet a value of each representation may have.
var repTypes = [numReps]TypeSet{
	RepNone:    TNone,
	RepTagged:  TAny,
	RepInt32:   TInt32,
	RepFloat64: TNumber,
	RepBool:    TBool,
	RepPtr:     TNone,
}

// Admits reports whether a value of representation r may have type t.
func (r Rep) Admits(t TypeSet) bool {
	if r >= numReps {
		return false
	}

	return t&^repTypes[r] == 0
}
