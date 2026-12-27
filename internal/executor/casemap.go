package executor

import (
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/regex"
)

// Case mapping and character classes by the input collation of a call, which the
// planner names "", "C", "pg_c_utf8", "pg_unicode_fast" or "unicode"
// (pg_locale.c, unicode_case.c).

func indeterminateCollation(what string) error {
	return &ExecError{Code: "42P22", Message: "could not determine which collation to use for " + what,
		Hint: "Use the COLLATE clause to set the collation explicitly."}
}

// regexCtype is pg_set_regex_collation.
func regexCtype(collation string) (*regex.Ctype, error) {
	switch collation {
	case optimizer.IndeterminateCollation:
		return nil, indeterminateCollation("regular expression")
	case "C":
		return regex.CtypeC, nil
	case "pg_c_utf8":
		return regex.CtypeBuiltin, nil
	case "pg_unicode_fast":
		return regex.CtypeBuiltinFull, nil
	}
	return regex.CtypeUnicode, nil
}

// lowerOf is the mapping of str_tolower; what names its caller in an error.
func lowerOf(collation, what string) (func(string) string, error) {
	switch collation {
	case optimizer.IndeterminateCollation:
		return nil, indeterminateCollation(what)
	case "C":
		return asciiLower, nil
	case "pg_unicode_fast", "unicode":
		return fullLower, nil
	}
	return strings.ToLower, nil
}

func upperOf(collation, what string) (func(string) string, error) {
	switch collation {
	case optimizer.IndeterminateCollation:
		return nil, indeterminateCollation(what)
	case "C":
		return asciiUpper, nil
	case "pg_unicode_fast", "unicode":
		return func(s string) string { return cases.Upper(language.Und).String(s) }, nil
	}
	return strings.ToUpper, nil
}

func asciiLower(s string) string {
	return mapBytes(s, func(c byte) byte {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		return c
	})
}

func asciiUpper(s string) string {
	return mapBytes(s, func(c byte) byte {
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		return c
	})
}

func mapBytes(s string, f func(byte) byte) string {
	b := []byte(s)
	for i, c := range b {
		b[i] = f(c)
	}
	return string(b)
}

// fullLower maps with SpecialCasing.txt: a capital sigma at the end of a word
// becomes a final one.
func fullLower(s string) string {
	var out strings.Builder
	r := []rune(s)
	for i := range r {
		out.WriteString(fullLowerAt(r, i))
	}
	return out.String()
}

func fullLowerAt(r []rune, i int) string {
	switch {
	case r[i] == 'Σ' && finalSigma(r, i):
		return "ς"
	case r[i] == 'İ':
		return "i̇"
	}
	return string(unicode.ToLower(r[i]))
}

// finalSigma is check_final_sigma.
func finalSigma(r []rune, at int) bool {
	before := at - 1
	for before >= 0 && caseIgnorable(r[before]) {
		before--
	}
	if before < 0 || !cased(r[before]) {
		return false
	}
	after := at + 1
	for after < len(r) && caseIgnorable(r[after]) {
		after++
	}
	return after == len(r) || !cased(r[after])
}

func cased(c rune) bool {
	return unicode.In(c, unicode.Lu, unicode.Ll, unicode.Lt, unicode.Other_Uppercase, unicode.Other_Lowercase)
}

// caseIgnorable is the property Case_Ignorable: the categories Mn, Me, Cf, Lm and Sk,
// and the word breaks MidLetter, MidNumLet and Single_Quote.
func caseIgnorable(c rune) bool {
	return unicode.In(c, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) ||
		strings.ContainsRune("'.:·΄·՟״‘’․‧︓﹒﹕＇．：", c)
}

// initCap is str_initcap: a letter or digit begins a word if none is before it.
func initCap(collation, s string) (string, error) {
	upper, err := upperOf(collation, "initcap() function")
	if err != nil {
		return "", err
	}
	full := collation == "pg_unicode_fast" || collation == "unicode"
	ctype, err := regexCtype(collation)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	r, inWord := []rune(s), false
	for i, c := range r {
		switch {
		case inWord && collation == "C":
			out.WriteString(asciiLower(string(c)))
		case inWord && full:
			out.WriteString(fullLowerAt(r, i))
		case inWord:
			out.WriteRune(unicode.ToLower(c))
		case full:
			out.WriteString(cases.Title(language.Und, cases.NoLower).String(string(c)))
		default:
			out.WriteString(upper(string(c)))
		}
		inWord = ctype.IsAlnum(c)
	}
	return out.String(), nil
}
