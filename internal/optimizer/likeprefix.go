package optimizer

import (
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/regex"
)

// The fixed prefix of LIKE and regular expression patterns, and the conditions
// for an index that follow from it (like_support.c).

// patternMatch is an operator that matches a pattern.
type patternMatch struct {
	regex, icase, negate bool
}

func patternMatchOf(op parser.OpCode) (patternMatch, bool) {
	switch op {
	case parser.OpLike:
		return patternMatch{}, true
	case parser.OpNotLike:
		return patternMatch{negate: true}, true
	case parser.OpILike:
		return patternMatch{icase: true}, true
	case parser.OpNotILike:
		return patternMatch{icase: true, negate: true}, true
	case parser.OpRegexMatch:
		return patternMatch{regex: true}, true
	case parser.OpRegexNoMatch:
		return patternMatch{regex: true, negate: true}, true
	case parser.OpRegexIMatch:
		return patternMatch{regex: true, icase: true}, true
	case parser.OpRegexINoMatch:
		return patternMatch{regex: true, icase: true, negate: true}, true
	}
	return patternMatch{}, false
}

// compiled is the regular expression as the executor uses it, nil for one that is
// not valid, which is reported when it is executed.
func (m patternMatch) compiled(pattern, collation string) *regex.Regex {
	flags := regex.Advanced | regex.NoSub
	if m.icase {
		flags |= regex.ICase
	}
	if collation == IndeterminateCollation {
		return nil
	}
	re, err := regex.Cached(pattern, flags, regex.CtypeOf(collation), nil)
	if err != nil {
		return nil
	}
	return re
}

// fixedPrefix is pattern_fixed_prefix: what every match begins with, exact if it is
// all of the match, and the selectivity of the rest of the pattern.
func (m patternMatch) fixedPrefix(pattern, collation string, isBytea bool) (prefix string, exact bool, rest float64) {
	if m.regex {
		if re := m.compiled(pattern, collation); re != nil {
			prefix, exact = re.Prefix()
		}
		if exact {
			return prefix, true, 1
		}
		return prefix, false, regexSelectivity(pattern, len(prefix))
	}
	var match []byte
	pos := 0
	for ; pos < len(pattern); pos++ {
		c := pattern[pos]
		if c == '%' || c == '_' {
			break
		}
		if c == '\\' {
			if pos++; pos >= len(pattern) {
				break
			}
			c = pattern[pos]
		}
		// A character with two cases is a sort of wildcard.
		if letter := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'; m.icase && (letter || c >= utf8.RuneSelf && collation != "C") {
			break
		}
		match = append(match, c)
	}
	return string(match), pos >= len(pattern), likeSelectivity(pattern[min(pos, len(pattern)):])
}

const (
	fixedCharSel       = 0.20 // about 1/5
	charRangeSel       = 0.25
	anyCharSel         = 0.9 // not 1, since it won't match end-of-string
	fullWildcardSel    = 5.0
	partialWildcardSel = 2.0
)

// likeSelectivity is like_selectivity.
func likeSelectivity(pattern string) float64 {
	pattern = strings.TrimLeft(pattern, "%_") // factored into the initial 1.0
	sel := 1.0
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '%':
			sel *= fullWildcardSel
		case '_':
			sel *= anyCharSel
		case '\\':
			if i++; i < len(pattern) {
				sel *= fixedCharSel
			}
		default:
			sel *= fixedCharSel
		}
	}
	return min(sel, 1)
}

// regexSelectivity is regex_selectivity.
func regexSelectivity(pattern string, prefix int) float64 {
	n := len(pattern)
	var sel float64
	if n > 0 && pattern[n-1] == '$' && (n == 1 || pattern[n-2] != '\\') {
		sel = regexPartSelectivity(pattern[:n-1])
	} else {
		sel = regexPartSelectivity(pattern) * fullWildcardSel // the text can go on
	}
	if prefix > 0 {
		if s := math.Pow(fixedCharSel, float64(prefix)); s > 0 {
			sel /= s
		}
	}
	return clampProbability(sel)
}

func regexPartSelectivity(p string) float64 {
	sel := 1.0
	depth, start := 0, 0
	times := func(s float64) {
		if depth == 0 {
			sel *= s
		}
	}
	at := func(i int) byte {
		if i < len(p) {
			return p[i]
		}
		return 0
	}
loop:
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c == '(':
			if depth == 0 {
				start = i
			}
			depth++
		case c == ')' && depth > 0:
			if depth--; depth == 0 {
				sel *= regexPartSelectivity(p[start+1 : i])
			}
		case c == '|' && depth == 0:
			sel += regexPartSelectivity(p[i+1:])
			break loop
		case c == '[':
			s := charRangeSel
			if i++; at(i) == '^' {
				s = 1 - charRangeSel
				i++
			}
			if at(i) == ']' {
				i++
			}
			for i < len(p) && p[i] != ']' {
				i++
			}
			times(s)
		case c == '.':
			times(anyCharSel)
		case c == '*' || c == '?' || c == '+':
			times(partialWildcardSel)
		case c == '{':
			for i < len(p) && p[i] != '}' {
				i++
			}
			times(partialWildcardSel)
		case c == '\\':
			if i++; i < len(p) {
				times(fixedCharSel)
			}
		default:
			times(fixedCharSel)
		}
	}
	return min(sel, 1)
}

// greaterString is make_greater_string for a text in the order of its bytes: a
// string greater than s and all that begin with it.
func greaterString(s string, isBytea bool) (string, bool) {
	b := []byte(s)
	for len(b) > 0 {
		n := 1
		if !isBytea {
			_, n = utf8.DecodeLastRune(b)
		}
		last := b[len(b)-n:]
		if isBytea && last[0] < 0xFF {
			last[0]++
			return string(b), true
		}
		if !isBytea && incrementUTF8(last) {
			return string(b), true
		}
		b = b[:len(b)-n]
	}
	return "", false
}

// incrementUTF8 is pg_utf8_increment.
func incrementUTF8(c []byte) bool {
	for i := len(c) - 1; i > 0; i-- {
		limit := byte(0xBF)
		if i == 1 && c[0] == 0xED {
			limit = 0x9F
		} else if i == 1 && c[0] == 0xF4 {
			limit = 0x8F
		}
		if c[i] < limit {
			c[i]++
			return true
		}
	}
	switch c[0] {
	case 0x7F, 0xDF, 0xEF, 0xF4:
		return false
	}
	c[0]++
	return true
}

// byteaText is the value of a bytea literal, false for one in the escape format
// that has escapes.
func byteaText(s string) (string, bool) {
	digits, isHex := strings.CutPrefix(s, `\x`)
	if !isHex {
		return s, !strings.Contains(s, `\`)
	}
	raw, err := hex.DecodeString(digits)
	return string(raw), err == nil
}

// patternOperand is a match of an expression with a constant pattern.
type patternOperand struct {
	patternMatch
	left      Expr
	typeName  string // text, name, bpchar or bytea
	pattern   string
	collation string
}

func patternOperandOf(op parser.OpCode, left, right Expr, collation string) (patternOperand, bool) {
	m, ok := patternMatchOf(op)
	if !ok || isConstExpr(left) {
		return patternOperand{}, false
	}
	p := patternOperand{patternMatch: m, left: withoutRelabel(BelowComparedCast(left)), collation: collation}
	if t := exprType(p.left); t.IsArray {
		return p, false
	} else {
		p.typeName = t.Name
	}
	switch p.typeName {
	case "name", "bytea", "bpchar", "text":
	case "varchar", "character varying":
		p.typeName = "text"
	case "char", "character":
		p.typeName = "bpchar"
	default:
		return p, false
	}
	if lit := literalOperand(right); lit != nil {
		right = lit
	}
	if p.pattern, ok = PatternConst(right); ok && p.typeName == "bytea" {
		if _, escaped := right.(*LikeEscapePattern); escaped || m.regex || m.icase {
			return p, false
		}
		p.pattern, ok = byteaText(p.pattern)
	}
	return p, ok
}

// literal is a value of the type of the pattern as statistics and keys have it.
func (p *patternOperand) literal(s string) *StringConst {
	if p.typeName == "bytea" {
		s = fmt.Sprintf(`\x%x`, s)
	}
	c := &StringConst{Value: s}
	if p.typeName == "name" {
		c.Type.Name = "text" // which name is compared with, and not cut off
	}
	return c
}

// patternQual marks a condition that follows from a match with a pattern: an
// index can use it, and the match itself is tested for each row that it finds.
type patternQual struct {
	match     Expr
	exact     bool
	bytea     bool
	collation string
}

// withPatternQuals adds to conjuncts those that match_pattern_prefix makes of LIKE
// and regular expressions. fitsIndex says which index can use them.
func withPatternQuals(conjuncts []Expr) []Expr {
	var out []Expr
	for i, c := range conjuncts {
		if quals := patternQuals(c); len(quals) > 0 {
			if out == nil {
				out = append(out, conjuncts[:i]...)
			}
			out = append(append(out, c), quals...)
		} else if out != nil {
			out = append(out, c)
		}
	}
	if out == nil {
		return conjuncts
	}
	return out
}

func patternQuals(c Expr) []Expr {
	b, ok := c.(*BinaryOp)
	if !ok || !patternOp(b.Op) {
		return nil
	}
	p, ok := patternOperandOf(b.Op, b.Left, b.Right, b.Collation)
	if !ok || p.negate {
		return nil
	}
	isBytea := p.typeName == "bytea"
	prefix, exact, _ := p.fixedPrefix(p.pattern, p.collation, isBytea)
	if prefix == "" && !exact {
		return nil
	}
	of := &patternQual{match: c, exact: exact, bytea: isBytea, collation: p.collation}
	qual := func(op parser.OpCode, value string) Expr {
		return &BinaryOp{pos: b.pos, Op: op, Left: p.left, Right: p.literal(value), of: of}
	}
	if exact {
		return []Expr{qual(parser.OpEq, prefix)}
	}
	quals := []Expr{qual(parser.OpGe, prefix)}
	if greater, ok := greaterString(prefix, isBytea); ok {
		quals = append(quals, qual(parser.OpLt, greater))
	}
	return quals
}

// matchedPattern is the match that a condition of withPatternQuals stands for, and
// any other condition itself.
func matchedPattern(e Expr) Expr {
	if b, ok := e.(*BinaryOp); ok && b.of != nil {
		return b.of.match
	}
	return e
}

func isPatternQual(e Expr) bool { return matchedPattern(e) != e }

// indexInStatisticsOrder reports whether the index column has the operators and the
// collation of the histogram that ANALYZE makes.
func indexInStatisticsOrder(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, pos int) bool {
	if hasPatternOps(idx, pos) {
		return false
	}
	col, ok := tableColumnByName(tbl, idx.Columns[pos])
	if !ok || pos >= len(idx.ColCollations) || idx.ColCollations[pos] == "" {
		return true
	}
	return idx.ColCollations[pos] == tableColumnCollation(cat, tbl, &col).name
}

func hasPatternOps(idx *catalog.Index, pos int) bool {
	return pos < len(idx.ColOpClasses) && strings.HasSuffix(idx.ColOpClasses[pos], "_pattern_ops")
}

// fitsIndex reports whether the operator class of the index column has the operator
// and, for a condition of withPatternQuals, the collation that it needs.
func (b *BinaryOp) fitsIndex(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, pos int) bool {
	patternOps := hasPatternOps(idx, pos)
	if b.of == nil {
		return b.Op == parser.OpEq || !patternOps
	}
	if b.of.bytea {
		return true
	}
	coll := ""
	if col, ok := tableColumnByName(tbl, idx.Columns[pos]); ok {
		coll = tableColumnCollation(cat, tbl, &col).name
	}
	if pos < len(idx.ColCollations) && idx.ColCollations[pos] != "" {
		coll = idx.ColCollations[pos]
	}
	coll = effectiveCollation(cat, coll)
	if b.of.exact {
		return coll == b.of.collation
	}
	return patternOps || coll != "unicode" // the others are in the order of the bytes
}
