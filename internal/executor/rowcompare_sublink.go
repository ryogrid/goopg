package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// evalRowCompareSublink evaluates `(a, b, …) OP (SELECT x, y, …)`, PG's
// ROWCOMPARE_SUBLINK. PG plans it as a SubPlan whose testexpr compares the
// row constructor with the sub-SELECT's output Params column by column
// (make_subplan / convert_testexpr, subselect.c), and ExecScanSubPlan
// (nodeSubplan.c) runs it: no row makes the result NULL, a second row is
// error 21000, and otherwise the testexpr — the row comparison PG's
// make_row_comparison_op builds — decides. So `=` is the AND and `<>` the OR
// of the element results, and the ordering operators let the first unequal
// pair decide. P0-E16.
func evalRowCompareSublink(op parser.OpCode, leftElems []optimizer.Expr, sq *optimizer.SubqueryExpr, slot SlotView, ctx *Context) (Datum, error) {
	right, found, err := evalRowSublinkRow(sq, slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if !found {
		return NullDatum, nil
	}
	left := make([]Datum, len(leftElems))
	for i, e := range leftElems {
		if left[i], err = evalExprSlot(e, slot, ctx); err != nil {
			return Datum{}, err
		}
	}
	out := sq.Plan.Output()
	return compareRowValues(ctx, op, left, right, func(i int) (Datum, Datum) {
		var rbp int64
		if i < len(out) && bpcharCatalogType(out[i].Type) {
			rbp = 1
		}
		return comparisonOperandsAsBpchar(parser.OpEq, left[i], right[i],
			declaredBpcharTypmod(leftElems[i]), rbp, isUnknownOperand(leftElems[i]), false)
	}, leftElems, recordPairs(ctx, leftElems, sq.Plan))
}

// compareRowValues compares two rows column by column: `=` is the AND and `<>`
// the OR of the results, and with an ordering operator the first unequal pair
// decides. pair gives the operands of a pair without a NULL, records (nil for none)
// compares those that are records.
func compareRowValues(ctx *Context, op parser.OpCode, left, right []Datum, pair func(int) (Datum, Datum), leftElems []optimizer.Expr, records []*recordComparer) (Datum, error) {
	sawNull := false
	for i := 0; i < min(len(left), len(right)); i++ {
		if left[i].IsNull() || right[i].IsNull() {
			if op == parser.OpEq || op == parser.OpNe {
				sawNull = true
				continue
			}
			return NullDatum, nil
		}
		lDat, rDat := pair(i)
		// PG resolves each pair to one operator, so a character-string left
		// element makes the pair a string comparison.
		var cmp int
		var err error
		if i < len(records) && records[i] != nil {
			cmp, err = records[i].compare(lDat, rDat, op == parser.OpEq || op == parser.OpNe)
		} else {
			if t, ok := keyImageType(leftElems[i], nil); ok {
				lDat, rDat = keyImage(ctx, t, lDat), keyImage(ctx, t, rDat)
			}
			cmp, err = compareDatumPlain(lDat, rDat, 0, textShapeAmbiguous(lDat, rDat) &&
				exprIsCharacterString(leftElems[i]))
		}
		if err != nil {
			return Datum{}, err
		}
		if cmp < 0 {
			return NewBoolDatum(op == parser.OpLt || op == parser.OpLe || op == parser.OpNe), nil
		} else if cmp > 0 {
			return NewBoolDatum(op == parser.OpGt || op == parser.OpGe || op == parser.OpNe), nil
		}
	}
	if sawNull {
		return NullDatum, nil
	}
	return NewBoolDatum(op == parser.OpEq || op == parser.OpLe || op == parser.OpGe), nil
}

// evalRowSublinkRow runs a ROWCOMPARE sublink's sub-SELECT for the current
// outer row and returns its one row (found=false when it returned none). It
// is evalSubquery's row twin: the same PARAM_EXEC binding for a lowered
// correlated sublink, the same outer-row push otherwise, and the same result
// cache, holding the whole row (an empty slice for "no row").
func evalRowSublinkRow(x *optimizer.SubqueryExpr, slot SlotView, ctx *Context) ([]Datum, bool, error) {
	if ctx.Ctx != nil {
		if err := ctx.Ctx.Err(); err != nil {
			return nil, false, statementCanceled(err)
		}
	}
	lowered := len(x.ParParam) > 0
	var cacheKey string
	if lowered {
		k, err := bindSubPlanParams(x, x.ParParam, x.Args, slot, ctx)
		if err != nil {
			return nil, false, err
		}
		cacheKey = k
	}
	stat := ctx.subPlanStat(x)
	stat.Calls++
	switch {
	case lowered:
	case x.IsNonCorrelated:
		cacheKey = ctx.scopedSublinkKey(stat, x.Plan, nonCorrelatedCacheKey(x, x.Plan))
	default:
		cacheKey = ctx.scopedSublinkKey(stat, x.Plan, fmt.Sprintf("%p|%s", x, outerRowKey(slot)))
	}
	cacheable := x.IsNonCorrelated || subPlanResultCacheable(ctx, x, x.Plan)
	scoped := !lowered
	if cacheable {
		if cached, ok := ctx.subqCacheGet(cacheKey, scoped); ok {
			stat.CacheHits++
			return cached, len(cached) > 0, nil
		}
	}
	stat.CacheMisses++
	vals, err := rowSublinkReadRow(x, slot, ctx, lowered)
	if err != nil {
		return nil, false, err
	}
	if cacheable {
		ctx.subqCachePut(cacheKey, scoped, vals)
	}
	return vals, len(vals) > 0, nil
}

// rowSublinkReadRow executes the sub-SELECT and reads at most one row, with
// the outer row pushed for an unlowered correlated sublink.
func rowSublinkReadRow(x *optimizer.SubqueryExpr, slot SlotView, ctx *Context, lowered bool) ([]Datum, error) {
	if !lowered {
		defer ctx.pushOuterRow(slot, x.OuterRowPad)()
	}
	defer enterSublinkCTEWindow(ctx, !x.IsNonCorrelated)()
	op, done, err := acquireSubPlanOp(ctx, x, x.Plan)
	if err != nil {
		return nil, err
	}
	defer done()
	res, err := op.Next()
	if err == EOF {
		return []Datum{}, nil
	}
	if err != nil {
		return nil, err
	}
	src := slotRow(res)
	width := optimizer.RowCompareSublinkWidth(x)
	if width > len(src) {
		width = len(src)
	}
	vals := make([]Datum, width)
	for i := 0; i < width; i++ {
		vals[i] = ownComputedValue(src[i])
	}
	if _, err := op.Next(); err != EOF {
		if err == nil {
			return nil, &ExecError{Code: "21000", Message: "more than one row returned by a subquery used as an expression"}
		}
		return nil, err
	}
	return vals, nil
}

// formatRowCompareSublink deparses `(a, b) OP (SELECT x, y …)` the way PG's
// EXPLAIN prints a ROWCOMPARE sublink. The plan's test expression compares
// each row element with the sub-SELECT's output Param `(SubPlan N).colI`
// (make_subplan's testexpr, subselect.c), built by make_row_comparison_op
// (parse_expr.c): `=` is an AND of the element `=`s, `<>` an OR of the
// element `<>`s, an ordering operator a RowCompareExpr `ROW(…) < ROW(…)`,
// and a one-element row a plain operator. A correlated SubPlan prints its
// test expression inside parentheses (ruleutils.c get_rule_expr, T_SubPlan);
// an InitPlan's Params are substituted into the qual itself. P0-E16.
func formatRowCompareSublink(x *optimizer.BinaryOp, reg *subPlanReg, qualify bool) (string, bool) {
	sq, ok := x.Right.(*optimizer.SubqueryExpr)
	if !ok || !sq.RowCompare {
		return "", false
	}
	elems, ok := rowConstructor(x.Left)
	if !ok || len(elems) == 0 {
		return "", false
	}
	name := subPlanName(reg, sq, sq.Plan)
	initPlan := (sq.IsNonCorrelated || sq.ParamInitPlan) && strings.HasPrefix(name, "InitPlan")
	op := x.Op.String()
	lefts := make([]string, len(elems))
	cols := make([]string, len(elems))
	for i, e := range elems {
		lefts[i] = formatExprQual(e, reg, qualify)
		cols[i] = fmt.Sprintf("(%s).col%d", name, i+1)
	}
	var test string
	switch {
	case len(elems) == 1:
		test = "(" + lefts[0] + " " + op + " " + cols[0] + ")"
	case x.Op == parser.OpEq || x.Op == parser.OpNe:
		join := " AND "
		if x.Op == parser.OpNe {
			join = " OR "
		}
		parts := make([]string, len(elems))
		for i := range elems {
			parts[i] = "(" + lefts[i] + " " + op + " " + cols[i] + ")"
		}
		test = "(" + strings.Join(parts, join) + ")"
	default:
		test = "(ROW(" + strings.Join(lefts, ", ") + ") " + op + " ROW(" + strings.Join(cols, ", ") + "))"
	}
	if !initPlan {
		test = "(" + test + ")"
	}
	return test, true
}
