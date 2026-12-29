// Predicate selectivity for the Filter case of EstimateRows.
//
// `clauseSelectivity` decomposes a Filter's predicate the same way
// upstream's `clauselist_selectivity` (postgres/src/backend/utils/
// adt/selfuncs.c) does, and returns a value in [0, 1] that scales
// the child estimate. AND multiplies, OR uses inclusion-exclusion,
// equality probes the MCV list with a non-MCV fallback, and range
// predicates interpolate the equi-depth histogram.
//
// When stats aren't available — table never ANALYZEd, predicate
// shape unrecognised, ColumnRef on neither side — we fall back to
// `defaultGenericSelectivity` (1/3). That keeps the M0003
// rules-only behaviour as the documented fallback.
//
// See docs/design/0006-0003-clauselist-selectivity.md.
package optimizer

import (
	"cmp"
	"math"
	"math/big"
	"strconv"
	"slices"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/adt/cash"

	"github.com/goopg/goopg/internal/catalog"
)

// clauseSelectivity returns the fraction of `child`'s rows expected
// to pass `expr`. Always in [0, 1].
func clauseSelectivity(expr Expr, child Node) float64 {
	if expr == nil {
		return 1.0
	}
	expr, child = bindExprKeys(expr, child)
	switch e := expr.(type) {
	case *FuncCall:
		if est, ok := textCallSelectivity(e, child); ok {
			return est.value
		}
		if sel, ok := operatorSelectivity(e, child); ok {
			return sel
		}
	case *BinaryOp:
		// Row-constructor comparison: estimate from the leading pair
		// (take2 P1-14b, rowcomparesel). Checked before the operator
		// dispatch because the operands are rows, not scalars.
		if sel, ok := rowCompareSelectivity(e.Op, e.Left, e.Right, child); ok {
			return sel
		}
		switch e.Op {
		case parser.OpAnd:
			// Independence is upstream's default for UNRELATED clauses, but
			// two inequalities on the SAME variable are not independent:
			// `x >= a AND x < b` selects the band between them, not the
			// product of two tail fractions. clauselist_selectivity pairs them
			// (clausesel.c); conjunctionSelectivity is that pairing, and it
			// falls back to the independent product for everything else.
			// take2 P1-13.
			return conjunctionSelectivity(splitConjuncts(e, nil), child)
		case parser.OpOr:
			a := clauseSelectivity(e.Left, child)
			b := clauseSelectivity(e.Right, child)
			return a + b - a*b
		case parser.OpEq:
			return eqOpSelectivity(e.Left, e.Right, child)
		case parser.OpNe:
			return clampProbability(1 - eqOpSelectivity(e.Left, e.Right, child) - comparedNullFraction(e.Left, e.Right, child))
		case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
			if e.counted {
				return countedOpSelectivity(e, child)
			}
			return rangeOpSelectivity(e.Op, e.Left, e.Right, child)
		case parser.OpLike, parser.OpILike, parser.OpNotLike, parser.OpNotILike,
			parser.OpRegexMatch, parser.OpRegexIMatch, parser.OpRegexNoMatch, parser.OpRegexINoMatch:
			// patternsel (like_support.c) — take2 P1-14b. LIKE with no
			// estimator fell through to defaultGenericSelectivity (1/3);
			// TPC-H Q9's `part LIKE '%green%'` priced 66,666 vs ~10.6k.
			return patternClauseSelectivity(e.Op, e.Left, e.Right, e.Collation, child).value
		}
	case *IsNullExpr:
		// nulltestsel (postgres/src/backend/utils/adt/selfuncs.c). take2 P1-14.
		//
		// ANALYZE has always collected NullFrac and persisted it as
		// stanullfrac, and this is the ONE clause it exists to answer — yet
		// `IS NULL` had no arm at all and fell through to the generic default
		// below, so the statistic was never read for its own predicate.
		return nullTestSelectivity(e, child)
	case *ColumnRef:
		// boolvarsel (selfuncs.c): a bare boolean column as a qual
		// (M0148-0001c3a5 (d)).
		if !e.Type.IsArray && (e.Type.Name == "bool" || e.Type.Name == "boolean") {
			return boolVarSelectivity(e, child)
		}
	case *CaseExpr:
		if e.PlaceHolder {
			return 0.5 // boolvarsel without statistics
		}
	case *IsBoolExpr:
		// booltestsel (selfuncs.c:1545) — take2 P1-14b. IS TRUE/FALSE had
		// no arm at all and fell through to the generic default, so a
		// boolean column's statistics were never read for their own
		// predicate — the same defect P1-14 just closed for IS NULL.
		return boolTestSelectivity(e, child)
	case *UnaryOp:
		if e.Op == parser.OpNot {
			return 1 - clauseSelectivity(e.Operand, child)
		}
	case *IsDistinctFromExpr:
		// clause_selectivity: a DistinctExpr is the negation of its operator =.
		sel := 1 - eqOpSelectivity(e.Left, e.Right, child)
		if e.Negated {
			sel = 1 - sel
		}
		return sel
	case *ExistsExpr:
		return subPlanClauseSelectivity
	case *InExpr:
		// The subquery form is a SubPlan clause (subPlanClauseSelectivity);
		// only the value-list form matches the column-IN-(consts) shape
		// selfuncs handles.
		if e.Plan != nil {
			return subPlanClauseSelectivity
		}
		if len(e.List) == 0 {
			return defaultGenericSelectivity
		}
		e = notInAsAll(e)
		cr, ok := BelowComparedCast(e.Operand).(*ColumnRef)
		if !ok {
			// M0145-0008g: scalararraysel over an expression operand.
			sel := inListExprSelectivity(e, child)
			if e.Negated {
				return 1 - sel
			}
			return sel
		}
		if runtimeArrayOperand(e) {
			sel := runtimeArraySelectivity(e, cr, child)
			if e.Negated {
				return 1 - sel
			}
			return sel
		}
		stats := columnStatsForChild(cr.Index, child)
		sel := inListSelectivity(e, cr, stats, columnRawRowsForChild(cr.Index, child), child)
		if e.Negated {
			return 1 - sel
		}
		return sel
	case *BooleanConst:
		if e.Value {
			return 1.0
		}
		return 0.0
	}
	return defaultGenericSelectivity
}

// subPlanClauseSelectivity is PG's estimate for a SubPlan clause — an
// `x [NOT] IN (subquery)` or `[NOT] EXISTS (subquery)` that stayed a
// SubPlan rather than becoming a semi/anti join. clause_selectivity_ext
// (postgres/src/backend/optimizer/path/clausesel.c) has no SubPlan arm, so
// the clause reaches its final `boolvarsel` call, whose no-statistics
// default is 0.5 (selfuncs.c); a NOT above it gives 1 - 0.5. The value is
// the same either way, which is why Negated is not consulted. TPC-DS Q16's
// `NOT IN` partsupp restriction is the witness (M0146-0002h).
const subPlanClauseSelectivity = 0.5

// inListSelectivity estimates `operand <op> ANY|ALL (elements)` by
// applying the element operator's own estimator per element and merging
// OR (ANY) or AND (ALL) — PG's scalararraysel (selfuncs.c:1821) structure,
// reusing goopg's per-operator estimators instead of re-deriving them.
//
// `e.AnyOp == 0` (plain IN) means equality; `e.AllOp` selects AND-merging;
// `e.NotEqualAny` (M0097-0067, `x != ANY`) means each element compares by
// `<>`. Negation (NOT IN) is applied by the caller, matching the old arm.
// The equality-ANY disjoint sum is accepted exactly when PG accepts it
// (in [0,1]); in the common small-sum case that reproduces the old plain
// sum bit-for-bit, and out-of-range sums fall back to the OR merge.
func inListSelectivity(e *InExpr, cr *ColumnRef, stats *catalog.ColumnStats, tuples float64, child Node) float64 {
	return inListMergeSelectivity(e, func(elem Expr) float64 {
		return inListElementSelectivity(e, cr, elem, stats, tuples, child)
	})
}

// runtimeArraySelectivity is scalararraysel for an array of unknown contents:
// ten elements of unknown value.
func runtimeArraySelectivity(e *InExpr, cr *ColumnRef, child Node) float64 {
	s2 := inListElementSelectivity(e, cr, &ParamRef{}, columnStatsForChild(cr.Index, child), columnRawRowsForChild(cr.Index, child), child)
	if e.AllOp {
		return clampProbability(math.Pow(s2, defaultArrayLength))
	}
	return clampProbability(1 - math.Pow(1-s2, defaultArrayLength))
}

// notInAsAll gives NOT IN the form that scalararraysel sees: `<> ALL`. NULLs in the
// column count for each element.
func notInAsAll(e *InExpr) *InExpr {
	if !e.Negated || e.AnyOp != 0 || e.NotEqualAny {
		return e
	}
	cp := *e
	cp.Negated, cp.AnyOp, cp.AllOp = false, parser.OpNe, true
	return &cp
}

// inListMergeSelectivity is scalararraysel's merge (selfuncs.c:1821): OR
// (ANY) or AND (ALL) of the per-element selectivities elemSel returns, with
// the equality-ANY disjoint sum (and the inequality-ALL twin) accepted when
// it stays in [0,1]. Factored out of inListSelectivity so the column and
// expression operands share one merge (M0145-0008g).
func inListMergeSelectivity(e *InExpr, elemSel func(Expr) float64) float64 {
	useOr := !e.AllOp
	isEquality := (e.AnyOp == 0 || e.AnyOp == parser.OpEq) && !e.NotEqualAny
	isInequality := e.AnyOp == parser.OpNe
	s1 := 0.0
	if !useOr {
		s1 = 1.0
	}
	s1disjoint := s1
	for _, elem := range estimatedElements(e) {
		s2 := elemSel(elem)
		if useOr {
			s1 = s1 + s2 - s1*s2
			if isEquality {
				s1disjoint += s2
			}
		} else {
			s1 = s1 * s2
			if isInequality {
				s1disjoint += s2 - 1.0
			}
		}
	}
	if ((useOr && isEquality) || (!useOr && isInequality)) && s1disjoint >= 0.0 && s1disjoint <= 1.0 {
		s1 = s1disjoint
	}
	return clampProbability(s1)
}

// inListExprSelectivity is scalararraysel for an operand that is not a bare
// column (M0145-0008g): `substr(c_phone, 1, 2) IN ('13', '31', …)`. PG calls
// the element operator's estimator per element (eqsel → var_eq_const, which
// with no statistics for the expression answers 1/DEFAULT_NUM_DISTINCT via
// get_variable_numdistinct) and merges; for TPC-H Q22's 7-element list that
// is 7 × 1/200 = 0.035, where goopg returned the generic 1/3. The per-element
// estimate here is the scalar clause estimator on the synthesized
// `operand <op> element`, so it is by construction what the same comparison
// gets when written out (sibling agreement with `expr = const`).
func inListExprSelectivity(e *InExpr, child Node) float64 {
	if sel, ok := ctidArraySelectivity(e, child); ok {
		return sel
	}
	op := e.AnyOp
	if op == 0 {
		op = parser.OpEq
	}
	if e.NotEqualAny {
		op = parser.OpNe
	}
	return inListMergeSelectivity(e, func(elem Expr) float64 {
		return clauseSelectivity(&BinaryOp{Op: op, Left: e.Operand, Right: elem}, child)
	})
}

// inListElementSelectivity prices one `operand <op> element` comparison
// with the estimator for the element operator: equality reuses the MCV /
// histogram machinery, ranges reuse the inequality estimator, LIKE reuses
// patternsel, and anything without an estimator declines to the generic
// default (PG punts operator-less shapes to 0.5; the file-local default
// applies here pending P1-14b's DEFAULT_* alignment).
func inListElementSelectivity(e *InExpr, cr *ColumnRef, elem Expr, stats *catalog.ColumnStats, tuples float64, child Node) float64 {
	// scalararraysel calls the element operator's own estimator, so eqsel's
	// isunique branch (selfuncs.c:338) applies per element exactly as it does
	// to a scalar `col = const` (uniqueEqSelectivity; sibling twins must
	// agree), and neqsel inherits it.
	if _, isNull := elem.(*NullConst); isNull {
		return 0 // every estimator's constisnull
	}
	eq := func() float64 {
		if sel, ok := uniqueEqSelectivity(cr, elem, child); ok {
			return sel
		}
		_, isParam := elem.(*ParamRef)
		if _, isRuntime := runtimeKeyType(elem); isParam || isRuntime || exprContainsColumnRef(elem) {
			return varEqNonConstSelectivity(stats, tuples)
		}
		return eqSelectivityForColumn(stats, elem, tuples, statTypeName(cr.Type))
	}
	ne := func() float64 {
		nulls := 0.0
		if stats != nil {
			nulls = stats.NullFrac
		}
		return clampProbability(1 - eq() - nulls)
	}
	if e.NotEqualAny {
		return ne()
	}
	switch e.AnyOp {
	case 0, parser.OpEq:
		return eq()
	case parser.OpNe:
		return ne()
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return rangeOpSelectivity(e.AnyOp, cr, elem, child)
	case parser.OpLike, parser.OpILike, parser.OpNotLike, parser.OpNotILike,
		parser.OpRegexMatch, parser.OpRegexIMatch, parser.OpRegexNoMatch, parser.OpRegexINoMatch:
		return patternClauseSelectivity(e.AnyOp, cr, elem, e.Collation, child).value
	default:
		return defaultGenericSelectivity
	}
}

// rowCompareLeadingPair returns the leading elements when both sides of
// a comparison are non-empty row constructors — the only input PG's
// rowcomparesel uses. Anything else (row vs scalar, row vs subquery,
// empty rows) declines to the pre-existing default.
func rowCompareLeadingPair(left, right Expr) (Expr, Expr, bool) {
	lr, ok := RowConstructor(left)
	if !ok || len(lr.Elems) == 0 {
		return nil, nil, false
	}
	rr, ok := RowConstructor(right)
	if !ok || len(rr.Elems) == 0 {
		return nil, nil, false
	}
	return lr.Elems[0], rr.Elems[0], true
}

// rowCompareSelectivity estimates `(a, ...) OP (b, ...)` from the LEADING
// pair alone as an ordinary scalar comparison, mirroring rowcomparesel
// (selfuncs.c:2204): refining with later columns would need multi-column
// statistics goopg does not keep. Join-side row comparisons stay as they
// were — this covers the restriction path the item scopes.
func rowCompareSelectivity(op parser.OpCode, left, right Expr, child Node) (float64, bool) {
	l, r, ok := rowCompareLeadingPair(left, right)
	if !ok {
		return 0, false
	}
	// eqsel / scalarineqsel: a NULL constant matches nothing (selfuncs.c
	// `if (constisnull) return 0.0`) — `(a, b) > (NULL, 5)` (M0148-0001c3a12).
	if _, isNull := r.(*NullConst); isNull && op != parser.OpNe {
		return 0, true
	}
	if _, isNull := l.(*NullConst); isNull && op != parser.OpNe {
		return 0, true
	}
	switch op {
	case parser.OpEq:
		return eqOpSelectivity(l, r, child), true
	case parser.OpNe:
		return clampProbability(1 - eqOpSelectivity(l, r, child) - comparedNullFraction(l, r, child)), true
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return rangeOpSelectivity(op, l, r, child), true
	default:
		return 0, false
	}
}

// rowCompareSelectivityWithSource is the reliability-tracking twin: the
// delegated estimator's reliability is the answer's.
func rowCompareSelectivityWithSource(op parser.OpCode, left, right Expr, child Node) (selectivityEstimate, bool) {
	l, r, ok := rowCompareLeadingPair(left, right)
	if !ok {
		return selectivityEstimate{}, false
	}
	switch op {
	case parser.OpEq, parser.OpNe:
		est := eqOpSelectivityWithSource(l, r, child)
		if op == parser.OpNe {
			return selectivityEstimate{value: clampProbability(1 - est.value - comparedNullFraction(l, r, child)), reliable: est.reliable}, true
		}
		return est, true
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return rangeOpSelectivityWithSource(op, l, r, child), true
	default:
		return selectivityEstimate{}, false
	}
}

// eqOpSelectivity handles `col = const` (or the swapped `const =
// col`). Returns the MCV frequency on a hit, the non-MCV fallback,
// or — when stats are missing — the upstream `1/200` constant.
// uniqueColumnTuples is `vardata->isunique` for a base column: the column is
// the sole key of a non-partial unique index on its relation
// (has_unique_index, plancat.c:2244), read from the scan's stamped
// UniqueKeys. It returns the relation's raw tuple count, the divisor eqsel
// and var_eq_non_const use (`selec = 1.0 / vardata->rel->tuples`,
// selfuncs.c:338, 500); ok is false when the column is not such a key or the
// count is unknown (< 1).
func uniqueColumnTuples(idx int, child Node) (float64, bool) {
	ref, ok := resolveBaseColumn(idx, child)
	if !ok || ref.rawRows < 1 {
		return 0, false
	}
	for _, k := range ref.uniqueKeys {
		if len(k) == 1 && k[0] == ref.col {
			return ref.rawRows, true
		}
	}
	return 0, false
}

// uniqueEqSelectivity applies eqsel's isunique branch — checked BEFORE any
// statistics, "assume there is exactly one match regardless of anything else"
// — to whichever operand of an equality is a unique base column.
//
// Restricted to `col = <non-column>`: a column-to-column equality is a join
// clause in PG, priced by eqjoinsel rather than eqsel, and this function must
// not reach it through clauseSelectivity.
func uniqueEqSelectivity(left, right Expr, child Node) (float64, bool) {
	_, lCtid := left.(*CTIDExpr)
	_, rCtid := right.(*CTIDExpr)
	if lCtid != rCtid {
		return ctidSelectivity(child)
	}
	_, lCol := left.(*ColumnRef)
	_, rCol := right.(*ColumnRef)
	if lCol == rCol {
		return 0, false
	}
	for _, e := range []Expr{left, right} {
		if cr, ok := e.(*ColumnRef); ok {
			if tuples, uok := uniqueColumnTuples(cr.Index, child); uok {
				return 1.0 / tuples, true
			}
		}
	}
	return 0, false
}

func eqOpSelectivity(left, right Expr, child Node) float64 {
	left, right = comparedOperand(left), comparedOperand(right)
	// M0145-0029 follow-up: without this branch a never-ANALYZEd primary key
	// fell to 1/200 (5000 rows of 1M), and once CREATE INDEX published the
	// heap size the planner seq-scanned a point lookup PG index-scans.
	if bothOfOneRelation(left, right, child) {
		return defaultEqSelectivity
	}
	if sel, ok := uniqueEqSelectivity(left, right, child); ok {
		return sel
	}
	col, val, ok := normalizeColumnConst(left, right)
	if !ok {
		// `col = <non-const>`: column-column and column-expression
		// equality (take2 P1-14b). This delegates to the existing
		// var_eq_non_const port rather than open-coding it a second
		// time — its no-statistics branch returns 1/200, which IS the
		// old default (defaultEqSelectivity), so the delegation is
		// bit-identical where there are no statistics and
		// stats-driven where there are.
		if cr, isCol := left.(*ColumnRef); isCol {
			return varEqNonConstSelectivity(columnStatsForChild(cr.Index, child), columnRawRowsForChild(cr.Index, child))
		} else if cr, isCol := right.(*ColumnRef); isCol {
			return varEqNonConstSelectivity(columnStatsForChild(cr.Index, child), columnRawRowsForChild(cr.Index, child))
		}
		return defaultEqSelectivity
	}
	stats := columnStatsForChild(col.Index, child)
	return eqSelectivityForColumn(stats, val, columnRawRowsForChild(col.Index, child), statTypeName(col.Type))
}

// comparedNullFraction is what var_eq_const and var_eq_non_const take off for "<>"
// besides the equality: the share of NULLs in the column.
func comparedNullFraction(left, right Expr, child Node) float64 {
	left, right = comparedOperand(left), comparedOperand(right)
	if bothOfOneRelation(left, right, child) {
		return 0
	}
	for _, e := range []Expr{left, right} {
		if cr, ok := e.(*ColumnRef); ok {
			if stats := columnStatsForChild(cr.Index, child); stats != nil {
				return stats.NullFrac
			}
			return 0
		}
	}
	return 0
}

// bothOfOneRelation reports an equality with columns of one relation on both
// sides, for which eqsel gives DEFAULT_EQ_SEL: no side is free of the relation
// (get_restriction_variable).
func bothOfOneRelation(left, right Expr, child Node) bool {
	lcols, rcols := varsWithSublinks(left), varsWithSublinks(right)
	for _, l := range lcols {
		lb, ok := resolveBaseColumn(l.Index, child)
		if !ok {
			continue
		}
		for _, r := range rcols {
			if rb, ok := resolveBaseColumn(r.Index, child); ok && lb.scan == rb.scan {
				return true
			}
		}
	}
	return false
}

// varsWithSublinks lists the columns that e reads, those of its correlated sublinks
// included: they are arguments of the SubPlan for pull_varnos.
func varsWithSublinks(e Expr) []*ColumnRef {
	out, _ := groupVarsOfExpr(e)
	walkSameScopeExprs(e, func(x Expr) {
		h := handleFor(x)
		if h == nil {
			return
		}
		outerRefEscapes(x, 0, func(o *OuterColumnRef, depth int) bool {
			if o.Level == depth && o.Index >= h.pad {
				out = append(out, &ColumnRef{pos: o.pos, Index: o.Index - h.pad, Name: o.Name, Type: o.Type})
			}
			return false
		})
	})
	return out
}

// isBpcharTypeName reports whether typeName is in PG's bpchar family —
// `char`, `bpchar`, `character`. The trio is the same one the hash-key
// admission check names (join_exec_keys.go).
func isBpcharTypeName(typeName string) bool {
	switch typeName {
	case "char", "bpchar", "character":
		return true
	}
	return false
}

// statLiteralEqual compares a statistics-stamped value — an MCV entry,
// rendered from the sampled datum by formatDatumDateStyle — with a query
// literal rendered by formatExprConstant. For the bpchar family the stamped
// form is blank-PADDED to the column width ("College             ") while
// the literal is not ("College"), so a byte-equal probe never matches and
// the clause falls to defaultEqSelectivity — M0146-0009a measured the
// 28.4x under-estimate this produces on `cd_education_status = 'College'`
// (est 9,604 vs MCV-implied ~272,000), cascading through join math to the
// EA finding on Q7/Q27's four-rel joinrel.
//
// The fix applies PG's own comparison semantics rather than padding the
// literal: bpchareq (postgres/src/backend/utils/adt/varchar.c:743) compares
// via bpchartruelen (:675), i.e. trailing blanks are insignificant, so both
// sides are stripped before the byte compare. That also covers the reverse
// case (a literal carrying trailing blanks, which PG likewise ignores).
//
// Numbers compare by value for the same reason (M0146-0198): var_eq_const
// (selfuncs.c) tests each MCV with the type's equality operator, and
// numeric_eq / int4eq / float8eq ignore the textual form. ANALYZE stamps a
// numeric(5,2) value as "-5.00" while the literal `-5` renders as "-5", so a
// byte compare missed the MCV — TPC-DS Q43's `s_gmt_offset = -5` estimated
// 1 row of store instead of PG's 12, and the join order followed.
func statLiteralEqual(stamped, literal, typeName string) bool {
	if strings.HasSuffix(typeName, "[]") {
		return stamped == literal || arrayStatCmp(stamped, literal, typeName) == 0
	}
	if a, b, ok := smallIntegers(stamped, literal, typeName); ok {
		return a == b
	}
	if isBpcharTypeName(typeName) {
		return strings.TrimRight(stamped, " ") == strings.TrimRight(literal, " ")
	}
	if stamped == literal {
		return true
	}
	if eq, ok := statNumericEqual(stamped, literal, typeName); ok {
		return eq
	}
	if CompareStatValues != nil {
		c, ok := CompareStatValues(typeName, stamped, literal)
		return ok && c == 0
	}
	return false
}

// statNumericEqual compares two renderings of a number-family value by value:
// exactly (big.Rat) for numeric and the integer types, as float64 for
// float4/float8. ok is false for any other type, or when either side does not
// parse (numeric 'NaN', 'Infinity'), and the caller keeps the text compare.
func statNumericEqual(a, b, typeName string) (eq, ok bool) {
	switch typeName {
	case "money":
		ca, errA := cash.In(a)
		cb, errB := cash.In(b)
		if errA != nil || errB != nil {
			return false, false
		}
		return ca == cb, true
	case "numeric", "decimal", "int2", "int4", "int8", "smallint", "integer", "int", "bigint":
		if ia, err := strconv.ParseInt(a, 10, 64); err == nil {
			if ib, err := strconv.ParseInt(b, 10, 64); err == nil {
				return ia == ib, true
			}
		}
		ra, okA := new(big.Rat).SetString(strings.TrimSpace(a))
		rb, okB := new(big.Rat).SetString(strings.TrimSpace(b))
		if !okA || !okB {
			return false, false
		}
		return ra.Cmp(rb) == 0, true
	case "float4", "float8", "real", "double precision":
		fa, errA := strconv.ParseFloat(strings.TrimSpace(a), 64)
		fb, errB := strconv.ParseFloat(strings.TrimSpace(b), 64)
		if errA != nil || errB != nil {
			return false, false
		}
		return fa == fb, true
	}
	return false, false
}

// eqSelectivityForColumn prices `col = const`. `tuples` is the relation's RAW
// tuple count, needed only to resolve the relative ndistinct form; pass 0 when
// it is unknown and the absolute form will still be used. `typeName` is the
// column's catalog type name — needed for the MCV probe's bpchar handling
// (statLiteralEqual).
func eqSelectivityForColumn(stats *catalog.ColumnStats, val Expr, tuples float64, typeName string) float64 {
	literal, ok := formatExprConstant(val)
	if !ok {
		return defaultEqSelectivity
	}
	if stats == nil {
		return defaultEqSelectivity
	}
	// Another text without a decimal point is another value.
	integer := isCanonicalInteger(literal) && (typeName == "numeric" || isIntegerTypeName(typeName))
	for _, mcv := range stats.MCV {
		if mcv.Value == literal || !(integer && !strings.Contains(mcv.Value, ".")) && statLiteralEqual(mcv.Value, literal, typeName) {
			return mcv.Frequency
		}
	}
	// Non-MCV bucket: split the leftover mass across the
	// non-MCV distinct values.
	mcvMass := 0.0
	for _, mcv := range stats.MCV {
		mcvMass += mcv.Frequency
	}
	// take2 P2-09: the RESOLVED ndistinct, not the raw absolute field. A
	// column whose distinct count scales with the relation stores the relative
	// form, and reading `.NDistinct` alone saw zero for it — so every equality
	// against a key column fell to defaultEqSelectivity and an IN-list over one
	// was out by three orders of magnitude.
	nd := stats.ResolvedNDistinct(tuples)
	if nd <= 0 && len(stats.MCV) == 0 {
		return defaultEqSelectivity
	}
	// var_eq_const: if the MCVs are all the values there are, nothing is left
	// for another constant; and it is not more frequent than the last of them.
	sel := clampSelectivity(1.0 - mcvMass - stats.NullFrac)
	if other := nd - float64(len(stats.MCV)); other > 1 {
		sel /= other
	}
	if n := len(stats.MCV); n > 0 {
		sel = min(sel, stats.MCV[n-1].Frequency)
	}
	return sel
}

// rangeOpSelectivity handles `col <op> const` for `< <= > >=`.
// Returns the histogram-bucket interpolation, scaled to the
// non-MCV mass, plus contributions from MCV values that satisfy
// the predicate.
func rangeOpSelectivity(op parser.OpCode, left, right Expr, child Node) float64 {
	col, val, swapped, ok := normalizeColumnConstRange(left, right)
	if !ok {
		return defaultIneqSelectivity
	}
	if swapped {
		op = swapInequalityOp(op)
	}
	stats := columnStatsForChild(col.Index, child)
	if sel, measured := rangeOpSelectivityStats(op, col, val, stats, columnRawRowsForChild(col.Index, child), childBaseColumnProbe(col.Index, child)); measured {
		return sel
	}
	return defaultIneqSelectivity
}

// rangeOpSelectivityStats is the stats-first core of
// `rangeOpSelectivity`: the MCV satisfied-mass plus
// `histogramOpSelectivity` over the non-MCV mass — PG's
// `scalarineqsel` (selfuncs.c:588) arithmetic — but over
// caller-attributed statistics instead of a child-plan lookup. The
// restriction path (which has a child Node) and the OR-join arm
// (which has only search relInfos) price one shape with this one
// body; sibling-paths rule: the two callers change together.
// ok=false when the shape carries no measurement (no statistics, a
// short histogram, or a non-constant) and the caller keeps its own
// default.
func rangeOpSelectivityStats(op parser.OpCode, col *ColumnRef, val Expr, stats *catalog.ColumnStats, tuples float64, probe endpointProbe) (float64, bool) {
	// M0142-0009: a column whose distinct values all fit the MCV list
	// (analyze.c's `nmultiple == ndistinct` case, `computeColumnStats`
	// mirrors it at operators_analyze.go:1441) legitimately stores NO
	// histogram — the non-MCV remainder is empty by construction, not
	// unmeasured. Bailing out here on histogram length alone discarded
	// that fully-measured MCV mass and fell back to defaultIneqSelectivity
	// for the WHOLE clause; PG's scalarineqsel instead sums mcv_selec with
	// a defaulted contribution over only the (here empty) non-MCV mass.
	// TPC-DS date_dim.d_moy (12 distinct values, always MCV-complete at
	// SF0.25/SF1) is the reproducing case: `d_moy BETWEEN 4 AND 10 AND
	// d_year = 1999` collapsed 212-actual rows to est=1.
	if stats == nil || (len(stats.Histogram) < 2 && len(stats.MCV) == 0) {
		return 0, false
	}
	literal, ok := formatExprConstant(val)
	if !ok {
		return 0, false
	}
	return scalarIneqSelStats(op, stats, literal, statTypeName(col.Type), tuples, probe)
}

// scalarIneqSelStats is rangeOpSelectivityStats' arithmetic over a bound
// already in histogram-string form — `scalarineqsel` (selfuncs.c) given a
// Datum, which is how mergejoinscansel calls it with the other side's range
// endpoints (M0146-0214). ok=false when the statistics carry no measurement.
// probe is get_actual_variable_range for the variable (nil when its relation
// has no usable index), consulted when the histogram search reaches an end.
func scalarIneqSelStats(op parser.OpCode, stats *catalog.ColumnStats, literal, typeName string, tuples float64, probe endpointProbe) (float64, bool) {
	return ineqSelStats(op, stats, literal, typeName, func(bounds []string) float64 {
		return histogramOpSelectivity(op, bounds, literal, typeName, histogramEqSel(stats, tuples), probe)
	})
}

// countedOpSelectivity is rangeOpSelectivity for an operator in whose order the
// histogram is not.
func countedOpSelectivity(e *BinaryOp, child Node) float64 {
	col, val, swapped, ok := normalizeColumnConstRange(e.Left, e.Right)
	if !ok {
		return defaultIneqSelectivity
	}
	op := e.Op
	if swapped {
		op = swapInequalityOp(op)
	}
	literal, ok := formatExprConstant(val)
	if !ok {
		return defaultIneqSelectivity
	}
	typeName := statTypeName(col.Type)
	sel, ok := ineqSelStats(op, columnStatsForChild(col.Index, child), literal, typeName, func(bounds []string) float64 {
		return countedHistogramSelectivity(op, bounds, literal, typeName)
	})
	if !ok {
		return defaultIneqSelectivity
	}
	return sel
}

// countedHistogramSelectivity is ineq_histogram_selectivity's part for a histogram
// that is not sorted as the operator needs it: the share of the bounds that satisfy it.
func countedHistogramSelectivity(op parser.OpCode, bounds []string, literal, typeName string) float64 {
	if len(bounds) < 2 {
		return -1
	}
	n := 0
	for _, b := range bounds {
		if rangeOpMatches(op, histCmp(b, literal, typeName)) {
			n++
		}
	}
	cutoff := 0.01 / float64(len(bounds)-1)
	return max(cutoff, min(1-cutoff, float64(n)/float64(len(bounds))))
}

// ineqSelStats is scalarineqsel with the estimate histSelectivity from the histogram.
func ineqSelStats(op parser.OpCode, stats *catalog.ColumnStats, literal, typeName string, histSelectivity func(bounds []string) float64) (float64, bool) {
	if stats == nil || (len(stats.Histogram) < 2 && len(stats.MCV) == 0) {
		return 0, false
	}

	// Histogram covers the non-MCV mass.
	mcvMass := 0.0
	mcvHits := 0.0
	for _, mcv := range stats.MCV {
		mcvMass += mcv.Frequency
		if rangeOpMatches(op, histCmp(mcv.Value, literal, typeName)) {
			mcvHits += mcv.Frequency
		}
	}
	nonMCVMass := 1.0 - mcvMass - stats.NullFrac
	if nonMCVMass < 0 {
		nonMCVMass = 0
	}
	// scalarineqsel: the histogram's share of the non-MCV mass, or half of it
	// when ineq_histogram_selectivity has no usable histogram (-1).
	histSel := histSelectivity(stats.Histogram)
	if histSel < 0 {
		histSel = 0.5
	}
	sel := mcvHits + histSel*nonMCVMass
	if sel < 0 {
		return 0, true
	}
	if sel > 1 {
		return 1, true
	}
	return sel, true
}

// endpointProbe is get_actual_variable_range for one variable: the actual
// current minimum (wantMax=false) or maximum, in histogram-bound form, read
// from a btree index leading on the column. nil when the variable's relation
// has no usable index — PG's "rel->indexlist == NIL" — so the probe is never
// attempted.
type endpointProbe func(wantMax bool) (string, bool)

// actualRangeProbe is the endpointProbe for column col of base table tbl,
// through the startup-wired catalog.ActualVariableRangeFunc (M0146-0233).
func actualRangeProbe(tbl *catalog.Table, col string) endpointProbe {
	if catalog.ActualVariableRangeFunc == nil || tbl == nil || tbl.OID == 0 || col == "" {
		return nil
	}
	return func(wantMax bool) (string, bool) {
		return catalog.ActualVariableRangeFunc(tbl, col, wantMax)
	}
}

// childBaseColumnProbe is actualRangeProbe for a restriction's column when
// child is the base relation's own scan (a leaf-local Filter peeled). PG's
// vardata->rel for a Var of a subquery or CTE is the derived rel, which has no
// indexes, so a column resolved THROUGH a derived boundary is never probed.
func childBaseColumnProbe(idx int, child Node) endpointProbe {
	ref, ok := resolveBaseColumn(idx, child)
	if !ok || ref.table == nil {
		return nil
	}
	n := child
	for {
		if f, isF := n.(*Filter); isF && f.Child != nil {
			n = f.Child
			continue
		}
		break
	}
	if scanTable(n) != ref.table {
		return nil
	}
	return actualRangeProbe(ref.table, ref.col)
}

// histogramOpSelectivity is PG's ineq_histogram_selectivity
// (postgres/src/backend/utils/adt/selfuncs.c) over a sorted histogram: the
// fraction of the histogram's mass satisfying `x <op> literal`, or -1 when
// there is no usable histogram (the caller, scalarineqsel, then takes half of
// the non-MCV mass). eqSel is the function's eq_selec, the selectivity of
// `x = literal` among the non-MCV values (histogramEqSel).
//
// The bin holding the literal is found by PG's binary search: the leftmost
// bound for which the probe `bound < literal` (`<`, `>=`) or `bound <=
// literal` (`<=`, `>`) fails. When the search is about to compare against the
// first or last bound, the bound is first replaced by the column's actual
// current minimum or maximum (get_actual_variable_range, through probe); with
// exactly two bounds both are refreshed up front. have_end records whether
// the last such refresh succeeded.
//
// PG then estimates `x <= literal` (histfrac) by interpolating inside the
// bin. The first bin is narrower than the rest by eq_selec, so it is rescaled
// to make `x <= first bound` come out as eq_selec; `<` and `>=` then subtract
// eq_selec, and `>`/`>=` flip the result. Without the eq_selec step goopg
// scored `>=` like `>` and `<=` like `<`: TPC-DS's `d_year BETWEEN 1999 AND
// 2001` lost two eq_selec (705 rows where PG estimates 1049; M0146-0005s).
//
// Finally the estimate is clamped: to [0, 1] when have_end, else to a
// hundredth of the histogram resolution from either end, because "the
// histogram boundaries are only approximate to begin with, and may well be
// out of date anyway" (M0146-0233).
func histogramOpSelectivity(op parser.OpCode, bounds []string, literal, typeName string, eqSel float64, probe endpointProbe) float64 {
	nvalues := len(bounds)
	if nvalues < 2 {
		return -1
	}
	var isgt, iseq bool
	switch op {
	case parser.OpLt:
	case parser.OpLe:
		iseq = true
	case parser.OpGt:
		isgt = true
	case parser.OpGe:
		isgt, iseq = true, true
	default:
		return defaultIneqSelectivity
	}
	strict := isgt == iseq // `<` and `>=` probe with `bound < literal`
	values := bounds
	copied := false
	setValue := func(i int, v string) {
		if !copied {
			values = append([]string(nil), bounds...)
			copied = true
		}
		values[i] = v
	}
	haveEnd := false
	if nvalues == 2 && probe != nil {
		lo, okLo := probe(false)
		hi, okHi := probe(true)
		// get_actual_variable_range fills both ends from one index or neither.
		if okLo && okHi {
			setValue(0, lo)
			setValue(1, hi)
			haveEnd = true
		}
	}
	lobound, hibound := 0, nvalues
	for lobound < hibound {
		p := (lobound + hibound) / 2
		if p == 0 && nvalues > 2 {
			haveEnd = false
			if probe != nil {
				if v, ok := probe(false); ok {
					setValue(0, v)
					haveEnd = true
				}
			}
		} else if p == nvalues-1 && nvalues > 2 {
			haveEnd = false
			if probe != nil {
				if v, ok := probe(true); ok {
					setValue(p, v)
					haveEnd = true
				}
			}
		}
		c := histCmp(values[p], literal, typeName)
		ltcmp := c < 0 || (c == 0 && !strict)
		if ltcmp {
			lobound = p + 1
		} else {
			hibound = p
		}
	}
	var histfrac float64
	switch {
	case lobound <= 0:
		histfrac = 0
	case lobound >= nvalues:
		histfrac = 1
	default:
		i := lobound
		binfrac := bucketFraction(values[i-1], values[i], literal, typeName)
		histfrac = (float64(i-1) + binfrac) / float64(nvalues-1)
		if i == 1 {
			histfrac += eqSel * (1.0 - binfrac)
		}
		if strict {
			histfrac -= eqSel
		}
	}
	sel := histfrac
	if isgt {
		sel = 1.0 - histfrac
	}
	if haveEnd {
		return clampSelectivity(sel)
	}
	cutoff := 0.01 / float64(nvalues-1)
	if sel < cutoff {
		return cutoff
	}
	if sel > 1.0-cutoff {
		return 1.0 - cutoff
	}
	return sel
}

// histogramEqSel is ineq_histogram_selectivity's eq_selec: every non-MCV
// distinct value is assumed equally common, 1/(ndistinct - #MCV), and 0 when
// that count is not above 1. `tuples` resolves a relative ndistinct; with 0
// only the absolute form is used.
func histogramEqSel(stats *catalog.ColumnStats, tuples float64) float64 {
	if stats == nil {
		return 0
	}
	other := stats.ResolvedNDistinct(tuples) - float64(len(stats.MCV))
	if other > 1 {
		return 1.0 / other
	}
	return 0
}

// bucketFraction returns the fraction of a single histogram
// bucket [lo, hi] that lies below `lit`. Always in [0, 1].
func bucketFraction(lo, hi, lit, typeName string) float64 {
	// bpchar histogram bounds are blank-padded; the literal is not.
	// Truelen-strip all three before scalarising so interpolation agrees
	// with the truelen ordering histCmp just used to place the literal
	// (bpcharcmp, varchar.c:909; M0146-0009a).
	if isBpcharTypeName(typeName) {
		lo = strings.TrimRight(lo, " ")
		hi = strings.TrimRight(hi, " ")
		lit = strings.TrimRight(lit, " ")
	}
	if isStringScalarType(typeName) {
		// take2 B-08: `convert_string_to_scalar` (selfuncs.c:4787-4906).
		// The three scalings share one adaptive range and one
		// common-prefix strip, so they are scaled jointly — three
		// independent single-value scalings would strip different
		// prefixes (e.g. lit "cb" in bucket ["c","d"] strips "c"
		// while the bounds strip nothing) and misplace the literal.
		litN, loN, hiN := convertStringBucketScales(lit, lo, hi)
		if hiN <= loN {
			// Bin boundaries identical after scaling: PG's
			// high <= low arm (binfrac = 0.5).
			return 0.5
		}
		if litN <= loN {
			return 0
		}
		if litN >= hiN {
			return 1
		}
		return (litN - loN) / (hiN - loN)
	}
	if typeName == "bytea" {
		return byteaBucketFraction(lo, hi, lit)
	}
	loN, loOK := numericValue(lo, typeName)
	hiN, hiOK := numericValue(hi, typeName)
	litN, litOK := numericValue(lit, typeName)
	if !loOK || !hiOK || !litOK || hiN <= loN {
		// Non-numeric or zero-width bucket: best-effort half.
		return 0.5
	}
	if litN <= loN {
		return 0
	}
	if litN >= hiN {
		return 1
	}
	return (litN - loN) / (hiN - loN)
}

// byteaBucketFraction is convert_bytea_to_scalar and the interpolation with it.
func byteaBucketFraction(lo, hi, lit string) float64 {
	raw := [3]string{}
	for i, v := range [3]string{lo, hi, lit} {
		var ok bool
		if raw[i], ok = byteaText(v); !ok {
			return 0.5
		}
	}
	for raw[0] != "" && raw[1] != "" && raw[2] != "" && raw[0][0] == raw[1][0] && raw[0][0] == raw[2][0] {
		raw[0], raw[1], raw[2] = raw[0][1:], raw[1][1:], raw[2][1:]
	}
	n := [3]float64{}
	for i, v := range raw {
		denom := 256.0
		for _, b := range []byte(v[:min(len(v), 10)]) {
			n[i] += float64(b) / denom
			denom *= 256
		}
	}
	switch loN, hiN, litN := n[0], n[1], n[2]; {
	case hiN <= loN:
		return 0.5
	case litN <= loN:
		return 0
	case litN >= hiN:
		return 1
	default:
		return (litN - loN) / (hiN - loN)
	}
}

// rangeOpMatches reports whether `cmp(a,b) <op> 0` holds for the
// given op. cmp is -1/0/1 in the usual sense.
func rangeOpMatches(op parser.OpCode, cmp int) bool {
	switch op {
	case parser.OpLt:
		return cmp < 0
	case parser.OpLe:
		return cmp <= 0
	case parser.OpGt:
		return cmp > 0
	case parser.OpGe:
		return cmp >= 0
	}
	return false
}

// histCmp compares two histogram-bound-formatted strings under
// the per-type total order. Integer / numeric / time go through
// numericValue; text-family types go through the string-scalar
// path (same function); anything else falls back to byte-wise
// compare.
func histCmp(a, b, typeName string) int {
	if strings.HasSuffix(typeName, "[]") {
		return arrayStatCmp(a, b, typeName)
	}
	if ia, ib, ok := smallIntegers(a, b, typeName); ok {
		return cmp.Compare(ia, ib)
	}
	if c, ok := compareISOTimes(a, b, typeName); ok {
		return c
	}
	// bpchar ordering is truelen ordering (bpcharcmp, varchar.c:909):
	// the stats-stamped bound is blank-padded and the literal is not,
	// so trailing blanks must be stripped on both sides before any
	// compare — `'College' < 'College             '` under a byte
	// compare where PG treats them as equal. Same miss class as
	// statLiteralEqual (M0146-0009a).
	if isBpcharTypeName(typeName) {
		a = strings.TrimRight(a, " ")
		b = strings.TrimRight(b, " ")
	}
	if an, ok := numericValue(a, typeName); ok && typeName != "interval" { // its months have 30 days
		if bn, ok := numericValue(b, typeName); ok {
			switch {
			case an < bn:
				return -1
			case an > bn:
				return 1
			}
			return 0
		}
	}
	if CompareStatValues != nil {
		if c, ok := CompareStatValues(typeName, a, b); ok {
			return c
		}
	}
	return strings.Compare(a, b)
}

// CompareStatValues compares two values of a built-in type that does not sort as
// its text does, such as jsonb and inet. The executor sets it.
var CompareStatValues func(typeName, a, b string) (int, bool)

// smallIntegers returns a and b if they are integers of a number type that a
// float64 holds exactly. A plan compares every common value and many bounds for
// every clause and index, and the general way to read a number is slow.
func smallIntegers(a, b, typeName string) (x, y int64, ok bool) {
	if x, ok = smallInteger(a); !ok {
		return 0, 0, false
	}
	if y, ok = smallInteger(b); !ok {
		return 0, 0, false
	}
	switch typeName {
	case "int4", "int8", "numeric":
		return x, y, true
	}
	switch typeName {
	case "int", "int2", "int4", "int8", "smallint", "integer", "bigint", "numeric", "decimal", "float4", "float8", "real", "double precision":
		return x, y, true
	}
	return 0, 0, false
}

// isCanonicalInteger reports a text as int8out and numeric_out write an integer, so that
// another integer has another text.
func isCanonicalInteger(s string) bool {
	v, ok := smallInteger(s)
	return ok && (s[0] != '0' && s[0] != '-' || s == strconv.FormatInt(v, 10))
}

func smallInteger(s string) (int64, bool) {
	digits := s
	if len(s) > 0 && s[0] == '-' {
		digits = s[1:]
	}
	if len(digits) == 0 || len(digits) > 15 {
		return 0, false
	}
	var v int64
	for i := range len(digits) {
		c := digits[i] - '0'
		if c > 9 {
			return 0, false
		}
		v = v*10 + int64(c)
	}
	if len(digits) < len(s) {
		v = -v
	}
	return v, true
}

// numericValue parses a histogram-bound or literal string back to
// a float64 for numeric / integer / numeric-typed columns. Reports
// (value, true) when the type is numeric and parsing succeeds;
// otherwise (0, false). Text-family columns scale through the
// string-scalar path (convert_one_string_to_scalar over the
// full-ASCII fallback range — a single-string context cannot
// derive the bucket-adaptive range, so bucket interpolation
// scales jointly in bucketFraction instead of coming through
// here); bool columns cannot use this path and fall back to
// byte-wise compare in histCmp.
func numericValue(s, typeName string) (float64, bool) {
	switch typeName {
	case "money":
		// convert_numeric_to_scalar (selfuncs.c) covers CASHOID: the Cash
		// count. Stats and literals are cash_out text. M0149-0001k5.
		c, err := cash.In(s)
		if err != nil {
			return 0, false
		}
		return float64(c), true
	case "int", "int2", "int4", "int8", "smallint", "integer", "bigint", "numeric", "decimal", "float", "float4", "float8", "real", "double precision":
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	case "text", "varchar", "char", "bpchar", "character varying", "name":
		return convertOneStringToScalar(s, ' ', 127), true

	// take2 P1-11b: `convert_timevalue_to_scalar` (selfuncs.c). Date and
	// timestamp values become a scalar so histogram interpolation can measure
	// WHERE in a bucket the literal falls.
	//
	// Without this the whole date family fell to `bucketFraction`'s flat 0.5.
	// Measured on lineitem, `l_shipdate <` at three points:
	// -0.19 %, -0.99 %, -3.22 % error. So the bucket itself was already found
	// correctly — ISO-8601 strings sort in date order, which is why the error
	// is bounded by one bucket rather than unbounded — and this removes the
	// residual half-bucket. It is a fidelity fix of a few percent, not the
	// large win the item's original wording implied (07 §4 records the
	// correction).
	case "date":
		// R44/K83 step B: the timestamp spellings are accepted here too,
		// because folding `date + interval` yields a TIMESTAMP literal (PG
		// spells it that way as well) which is then compared against a DATE
		// column's histogram. Without these layouts the folded literal fails
		// to parse, `bucketFraction` falls back to a flat 0.5, and the fold
		// lands the estimate within half a bucket instead of on it — the
		// residual this arm's own comment above exists to remove.
		//
		// The day-based scale is kept for every layout: both the literal and
		// the histogram bounds come through this same function with the same
		// typeName, so the scale only has to be self-consistent, and mixing
		// in the timestamp arm's seconds scale would break that.
		if t, ok := isoTime(s); ok {
			return float64(t.Unix()) / 86400.0, true
		}
		for _, layout := range []string{
			"2006-01-02",
			"2006-01-02 15:04:05.999999",
			"2006-01-02 15:04:05",
		} {
			if t, err := time.Parse(layout, padISODateLiteral(s)); err == nil {
				// Julian-style day number; only differences matter here.
				return float64(t.Unix()) / 86400.0, true
			}
		}
		return 0, false
	case "interval":
		months, days, micros, ok := parser.ParseIntervalBody(s)
		return float64(micros) + float64(days)*86400e6 + float64(months)*(365.25/12.0*86400e6), ok
	case "timestamp", "timestamp without time zone", "timestamptz", "timestamp with time zone":
		// UnixNano wraps outside 1678..2261, so a far date uses seconds.
		seconds := func(t time.Time) float64 {
			if y := t.Year(); y < 1678 || y > 2261 {
				return float64(t.Unix())
			}
			return float64(t.UnixNano()) / 1e9
		}
		if t, ok := isoTime(s); ok {
			return seconds(t), true
		}
		for _, layout := range []string{
			"2006-01-02 15:04:05.999999-07",
			"2006-01-02 15:04:05.999999",
			"2006-01-02 15:04:05",
			"2006-01-02",
		} {
			if t, err := time.Parse(layout, padISODateLiteral(s)); err == nil {
				return seconds(t), true
			}
		}
		return 0, false
	}
	return 0, false
}

// compareISOTimes compares dates and timestamps of the forms of isoTime, whose
// order is that of their text.
func compareISOTimes(a, b, typeName string) (int, bool) {
	switch typeName {
	case "date", "timestamp", "timestamp without time zone":
	default:
		return 0, false
	}
	if !hasISOForm(a) || !hasISOForm(b) {
		return 0, false
	}
	if c := strings.Compare(a[:10], b[:10]); c != 0 || len(a) == len(b) {
		return cmp.Or(c, strings.Compare(a, b)), true
	}
	const midnight = " 00:00:00"
	if len(a) == 10 {
		return strings.Compare(midnight, b[10:]), true
	}
	return strings.Compare(a[10:], midnight), true
}

func load8(s string) uint64 {
	_ = s[7]
	return uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
		uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
}

func hasISOForm(s string) bool {
	const form = "0000-00-00 00:00:00"
	if len(s) != 10 && len(s) != len(form) {
		return false
	}
	// Eight characters at once: a digit less '0' is at most 9, a separator less
	// itself 0, and no more becomes 0x80 when 0x76 or 0x7f is added.
	const (
		date, dateTop = 0x2d30302d30303030, 0x7f76767f76767676 // 0000-00-
		hour, hourTop = 0x30303a3030203030, 0x76767f76767f7676 // 00 00:00
	)
	misfit := func(at int, form, top uint64) bool {
		v := load8(s[at:]) ^ form
		return (v+top|v)&0x8080808080808080 != 0
	}
	from := 8
	if misfit(0, date, dateTop) {
		return false
	}
	if len(s) > 10 {
		if misfit(8, hour, hourTop) {
			return false
		}
		from = 16
	}
	for i := from; i < len(s); i++ {
		if form[i] == '0' && s[i]-'0' > 9 || form[i] != '0' && s[i] != form[i] {
			return false
		}
	}
	return true
}

// isoTime reads YYYY-MM-DD and YYYY-MM-DD HH:MM:SS, as the statistics have them.
// Planning compares a constant with some hundred of these; time.Parse with one
// layout after the other was a fifth of the time of planning a short query.
func isoTime(s string) (time.Time, bool) {
	if len(s) != 10 && len(s) != 19 {
		return time.Time{}, false
	}
	n, bad := [6]int{}, false
	number := func(at, end int) (v int) {
		for ; at < end; at++ {
			d := s[at] - '0'
			bad = bad || d > 9
			v = 10*v + int(d)
		}
		return v
	}
	n[0], n[1], n[2] = number(0, 4), number(5, 7), number(8, 10)
	bad = bad || s[4] != '-' || s[7] != '-'
	if len(s) == 19 {
		n[3], n[4], n[5] = number(11, 13), number(14, 16), number(17, 19)
		bad = bad || s[10] != ' ' || s[13] != ':' || s[16] != ':' || n[3] > 23 || n[4] > 59 || n[5] > 59
	}
	if bad || n[1] < 1 || n[1] > 12 {
		return time.Time{}, false
	}
	t := time.Date(n[0], time.Month(n[1]), n[2], n[3], n[4], n[5], 0, time.UTC)
	return t, t.Day() == n[2]
}

// padISODateLiteral zero-pads the month and day of an ISO `YYYY-M-D` date
// (optionally followed by a space and a time), so the fixed Go layouts above
// accept the spellings PG's date_in does: TPC-DS Q94 writes `'2002-5-01'`
// (M0141-S2b-17). Without it that literal failed to parse, the histogram
// lookup fell to a flat bucket fraction, and the `date + interval` fold
// (parseTemporalLiteral) declined, leaving the other bound unestimated too.
//
// Only the 4-digit-year dash form is normalized, the subset the executor's
// own parser (nodes.parseDateFields) takes the same way. Any other spelling
// is returned trimmed and unchanged, so it parses or fails exactly as before.
func padISODateLiteral(s string) string {
	s = strings.TrimSpace(s)
	datePart, rest := s, ""
	if i := strings.IndexByte(s, ' '); i >= 0 {
		datePart, rest = s[:i], s[i:]
	}
	f := strings.Split(datePart, "-")
	if len(f) != 3 || len(f[0]) != 4 || len(f[1]) < 1 || len(f[1]) > 2 || len(f[2]) < 1 || len(f[2]) > 2 {
		return s
	}
	for _, part := range f {
		for _, c := range part {
			if c < '0' || c > '9' {
				return s
			}
		}
	}
	if len(f[1]) == 1 {
		f[1] = "0" + f[1]
	}
	if len(f[2]) == 1 {
		f[2] = "0" + f[2]
	}
	return f[0] + "-" + f[1] + "-" + f[2] + rest
}

// isStringScalarType reports whether typeName is one of the
// character-string types `convert_to_scalar` handles
// (selfuncs.c:4637-4641: CHAROID, BPCHAROID, VARCHAROID, TEXTOID,
// NAMEOID). Network types (INETOID and kin) are EXPLICITLY OUT —
// deferred with the rest of B-03's network variants.
func isStringScalarType(typeName string) bool {
	switch typeName {
	case "text", "varchar", "char", "bpchar", "character varying", "name":
		return true
	}
	return false
}

// stringScalarRange derives `convert_string_to_scalar`'s digit
// range (rangelo, rangehi) from a histogram bucket's bounds: the
// smallest and largest byte seen in either bound, widened to the
// full A-Z / a-z / 0-9 run when the range touches it, and reset
// to the full ASCII set (' ' to 127) when the range spans fewer
// than 10 characters (selfuncs.c:4798-4846).
func stringScalarRange(lo, hi string) (rangelo, rangehi int) {
	lob, hib := []byte(lo), []byte(hi)
	if len(hib) > 0 {
		rangelo, rangehi = int(hib[0]), int(hib[0])
	}
	for _, b := range lob {
		if rangelo > int(b) {
			rangelo = int(b)
		}
		if rangehi < int(b) {
			rangehi = int(b)
		}
	}
	for _, b := range hib {
		if rangelo > int(b) {
			rangelo = int(b)
		}
		if rangehi < int(b) {
			rangehi = int(b)
		}
	}
	// If range includes any upper-case ASCII chars, make it include all.
	if rangelo <= 'Z' && rangehi >= 'A' {
		if rangelo > 'A' {
			rangelo = 'A'
		}
		if rangehi < 'Z' {
			rangehi = 'Z'
		}
	}
	// Ditto lower-case.
	if rangelo <= 'z' && rangehi >= 'a' {
		if rangelo > 'a' {
			rangelo = 'a'
		}
		if rangehi < 'z' {
			rangehi = 'z'
		}
	}
	// Ditto digits.
	if rangelo <= '9' && rangehi >= '0' {
		if rangelo > '0' {
			rangelo = '0'
		}
		if rangehi < '9' {
			rangehi = '9'
		}
	}
	// If range includes less than 10 chars, assume we have not got
	// enough data, and make it include the regular ASCII set.
	if rangehi-rangelo < 9 {
		rangelo = ' '
		rangehi = 127
	}
	return rangelo, rangehi
}

// stripStringCommonPrefix drops the common byte prefix shared by
// all three strings (selfuncs.c:4851-4856) — the "zoom in" that
// lets a narrow bucket (e.g. one area code's phone numbers) use
// the full scalar resolution.
func stripStringCommonPrefix(value, lo, hi string) (string, string, string) {
	vb, lob, hib := []byte(value), []byte(lo), []byte(hi)
	for len(lob) > 0 && len(hib) > 0 && len(vb) > 0 && lob[0] == hib[0] && lob[0] == vb[0] {
		vb, lob, hib = vb[1:], lob[1:], hib[1:]
	}
	return string(vb), string(lob), string(hib)
}

// convertOneStringToScalar ports `convert_one_string_to_scalar`
// (selfuncs.c:4866-4906): the first 12 bytes as a base-N
// fraction, where N is the range width + 1. Out-of-range bytes
// clamp to just outside the range; the empty string scales to 0.
func convertOneStringToScalar(s string, rangelo, rangehi int) float64 {
	b := []byte(s)
	if len(b) == 0 {
		return 0.0
	}
	if len(b) > 12 {
		b = b[:12]
	}
	base := float64(rangehi - rangelo + 1)
	num, denom := 0.0, base
	for _, c := range b {
		ch := int(c)
		if ch < rangelo {
			ch = rangelo - 1
		} else if ch > rangehi {
			ch = rangehi + 1
		}
		num += float64(ch-rangelo) / denom
		denom *= base
	}
	return num
}

// convertStringToScalar ports `convert_string_to_scalar`
// (postgres/src/backend/utils/adt/selfuncs.c:4787-4864) for one
// value: the adaptive digit range from `lo`/`hi`, the common
// prefix of all three stripped, then the base-N fraction. Byte
// semantics throughout (unsigned char in C; []byte here), so
// multibyte bytes order exactly as PG's C-locale path sees them.
func convertStringToScalar(value, lo, hi string) float64 {
	rangelo, rangehi := stringScalarRange(lo, hi)
	stripped, _, _ := stripStringCommonPrefix(value, lo, hi)
	return convertOneStringToScalar(stripped, rangelo, rangehi)
}

// convertStringBucketScales scales a bucket literal together with
// its bounds — the joint form `ineq_histogram_selectivity` needs
// (selfuncs.c:1230-1258): one range, one common-prefix strip
// shared by all three, so the literal and the bounds are measured
// on the same scale.
func convertStringBucketScales(lit, lo, hi string) (litN, loN, hiN float64) {
	rangelo, rangehi := stringScalarRange(lo, hi)
	strippedLit, strippedLo, strippedHi := stripStringCommonPrefix(lit, lo, hi)
	return convertOneStringToScalar(strippedLit, rangelo, rangehi),
		convertOneStringToScalar(strippedLo, rangelo, rangehi),
		convertOneStringToScalar(strippedHi, rangelo, rangehi)
}

// normalizeColumnConst recognises `col op const` and `const op col`
// for equality. Returns the column ref and the constant side; ok
// is false when the predicate isn't shaped that way.
func normalizeColumnConst(l, r Expr) (*ColumnRef, Expr, bool) {
	if cr, ok := l.(*ColumnRef); ok {
		if lit := literalOperand(r); lit != nil {
			return cr, lit, true
		}
	}
	if cr, ok := r.(*ColumnRef); ok {
		if lit := literalOperand(l); lit != nil {
			return cr, lit, true
		}
	}
	l, r = comparedOperand(l), comparedOperand(r)
	if cr, ok := l.(*ColumnRef); ok && isConstExpr(r) {
		return cr, r, true
	}
	if cr, ok := r.(*ColumnRef); ok && isConstExpr(l) {
		return cr, l, true
	}
	if cr, ok := l.(*ColumnRef); ok {
		if ic, isInt := integerCastLiteral(r); isInt {
			return cr, ic, true
		}
	}
	if cr, ok := r.(*ColumnRef); ok {
		if ic, isInt := integerCastLiteral(l); isInt {
			return cr, ic, true
		}
	}
	if cr, ok := l.(*ColumnRef); ok {
		if nc, isName := nameCastLiteral(r); isName {
			return cr, nc, true
		}
		if mc, isMoney := moneyCastLiteral(r); isMoney {
			return cr, mc, true
		}
	}
	if cr, ok := r.(*ColumnRef); ok {
		if nc, isName := nameCastLiteral(l); isName {
			return cr, nc, true
		}
		if mc, isMoney := moneyCastLiteral(l); isMoney {
			return cr, mc, true
		}
	}
	return nil, nil, false
}

// comparedOperand is a column or constant without the cast to the type in which
// it is compared: PG's cross-type operators read the statistics of the column.
func comparedOperand(e Expr) Expr {
	if c, ok := e.(*CastExpr); ok && commonTypeCanonical(c.TargetType) == "float8" {
		_, isNum := c.Operand.(*NumericConst)
		if _, isInt := c.Operand.(*IntegerConst); isInt || isNum {
			return c.Operand // 100.5::float8
		}
	}
	below := BelowComparedCast(e)
	if _, isCol := below.(*ColumnRef); isCol || isConstExpr(below) {
		return below
	}
	return e
}

// integerCastLiteral reads an explicit cast of an integer literal to an
// integer type — `3::int8`, `-3::int8` (-(3::int8)), `1::int2` — as the
// integer Const eval_const_expressions folds it to (M0148-0001c3a6 (i)), so
// the selectivity code reads statistics through it as PG does.
func integerCastLiteral(e Expr) (*IntegerConst, bool) {
	neg := false
	if u, ok := e.(*UnaryOp); ok && u.Op == parser.OpUnaryNeg {
		neg, e = true, u.Operand
	}
	c, ok := e.(*CastExpr)
	if !ok || !c.Explicit || c.Typmod != 0 {
		return nil, false
	}
	ic, isInt := c.Operand.(*IntegerConst)
	if !isInt {
		return nil, false
	}
	switch c.TargetType {
	case "int2", "smallint", "int4", "int", "integer", "int8", "bigint":
	default:
		return nil, false
	}
	v := ic.Value
	if neg {
		v = -v
	}
	wide := c.TargetType == "int8" || c.TargetType == "bigint"
	return &IntegerConst{pos: ic.pos, Value: v, Wide: wide}, true
}

// nameCastLiteral reads a string literal cast to name — the CastExpr the
// resolver wraps around the non-name side of a comparison with a name column
// (planner.go, M0097-0003), or an explicit 'x'::name — as the name Const
// eval_const_expressions folds it to: namein truncates to NAMEDATALEN-1 = 63
// bytes. Without it `relname = 'x'`-shaped quals missed the column's MCVs and
// histogram and were priced as column = expression (1/ndistinct).
// M0149-0001j.
func nameCastLiteral(e Expr) (*StringConst, bool) {
	c, ok := e.(*CastExpr)
	if !ok || c.Typmod != 0 || c.TargetType != "name" {
		return nil, false
	}
	sc, ok := c.Operand.(*StringConst)
	if !ok {
		return nil, false
	}
	v := sc.Value
	if len(v) > 63 {
		v = v[:63]
	}
	out := *sc
	out.Value = v
	return &out, true
}

// moneyCastLiteral reads a string literal cast to money (the resolver's
// coercion of a literal compared with a money column, or an explicit
// 'x'::money) as the money Const PG folds it to, rendered as cash_out text —
// the form money statistics are stamped in. M0149-0001k5.
func moneyCastLiteral(e Expr) (*StringConst, bool) {
	c, ok := e.(*CastExpr)
	if !ok || c.TargetType != "money" {
		return nil, false
	}
	sc, ok := c.Operand.(*StringConst)
	if !ok {
		return nil, false
	}
	v, err := cash.In(sc.Value)
	if err != nil {
		return nil, false
	}
	out := *sc
	out.Value = cash.Out(v)
	return &out, true
}

// literalOperand is e as the statistics are compared with it, if e is a literal of
// a type: its text, or the cast itself of an array.
func literalOperand(e Expr) Expr {
	if _, isArray := arrayCastLiteral(e); isArray {
		return e
	}
	if lit := typedLiteralText(e); lit != nil {
		return lit
	}
	if c, ok := e.(*CastExpr); ok && c.Explicit && c.Typmod == 0 && c.SourceType == UnknownTypeName {
		switch name := c.TargetType; { // the other types have constants of their own
		case slices.Contains([]string{"jsonb", "interval", "inet", "cidr", "macaddr", "macaddr8", "uuid", "bytea"}, name), catalog.IsBuiltinRangeType(name):
			if s, ok := c.Operand.(*StringConst); ok {
				return s
			}
		}
	}
	return nil
}

// normalizeColumnConstRange is the same shape recogniser as
// normalizeColumnConst, but it also reports whether the column
// was on the right (so callers can flip the operator).
func normalizeColumnConstRange(l, r Expr) (*ColumnRef, Expr, bool, bool) {
	if cr, ok := l.(*ColumnRef); ok {
		if lit := literalOperand(r); lit != nil {
			return cr, lit, false, true
		}
	}
	if cr, ok := r.(*ColumnRef); ok {
		if lit := literalOperand(l); lit != nil {
			return cr, lit, true, true
		}
	}
	l, r = comparedOperand(l), comparedOperand(r)
	if cr, ok := l.(*ColumnRef); ok && isConstExpr(r) {
		return cr, r, false, true
	}
	if cr, ok := r.(*ColumnRef); ok && isConstExpr(l) {
		return cr, l, true, true
	}
	if cr, ok := l.(*ColumnRef); ok {
		if ic, isInt := integerCastLiteral(r); isInt {
			return cr, ic, false, true
		}
	}
	if cr, ok := r.(*ColumnRef); ok {
		if ic, isInt := integerCastLiteral(l); isInt {
			return cr, ic, true, true
		}
	}
	if cr, ok := l.(*ColumnRef); ok {
		if nc, isName := nameCastLiteral(r); isName {
			return cr, nc, false, true
		}
		if mc, isMoney := moneyCastLiteral(r); isMoney {
			return cr, mc, false, true
		}
	}
	if cr, ok := r.(*ColumnRef); ok {
		if nc, isName := nameCastLiteral(l); isName {
			return cr, nc, true, true
		}
		if mc, isMoney := moneyCastLiteral(l); isMoney {
			return cr, mc, true, true
		}
	}
	return nil, nil, false, false
}

func swapInequalityOp(op parser.OpCode) parser.OpCode {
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

// isConstExpr reports whether e is a literal the planner can
// render through formatExprConstant for MCV / histogram lookup.
// ParamRef is intentionally excluded — bind values aren't known
// at plan time.
func isConstExpr(e Expr) bool {
	switch e.(type) {
	case *IntegerConst, *StringConst, *NumericConst, *BooleanConst, *TypedStringLit:
		return true
	}
	return false
}

// formatExprConstant renders a constant expression to the same
// canonical string ANALYZE used when stamping MCV.Value /
// Histogram entries. The match is byte-equal — no smart numeric
// canonicalisation is needed because both sides go through the
// executor's Datum.Format and the planner's formatter mirrors it.
func formatExprConstant(e Expr) (string, bool) {
	switch x := e.(type) {
	case *IntegerConst:
		return strconv.FormatInt(x.Value, 10), true
	case *StringConst:
		return x.Value, true
	case *NumericConst:
		return x.Value, true
	case *BooleanConst:
		if x.Value {
			return "t", true
		}
		return "f", true
	case *TypedStringLit:
		// Date / timestamp literals share the value byte-for-byte
		// with what ANALYZE stamps via Datum.Format for those
		// kinds — both render through Go's time formatting.
		return x.Value, true
	case *CastExpr:
		if s, ok := arrayCastLiteral(x); ok {
			return s.Value, true
		}
		// A literal of a type whose input function runs at execution, as uuid and
		// ranges: PostgreSQL has a Const.
		if s, ok := x.Operand.(*StringConst); ok && x.Typmod <= 0 {
			return s.Value, true
		}
	}
	return "", false
}

// columnStatsForChild walks the child plan tree to find a
// SeqScan whose Table.Stats describes the column at logical
// index `idx` (matches the executor's Output indexing). Returns
// nil when the column doesn't trace back to a base relation
// with stats — that's the unanalysed-table fallback.
// columnRawRowsForChild is columnStatsForChild's companion: the relation's RAW,
// unfiltered tuple count, which is the divisor the relative ndistinct form
// needs. Returns 0 when the column does not resolve to a base relation, which
// ResolvedNDistinct treats as "absolute form only". take2 P2-09.
func columnRawRowsForChild(idx int, child Node) float64 {
	if ref, ok := resolveBaseColumn(idx, child); ok {
		return ref.rawRows
	}
	return 0
}

func columnStatsForChild(idx int, child Node) *catalog.ColumnStats {
	// take2 P1-26: ONE arm list, not two.
	//
	// This used to be a second full walker over the plan tree, duplicating
	// resolveBaseColumn's arms — and its own comment recorded the rule it was
	// breaking: "kept in step with columnNDistinctForChild's arm list
	// (hard-won rule: sibling paths change together)". Keeping two walkers in
	// step by hand is what the sibling-paths rule exists to prevent, and the
	// pair had already drifted: this one had NO *IndexScan arm, so a column
	// reached through an index-probed leaf resolved to no statistics at all
	// and every clause over it fell to a default selectivity, while the
	// ndistinct twin resolved it fine.
	//
	// Delegating gives the index-probed leaf MCV and histogram access and
	// makes future drift impossible rather than merely discouraged.
	return columnStatsForChildBase(idx, child)
}

// selectivityEstimate carries a clause's selectivity together
// with a `reliable` flag that distinguishes stat-driven results
// from generic fallbacks. (M0077-0002 / Slice B per design 02
// §2.) Used by `estimateBaseRelInfo` so a relation's filtered
// row count is only updated from the scaled value when the
// estimate is trustworthy.
type selectivityEstimate struct {
	value    float64
	reliable bool
}

// clauseSelectivityWithSource is the reliability-tracking twin
// of `clauseSelectivity`. It returns the same numeric estimate
// but also reports whether real column stats drove the result.
// AND/OR composition is reliable iff both children are; UnaryOp
// NOT inherits its operand's flag. Equality and range fallbacks
// (`defaultEqSelectivity`, `defaultIneqSelectivity`) and the
// generic `defaultGenericSelectivity` are reported as
// reliable=false. BooleanConst is exact (reliable=true).
// KNOWN DIVERGENCE (rowest A1): the plain twin pairs range bands
// (`x>=a AND x<=b` via conjunctionSelectivity, incl. the
// null-fraction add-back) while this twin's AND arm multiplies
// pairwise. Same Filter can estimate two ways, differing by up to
// the null fraction on paired bands. Pre-existing gap (pairing
// predates A1); porting the band formula here is filed follow-up
// work, not part of A1.
//
// R36: `baseRelInfo.filteredRows` NO LONGER READS THIS FLAG.
// Baserel sizing now multiplies unconditionally, as
// `set_baserel_size_estimates` does, and it consumes the plain
// `clauseSelectivity` twin rather than this one precisely
// BECAUSE of the pairing divergence noted just above: on a
// histogram-less `x>=a AND x<b` band this twin returns
// 1/3 x 1/3 = 0.111 where PG's punt rule gives
// DEFAULT_RANGE_INEQ_SEL = 0.005. Formerly:
// Slice B used this to gate updates to
// `baseRelInfo.filteredRows`: when reliability is false, the
// row count keeps its pre-filter value rather than picking up
// arbitrary fallback constants that the cost model would then
// over-trust.
func clauseSelectivityWithSource(expr Expr, child Node) selectivityEstimate {
	if expr == nil {
		return selectivityEstimate{value: 1.0, reliable: true}
	}
	expr, child = bindExprKeys(expr, child)
	switch e := expr.(type) {
	case *FuncCall:
		if est, ok := textCallSelectivity(e, child); ok {
			return est
		}
		if sel, ok := operatorSelectivity(e, child); ok {
			return selectivityEstimate{value: sel}
		}
	case *BinaryOp:
		// Same row-constructor check as clauseSelectivity above, through
		// the reliability-tracking estimators.
		if est, ok := rowCompareSelectivityWithSource(e.Op, e.Left, e.Right, child); ok {
			return est
		}
		switch e.Op {
		case parser.OpAnd:
			// B-05b: extended statistics over the flattened conjuncts
			// first (clauselist_selectivity_ext order), with the
			// reliability-tracking twin pricing consumed clauses.
			// Empty registry => ext value 1.0, reliable, nothing
			// marked: identical to the old pairwise product.
			conjuncts := splitConjuncts(e, nil)
			ext, extEstimated := statextClauselistSelectivityWithSource(conjuncts, child)
			v, rel := ext.value, ext.reliable
			for i, c := range conjuncts {
				if extEstimated[i] {
					continue
				}
				sub := clauseSelectivityWithSource(c, child)
				v *= sub.value
				rel = rel && sub.reliable
			}
			return selectivityEstimate{value: v, reliable: rel}
		case parser.OpOr:
			a := clauseSelectivityWithSource(e.Left, child)
			b := clauseSelectivityWithSource(e.Right, child)
			return selectivityEstimate{value: a.value + b.value - a.value*b.value, reliable: a.reliable && b.reliable}
		case parser.OpEq:
			return eqOpSelectivityWithSource(e.Left, e.Right, child)
		case parser.OpNe:
			eq := eqOpSelectivityWithSource(e.Left, e.Right, child)
			return selectivityEstimate{value: clampProbability(1 - eq.value - comparedNullFraction(e.Left, e.Right, child)), reliable: eq.reliable}
		case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
			est := rangeOpSelectivityWithSource(e.Op, e.Left, e.Right, child)
			if e.counted && est.reliable {
				est.value = countedOpSelectivity(e, child)
			}
			return est
		case parser.OpLike, parser.OpILike, parser.OpNotLike, parser.OpNotILike,
			parser.OpRegexMatch, parser.OpRegexIMatch, parser.OpRegexNoMatch, parser.OpRegexINoMatch:
			return patternClauseSelectivity(e.Op, e.Left, e.Right, e.Collation, child)
		}
	case *IsBoolExpr:
		if v, ok := boolTestSelectivityInner(e, child); ok {
			return selectivityEstimate{value: v, reliable: true}
		}
		return selectivityEstimate{value: defaultGenericSelectivity, reliable: false}
	case *UnaryOp:
		if e.Op == parser.OpNot {
			sub := clauseSelectivityWithSource(e.Operand, child)
			return selectivityEstimate{value: 1 - sub.value, reliable: sub.reliable}
		}
	case *ExistsExpr:
		return selectivityEstimate{value: subPlanClauseSelectivity, reliable: false}
	case *InExpr:
		if e.Plan != nil {
			return selectivityEstimate{value: subPlanClauseSelectivity, reliable: false}
		}
		if len(e.List) == 0 {
			return selectivityEstimate{value: defaultGenericSelectivity, reliable: false}
		}
		e = notInAsAll(e)
		cr, ok := BelowComparedCast(e.Operand).(*ColumnRef)
		if !ok {
			// M0145-0008g: scalararraysel over an expression operand — the
			// same estimate the plain arm returns (sibling twins agree).
			// Unreliable: with no expression statistics PG's own answer is
			// get_variable_numdistinct's default (isdefault).
			sel := inListExprSelectivity(e, child)
			if e.Negated {
				sel = 1 - sel
			}
			return selectivityEstimate{value: sel, reliable: false}
		}
		stats := columnStatsForChild(cr.Index, child)
		// A unique key column is priced from the catalog alone (the isunique
		// branch inListElementSelectivity applies), so it is reliable
		// without statistics, as eqOpSelectivityWithSource treats it.
		if _, unique := uniqueColumnTuples(cr.Index, child); stats == nil && !unique {
			return selectivityEstimate{value: defaultGenericSelectivity, reliable: false}
		}
		sel := inListSelectivity(e, cr, stats, columnRawRowsForChild(cr.Index, child), child)
		if e.Negated {
			return selectivityEstimate{value: 1 - sel, reliable: true}
		}
		return selectivityEstimate{value: sel, reliable: true}
	case *BooleanConst:
		if e.Value {
			return selectivityEstimate{value: 1.0, reliable: true}
		}
		return selectivityEstimate{value: 0.0, reliable: true}
	}
	return selectivityEstimate{value: defaultGenericSelectivity, reliable: false}
}

// eqOpSelectivityWithSource is the reliability-tracking twin of
// `eqOpSelectivity`. Reliable iff a `column = const` shape is
// matched AND the column has stats.
func eqOpSelectivityWithSource(left, right Expr, child Node) selectivityEstimate {
	left, right = comparedOperand(left), comparedOperand(right)
	// The isunique branch, as in eqOpSelectivity (sibling twins must agree);
	// catalog-proven, so reliable.
	if sel, ok := uniqueEqSelectivity(left, right, child); ok {
		return selectivityEstimate{value: sel, reliable: true}
	}
	col, val, ok := normalizeColumnConst(left, right)
	if !ok {
		// Same delegation as eqOpSelectivity above; reliable iff the
		// column resolves against statistics.
		if bothOfOneRelation(left, right, child) {
			return selectivityEstimate{value: defaultEqSelectivity, reliable: false}
		}
		if cr, isCol := left.(*ColumnRef); isCol {
			if stats := columnStatsForChild(cr.Index, child); stats != nil {
				return selectivityEstimate{value: varEqNonConstSelectivity(stats, columnRawRowsForChild(cr.Index, child)), reliable: true}
			}
		} else if cr, isCol := right.(*ColumnRef); isCol {
			if stats := columnStatsForChild(cr.Index, child); stats != nil {
				return selectivityEstimate{value: varEqNonConstSelectivity(stats, columnRawRowsForChild(cr.Index, child)), reliable: true}
			}
		}
		return selectivityEstimate{value: defaultEqSelectivity, reliable: false}
	}
	stats := columnStatsForChild(col.Index, child)
	if stats == nil {
		return selectivityEstimate{value: defaultEqSelectivity, reliable: false}
	}
	return selectivityEstimate{value: eqSelectivityForColumn(stats, val, columnRawRowsForChild(col.Index, child), statTypeName(col.Type)), reliable: true}
}

// rangeOpSelectivityWithSource is the reliability-tracking twin
// of `rangeOpSelectivity`. Reliable iff a `column <op> const`
// shape is matched AND the column has a usable histogram.
// Generic fallback (no histogram, ≥2 entries required) reports
// reliable=false so `baseRelInfo.filteredRows` falls back to the
// pre-filter row count.
func rangeOpSelectivityWithSource(op parser.OpCode, left, right Expr, child Node) selectivityEstimate {
	col, _, _, ok := normalizeColumnConstRange(left, right)
	if !ok {
		return selectivityEstimate{value: defaultIneqSelectivity, reliable: false}
	}
	stats := columnStatsForChild(col.Index, child)
	if stats == nil || len(stats.Histogram) < 2 {
		return selectivityEstimate{value: defaultIneqSelectivity, reliable: false}
	}
	// Histogram present → trust rangeOpSelectivity's interpolation.
	val := rangeOpSelectivity(op, left, right, child)
	return selectivityEstimate{value: val, reliable: true}
}

// defaultUnkSel / defaultNotUnkSel are PG's DEFAULT_UNK_SEL and
// DEFAULT_NOT_UNK_SEL (postgres/src/include/utils/selfuncs.h:55-56), used when
// no statistics are available for the column under test.
const (
	defaultUnkSel    = 0.005
	defaultNotUnkSel = 1.0 - defaultUnkSel
)

// boolTestSelectivity estimates `x IS [NOT] TRUE/FALSE/UNKNOWN` from the
// column's statistics, mirroring booltestsel
// (postgres/src/backend/utils/adt/selfuncs.c:1545).
//
// A boolean column has at most two distinct values, so MCV[0] plus the null
// fraction determines everything: when MCV[0] is TRUE its frequency is the
// TRUE mass, otherwise the TRUE mass is 1 - freq(MCV[0]) - nullfrac, and the
// FALSE mass is whatever remains. Without MCV data the null fraction still
// answers UNKNOWN, and TRUE/FALSE split the non-null mass 50/50.
//
// With NO statistics (or a non-column operand) it follows PG's rule: IS
// [NOT] UNKNOWN take DEFAULT_UNK_SEL / DEFAULT_NOT_UNK_SEL, IS TRUE / IS NOT
// FALSE recurse into the argument's clause selectivity (boolvarsel's 0.5 for
// a bare column, M0148-0001c3a5 (d)), IS FALSE / IS NOT TRUE its
// complement. An MCV[0] whose rendered form is not recognisably boolean
// falls through to the no-MCV rule.
func boolTestSelectivity(e *IsBoolExpr, child Node) float64 {
	est, _ := boolTestSelectivityInner(e, child)
	return est
}

// boolTestKind maps the test flags onto PG's BoolTestType vocabulary.
func boolTestKind(e *IsBoolExpr) string {
	switch {
	case e.TestTrue && !e.TestFalse && !e.Negated:
		return "true"
	case e.TestTrue && !e.TestFalse && e.Negated:
		return "nottrue"
	case !e.TestTrue && e.TestFalse && !e.Negated:
		return "false"
	case !e.TestTrue && e.TestFalse && e.Negated:
		return "notfalse"
	case !e.TestTrue && !e.TestFalse && !e.Negated:
		return "unknown"
	default:
		return "notunknown"
	}
}

// isTrueMCVValue / isFalseMCVValue recognise a boolean MCV entry's
// rendered form. MCV values compare by rendered text throughout the
// estimator (take2 P1-15), so the match is textual: the full words in any
// case plus the single-letter/numeral abbreviations datasets use.
func isTrueMCVValue(v string) bool {
	switch strings.ToLower(v) {
	case "true", "t", "1":
		return true
	}
	return false
}

func isFalseMCVValue(v string) bool {
	switch strings.ToLower(v) {
	case "false", "f", "0":
		return true
	}
	return false
}

func boolTestSelectivityInner(e *IsBoolExpr, child Node) (float64, bool) {
	cr, ok := BelowComparedCast(e.Operand).(*ColumnRef)
	var cs *catalog.ColumnStats
	if ok {
		cs = columnStatsForChild(cr.Index, child)
	}
	if cs == nil {
		// booltestsel without statistics (M0148-0001c3a5 (d)): IS
		// [NOT] UNKNOWN take the fixed defaults; IS TRUE / IS NOT FALSE
		// are the argument's own clause selectivity (boolvarsel's 0.5 for a
		// bare column), IS FALSE / IS NOT TRUE its complement.
		switch boolTestKind(e) {
		// A default, not a statistic: reported unreliable.
		case "unknown":
			return defaultUnknownSel, false
		case "notunknown":
			return 1 - defaultUnknownSel, false
		case "true", "notfalse":
			return clampProbability(clauseSelectivity(e.Operand, child)), false
		default:
			return clampProbability(1 - clauseSelectivity(e.Operand, child)), false
		}
	}
	freqNull := cs.NullFrac
	if freqNull < 0 {
		freqNull = 0
	}
	if freqNull > 1 {
		freqNull = 1
	}
	// MCV[0] decides the split when it is recognisably boolean; anything
	// else (including no MCV at all) uses the nullfrac-adjusted 50/50.
	freqTrue, freqFalse := -1.0, -1.0
	if len(cs.MCV) > 0 {
		if isTrueMCVValue(cs.MCV[0].Value) {
			freqTrue = cs.MCV[0].Frequency
		} else if isFalseMCVValue(cs.MCV[0].Value) {
			freqTrue = 1.0 - cs.MCV[0].Frequency - freqNull
		}
	}
	if freqTrue >= 0 {
		freqFalse = 1.0 - freqTrue - freqNull
	}
	var sel float64
	switch boolTestKind(e) {
	case "unknown":
		sel = freqNull
	case "notunknown":
		sel = 1.0 - freqNull
	case "true":
		if freqTrue >= 0 {
			sel = freqTrue
		} else {
			sel = (1.0 - freqNull) / 2.0
		}
	case "false":
		if freqTrue >= 0 {
			sel = freqFalse
		} else {
			sel = (1.0 - freqNull) / 2.0
		}
	case "nottrue":
		if freqTrue >= 0 {
			sel = 1.0 - freqTrue
		} else {
			sel = (freqNull + 1.0) / 2.0
		}
	case "notfalse":
		if freqTrue >= 0 {
			sel = 1.0 - freqFalse
		} else {
			sel = (freqNull + 1.0) / 2.0
		}
	}
	return clampProbability(sel), true
}

// nullTestSelectivity estimates `x IS NULL` / `x IS NOT NULL` from the column's
// recorded null fraction, mirroring nulltestsel.
//
// PG reads stats->stanullfrac and returns it directly for IS_NULL, or
// 1 - stanullfrac for IS NOT NULL; with no statistics it falls back to
// DEFAULT_UNK_SEL / DEFAULT_NOT_UNK_SEL.
func nullTestSelectivity(e *IsNullExpr, child Node) float64 {
	cr, ok := BelowComparedCast(e.Operand).(*ColumnRef)
	if !ok {
		// Not a bare column — PG's nulltestsel handles only Var and Const
		// operands and defaults for anything else.
		if e.Negated {
			return defaultNotUnkSel
		}
		return defaultUnkSel
	}
	cs := columnStatsForChild(cr.Index, child)
	if cs == nil {
		if e.Negated {
			return defaultNotUnkSel
		}
		return defaultUnkSel
	}
	freqNull := cs.NullFrac
	if freqNull < 0 {
		freqNull = 0
	}
	if freqNull > 1 {
		freqNull = 1
	}
	if e.Negated {
		return 1.0 - freqNull
	}
	return freqNull
}

// defaultUnknownSel is DEFAULT_UNK_SEL (selfuncs.h): `x IS UNKNOWN` without
// statistics.
const defaultUnknownSel = 0.005

// boolVarSelectivity is boolvarsel (selfuncs.c): with statistics a boolean
// column V is V = true (var_eq_const, the TRUE mass booltestsel's IS TRUE
// reads off the MCV / null fraction); without them the default is 0.5.
func boolVarSelectivity(cr *ColumnRef, child Node) float64 {
	if columnStatsForChild(cr.Index, child) == nil {
		return 0.5
	}
	sel, _ := boolTestSelectivityInner(&IsBoolExpr{pos: cr.pos, Operand: cr, TestTrue: true}, child)
	return sel
}

