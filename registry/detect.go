package registry

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	defaultKey  = "default"
	functionKey = "function"
)

// stripBOMAndShebang removes a UTF-8 BOM and replaces a leading #! shebang
// line with a JS single-line comment so original line numbers are preserved.
func stripBOMAndShebang(src string) string {
	src = strings.TrimPrefix(src, "\uFEFF")
	if strings.HasPrefix(src, "#!") {
		return "//" + src[2:]
	}

	return src
}

// hasESMSyntax reports whether src contains top-level static ES module import
// or export statements, ignoring comments, string literals, regex literals,
// template literals, dynamic import() calls, and import.meta expressions.
func hasESMSyntax(src string) bool {
	s := newJSScanner(src)
	depth := 0
	prevNonSpace := byte(0)

	for {
		tok, kind := s.nextToken()
		if kind == tokEOF {
			return false
		}

		if kind == tokIdent && depth == 0 && prevNonSpace != '.' && isTopLevelESMKeyword(s, tok) {
			return true
		}

		depth, prevNonSpace = advanceSyntaxDepth(depth, tok, kind)
	}
}

func isTopLevelESMKeyword(s *jsScanner, tok string) bool {
	return (tok == "export" && isExportStatement(s)) ||
		(tok == "import" && isStaticImportStatement(s))
}

func advanceSyntaxDepth(depth int, tok string, kind tokKind) (int, byte) {
	switch kind {
	case tokTemplateHead:
		return depth + 1, '{'
	case tokTemplateTail:
		return max(depth-1, 0), 'a'
	case tokPunct:
		switch tok {
		case "{", "(", "[":
			depth++
		case "}", ")", "]":
			depth = max(depth-1, 0)
		}

		if len(tok) > 0 {
			return depth, tok[len(tok)-1]
		}

		return depth, 0
	default:
		return depth, 'a'
	}
}

// isExportStatement checks whether the tokens following an "export" keyword
// begin a valid ES module export declaration.
func isExportStatement(s *jsScanner) bool {
	peek := s.clone()
	tok, kind := peek.nextToken()

	if kind == tokPunct {
		return tok == "{" || tok == "*"
	}

	if kind != tokIdent {
		return false
	}

	switch tok {
	case defaultKey, "const", "let", "var", functionKey, "class", "async":
		return true
	}

	return false
}

// isStaticImportStatement checks whether the tokens following an "import"
// keyword begin a static ES module import declaration (as opposed to dynamic
// import(...) or import.meta).
func isStaticImportStatement(s *jsScanner) bool {
	peek := s.clone()
	tok, kind := peek.nextToken()

	switch kind {
	case tokString:
		// Side-effect import: import "mod"
		return true
	case tokPunct:
		// Named or namespace import: import { ... } or import * as ...
		// Dynamic import(...) and import.meta start with "(" or "." and are excluded.
		return tok == "{" || tok == "*"
	case tokIdent:
		// Default import: import foo from "mod"
		return true
	}

	return false
}

// hasCJSMarkers reports whether src references CommonJS globals (module,
// exports, require, __filename, __dirname) as standalone identifiers outside
// comments, regex literals, and string literals (scanning inside `${...}`
// template expressions).
func hasCJSMarkers(src string) bool {
	s := newJSScanner(src)
	prevDot := false

	for {
		tok, kind := s.nextToken()
		if kind == tokEOF {
			return false
		}

		if kind == tokIdent && !prevDot {
			switch tok {
			case "require", "exports", "__filename", "__dirname":
				return true
			case "module":
				peek := s.clone()

				nextTok, nextKind := peek.nextToken()
				if nextKind == tokPunct && nextTok == "." {
					propTok, propKind := peek.nextToken()
					if propKind == tokIdent && propTok == "exports" {
						return true
					}
				}
			}
		}

		prevDot = kind == tokPunct && tok == "."
	}
}

// hasTopLevelAwait reports whether an ES module source contains an `await`
// operator outside of any function, method, or class body (including `for await`
// and `${await ...}` inside template literals).
func hasTopLevelAwait(src string) bool {
	s := newJSScanner(src)
	prevNonSpace := byte(0)

	for {
		tok, kind := s.nextToken()
		if kind == tokEOF {
			return false
		}

		switch kind {
		case tokIdent:
			found, nextPrev := checkIdentForTLA(s, tok, prevNonSpace)
			if found {
				return true
			}

			prevNonSpace = nextPrev
		case tokPunct:
			prevNonSpace = checkPunctForTLA(s, tok)
		default:
			prevNonSpace = 'a'
		}
	}
}

func checkIdentForTLA(s *jsScanner, tok string, prevNonSpace byte) (bool, byte) {
	if prevNonSpace == '.' {
		return false, 'a'
	}

	switch tok {
	case "await":
		// Ignore object property keys like `{ await: 1 }`.
		peek := s.clone()

		nextTok, nextKind := peek.nextToken()
		if nextKind != tokPunct || nextTok != ":" {
			return true, 'a'
		}
	case functionKey:
		skipFunctionBody(s)

		return false, '}'
	case "class":
		skipClassBody(s)

		return false, '}'
	case "async":
		if skipAsyncMethodBody(s) {
			return false, '}'
		}
	}

	return false, 'a'
}

func checkPunctForTLA(s *jsScanner, tok string) byte {
	if tok == "=" {
		peek := s.clone()

		nextTok, nextKind := peek.nextToken()
		if nextKind == tokPunct && nextTok == ">" {
			// Arrow function: consume '>' and skip its body.
			s.nextToken()
			skipArrowBody(s)

			return '}'
		}
	}

	if len(tok) > 0 {
		return tok[len(tok)-1]
	}

	return 0
}

// skipFunctionBody skips optional `*` / name, the balanced parameter list
// `(...)` (which may contain destructuring `{ a } = {}`), and the `{ ... }` body.
func skipFunctionBody(s *jsScanner) {
	for {
		tok, kind := s.nextToken()
		if kind == tokEOF {
			return
		}

		if kind == tokPunct && tok == "(" {
			skipBalanced(s, "(", ")")

			break
		}
	}

	for {
		tok, kind := s.nextToken()
		if kind == tokEOF {
			return
		}

		if kind == tokPunct && tok == "{" {
			skipBalancedBraces(s)

			return
		}
	}
}

// skipClassBody skips the class header (optional name and extends clause) and
// its `{ ... }` body.
func skipClassBody(s *jsScanner) {
	for {
		tok, kind := s.nextToken()
		if kind == tokEOF {
			return
		}

		if kind == tokPunct && tok == "{" {
			skipBalancedBraces(s)

			return
		}
	}
}

// skipAsyncMethodBody detects object-literal or class async shorthand methods
// such as `async foo(...) { ... }`, `async "foo"(...) { ... }`,
// `async 0(...) { ... }`, `async #foo(...) { ... }`, `async *foo(...) { ... }`,
// or `async [expr](...) { ... }` and advances s past their body.
func skipAsyncMethodBody(s *jsScanner) bool {
	peek := s.clone()
	tok, kind := peek.nextToken()

	// Optional generator marker: `async *m() { ... }`
	if kind == tokPunct && tok == "*" {
		tok, kind = peek.nextToken()
	}

	if !consumeMethodName(&peek, tok, kind) {
		return false
	}

	openParen, openKind := peek.nextToken()
	if openKind != tokPunct || openParen != "(" {
		return false
	}

	skipBalanced(&peek, "(", ")")

	openBrace, braceKind := peek.nextToken()
	if braceKind != tokPunct || openBrace != "{" {
		return false
	}

	skipBalancedBraces(&peek)
	s.assign(peek)

	return true
}

func consumeMethodName(peek *jsScanner, tok string, kind tokKind) bool {
	switch {
	case kind == tokIdent && tok != functionKey:
		return true
	case kind == tokString || kind == tokNumber:
		return true
	case kind == tokPunct && tok == "#":
		_, idKind := peek.nextToken()

		return idKind == tokIdent
	case kind == tokPunct && tok == "[":
		skipBalanced(peek, "[", "]")

		return true
	default:
		return false
	}
}

func skipBalanced(s *jsScanner, openDelim, closeDelim string) {
	depth := 1
	for depth > 0 {
		tok, kind := s.nextToken()
		if kind == tokEOF {
			return
		}

		if kind == tokPunct {
			switch tok {
			case openDelim:
				depth++
			case closeDelim:
				depth--
			}
		}
	}
}

// skipArrowBody skips either a block arrow body `{ ... }` or a concise
// expression arrow body, stopping at statement/ASI boundaries so subsequent
// lines' top-level await statements are not swallowed.
func skipArrowBody(s *jsScanner) {
	peek := s.clone()
	tok, kind := peek.nextToken()

	if kind == tokPunct && tok == "{" {
		s.nextToken()
		skipBalancedBraces(s)

		return
	}

	depth := 0
	prevCanEndExpr := false

	for {
		next := s.clone()
		t, k := next.nextToken()

		if k == tokEOF {
			return
		}

		if depth == 0 && prevCanEndExpr && next.hadNewline && !isExpressionContinuation(t, k) {
			// ASI terminated the concise arrow expression on the previous line;
			// leave `s` positioned before this token.
			return
		}

		if k == tokPunct && depth == 0 && (t == "}" || t == ")" || t == "]" || t == ";" || t == ",") {
			// Leave closing delimiter / separator for the caller.
			return
		}

		s.assign(next)

		if k == tokTemplateHead {
			depth++
			prevCanEndExpr = false

			continue
		}

		if k == tokTemplateTail {
			if depth > 0 {
				depth--
			}

			prevCanEndExpr = true

			continue
		}

		if k == tokPunct {
			switch t {
			case "{", "(", "[":
				depth++
				prevCanEndExpr = false
			case "}", ")", "]":
				if depth > 0 {
					depth--
				}

				prevCanEndExpr = true
			default:
				prevCanEndExpr = false
			}

			continue
		}

		prevCanEndExpr = k != tokIdent || !isPrefixKeyword(t)
	}
}

func isExpressionContinuation(tok string, kind tokKind) bool {
	if kind == tokIdent {
		return tok == "in" || tok == "instanceof"
	}

	if kind != tokPunct {
		return false
	}

	switch tok {
	case ".", "?", ":", "+", "-", "*", "/", "%", "&", "|", "^", "=", "<", ">", "(", "[":
		return true
	}

	return false
}

func isPrefixKeyword(tok string) bool {
	switch tok {
	case "return", "case", "throw", "in", "instanceof", "typeof", "void",
		"delete", "new", "yield", "await", "of", "do", "else", "export", defaultKey:
		return true
	}

	return false
}

func skipBalancedBraces(s *jsScanner) {
	depth := 1
	for depth > 0 {
		tok, kind := s.nextToken()
		if kind == tokEOF {
			return
		}

		if kind == tokPunct {
			switch tok {
			case "{":
				depth++
			case "}":
				depth--
			}
		}
	}
}

// isValidExportIdent reports whether name is a pure ASCII JavaScript identifier
// (excluding "default") that can be emitted directly in `export { _ as name }`.
// All other keys (including non-ASCII or reserved/punctuation names) are emitted
// using ES2022 string-literal export names (`export { _ as "..." }`).
func isValidExportIdent(name string) bool {
	if name == "" || name == defaultKey {
		return false
	}

	for i := range len(name) {
		c := name[i]
		if i == 0 {
			if !isIdentStartByte(c) {
				return false
			}
		} else if !isIdentPartByte(c) {
			return false
		}
	}

	return true
}

type tokKind uint8

const (
	tokEOF tokKind = iota
	tokIdent
	tokNumber
	tokString
	tokRegex
	tokTemplateHead
	tokTemplateTail
	tokPunct
	tokOther
)

type jsScanner struct {
	src        string
	pos        int
	hadNewline bool
	// regexAllowed tracks whether a `/` at the current position starts a
	// regular expression literal rather than a division operator.
	regexAllowed bool
	// templateBraces tracks nested `{` depth for each active `${...}`
	// interpolation inside template literals.
	templateBraces []int
}

func newJSScanner(src string) *jsScanner {
	return &jsScanner{
		src:          stripBOMAndShebang(src),
		regexAllowed: true,
	}
}

func (s *jsScanner) clone() jsScanner {
	cp := *s
	if len(s.templateBraces) > 0 {
		cp.templateBraces = slices.Clone(s.templateBraces)
	}

	return cp
}

func (s *jsScanner) assign(other jsScanner) {
	*s = other
}

func (s *jsScanner) skipWhitespaceAndComments() {
	s.hadNewline = false
	n := len(s.src)

	for s.pos < n {
		c := s.src[s.pos]
		if c == '\n' || c == '\r' {
			s.hadNewline = true
			s.pos++

			continue
		}

		if c == ' ' || c == '\t' || c == '\f' || c == '\v' {
			s.pos++

			continue
		}

		if c == '/' && s.skipComment() {
			continue
		}

		break
	}
}

func (s *jsScanner) skipComment() bool {
	n := len(s.src)
	if s.pos+1 >= n {
		return false
	}

	switch s.src[s.pos+1] {
	case '/':
		s.pos += 2
		for s.pos < n && s.src[s.pos] != '\n' {
			s.pos++
		}

		return true
	case '*':
		s.pos += 2
		for s.pos+1 < n && (s.src[s.pos] != '*' || s.src[s.pos+1] != '/') {
			if s.src[s.pos] == '\n' || s.src[s.pos] == '\r' {
				s.hadNewline = true
			}

			s.pos++
		}

		s.pos = min(s.pos+2, n)

		return true
	default:
		return false
	}
}

func (s *jsScanner) nextToken() (string, tokKind) {
	s.skipWhitespaceAndComments()

	n := len(s.src)
	if s.pos >= n {
		return "", tokEOF
	}

	c := s.src[s.pos]

	if c == '\'' || c == '"' {
		s.skipQuoted(c)
		s.regexAllowed = false

		return "", tokString
	}

	if c == '`' {
		s.pos++

		return s.scanTemplateChunk(false)
	}

	if c == '/' && s.regexAllowed {
		s.skipRegex()
		s.regexAllowed = false

		return "", tokRegex
	}

	if c >= '0' && c <= '9' {
		tok := s.scanNumber()
		s.regexAllowed = false

		return tok, tokNumber
	}

	if isIdentStartByte(c) || c >= utf8.RuneSelf {
		return s.scanIdentifier()
	}

	return s.scanPunct(c)
}

func (s *jsScanner) scanNumber() string {
	start := s.pos
	n := len(s.src)

	for s.pos < n {
		b := s.src[s.pos]
		if (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '.' {
			s.pos++

			continue
		}

		break
	}

	return s.src[start:s.pos]
}

func (s *jsScanner) scanIdentifier() (string, tokKind) {
	start := s.pos
	n := len(s.src)

	for s.pos < n {
		b := s.src[s.pos]
		if isIdentPartByte(b) {
			s.pos++

			continue
		}

		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s.src[s.pos:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				s.pos += size

				continue
			}
		}

		break
	}

	if s.pos == start {
		_, size := utf8.DecodeRuneInString(s.src[s.pos:])
		s.pos += size
		s.regexAllowed = true

		return "", tokOther
	}

	ident := s.src[start:s.pos]
	s.regexAllowed = isPrefixKeyword(ident)

	return ident, tokIdent
}

func (s *jsScanner) scanPunct(c byte) (string, tokKind) {
	s.pos++

	if len(s.templateBraces) > 0 {
		top := len(s.templateBraces) - 1

		switch c {
		case '{':
			s.templateBraces[top]++
		case '}':
			if s.templateBraces[top] == 0 {
				s.templateBraces = s.templateBraces[:top]

				return s.scanTemplateChunk(true)
			}

			s.templateBraces[top]--
		}
	}

	s.regexAllowed = c != ')' && c != ']'

	return s.src[s.pos-1 : s.pos], tokPunct
}

func (s *jsScanner) skipQuoted(quote byte) {
	n := len(s.src)
	s.pos++ // opening quote

	for s.pos < n {
		c := s.src[s.pos]
		if c == '\\' {
			s.pos += 2

			continue
		}

		s.pos++

		if c == quote {
			return
		}
	}
}

func (s *jsScanner) skipRegex() {
	n := len(s.src)
	s.pos++ // opening '/'
	inClass := false

	for s.pos < n {
		c := s.src[s.pos]
		if c == '\\' {
			s.pos += 2

			continue
		}

		if c == '\n' || c == '\r' {
			return
		}

		s.pos++

		switch {
		case c == '[':
			inClass = true
		case c == ']' && inClass:
			inClass = false
		case c == '/' && !inClass:
			for s.pos < n && isASCIIAlpha(s.src[s.pos]) {
				s.pos++
			}

			return
		}
	}
}

// scanTemplateChunk scans from after an opening “ ` “ or a closing `}` of a
// `${...}` interpolation until either `${` (pushing onto templateBraces and
// returning tokTemplateHead) or the closing “ ` “ (returning tokTemplateTail
// when resuming after `${...}`, or tokString for a simple no-substitution
// template literal).
func (s *jsScanner) scanTemplateChunk(resuming bool) (string, tokKind) {
	n := len(s.src)

	for s.pos < n {
		c := s.src[s.pos]
		if c == '\\' {
			s.pos += 2

			continue
		}

		if c == '`' {
			s.pos++
			s.regexAllowed = false

			if resuming {
				return "", tokTemplateTail
			}

			return "", tokString
		}

		if c == '$' && s.pos+1 < n && s.src[s.pos+1] == '{' {
			s.pos += 2
			s.templateBraces = append(s.templateBraces, 0)
			s.regexAllowed = true

			if resuming {
				// Middle chunk between two interpolations: stays at same depth.
				return "", tokPunct
			}

			return "", tokTemplateHead
		}

		s.pos++
	}

	s.regexAllowed = false

	if resuming {
		return "", tokTemplateTail
	}

	return "", tokString
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentStartByte(c byte) bool {
	return isASCIIAlpha(c) || c == '_' || c == '$'
}

func isIdentPartByte(c byte) bool {
	return isIdentStartByte(c) || (c >= '0' && c <= '9')
}
