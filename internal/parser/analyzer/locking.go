package analyzer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// CheckSelectLocking refuses a locking clause over a query level whose rows are
// not rows of its tables. The planner calls it for the levels that inherit a
// clause: subqueries and views.
func CheckSelectLocking(s *parser.SelectStmt, strength parser.LockStrength, cat catalog.Catalog) error {
	refuse := func(what string) error {
		return analyzeError(0, "0A000", fmt.Sprintf("%s is not allowed with %s", strength, what))
	}
	has := func(match func(*parser.FuncCall) bool) bool {
		return slices.ContainsFunc(s.Targets, func(t parser.ResTarget) bool { return exprHasCall(t.Expr, match) }) ||
			slices.ContainsFunc(s.OrderBy, func(o parser.SortBy) bool { return exprHasCall(o.Expr, match) })
	}
	switch {
	case s.SetOp != nil:
		return refuse("UNION/INTERSECT/EXCEPT")
	case s.SetOpOperand != nil:
		return CheckSelectLocking(s.SetOpOperand, strength, cat)
	case s.Distinct || len(s.DistinctOn) > 0:
		return refuse("DISTINCT clause")
	case len(s.GroupBy) > 0 || s.GroupingSets != nil:
		return refuse("GROUP BY clause")
	case s.Having != nil:
		return refuse("HAVING clause")
	case has(func(fc *parser.FuncCall) bool { return isAggregateCall(fc, cat) }):
		return refuse("aggregate functions")
	case has(func(fc *parser.FuncCall) bool { return fc.Over != nil }):
		return refuse("window functions")
	case has(func(fc *parser.FuncCall) bool { return alwaysSRFCall(fc, cat) }):
		return refuse("set-returning functions in the target list")
	}
	return nil
}

func isAggregateCall(fc *parser.FuncCall, cat catalog.Catalog) bool {
	if fc.Over != nil {
		return false
	}
	switch strings.ToLower(fc.Name.Name) {
	case "rank", "dense_rank", "cume_dist", "percent_rank":
		return len(fc.WithinGroup) > 0
	}
	if isAnalyzerAggregateName(fc.Name.Name) {
		return true
	}
	if cat == nil {
		return false
	}
	return len(cat.UserAggregatesNamed(fc.Name)) > 0
}

// isAnalyzerAggregateName mirrors planner.isAggregateFunc's set of names.
func isAnalyzerAggregateName(name string) bool {
	switch strings.ToLower(name) {
	case "count", "sum", "avg", "min", "max",
		"var_pop", "var_samp", "variance", "stddev_pop", "stddev_samp", "stddev",
		"corr", "covar_pop", "covar_samp",
		"regr_count", "regr_sxx", "regr_syy", "regr_sxy",
		"regr_avgx", "regr_avgy", "regr_r2", "regr_slope", "regr_intercept",
		"bool_and", "bool_or", "every",
		"bit_and", "bit_or", "bit_xor",
		"string_agg", "array_agg", "json_agg", "jsonb_agg",
		"json_agg_strict", "jsonb_agg_strict",
		"json_object_agg", "json_object_agg_strict", "json_object_agg_unique", "json_object_agg_unique_strict",
		"jsonb_object_agg", "jsonb_object_agg_strict", "jsonb_object_agg_unique", "jsonb_object_agg_unique_strict",
		"xmlagg", "any_value", "range_agg", "range_intersect_agg",
		"percentile_cont", "percentile_disc", "mode",
		"rank", "dense_rank", "cume_dist", "percent_rank":
		return true
	}
	return false
}

// analyzeLockingClauses is transformLockingClause for the query level s. What
// the clauses cover inside its subqueries and views is checked when those are
// planned.
func analyzeLockingClauses(s *parser.SelectStmt, ctx *scope) error {
	if len(s.ValuesRows) > 0 {
		return analyzeError(0, "0A000", s.Locking[0].Strength.String()+" cannot be applied to VALUES")
	}
	for _, lc := range s.Locking {
		if err := CheckSelectLocking(s, lc.Strength, ctx.cat); err != nil {
			return err
		}
		if len(lc.Targets) == 0 {
			if err := checkLockedItems(s, nil, lc.Strength, ctx.cat); err != nil {
				return err
			}
		}
		for i := range lc.Targets {
			name := lc.Target(i)
			if name.Schema != "" {
				return analyzeError(name.Pos(), "42601", lc.Strength.String()+" must specify unqualified relation names")
			}
			kind, ok := lockedKind(name.Name, s.FromExprs, ctx)
			if !ok && slices.ContainsFunc(ctx.named(), func(r scopeRel) bool { return r.qualifiedOnly && r.alias == name.Name }) {
				kind, ok = "a join", true // JOIN ... USING (...) AS name
			}
			if !ok {
				return analyzeError(name.Pos(), "42P01",
					fmt.Sprintf("relation %q in %s clause not found in FROM clause", name.Name, lc.Strength))
			}
			if kind != "" {
				return analyzeError(name.Pos(), "0A000", fmt.Sprintf("%s cannot be applied to %s", lc.Strength, kind))
			}
			if err := checkLockedItems(s, &name.Name, lc.Strength, ctx.cat); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkLockedItems applies a locking clause to the subqueries in FROM, or to the
// one called only.
func checkLockedItems(s *parser.SelectStmt, only *string, strength parser.LockStrength, cat catalog.Catalog) error {
	for _, rv := range s.From {
		sub := rv.Subquery
		if sub == nil {
			continue
		}
		if !rv.InParentheses() {
			if only != nil && rv.Alias != *only {
				continue
			}
			if err := CheckSelectLocking(sub, strength, cat); err != nil {
				return err
			}
			for sub.SetOpOperand != nil && sub.SetOp == nil {
				sub = sub.SetOpOperand
			}
		}
		in := only
		if !rv.InParentheses() {
			in = nil
		}
		if err := checkLockedItems(sub, in, strength, cat); err != nil {
			return err
		}
	}
	return nil
}

// lockedKind finds the FROM item called name. kind is what it is, if its rows
// cannot be locked.
func lockedKind(name string, from []parser.FromExpr, ctx *scope) (kind string, ok bool) {
	visit := func(rv parser.RangeVar) bool {
		visible := rv.Alias
		switch {
		case rv.GroupedJoinUnaliased:
			visible = ""
		case visible == "" && rv.TableFunc != nil:
			visible = rv.TableFunc.Name
		case visible == "":
			visible = rv.Name
		}
		if visible != "" && visible == name {
			ok = true
			switch {
			case rv.InParentheses():
				kind = "a join"
			case rv.TableFunc != nil:
				kind = "a function"
			case rv.Subquery == nil && rv.Schema == "" && ctx.cte(rv.Name) != nil:
				kind = "a WITH query"
			case rv.Subquery == nil && rv.Schema == "" && namedStore(ctx.cat, rv.Name) != nil:
				kind = "a named tuplestore"
			}
			return true
		}
		if rv.InParentheses() {
			kind, ok = lockedKind(name, rv.Subquery.FromExprs, ctx)
		}
		return ok
	}
	for _, fe := range from {
		if visit(fe.Base) {
			return kind, true
		}
		for _, j := range fe.Joins {
			if visit(j.Right) {
				return kind, true
			}
		}
	}
	return "", false
}
