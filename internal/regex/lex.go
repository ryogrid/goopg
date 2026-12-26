package regex

// The lexical analyser (regc_lex.c). It returns types and values in
// v.nexttype and v.nextvalue.

// Token and arc types (regcomp.c). Characters stand for themselves.
const (
	tEMPTY     = 'n' // no token present
	tEOS       = 'e' // end of string
	tPLAIN     = 'p' // ordinary character
	tDIGIT     = 'd' // digit (in bound)
	tBACKREF   = 'b' // back reference
	tCOLLEL    = 'I' // start of [.
	tECLASS    = 'E' // start of [=
	tCCLASS    = 'C' // start of [:
	tEND       = 'X' // end of [. [= [:
	tCCLASSS   = 's' // char class shorthand escape
	tCCLASSC   = 'c' // complement char class shorthand escape
	tRANGE     = 'R' // - within [] which might be range delim.
	tLACON     = 'L' // lookaround constraint subRE
	tAHEAD     = 'a' // color-lookahead arc
	tBEHIND    = 'r' // color-lookbehind arc
	tWBDRY     = 'w' // word boundary constraint
	tNWBDRY    = 'W' // non-word-boundary constraint
	tCANTMATCH = 'x' // arc that cannot match anything
	tSBEGIN    = 'A' // beginning of string (even if not BOL)
	tSEND      = 'Z' // end of string (even if not EOL)
)

// Lexical contexts.
const (
	lERE   = 1 // mainline ERE/ARE
	lBRE   = 2 // mainline BRE
	lQ     = 3 // literal string
	lEBND  = 4 // ERE/ARE bound
	lBBND  = 5 // BRE bound
	lBRACK = 6 // brackets
	lCEL   = 7 // collating element
	lECL   = 8 // equivalence class
	lCCL   = 9 // character class
)

func (v *vars) atEOS() bool       { return v.now >= len(v.pat) }
func (v *vars) have(n int) bool   { return len(v.pat)-v.now >= n }
func (v *vars) next1(c chr) bool  { return !v.atEOS() && v.pat[v.now] == c }
func (v *vars) see(t int) bool    { return v.nexttype == t }
func (v *vars) set(t int)         { v.nexttype = t }
func (v *vars) setv(t int, n chr) { v.nexttype, v.nextvalue = t, n }
func (v *vars) eat(t int) bool {
	if !v.see(t) {
		return false
	}
	v.next()
	return true
}

func (v *vars) lexstart() {
	v.prefixes()
	switch {
	case v.cflags&Quote != 0:
		v.lexcon = lQ
	case v.cflags&Extended != 0:
		v.lexcon = lERE
	default:
		v.lexcon = lBRE
	}
	v.nexttype = tEMPTY // remember we were at the start
	v.next()
}

// prefixes implements the special prefixes *** and (?xyz).
func (v *vars) prefixes() {
	if v.cflags&Quote != 0 {
		return
	}
	if v.have(4) && v.pat[v.now] == '*' && v.pat[v.now+1] == '*' && v.pat[v.now+2] == '*' {
		switch v.pat[v.now+3] {
		case '?':
			fail(regBadPat)
		case '=':
			v.cflags |= Quote
			v.cflags &^= Advanced | Expanded | Newline
			v.now += 4
			return
		case ':':
			v.cflags |= Advanced
			v.now += 4
		default:
			fail(regBadRpt)
		}
	}
	if v.cflags&Advanced != Advanced {
		return
	}
	if !(v.have(3) && v.pat[v.now] == '(' && v.pat[v.now+1] == '?' && v.ctype.isalpha(v.pat[v.now+2])) {
		return
	}
	v.now += 2
	for ; !v.atEOS() && v.ctype.isalpha(v.pat[v.now]); v.now++ {
		switch v.pat[v.now] {
		case 'b':
			v.cflags &^= Advanced | Quote
		case 'c':
			v.cflags &^= ICase
		case 'e':
			v.cflags |= Extended
			v.cflags &^= advF | Quote
		case 'i':
			v.cflags |= ICase
		case 'm', 'n':
			v.cflags |= Newline
		case 'p':
			v.cflags |= NLStop
			v.cflags &^= NLAnch
		case 'q':
			v.cflags |= Quote
			v.cflags &^= Advanced
		case 's':
			v.cflags &^= Newline
		case 't':
			v.cflags &^= Expanded
		case 'w':
			v.cflags &^= NLStop
			v.cflags |= NLAnch
		case 'x':
			v.cflags |= Expanded
		default:
			fail(regBadOpt)
		}
	}
	if !v.next1(')') {
		fail(regBadOpt)
	}
	v.now++
	if v.cflags&Quote != 0 {
		v.cflags &^= Expanded | Newline
	}
}

func (v *vars) next() {
restart: // after a comment
	v.lasttype = v.nexttype

	if v.cflags&Expanded != 0 {
		switch v.lexcon {
		case lERE, lBRE, lEBND, lBBND:
			v.skip()
		}
	}

	if v.atEOS() {
		switch v.lexcon {
		case lERE, lBRE, lQ:
			v.set(tEOS)
			return
		case lEBND, lBBND:
			fail(regEBrace)
		default:
			fail(regEBrack)
		}
	}

	c := v.pat[v.now]
	v.now++

	switch v.lexcon {
	case lBRE:
		v.brenext(c)
		return
	case lERE: // see below
	case lQ:
		v.setv(tPLAIN, c)
		return
	case lBBND, lEBND:
		switch {
		case c >= '0' && c <= '9':
			v.setv(tDIGIT, c-'0')
		case c == ',':
			v.set(',')
		case c == '}' && v.lexcon == lEBND:
			v.lexcon = lERE
			v.greedy('}')
		case c == '\\' && v.lexcon == lBBND && v.next1('}'):
			v.now++
			v.lexcon = lBRE
			v.setv('}', 1)
		default:
			fail(regBadBr)
		}
		return
	case lBRACK:
		v.bracknext(c)
		return
	case lCEL:
		v.classnext(c, '.')
		return
	case lECL:
		v.classnext(c, '=')
		return
	case lCCL:
		v.classnext(c, ':')
		return
	}

	// that got rid of everything except EREs and AREs
	switch c {
	case '|':
		v.set('|')
		return
	case '*', '+', '?':
		v.greedy(int(c))
		return
	case '{': // bounds start or plain character
		if v.cflags&Expanded != 0 {
			v.skip()
		}
		if v.atEOS() || !v.ctype.isdigit(v.pat[v.now]) {
			v.setv(tPLAIN, c)
		} else {
			v.lexcon = lEBND
			v.set('{')
		}
		return
	case '(': // parenthesis, or advanced extension
		if v.cflags&advF == 0 || !v.next1('?') {
			v.setv('(', 1)
			return
		}
		v.now++
		if v.atEOS() {
			fail(regBadRpt)
		}
		c = v.pat[v.now]
		v.now++
		switch c {
		case ':': // non-capturing paren
			v.setv('(', 0)
		case '#': // comment
			for !v.atEOS() && v.pat[v.now] != ')' {
				v.now++
			}
			if !v.atEOS() {
				v.now++
			}
			goto restart
		case '=':
			v.setv(tLACON, latypeAheadPos)
		case '!':
			v.setv(tLACON, latypeAheadNeg)
		case '<':
			if v.atEOS() {
				fail(regBadRpt)
			}
			c = v.pat[v.now]
			v.now++
			switch c {
			case '=':
				v.setv(tLACON, latypeBehindPos)
			case '!':
				v.setv(tLACON, latypeBehindNeg)
			default:
				fail(regBadRpt)
			}
		default:
			fail(regBadRpt)
		}
		return
	case ')':
		v.setv(')', c)
		return
	case '[':
		v.brackstart()
		return
	case '.', '^', '$':
		v.set(int(c))
		return
	case '\\': // mostly punctuation, except in AREs
		if v.atEOS() {
			fail(regEEscape)
		}
	default:
		v.setv(tPLAIN, c)
		return
	}

	// ERE/ARE backslash handling
	if v.cflags&advF == 0 {
		v.setv(tPLAIN, v.pat[v.now])
		v.now++
		return
	}
	v.lexescape()
}

// greedy is for a quantifier, which a following ? makes prefer shorter matches.
func (v *vars) greedy(t int) {
	if v.cflags&advF != 0 && v.next1('?') {
		v.now++
		v.setv(t, 0)
		return
	}
	v.setv(t, 1)
}

// brackstart is after a [: easy, except for [[:<:]] and [[:>:]].
func (v *vars) brackstart() {
	if v.have(6) {
		p := v.pat[v.now : v.now+6]
		if p[0] == '[' && p[1] == ':' && (p[2] == '<' || p[2] == '>') && p[3] == ':' && p[4] == ']' && p[5] == ']' {
			v.now += 6
			v.set(int(p[2]))
			return
		}
	}
	v.lexcon = lBRACK
	if v.next1('^') {
		v.now++
		v.setv('[', 0)
		return
	}
	v.setv('[', 1)
}

// bracknext: brackets are not too hard.
func (v *vars) bracknext(c chr) {
	switch c {
	case ']':
		if v.lasttype == '[' {
			v.setv(tPLAIN, c)
			return
		}
		v.lexcon = lBRE
		if v.cflags&Extended != 0 {
			v.lexcon = lERE
		}
		v.set(']')
	case '\\':
		if v.cflags&advF == 0 {
			v.setv(tPLAIN, c)
			return
		}
		if v.atEOS() {
			fail(regEEscape)
		}
		v.lexescape()
		switch v.nexttype { // not all escapes okay here
		case tPLAIN, tCCLASSS, tCCLASSC:
		default:
			fail(regEEscape)
		}
	case '-':
		if v.lasttype == '[' || v.next1(']') {
			v.setv(tPLAIN, c)
		} else {
			v.setv(tRANGE, c)
		}
	case '[':
		if v.atEOS() {
			fail(regEBrack)
		}
		d := v.pat[v.now]
		v.now++
		switch d {
		case '.':
			v.lexcon = lCEL
			v.set(tCOLLEL) // might or might not be locale-specific
		case '=':
			v.lexcon = lECL
			v.set(tECLASS)
		case ':':
			v.lexcon = lCCL
			v.set(tCCLASS)
		default: // oops
			v.now--
			v.setv(tPLAIN, c)
		}
	default:
		v.setv(tPLAIN, c)
	}
}

// classnext is within [. .], [= =] or [: :]; these are easy.
func (v *vars) classnext(c, delim chr) {
	if c == delim && v.next1(']') {
		v.now++
		v.lexcon = lBRACK
		v.setv(tEND, delim)
		return
	}
	v.setv(tPLAIN, c)
}

// lexescape parses an ARE backslash escape; the backslash is already read.
func (v *vars) lexescape() {
	c := v.pat[v.now]
	v.now++

	// if it's not alphanumeric ASCII, treat it as a plain character
	if !('a' <= c && c <= 'z') && !('A' <= c && c <= 'Z') && !('0' <= c && c <= '9') {
		v.setv(tPLAIN, c)
		return
	}
	switch c {
	case 'a':
		v.setv(tPLAIN, '\a')
	case 'A':
		v.setv(tSBEGIN, 0)
	case 'b':
		v.setv(tPLAIN, '\b')
	case 'B':
		v.setv(tPLAIN, '\\')
	case 'c':
		if v.atEOS() {
			fail(regEEscape)
		}
		v.setv(tPLAIN, v.pat[v.now]&0o37)
		v.now++
	case 'd':
		v.setv(tCCLASSS, ccDigit)
	case 'D':
		v.setv(tCCLASSC, ccDigit)
	case 'e':
		v.setv(tPLAIN, 0o33)
	case 'f':
		v.setv(tPLAIN, '\f')
	case 'm':
		v.set('<')
	case 'M':
		v.set('>')
	case 'n':
		v.setv(tPLAIN, '\n')
	case 'r':
		v.setv(tPLAIN, '\r')
	case 's':
		v.setv(tCCLASSS, ccSpace)
	case 'S':
		v.setv(tCCLASSC, ccSpace)
	case 't':
		v.setv(tPLAIN, '\t')
	case 'u':
		v.setv(tPLAIN, inRange(v.lexdigits(16, 4, 4)))
	case 'U':
		v.setv(tPLAIN, inRange(v.lexdigits(16, 8, 8)))
	case 'v':
		v.setv(tPLAIN, '\v')
	case 'w':
		v.setv(tCCLASSS, ccWord)
	case 'W':
		v.setv(tCCLASSC, ccWord)
	case 'x':
		v.setv(tPLAIN, inRange(v.lexdigits(16, 1, 255))) // REs >255 long outside spec
	case 'y':
		v.setv(tWBDRY, 0)
	case 'Y':
		v.setv(tNWBDRY, 0)
	case 'Z':
		v.setv(tSEND, 0)
	case '1', '2', '3', '4', '5', '6', '7', '8', '9':
		save := v.now
		v.now-- // put first digit back
		n := chr(v.lexdigits(10, 1, 255))
		// ugly heuristic (first test is "exactly 1 digit?")
		if v.now == save || (n > 0 && int(n) <= v.nsubexp) {
			v.setv(tBACKREF, n)
			return
		}
		// oops, doesn't look like it's a backref after all...
		v.now = save
		v.octal()
	case '0':
		v.octal()
	default:
		fail(regEEscape) // unrecognized escape
	}
}

func (v *vars) octal() {
	v.now-- // put first digit back
	n := chr(v.lexdigits(8, 1, 3))
	if n > 0xff { // out of range, so we handled one digit too much
		v.now--
		n >>= 3
	}
	v.setv(tPLAIN, n)
}

func inRange(n uint32) chr {
	if n > chrMax {
		fail(regEEscape)
	}
	return chr(n)
}

// lexdigits is the backslash-hex digits part; it wraps around as in C.
func (v *vars) lexdigits(base uint32, minlen, maxlen int) uint32 {
	var n uint32
	l := 0
	for ; l < maxlen && !v.atEOS(); l++ {
		c := v.pat[v.now]
		d := base
		switch {
		case c >= '0' && c <= '9':
			d = uint32(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint32(c-'A') + 10
		}
		if d >= base {
			break
		}
		v.now++
		n = n*base + d
	}
	if l < minlen {
		fail(regEEscape)
	}
	return n
}

// brenext gets the next BRE token. This is much like EREs except for all the
// stupid backslashes and the context-dependency of some things.
func (v *vars) brenext(c chr) {
	switch c {
	case '*':
		if v.lasttype == tEMPTY || v.lasttype == '(' || v.lasttype == '^' {
			v.setv(tPLAIN, c)
			return
		}
		v.setv('*', 1)
		return
	case '[':
		v.brackstart()
		return
	case '.':
		v.set('.')
		return
	case '^':
		if v.lasttype == tEMPTY || v.lasttype == '(' {
			v.set('^')
			return
		}
		v.setv(tPLAIN, c)
		return
	case '$':
		if v.cflags&Expanded != 0 {
			v.skip()
		}
		if v.atEOS() || v.have(2) && v.pat[v.now] == '\\' && v.pat[v.now+1] == ')' {
			v.set('$')
			return
		}
		v.setv(tPLAIN, c)
		return
	case '\\': // see below
	default:
		v.setv(tPLAIN, c)
		return
	}

	if v.atEOS() {
		fail(regEEscape)
	}
	c = v.pat[v.now]
	v.now++
	switch c {
	case '{':
		v.lexcon = lBBND
		v.set('{')
	case '(':
		v.setv('(', 1)
	case ')':
		v.setv(')', c)
	case '<', '>':
		v.set(int(c))
	case '1', '2', '3', '4', '5', '6', '7', '8', '9':
		v.setv(tBACKREF, c-'0')
	default:
		v.setv(tPLAIN, c)
	}
}

// skip skips white space and comments in expanded form.
func (v *vars) skip() {
	for {
		for !v.atEOS() && v.ctype.isspace(v.pat[v.now]) {
			v.now++
		}
		if !v.next1('#') {
			return
		}
		for !v.atEOS() && v.pat[v.now] != '\n' {
			v.now++
		}
		// leave the newline to be picked up by the iscspace loop
	}
}
