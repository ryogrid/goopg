package optimizer

import (
	"strconv"

	"github.com/goopg/goopg/internal/parser"
)

// Range-clause pairing — PostgreSQL's RangeQueryClause handling from
// clauselist_selectivity (postgres/src/backend/optimizer/path/clausesel.c).
//
// WHY. An AND of two inequalities on the SAME column is not two independent
// events. `l_shipdate >= '1994-01-01' AND l_shipdate < '1995-01-01'` selects one
// year from a column spanning about seven, i.e. ~0.14. Estimated as independent
// factors it comes out at
//
//	P(>= 1994) * P(< 1995)  ~=  0.714 * 0.428  =  0.306
//
// — a 2.1x overestimate, and the shape is everywhere in both benchmark suites
// (TPC-H Q1, Q3, Q4, Q5, Q6, Q7, Q8, Q10, Q12, Q14, Q15, Q20).
//
// PG's rule: for `x > a` the selectivity is the fraction ABOVE a, for `x < b`
// the fraction BELOW b, so when both bounds are present the fraction BETWEEN
// them is `hibound + lobound - 1`. clausesel.c:273 onward.
//
// take2 P1-13. This only became worth doing once histograms survived a restart
// (P1-11c): before that both bounds returned DEFAULT_INEQ_SEL and the pairing
// had nothing real to combine.

// defaultRangeIneqSel is PG's DEFAULT_RANGE_INEQ_SEL
// (postgres/src/include/utils/selfuncs.h:40).
const defaultRangeIneqSel = 0.005

// rangeQueryClause groups the inequality bounds found on one variable, mirroring
// clausesel.c's RangeQueryClause struct. cr is the first bound's column
// reference (both bounds share the variable by key) for the null-fraction
// correction below; nil when the pairing was built without one.
type rangeQueryClause struct {
	key         string
	cr          *ColumnRef
	haveLoBound bool
	haveHiBound bool
	loBound     float64
	hiBound     float64
}

// splitConjuncts flattens an AND tree into its conjuncts, as
// clauselist_selectivity receives an already-flattened implicit-AND list.
func splitConjuncts(e Expr, out []Expr) []Expr {
	if b, ok := e.(*BinaryOp); ok && b.Op == parser.OpAnd {
		out = splitConjuncts(b.Left, out)
		return splitConjuncts(b.Right, out)
	}
	return append(out, e)
}

// rangeBoundOf reports whether e is `var <op> const` (or the mirrored
// `const <op> var`) with an inequality operator, and if so returns a stable key
// for the variable, whether the clause is a LOW bound, and the bound's column
// reference (for the null-fraction correction in the pairing completion).
//
// PG decides lo/hi from the operator's strategy number after normalising which
// side the Var is on (clausesel.c:236-251): `x > c` and `c < x` are both low
// bounds. The same normalisation is done here through normalizeColumnConstRange,
// which reports whether the column was on the right so the operator can be
// flipped.
func rangeBoundOf(e Expr) (key string, isLo bool, col *ColumnRef, ok bool) {
	b, isBin := e.(*BinaryOp)
	if !isBin {
		return "", false, nil, false
	}
	switch b.Op {
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
	default:
		return "", false, nil, false
	}
	cr, _, colOnRight, matched := normalizeColumnConstRange(b.Left, b.Right)
	if !matched {
		cr, colOnRight, matched = normalizeColumnPseudoConstRange(b.Left, b.Right)
	}
	if !matched || cr == nil {
		return "", false, nil, false
	}
	op := b.Op
	if colOnRight {
		op = flipComparison(op)
	}
	// After normalisation the column is on the left, so `>`/`>=` bound it from
	// below and `<`/`<=` from above.
	switch op {
	case parser.OpGt, parser.OpGe:
		return rangeVarKey(cr), true, cr, true
	default:
		return rangeVarKey(cr), false, cr, true
	}
}

// normalizeColumnPseudoConstRange is the rest of clauselist_selectivity's
// pairing test (clausesel.c): a bound pairs when one operand is the variable
// and the other is pseudo-constant (is_pseudo_constant_clause_relids), not
// only a literal. An InitPlan output or a bind parameter qualifies, so TPC-DS
// Q54's `d_month_seq >= (InitPlan 1) AND d_month_seq <= (InitPlan 2)` is one
// range — and, both bounds being DEFAULT_INEQ_SEL (scalarineqsel cannot
// estimate a non-Const), PG collapses it to DEFAULT_RANGE_INEQ_SEL 0.005
// where two separate factors gave 0.111 (M0146-0184).
func normalizeColumnPseudoConstRange(l, r Expr) (*ColumnRef, bool, bool) {
	l, r = comparedOperand(l), comparedOperand(r)
	if cr, ok := l.(*ColumnRef); ok && isRangePseudoConstant(r) {
		return cr, false, true
	}
	if cr, ok := r.(*ColumnRef); ok && isRangePseudoConstant(l) {
		return cr, true, true
	}
	return nil, false, false
}

// isRangePseudoConstant reports whether e holds no column of the current
// level and nothing volatile: a literal, a bind parameter, an uncorrelated
// scalar sublink PG plans as an InitPlan, or casts and operators over those.
// A function call declines (volatility is not checked here), as does any
// other node — fail-closed, which keeps the old separate-factor estimate.
func isRangePseudoConstant(e Expr) bool {
	if e == nil {
		return false
	}
	ok := true
	// scopeIgnore does not descend into a sublink's body; SublinkIsInitPlan
	// decides that it is uncorrelated. An unrecognised node aborts the walk.
	walked := walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(x Expr) bool {
		switch n := x.(type) {
		case *IntegerConst, *StringConst, *NumericConst, *BooleanConst, *TypedStringLit, *ParamRef, *CastExpr:
		case *SubqueryExpr:
			ok = SublinkIsInitPlan(n)
		case *BinaryOp:
			switch n.Op {
			case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv:
			default:
				ok = false
			}
		default:
			ok = false
		}
		return ok
	}})
	return walked && ok
}

// flipComparison mirrors an operator across its operands: `c < x` means the
// same as `x > c`.
func flipComparison(op parser.OpCode) parser.OpCode {
	switch op {
	case parser.OpLt:
		return parser.OpGt
	case parser.OpLe:
		return parser.OpGe
	case parser.OpGt:
		return parser.OpLt
	case parser.OpGe:
		return parser.OpLe
	}
	return op
}

// rangeVarKey identifies the variable a bound applies to. PG compares Vars with
// equal(); goopg's ColumnRef carries the resolved binding coordinate, so the
// FROM-item index plus the column index is the same identity. The resolved
// name is not sufficient on its own — two relations in one query can both have
// a column called `id`, and pairing their bounds would be wrong.
func rangeVarKey(cr *ColumnRef) string {
	return strconv.Itoa(int(cr.SourceTableIdx)) + "\x00" + strconv.Itoa(cr.Index)
}

// conjunctionSelectivity is goopg's clauselist_selectivity: it estimates an
// AND-list, pairing inequality bounds on the same variable instead of
// multiplying them as independent events.
//
// B-05b: extended statistics run first, exactly as clauselist_selectivity_ext
// calls statext_clauselist_selectivity before the range-pairing loop: clauses
// consumed there (estimatedclauses) are skipped below. With nothing
// registered the ext call returns 1.0 with no clause marked and the loop is
// bit-identical to the pre-B-05b one.
func conjunctionSelectivity(conjuncts []Expr, child Node) float64 {
	extSel, estimated := statextClauselistSelectivity(conjuncts, child)
	bound := child
	for i, c := range conjuncts {
		if e, scan := bindExprKeys(c, child); scan != child {
			if bound == child {
				conjuncts = append([]Expr(nil), conjuncts...)
			}
			conjuncts[i], bound = e, scan // all have the same columns
		}
	}
	child = bound
	var groups []*rangeQueryClause
	find := func(key string) *rangeQueryClause {
		for _, g := range groups {
			if g.key == key {
				return g
			}
		}
		g := &rangeQueryClause{key: key}
		groups = append(groups, g)
		return g
	}

	s1 := extSel
	for idx, c := range conjuncts {
		if estimated[idx] {
			// Consumed by extended statistics (clausesel.c's
			// bms_is_member(estimatedclauses) skip).
			continue
		}
		c = byteComparison(c)
		key, isLo, boundCR, ok := rangeBoundOf(c)
		if ok && columnIsAggregateResult(boundCR, child) {
			// M0146-0005bl: clausesel.c pairs bounds only on a clause over
			// exactly one relation (`NumRelids(root, clause) == 1`); a HAVING
			// bound on an aggregate result is an Aggref with no relids, so
			// each bound is its own DEFAULT_INEQ_SEL factor (TPC-DS Q34's
			// `count(*) BETWEEN 15 AND 20`: PG 1/9, not 0.005).
			ok = false
		}
		if !ok {
			// Not a pairable bound: multiply it in as before.
			s1 *= clauseSelectivity(c, child)
			continue
		}
		s2 := clauseSelectivity(c, child)
		g := find(key)
		if g.cr == nil {
			g.cr = boundCR
		}
		if isLo {
			// Two similar clauses (`x > y AND x >= z`): keep the more
			// restrictive one, as clausesel.c:456-471 does.
			if !g.haveLoBound || g.loBound > s2 {
				g.haveLoBound, g.loBound = true, s2
			}
		} else {
			if !g.haveHiBound || g.hiBound > s2 {
				g.haveHiBound, g.hiBound = true, s2
			}
		}
	}

	for _, g := range groups {
		if !g.haveLoBound || !g.haveHiBound {
			// Only one side: it is an ordinary inequality and contributes its
			// own selectivity (clausesel.c:330-340).
			if g.haveLoBound {
				s1 *= g.loBound
			}
			if g.haveHiBound {
				s1 *= g.hiBound
			}
			continue
		}
		// PG refuses to combine when either bound is itself a punt
		// (`hibound == DEFAULT_INEQ_SEL || lobound == DEFAULT_INEQ_SEL`
		// → DEFAULT_RANGE_INEQ_SEL): a defaulted bound plus a null
		// fraction can fabricate a confident selectivity out of two
		// unknowns (0.33+0.33-1+0.5 = +0.16 trusted vs PG 0.005).
		var s2 float64
		if g.hiBound == defaultIneqSelectivity || g.loBound == defaultIneqSelectivity {
			s2 = defaultRangeIneqSel
		} else {
			s2 = g.hiBound + g.loBound - 1.0
			// PG adds nulltestsel(IS_NULL) here (clausesel.c:283) to
			// undo the double-exclusion of NULLs: both bounds exclude
			// NULLs, so the subtraction removes them twice. Add the
			// column's null fraction back when statistics resolve it;
			// without stats the term stays omitted (slight
			// under-estimate, never the independent product).
			// Rowest A1: Q28's scans estimated 1 row against 15,410
			// actual without this correction. The correction needs a
			// resolved column identity (SourceTableIdx != 0):
			// zero-valued refs are synthesized without one
			// (patternsel) and could donate the wrong column's
			// fraction.
			// NOTE: s2 is intentionally NOT clamped to 1.0 here — the
			// function-final clamp below already bounds the output, and
			// an early clamp would undercut PG's late composition.
			if g.cr != nil && g.cr.SourceTableIdx != 0 {
				if cs := columnStatsForChild(g.cr.Index, child); cs != nil {
					s2 += cs.NullFrac
				}
			}
		}
		switch {
		case s2 < -0.01:
			// Very negative means at least one side was a default estimate we
			// failed to recognise; PG falls back rather than trusting it.
			s2 = defaultRangeIneqSel
		case s2 <= 0.0:
			// Just roundoff on a very tight range.
			s2 = 1.0e-10
		}
		s1 *= s2
	}
	if s1 < 0 {
		return 0
	}
	if s1 > 1 {
		return 1
	}
	return s1
}

// columnIsAggregateResult reports whether cr, read against child's output,
// is an aggregate's result rather than a grouping column: an Aggregate emits
// [group exprs, aggregate results, grouping masks, passthrough], and only the
// group exprs and passthrough columns are variables of a relation in PG's
// terms — the aggregate results and GROUPING() masks are expressions over
// none (NumRelids 0).
func columnIsAggregateResult(cr *ColumnRef, child Node) bool {
	if cr == nil || child == nil {
		return false
	}
	agg, ok := child.(*Aggregate)
	if !ok {
		return false
	}
	lo := len(agg.GroupExprs)
	hi := lo + len(agg.Aggs) + len(agg.GroupingMasks)
	return cr.Index >= lo && cr.Index < hi
}
