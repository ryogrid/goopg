package tsearch

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxWordLen   = 1<<11 - 1 // MAXSTRLEN
	maxVectorLen = 1<<20 - 1 // MAXSTRPOS
	maxPos       = 1 << 14   // MAXENTRYPOS
	maxPositions = 256       // MAXNUMPOS
)

// Position is a position with a weight of 0 (D) to 3 (A) in the two high bits
// (WordEntryPos).
type Position uint16

func (p Position) Pos() int    { return int(p & (maxPos - 1)) }
func (p Position) Weight() int { return int(p >> 14) }

func (p Position) withWeight(w int) Position { return p&(maxPos-1) | Position(w)<<14 }

// Lexeme is a word of a tsvector.
type Lexeme struct {
	Word      string
	Positions []Position
}

// Vector is a tsvector: different words in order.
type Vector []Lexeme

func compareWords(a, b string, then int) int { return cmp.Or(strings.Compare(a, b), then) }

// checkSize refuses a value that is too long for the type.
func (v Vector) checkSize() error {
	n := v.dataSize()
	if n > maxVectorLen {
		return &Error{Code: "54000", Message: fmt.Sprintf("string is too long for tsvector (%d bytes, max %d bytes)", n, maxVectorLen)}
	}
	return nil
}

// newVector sorts words and joins the same ones (uniqueentry).
func newVector(in []Lexeme) Vector {
	slices.SortStableFunc(in, func(a, b Lexeme) int { return strings.Compare(a.Word, b.Word) })
	v := in[:0]
	for _, l := range in {
		if n := len(v); n > 0 && v[n-1].Word == l.Word {
			v[n-1].Positions = append(v[n-1].Positions, l.Positions...)
			continue
		}
		v = append(v, l)
	}
	for i := range v {
		v[i].Positions = uniquePositions(v[i].Positions)
	}
	return v
}

// uniquePositions keeps the highest weight of a position (uniquePos).
func uniquePositions(in []Position) []Position {
	slices.SortStableFunc(in, func(a, b Position) int { return a.Pos() - b.Pos() })
	out := in[:0]
	for _, p := range in {
		n := len(out)
		if n > 0 && out[n-1].Pos() == p.Pos() {
			out[n-1] = max(out[n-1], p)
			continue
		}
		if n >= maxPositions-1 || n > 0 && out[n-1].Pos() == maxPos-1 {
			break
		}
		out = append(out, p)
	}
	return out
}

// ParseVector is tsvectorin.
func ParseVector(s string) (Vector, error) {
	in := newTokenReader(s, false, false)
	var words []Lexeme
	size := 0
	for {
		word, positions, ok, err := in.next()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if len(word) >= maxWordLen {
			return nil, &Error{Code: "54000", Message: fmt.Sprintf("word is too long (%d bytes, max %d bytes)", len(word), maxWordLen-1)}
		}
		if size > maxVectorLen {
			return nil, &Error{Code: "54000", Message: fmt.Sprintf("string is too long for tsvector (%d bytes, max %d bytes)", size, maxVectorLen)}
		}
		size += len(word)
		words = append(words, Lexeme{word, positions})
	}
	v := newVector(words)
	return v, v.checkSize()
}

// String is tsvectorout.
func (v Vector) String() string {
	var b strings.Builder
	for i, l := range v {
		if i > 0 {
			b.WriteByte(' ')
		}
		writeQuoted(&b, l.Word)
		for j, p := range l.Positions {
			b.WriteByte(":,"[min(j, 1)])
			b.WriteString(strconv.Itoa(p.Pos()))
			if w := p.Weight(); w > 0 {
				b.WriteByte("DCBA"[w])
			}
		}
	}
	return b.String()
}

func writeQuoted(b *strings.Builder, word string) {
	b.WriteByte('\'')
	for i := range len(word) {
		if c := word[i]; c == '\'' || c == '\\' {
			b.WriteByte(c)
		}
		b.WriteByte(word[i])
	}
	b.WriteByte('\'')
}

// tokenReader is TSVectorParseState: it reads the words of a tsvector or a tsquery.
type tokenReader struct {
	whole, rest string
	query, web  bool
}

func newTokenReader(s string, query, web bool) *tokenReader {
	return &tokenReader{whole: s, rest: s, query: query, web: web}
}

func (r *tokenReader) syntaxError() error {
	kind := "tsvector"
	if r.query {
		kind = "tsquery"
	}
	return &Error{Code: "42601", Message: fmt.Sprintf("syntax error in %s: \"%s\"", kind, r.whole)}
}

func isSpaceByte(c byte) bool { return c == ' ' || c >= '\t' && c <= '\r' }

func isOperatorByte(c byte) bool { return strings.IndexByte("!&|()<", c) >= 0 }

// next is gettoken_tsvector. In a query it stops before a colon or an operator.
func (r *tokenReader) next() (word string, positions []Position, ok bool, err error) {
	const (
		waitWord = iota
		waitEndWord
		waitNextChar
		waitEndQuoted
		waitPosInfo
		inPosInfo
		waitPosDelim
		waitCharQuoted
	)
	state, after := waitWord, 0
	var b []byte
	take := func() {
		_, n := utf8.DecodeRuneInString(r.rest)
		b = append(b, r.rest[:n]...)
		r.rest = r.rest[n:]
	}
	result := func() (string, []Position, bool, error) { return string(b), positions, true, nil }
	for {
		c, end := byte(0), r.rest == ""
		if !end {
			c = r.rest[0]
		}
		skip := func() { r.rest = r.rest[1:] }
		stops := end || isSpaceByte(c) || r.query && isOperatorByte(c) || r.web && c == '"'
		switch state {
		case waitWord:
			switch {
			case end:
				return "", nil, false, nil
			case !r.web && c == '\'':
				state = waitEndQuoted
				skip()
			case !r.web && c == '\\':
				state, after = waitNextChar, waitEndWord
				skip()
			case isSpaceByte(c):
				skip()
			case stops:
				return "", nil, false, r.syntaxError()
			default:
				state = waitEndWord
				take()
			}
		case waitNextChar:
			if end {
				return "", nil, false, &Error{Code: "42601", Message: fmt.Sprintf("there is no escaped character: \"%s\"", r.whole)}
			}
			state = after
			take()
		case waitEndWord:
			switch {
			case !r.web && !end && c == '\\':
				state, after = waitNextChar, waitEndWord
				skip()
			case stops:
				if len(b) == 0 {
					return "", nil, false, r.syntaxError()
				}
				return result()
			case c == ':':
				if len(b) == 0 {
					return "", nil, false, r.syntaxError()
				}
				if r.query {
					return result()
				}
				state = inPosInfo
				skip()
			default:
				take()
			}
		case waitEndQuoted:
			switch {
			case end:
				return "", nil, false, r.syntaxError()
			case !r.web && c == '\'':
				state = waitCharQuoted
				skip()
			case !r.web && c == '\\':
				state, after = waitNextChar, waitEndQuoted
				skip()
			default:
				take()
			}
		case waitCharQuoted:
			switch {
			case !end && !r.web && c == '\'':
				state = waitEndQuoted
				take()
			case len(b) == 0:
				return "", nil, false, r.syntaxError()
			case r.query:
				return result()
			default:
				state = waitPosInfo
			}
		case waitPosInfo:
			if end || c != ':' {
				return result()
			}
			state = inPosInfo
			skip()
		case inPosInfo:
			n := len(r.rest) - len(strings.TrimLeft(r.rest, "0123456789"))
			if n == 0 {
				return "", nil, false, r.syntaxError()
			}
			at, err := strconv.Atoi(r.rest[:n])
			if err != nil {
				at = maxPos
			}
			if at == 0 {
				return "", nil, false, &Error{Code: "42601", Message: fmt.Sprintf("wrong position info in tsvector: \"%s\"", r.whole)}
			}
			positions = append(positions, Position(min(at, maxPos-1)))
			state = waitPosDelim
			r.rest = r.rest[n:]
		case waitPosDelim:
			last := len(positions) - 1
			weight := strings.IndexByte("DCBA", c&^0x20)
			switch {
			case end || isSpaceByte(c):
				return result()
			case c == ',':
				state = inPosInfo
			case c == '*':
				weight = 3
				fallthrough
			case weight >= 0:
				if positions[last].Weight() != 0 {
					return "", nil, false, r.syntaxError()
				}
				positions[last] = positions[last].withWeight(weight)
			case c < '0' || c > '9':
				return "", nil, false, r.syntaxError()
			}
			skip()
		}
	}
}
