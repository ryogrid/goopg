// Package similarto translates the patterns of SIMILAR TO and of SUBSTRING(...
// SIMILAR ...) to regular expressions (similar_escape_internal in regexp.c).
package similarto

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// DefaultEscape is the escape character if there is no ESCAPE clause.
const DefaultEscape = `\`

var (
	ErrInvalidEscape          = errors.New("invalid escape string")
	ErrTooManyQuoteSeparators = errors.New("SQL regular expression may not contain more than two escape-double-quote separators")
)

// Convert gives the POSIX form of pattern. An empty escape means that there is
// no escape character.
//
// We surround the transformed input string with
//
//	^(?: ... )$
//
// which requires some explanation. We need "^" and "$" to force the pattern to
// match the entire input string as per the SQL spec. The "(?:" and ")" are a
// non-capturing set of parens; we have to have parens in case the string
// contains "|", else the "^" and "$" will be bound into the first and last
// alternatives which is not what we want, and the parens must be non capturing
// because we don't want them to count when selecting output for SUBSTRING.
//
// Escape-double-quote separators, of which there can be two, divide the pattern
// into three parts, and the text that the middle one matches is the result of
// SUBSTRING. They become
//
//	^(?:part1){1,1}?(part2){1,1}(?:part3)$
//
// which also makes part1 take the least and part2 the most text, if there is a
// choice.
func Convert(pattern, escape string) (string, error) {
	if utf8.RuneCountInString(escape) > 1 {
		return "", ErrInvalidEscape
	}
	var b strings.Builder
	b.Grow(len(pattern)*3 + 8)
	b.WriteString("^(?:")

	afterEscape := false
	quotes := 0
	bracketDepth := 0 // square bracket nesting level
	// Inside brackets, charClassPos is 1 after the opening bracket, 2 after a ^
	// that follows it, and more once a ] is no longer an ordinary character.
	charClassPos := 0

	for len(pattern) > 0 {
		_, size := utf8.DecodeRuneInString(pattern)
		c := pattern[:size]
		pattern = pattern[size:]
		if size > 1 && len(escape) > 1 { // a separate path of the original
			switch {
			case afterEscape:
				b.WriteString(`\` + c)
				afterEscape = false
			case c == escape:
				afterEscape = true
			default:
				b.WriteString(c)
			}
			continue
		}
		switch {
		case afterEscape:
			if c == `"` && bracketDepth < 1 {
				switch quotes {
				case 0:
					b.WriteString("){1,1}?(")
				case 1:
					b.WriteString("){1,1}(?:")
				default:
					return "", ErrTooManyQuoteSeparators
				}
				quotes++
			} else {
				// We allow any character at all to be escaped; notably, this
				// allows access to POSIX character-class escapes such as "\d".
				b.WriteString(`\` + c)
				charClassPos = 3
			}
			afterEscape = false
		case c == escape:
			// SQL escape character; do not send to output
			afterEscape = true
		case bracketDepth > 0:
			if c == `\` {
				// If we're in a character class, but the SQL escape character
				// is not the backslash, we have to double it
				b.WriteByte('\\')
			}
			b.WriteString(c)
			switch {
			case c == "]" && charClassPos > 2:
				bracketDepth-- // found the real end of a bracket pair
			case c == "[":
				bracketDepth++ // start of a nested bracket pair
				charClassPos = 3
			case c == "^":
				charClassPos++
			default:
				charClassPos = 3
			}
		case c == "[":
			b.WriteString(c)
			bracketDepth, charClassPos = 1, 1
		case c == "%":
			b.WriteString(".*")
		case c == "_":
			b.WriteByte('.')
		case c == "(":
			b.WriteString("(?:") // convert to non-capturing parenthesis
		case c == `\`, c == ".", c == "^", c == "$":
			b.WriteString(`\` + c)
		default:
			b.WriteString(c)
		}
	}
	b.WriteString(")$")
	return b.String(), nil
}
