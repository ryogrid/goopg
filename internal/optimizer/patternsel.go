package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/regex"
)

// Selectivity of LIKE, ILIKE and regular expressions (patternsel_common,
// like_support.c).

// defaultMatchSelectivity is upstream's DEFAULT_MATCH_SEL
// (selfuncs.h:46): the estimate for a pattern that is not a constant, and
// 1-that for the negated operators.
const defaultMatchSelectivity = 0.005

// matchLikePattern reports whether value matches a LIKE pattern (% and _
// wildcards, backslash escapes). A port of the core loop of PG's MatchText
// (like_match.c) restricted to LIKE metacharacters — sufficient for an
// estimator, which applies it to statistics strings, never to table data.
func matchLikePattern(value, pattern string, icase bool) bool {
	if icase {
		value = strings.ToLower(value)
		pattern = strings.ToLower(pattern)
	}
	vr, pr := []rune(value), []rune(pattern)
	return matchLikeRunes(vr, pr)
}

func matchLikeRunes(v, p []rune) bool {
	vi, pi := 0, 0
	star, match := -1, 0
	for vi < len(v) {
		if pi < len(p) {
			switch p[pi] {
			case '\\':
				if pi+1 < len(p) {
					pi++
					if v[vi] == p[pi] {
						vi++
						pi++
						continue
					}
					if !backtrackLike(v, p, &vi, &pi, star, &match) {
						return false
					}
					continue
				}
				// Trailing backslash matches a literal backslash.
				if v[vi] == '\\' {
					vi++
					pi++
					continue
				}
				if !backtrackLike(v, p, &vi, &pi, star, &match) {
					return false
				}
				continue
			case '_':
				vi++
				pi++
				continue
			case '%':
				star = pi
				match = vi
				pi++
				continue
			default:
				if v[vi] == p[pi] {
					vi++
					pi++
					continue
				}
				if !backtrackLike(v, p, &vi, &pi, star, &match) {
					return false
				}
				continue
			}
		}
		if !backtrackLike(v, p, &vi, &pi, star, &match) {
			return false
		}
	}
	for pi < len(p) && p[pi] == '%' {
		pi++
	}
	return pi == len(p)
}

func backtrackLike(v, p []rune, vi, pi *int, star int, match *int) bool {
	if star == -1 {
		return false
	}
	*match++
	*vi = *match
	*pi = star + 1
	return *vi <= len(v)
}

// selectivity is patternsel_common for a constant pattern. hasStats says that the
// column has statistics.
func (p *patternOperand) selectivity(child Node) (sel float64, hasStats bool) {
	isBytea := p.typeName == "bytea"
	prefix, exact, rest := p.fixedPrefix(p.pattern, p.collation, isBytea)
	left, child := bindExprKeys(p.left, child)
	col, isCol := left.(*ColumnRef)
	if !isCol {
		if exact {
			sel = defaultEqSelectivity
		} else if sel = rest; prefix != "" || p.prefix {
			sel *= defaultMatchSelectivity
		}
		return p.negated(max(min(sel, 0.9999), 0.0001), 0), false
	}
	stats := columnStatsForChild(col.Index, child)
	tuples := columnRawRowsForChild(col.Index, child)
	equal := func() float64 { return eqSelectivityForColumn(stats, p.literal(prefix), tuples, p.typeName) }
	nullfrac := 0.0
	if stats != nil {
		nullfrac = stats.NullFrac
	}
	if exact {
		return p.negated(equal(), nullfrac), stats != nil
	}

	// The part of the histogram that matches, without its ends.
	matches := p.matcher(isBytea)
	var bounds []string
	if stats != nil {
		bounds = stats.Histogram
	}
	selec, size := -1.0, len(bounds)
	if size >= 10 {
		n := 0
		for _, b := range bounds[1 : size-1] {
			if matches(b) {
				n++
			}
		}
		selec = float64(n) / float64(size-2)
	}
	if size < 100 {
		if prefix != "" || p.prefix { // prefix_selectivity
			prefixsel := defaultMatchSelectivity
			if size >= 2 {
				ineq := func(op parser.OpCode, value string) float64 {
					return histogramOpSelectivity(op, bounds, p.literal(value).Value, p.typeName, histogramEqSel(stats, tuples), childBaseColumnProbe(col.Index, child))
				}
				prefixsel = ineq(parser.OpGe, prefix)
				if greater, ok := greaterString(prefix, isBytea); ok {
					prefixsel += ineq(parser.OpLt, greater) - 1
				}
				prefixsel = max(prefixsel, equal())
			}
			rest *= prefixsel
		}
		if selec < 0 {
			selec = rest
		} else {
			// The larger the histogram, the more it is trusted.
			w := float64(size) / 100
			selec = selec*w + rest*(1-w)
		}
	}
	selec = max(min(selec, 0.9999), 0.0001)

	// The histogram stands for the values that are neither NULL nor common.
	common, matched := 0.0, 0.0
	if stats != nil {
		for _, m := range stats.MCV {
			common += m.Frequency
			if matches(m.Value) {
				matched += m.Frequency
			}
		}
	}
	return p.negated(selec*(1-nullfrac-common)+matched, nullfrac), stats != nil
}

func (p *patternOperand) negated(sel, nullfrac float64) float64 {
	if p.negate {
		sel = 1 - sel - nullfrac
	}
	return clampProbability(sel)
}

// matcher tests a value of the statistics.
func (p *patternOperand) matcher(isBytea bool) func(string) bool {
	switch {
	case p.prefix:
		return func(s string) bool { return strings.HasPrefix(s, p.pattern) }
	case p.regex:
		re := p.compiled(p.pattern, p.collation)
		return func(s string) bool {
			if re == nil {
				return false
			}
			ok, err := re.MatchString(s, regex.Interrupter(nil))
			return ok && err == nil
		}
	case isBytea:
		return func(s string) bool {
			raw, ok := byteaText(s)
			return ok && matchLikePattern(raw, p.pattern, false)
		}
	}
	return func(s string) bool { return matchLikePattern(s, p.pattern, p.icase) }
}

// patternClauseSelectivity is the estimate of an operator that matches a pattern. It
// is reliable if it is made of statistics.
func patternClauseSelectivity(op parser.OpCode, left, right Expr, collation string, child Node) selectivityEstimate {
	// The operators are strict: never true, even negated.
	for _, e := range []Expr{left, right} {
		if _, isNull := e.(*NullConst); isNull {
			return selectivityEstimate{value: 0.0, reliable: true}
		}
	}
	if p, ok := patternOperandOf(op, left, right, collation); ok {
		sel, hasStats := p.selectivity(child)
		return selectivityEstimate{value: sel, reliable: hasStats}
	}
	if m, _ := patternMatchOf(op); m.negate {
		return selectivityEstimate{value: 1 - defaultMatchSelectivity}
	}
	return selectivityEstimate{value: defaultMatchSelectivity}
}

// byteComparison is an operator like ~<~ as the comparison that estimates it, and any
// other condition itself.
func byteComparison(e Expr) Expr {
	fc, ok := e.(*FuncCall)
	if !ok {
		return e
	}
	op, ok := patternOperator(fc)
	if !ok {
		return e
	}
	return &BinaryOp{pos: fc.pos, Op: op, Left: withoutRelabel(fc.Args[0]), Right: withoutRelabel(fc.Args[1]), counted: true}
}

// textCallSelectivity is the estimate of ^@, starts_with, and ~<~ and the like.
func textCallSelectivity(fc *FuncCall, child Node) (est selectivityEstimate, ok bool) {
	if c := byteComparison(fc); c != fc {
		return clauseSelectivityWithSource(c, child), true
	}
	p, isPrefix, ok := prefixOperandOf(fc)
	if !isPrefix {
		return est, false
	}
	if !ok {
		return selectivityEstimate{value: defaultMatchSelectivity}, true
	}
	sel, hasStats := p.selectivity(child)
	return selectivityEstimate{value: sel, reliable: hasStats}, true
}

// checkRegexes reports a regular expression in the conditions of a plan that is not
// valid, whether or not a row will be compared with it: PostgreSQL estimates them.
func checkRegexes(root Node) (err error) {
	var cond func(e Expr)
	check := func(op parser.OpCode, right Expr, collation string) {
		m, ok := patternMatchOf(op)
		if !ok || !m.regex || err != nil || collation == IndeterminateCollation {
			return
		}
		if lit := literalOperand(right); lit != nil {
			right = lit
		}
		if pattern, ok := PatternConst(right); ok {
			if _, bad := m.compile(pattern, collation); regex.IsRegexError(bad) {
				err = &PlanError{Code: "2201B", Message: "invalid regular expression: " + bad.Error()}
			}
		}
	}
	cond = func(e Expr) {
		switch x := e.(type) {
		case *UnaryOp:
			if x.Op == parser.OpNot {
				cond(x.Operand)
			}
		case *BinaryOp:
			if x.Op == parser.OpAnd || x.Op == parser.OpOr {
				cond(x.Left)
				cond(x.Right)
				return
			}
			check(x.Op, x.Right, x.Collation)
		case *InExpr:
			for _, el := range x.List {
				check(x.AnyOp, el, x.Collation)
			}
		}
	}
	seen := map[Node]bool{}
	var walk func(n Node)
	walk = func(n Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		switch x := n.(type) {
		case *Filter:
			cond(x.Predicate)
		case *Join:
			cond(x.Predicate)
		case *NestedLoopIndexJoin:
			cond(x.Predicate)
		}
		for _, c := range append(PlanChildren(n), NodeSubplans(n)...) {
			walk(c)
		}
	}
	walk(root)
	return err
}

// PatternConst is the text of a constant pattern, with the backslash as its
// escape character (like_escape).
func PatternConst(val Expr) (string, bool) {
	switch v := val.(type) {
	case *StringConst:
		return v.Value, true
	case *TypedStringLit:
		return v.Value, v.Type == "text"
	case *LikeEscapePattern:
		pat, ok := PatternConst(v.Pattern)
		if !ok || v.Escape == nil {
			return pat, ok
		}
		esc, ok := PatternConst(v.Escape)
		if !ok || len([]rune(esc)) > 1 {
			return "", false // an error when it is executed
		}
		if esc == "" {
			return strings.ReplaceAll(pat, `\`, `\\`), true
		}
		if esc == `\` {
			return pat, true
		}
		var out strings.Builder
		escaped := false
		for _, c := range pat {
			switch {
			case string(c) == esc && !escaped:
				out.WriteByte('\\')
				escaped = true
				continue
			case c == '\\' && !escaped:
				out.WriteString(`\\`)
			default:
				out.WriteRune(c)
			}
			escaped = false
		}
		return out.String(), true
	}
	return "", false
}
