package regex

import (
	"sync"
	"unicode"
)

// Character classes (regguts.h, enum char_classes).
const (
	ccAlnum = iota
	ccAlpha
	ccASCII
	ccBlank
	ccCntrl
	ccDigit
	ccGraph
	ccLower
	ccPrint
	ccPunct
	ccSpace
	ccUpper
	ccXdigit
	ccWord
	numCClasses
)

var classNames = [numCClasses]string{
	"alnum", "alpha", "ascii", "blank", "cntrl", "digit", "graph",
	"lower", "print", "punct", "space", "upper", "xdigit", "word",
}

// Ctype says to which classes a character belongs and what its other case is:
// the part of a collation that a regular expression sees (regc_pg_locale.c).
type Ctype struct {
	c       bool // ASCII only
	builtin bool // the functions of unicode_category.c
	full    bool // not their POSIX compatible variant
	cache [numCClasses]struct {
		once sync.Once
		cv   *cvec
	}
}

var (
	// CtypeC is that of the collations C and POSIX: only ASCII has letters.
	CtypeC = &Ctype{c: true}
	// CtypeUnicode is that of the UTF-8 locales of glibc, made from the
	// properties of Unicode: only 0-9 are digits, the digits of other scripts
	// count as letters, all visible characters but letters and digits are
	// punctuation, no-break spaces are no spaces. It goes with upper() and
	// lower(), which map the case of all of Unicode.
	CtypeUnicode = &Ctype{}
	// CtypeBuiltin is that of the built-in collation pg_c_utf8, and
	// CtypeBuiltinFull that of pg_unicode_fast.
	CtypeBuiltin     = &Ctype{builtin: true}
	CtypeBuiltinFull = &Ctype{builtin: true, full: true}
)

func (l *Ctype) isdigit(c chr) bool {
	return c >= '0' && c <= '9' || l.full && unicode.Is(unicode.Nd, c)
}

func (l *Ctype) isalpha(c chr) bool {
	if c < 0x80 {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	if l.builtin {
		return unicode.In(c, unicode.L, unicode.Nl, unicode.Other_Alphabetic)
	}
	return !l.c && (unicode.In(c, unicode.L, unicode.Nd, unicode.Nl) || unicode.Is(unicode.Other_Alphabetic, c))
}

func (l *Ctype) isalnum(c chr) bool { return l.isdigit(c) || l.isalpha(c) }
// CtypeOf is that of a collation as the planner names it.
func CtypeOf(collation string) *Ctype {
	switch collation {
	case "C":
		return CtypeC
	case "pg_c_utf8":
		return CtypeBuiltin
	case "pg_unicode_fast":
		return CtypeBuiltinFull
	}
	return CtypeUnicode
}

// IsAlnum reports whether c is a letter or digit.
func (l *Ctype) IsAlnum(c rune) bool { return l.isalnum(c) }

func (l *Ctype) isword(c chr) bool  { return c == '_' || l.isalnum(c) }

func (l *Ctype) isupper(c chr) bool {
	if c < 0x80 {
		return c >= 'A' && c <= 'Z'
	}
	if l.builtin {
		return unicode.In(c, unicode.Lu, unicode.Other_Uppercase)
	}
	return !l.c && (unicode.In(c, unicode.Lu, unicode.Lt) || unicode.Is(unicode.Other_Uppercase, c))
}

func (l *Ctype) islower(c chr) bool {
	if c < 0x80 {
		return c >= 'a' && c <= 'z'
	}
	if l.builtin {
		return unicode.In(c, unicode.Ll, unicode.Other_Lowercase)
	}
	return !l.c && (unicode.Is(unicode.Ll, c) || unicode.Is(unicode.Other_Lowercase, c) ||
		unicode.Is(unicode.Lt, c) && unicode.ToUpper(c) != c)
}

func (l *Ctype) isspace(c chr) bool {
	if c < 0x80 {
		return c == ' ' || c >= '\t' && c <= '\r'
	}
	return !l.c && unicode.Is(unicode.White_Space, c) && (l.builtin || !noBreak(c))
}

func noBreak(c chr) bool { return c == 0x85 || c == 0xa0 || c == 0x2007 || c == 0x202f }

func (l *Ctype) isgraph(c chr) bool {
	if c < 0x80 {
		return c > ' ' && c < 0x7f
	}
	if l.builtin {
		return isAssigned(c) && !unicode.In(c, unicode.Cc, unicode.Cs) && !l.isspace(c)
	}
	return l.isprint(c) && !l.isspace(c)
}

func (l *Ctype) isprint(c chr) bool {
	if c < 0x80 {
		return c >= ' ' && c < 0x7f
	}
	if l.builtin {
		return l.isgraph(c) || unicode.Is(unicode.Zs, c)
	}
	return !l.c && unicode.In(c, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs, unicode.Cf, unicode.Co)
}

// isAssigned reports whether c is a character of Unicode.
func isAssigned(c chr) bool {
	return unicode.In(c, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z, unicode.C)
}

func (l *Ctype) ispunct(c chr) bool {
	switch {
	case l.full:
		return unicode.Is(unicode.P, c)
	case l.builtin:
		return !l.isalpha(c) && unicode.In(c, unicode.P, unicode.S)
	}
	return l.isgraph(c) && !l.isalnum(c)
}

func (l *Ctype) toupper(c chr) chr {
	if c < 0x80 {
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		return c
	}
	if l.c || c > unicode.MaxRune {
		return c
	}
	return unicode.ToUpper(c)
}

func (l *Ctype) tolower(c chr) chr {
	if c < 0x80 {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		return c
	}
	if l.c || c > unicode.MaxRune {
		return c
	}
	return unicode.ToLower(c)
}

func (l *Ctype) probe(class int) func(chr) bool {
	switch class {
	case ccPrint:
		return l.isprint
	case ccAlnum:
		return l.isalnum
	case ccAlpha:
		return l.isalpha
	case ccWord:
		return l.isword
	case ccDigit:
		return l.isdigit
	case ccPunct:
		return l.ispunct
	case ccSpace:
		return l.isspace
	case ccLower:
		return l.islower
	case ccUpper:
		return l.isupper
	case ccGraph:
		return l.isgraph
	}
	return nil
}

// cvec is a set of characters: single ones and ranges (regc_cvec.c).
type cvec struct {
	chrs       []chr
	ranges     [][2]chr
	cclasscode int // the class to test characters above maxSimpleChr for, or -1
}

func rangeCvec(r ...[2]chr) *cvec { return &cvec{ranges: r, cclasscode: -1} }

// getCache is pg_ctype_get_cache: the characters of a class up to
// maxSimpleChr. Those above are looked up when they are met.
func (l *Ctype) getCache(class int) *cvec {
	e := &l.cache[class]
	e.once.Do(func() {
		is := l.probe(class)
		cv := &cvec{cclasscode: class}
		last := chr(maxSimpleChr)
		if l.c {
			last, cv.cclasscode = 127, -1
		}
		for c := chr(0); c <= last; c++ {
			if !is(c) {
				continue
			}
			from := c
			for c < last && is(c+1) {
				c++
			}
			cv.ranges = append(cv.ranges, [2]chr{from, c})
		}
		e.cv = cv
	})
	return e.cv
}

func (v *vars) cclasscvec(class int, cases bool) *cvec {
	// Remap lower and upper to alpha if the match is case insensitive.
	if cases && (class == ccLower || class == ccUpper) {
		class = ccAlpha
	}
	switch class {
	case ccASCII:
		return rangeCvec([2]chr{0, 0x7f})
	case ccBlank:
		return &cvec{chrs: []chr{'\t', ' '}, cclasscode: -1}
	case ccCntrl:
		return rangeCvec([2]chr{0, 0x1f}, [2]chr{0x7f, 0x9f})
	case ccXdigit:
		return rangeCvec([2]chr{'0', '9'}, [2]chr{'a', 'f'}, [2]chr{'A', 'F'})
	}
	return v.ctype.getCache(class)
}

// cclassColumnIndex gives the column of the high color map for c.
func (cm *colormap) cclassColumnIndex(c chr) int {
	col := 0
	for _, class := range cm.classes {
		if cm.ctype.probe(class)(c) {
			col |= cm.classbits[class]
		}
	}
	return col
}

// allcases gives the case variants of c (including c itself).
func (v *vars) allcases(c chr) *cvec {
	lc, uc := v.ctype.tolower(c), v.ctype.toupper(c)
	cv := &cvec{chrs: []chr{lc}, cclasscode: -1}
	if lc != uc {
		cv.chrs = append(cv.chrs, uc)
	}
	return cv
}

// chrrange supplies the characters of a range, including legality check.
func (v *vars) chrrange(a, b chr, cases bool) *cvec {
	if a > b {
		fail(regERange)
	}
	cv := rangeCvec([2]chr{a, b})
	if !cases { // easy version
		return cv
	}
	// Only the case variants outside of the range are added one by one; since
	// nobody writes a range of that many, the C code gives up at 100000.
	space := 100000
	if n := int64(b) - int64(a) + 1; n < int64(space) {
		space = int(n)
	}
	add := func(cc chr) {
		if len(cv.chrs) >= space {
			fail(regETooBig)
		}
		cv.chrs = append(cv.chrs, cc)
	}
	for c := a; c <= b; c++ {
		if c > 0x10ffff {
			break // no case there
		}
		if cc := v.ctype.tolower(c); cc != c && (cc < a || b < cc) {
			add(cc)
		}
		if cc := v.ctype.toupper(c); cc != c && (cc < a || b < cc) {
			add(cc)
		}
	}
	return cv
}

func (v *vars) eclass(c chr, cases bool) *cvec {
	if cases {
		return v.allcases(c)
	}
	return &cvec{chrs: []chr{c}, cclasscode: -1}
}

// element maps a collating-element name to its character.
func (v *vars) element(name []chr) chr {
	if len(name) == 1 {
		return name[0]
	}
	c, ok := cnames[string(name)]
	if !ok {
		fail(regECollate)
	}
	return c
}

func (v *vars) lookupcclass(name []chr) int {
	for i, n := range classNames {
		if n == string(name) {
			return i
		}
	}
	fail(regECtype)
	return 0
}

// cnames are the ASCII character names of POSIX.
var cnames = map[string]chr{
	"NUL":                  0,
	"SOH":                  1,
	"STX":                  2,
	"ETX":                  3,
	"EOT":                  4,
	"ENQ":                  5,
	"ACK":                  6,
	"BEL":                  7,
	"alert":                7,
	"BS":                   8,
	"backspace":            8,
	"HT":                   9,
	"tab":                  9,
	"LF":                   10,
	"newline":              10,
	"VT":                   11,
	"vertical-tab":         11,
	"FF":                   12,
	"form-feed":            12,
	"CR":                   13,
	"carriage-return":      13,
	"SO":                   14,
	"SI":                   15,
	"DLE":                  16,
	"DC1":                  17,
	"DC2":                  18,
	"DC3":                  19,
	"DC4":                  20,
	"NAK":                  21,
	"SYN":                  22,
	"ETB":                  23,
	"CAN":                  24,
	"EM":                   25,
	"SUB":                  26,
	"ESC":                  27,
	"IS4":                  28,
	"FS":                   28,
	"IS3":                  29,
	"GS":                   29,
	"IS2":                  30,
	"RS":                   30,
	"IS1":                  31,
	"US":                   31,
	"space":                ' ',
	"exclamation-mark":     '!',
	"quotation-mark":       '"',
	"number-sign":          '#',
	"dollar-sign":          '$',
	"percent-sign":         '%',
	"ampersand":            '&',
	"apostrophe":           '\'',
	"left-parenthesis":     '(',
	"right-parenthesis":    ')',
	"asterisk":             '*',
	"plus-sign":            '+',
	"comma":                ',',
	"hyphen":               '-',
	"hyphen-minus":         '-',
	"period":               '.',
	"full-stop":            '.',
	"slash":                '/',
	"solidus":              '/',
	"zero":                 '0',
	"one":                  '1',
	"two":                  '2',
	"three":                '3',
	"four":                 '4',
	"five":                 '5',
	"six":                  '6',
	"seven":                '7',
	"eight":                '8',
	"nine":                 '9',
	"colon":                ':',
	"semicolon":            ';',
	"less-than-sign":       '<',
	"equals-sign":          '=',
	"greater-than-sign":    '>',
	"question-mark":        '?',
	"commercial-at":        '@',
	"left-square-bracket":  '[',
	"backslash":            '\\',
	"reverse-solidus":      '\\',
	"right-square-bracket": ']',
	"circumflex":           '^',
	"circumflex-accent":    '^',
	"underscore":           '_',
	"low-line":             '_',
	"grave-accent":         '`',
	"left-brace":           '{',
	"left-curly-bracket":   '{',
	"vertical-line":        '|',
	"right-brace":          '}',
	"right-curly-bracket":  '}',
	"tilde":                '~',
	"DEL":                  127,
}
