package parser

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// RewriteSearchCycle turns the SEARCH / CYCLE clauses of the CTEs of w into
// extra columns of their queries, as rewriteSearchCycle.c does, after the
// checks of parse_cte.c (analyzeCTE). For
//
//	WITH RECURSIVE r (c1, c2) AS (q1 UNION [ALL] SELECT trosl FROM r ...)
//	  SEARCH DEPTH FIRST BY c1 SET sqc  CYCLE c1 SET cmc TO v DEFAULT d USING cpa
//
// the query becomes
//
//	SELECT c1, c2, ARRAY[ROW(c1)], d, ARRAY[ROW(c1)]
//	  FROM (q1) "*TLOCRN*" (c1, c2)
//	UNION [ALL]
//	SELECT c1, c2, sqc || ARRAY[ROW(c1)],
//	       CASE WHEN ROW(c1) = ANY (cpa) THEN v ELSE d END, cpa || ARRAY[ROW(c1)]
//	  FROM (SELECT trosl, r.sqc, r.cmc, r.cpa FROM r ...) "*TROCRN*" (c1, c2, sqc, cmc, cpa)
//	 WHERE cmc <> v
//
// and its column list gains sqc, cmc and cpa. BREADTH FIRST keeps
// ROW(depth, c1) instead, the depth counted as (sqc).f1 + 1. M0150-0165.
func RewriteSearchCycle(w *WithClause) *SyntaxError {
	if w == nil {
		return nil
	}
	for _, cte := range w.CTEs {
		if cte == nil || cte.Search == nil && cte.Cycle == nil {
			continue
		}
		if err := rewriteSearchCycleCTE(cte, w.Recursive); err != nil {
			return err
		}
	}
	return nil
}

func searchCycleErr(pos int, code, format string, args ...any) *SyntaxError {
	return &SyntaxError{Pos: pos, Message: fmt.Sprintf(format, args...), Raw: true, Code: code}
}

func quoteIdentText(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func rewriteSearchCycleCTE(cte *CommonTableExpr, recursive bool) *SyntaxError {
	q := cte.Query
	if !recursive || q == nil {
		return searchCycleErr(cte.pos, "42601", "WITH query is not recursive")
	}
	if q.SetOp == nil || q.SetOp.Type != SetOpUnion || q.SetOp.Right == nil {
		return searchCycleErr(cte.pos, "42601", "WITH query is not recursive")
	}
	if q.SetOpOperand != nil || len(q.ValuesRows) > 0 && len(q.Targets) == 0 {
		return searchCycleErr(-1, "0A000", "with a SEARCH or CYCLE clause, the left side of the UNION must be a SELECT")
	}
	right := q.SetOp.Right
	// A UNION B UNION C chains to the right here (Right = B, B.SetOp = C),
	// while PG nests it to the left: an unparenthesized chain is PG's set
	// operation on the LEFT side, a parenthesized one is its right side.
	if right.SetOp != nil && !right.Parenthesized && right.SetOp.Type != SetOpIntersect {
		return searchCycleErr(-1, "0A000", "with a SEARCH or CYCLE clause, the left side of the UNION must be a SELECT")
	}
	if right.SetOp != nil || right.SetOpOperand != nil {
		return searchCycleErr(-1, "42601", "with a SEARCH or CYCLE clause, the right side of the UNION must be a SELECT")
	}
	cols := slices.Clone(cte.Columns)
	for i := len(cols); i < len(q.Targets); i++ { // the names of the non-recursive term
		if _, star := q.Targets[i].Expr.(*StarExpr); star {
			// The names come from the catalog, which the parser has not got.
			return searchCycleErr(cte.pos, "0A000", "a SEARCH or CYCLE clause needs a column list on WITH query \"%s\" whose non-recursive term selects *", cte.Name)
		}
		cols = append(cols, targetName(q.Targets[i]))
	}
	if s := cte.Search; s != nil {
		if err := checkClauseCols(s.Cols, cols, s.pos, "search"); err != nil {
			return err
		}
		if slices.Contains(cols, s.SeqColumn) {
			return searchCycleErr(s.pos, "42601", "search sequence column name %q already used in WITH query column list", s.SeqColumn)
		}
	}
	if c := cte.Cycle; c != nil {
		if err := checkClauseCols(c.Cols, cols, c.pos, "cycle"); err != nil {
			return err
		}
		if slices.Contains(cols, c.MarkColumn) {
			return searchCycleErr(c.pos, "42601", "cycle mark column name %q already used in WITH query column list", c.MarkColumn)
		}
		if slices.Contains(cols, c.PathColumn) {
			return searchCycleErr(c.pos, "42601", "cycle path column name %q already used in WITH query column list", c.PathColumn)
		}
		if c.MarkColumn == c.PathColumn {
			return searchCycleErr(c.pos, "42601", "cycle mark column name and cycle path column name are the same")
		}
		if c.MarkValue != nil {
			// parse_cte.c select_common_type over TO and DEFAULT, then the
			// mark type's equality operator (get_sort_group_operators).
			vt, dt := literalTypeName(c.MarkValue), literalTypeName(c.MarkDefault)
			if vt != "" && dt != "" && vt != "unknown" && dt != "unknown" && typeCategoryOf(vt) != typeCategoryOf(dt) {
				return searchCycleErr(c.MarkDefault.Pos(), "42804", "CYCLE types %s and %s cannot be matched", vt, dt)
			}
			mt := vt
			if mt == "" || mt == "unknown" {
				mt = dt
			}
			if noEqualityTypes[mt] {
				return searchCycleErr(-1, "42883", "could not identify an equality operator for type %s", mt)
			}
		}
	}
	if s, c := cte.Search, cte.Cycle; s != nil && c != nil {
		if s.SeqColumn == c.MarkColumn {
			return searchCycleErr(s.pos, "42601", "search sequence column name and cycle mark column name are the same")
		}
		if s.SeqColumn == c.PathColumn {
			return searchCycleErr(s.pos, "42601", "search sequence column name and cycle path column name are the same")
		}
	}

	expr := func(text string) Expr {
		e, err := ParseExpr(text)
		if err != nil {
			panic(fmt.Sprintf("RewriteSearchCycle: %s: %v", text, err))
		}
		return e
	}
	row := func(names []string) string {
		q := make([]string, len(names))
		for i, n := range names {
			q[i] = quoteIdentText(n)
		}
		return "ROW(" + strings.Join(q, ", ") + ")"
	}
	// The recursive term's name for the CTE, which rewriteSearchCycle.c
	// looks for in the right-hand SELECT's own range table.
	ref, found := "", false
	if right.With == nil || !slices.ContainsFunc(right.With.CTEs, func(c *CommonTableExpr) bool { return c.Name == cte.Name }) {
		for _, rv := range topLevelRangeVars(right) {
			if rv.Subquery == nil && rv.TableFunc == nil && rv.Schema == "" && rv.Name == cte.Name {
				ref, found = cmp.Or(rv.Alias, rv.Name), true
				break
			}
		}
	}
	if !found {
		return searchCycleErr(-1, "0A000", "with a SEARCH or CYCLE clause, the recursive reference to WITH query \"%s\" must be at the top level of its right-hand SELECT", cte.Name)
	}
	var extras []string
	var leftExtra, rightExtra []Expr
	var where Expr
	if s := cte.Search; s != nil {
		extras = append(extras, s.SeqColumn)
		seq := quoteIdentText(s.SeqColumn)
		if s.BreadthFirst {
			leftExtra = append(leftExtra, expr("ROW(0::int8, "+strings.TrimPrefix(row(s.Cols), "ROW(")))
			rightExtra = append(rightExtra, expr("ROW(("+seq+").f1 + 1, "+strings.TrimPrefix(row(s.Cols), "ROW(")))
		} else {
			leftExtra = append(leftExtra, expr("ARRAY["+row(s.Cols)+"]"))
			rightExtra = append(rightExtra, expr("array_cat("+seq+", ARRAY["+row(s.Cols)+"])"))
		}
	}
	if c := cte.Cycle; c != nil {
		extras = append(extras, c.MarkColumn, c.PathColumn)
		mv, md := c.MarkValue, c.MarkDefault
		if mv == nil {
			mv, md = expr("true"), expr("false")
		}
		path := quoteIdentText(c.PathColumn)
		mark := expr("CASE WHEN " + row(c.Cols) + " = ANY (" + path + ") THEN NULL ELSE NULL END").(*CaseExpr)
		mark.Whens[0].Then, mark.Else = mv, md
		leftExtra = append(leftExtra, md, expr("ARRAY["+row(c.Cols)+"]"))
		rightExtra = append(rightExtra, mark, expr("array_cat("+path+", ARRAY["+row(c.Cols)+"])"))
		ne := expr(quoteIdentText(c.MarkColumn) + " <> NULL").(*BinaryOp)
		ne.Right = mv
		where = ne
	}
	plain := func() []ResTarget {
		t := make([]ResTarget, len(cols))
		for i, n := range cols {
			t[i] = ResTarget{Expr: &ColumnRef{Column: n}}
		}
		return t
	}
	// The non-recursive term, wrapped.
	left := *q
	left.SetOp, left.With = nil, nil
	newLeft := NewSelectStmt(q.pos)
	newLeft.Targets = plain()
	for _, e := range leftExtra {
		newLeft.Targets = append(newLeft.Targets, ResTarget{Expr: e})
	}
	left.Parenthesized = true
	newLeft.From = []RangeVar{{Alias: "*TLOCRN*", Columns: slices.Clone(cols), Subquery: &left}}
	newLeft.FromExprs = []FromExpr{{Base: newLeft.From[0]}}
	// The recursive term, with the CTE's extra columns carried through.
	inner := *right
	inner.Targets = expandCTEStars(right, ref, cols)
	for _, x := range extras {
		inner.Targets = append(inner.Targets, ResTarget{Expr: &ColumnRef{Table: ref, Column: x}})
	}
	newRight := NewSelectStmt(right.pos)
	newRight.Targets = plain()
	for _, e := range rightExtra {
		newRight.Targets = append(newRight.Targets, ResTarget{Expr: e})
	}
	inner.Parenthesized = true
	newRight.From = []RangeVar{{Alias: "*TROCRN*", Columns: append(slices.Clone(cols), extras...), Subquery: &inner}}
	newRight.FromExprs = []FromExpr{{Base: newRight.From[0]}}
	newRight.Where = where
	newLeft.SetOp = &SetOpClause{pos: q.SetOp.pos, Type: SetOpUnion, All: q.SetOp.All, Right: newRight}
	newLeft.With = q.With
	newLeft.Parenthesized = q.Parenthesized
	cte.Query = newLeft
	cte.Columns = append(cols, extras...)
	return nil
}

func checkClauseCols(list, cols []string, pos int, what string) *SyntaxError {
	var seen []string
	for _, n := range list {
		if !slices.Contains(cols, n) {
			return searchCycleErr(pos, "42601", "%s column %q not in WITH query column list", what, n)
		}
		if slices.Contains(seen, n) {
			return searchCycleErr(pos, "42701", "%s column %q specified more than once", what, n)
		}
		seen = append(seen, n)
	}
	return nil
}

// targetName is the output name of a target of the non-recursive term
// (FigureColname for the forms a CTE column list can leave out).
func targetName(t ResTarget) string {
	if t.Alias != "" {
		return t.Alias
	}
	if c, ok := t.Expr.(*ColumnRef); ok && c.Column != "" && c.Column != "*" {
		return c.Column
	}
	return "?column?"
}

// topLevelRangeVars lists the FROM items of s itself, join members included.
func topLevelRangeVars(s *SelectStmt) []RangeVar {
	var out []RangeVar
	if len(s.FromExprs) == 0 {
		return s.From
	}
	for _, f := range s.FromExprs {
		out = append(out, f.Base)
		for _, j := range f.Joins {
			out = append(out, j.Right)
		}
	}
	return out
}

// expandCTEStars returns the recursive term's targets with the stars that
// cover the CTE spelled out as its original columns: the rewrite adds the
// SEARCH / CYCLE columns to the CTE, while PG expands the star before it
// does (rewriteSearchAndCycle runs on the analyzed query).
func expandCTEStars(right *SelectStmt, ref string, cols []string) []ResTarget {
	items := topLevelRangeVars(right)
	var out []ResTarget
	for _, t := range right.Targets {
		st, ok := t.Expr.(*StarExpr)
		switch {
		case !ok:
			out = append(out, t)
		case st.Schema == "" && st.Table == ref:
			for _, c := range cols {
				out = append(out, ResTarget{Expr: &ColumnRef{Table: ref, Column: c}})
			}
		case st.Schema == "" && st.Table == "" && plainFromItems(right):
			for _, rv := range items {
				name := cmp.Or(rv.Alias, rv.Name)
				if rv.Subquery == nil && rv.TableFunc == nil && rv.Schema == "" && name == ref {
					for _, c := range cols {
						out = append(out, ResTarget{Expr: &ColumnRef{Table: ref, Column: c}})
					}
					continue
				}
				schema := rv.Schema
				if rv.Alias != "" {
					schema = ""
				}
				out = append(out, ResTarget{Expr: &StarExpr{Schema: schema, Table: name}})
			}
		default:
			out = append(out, t)
		}
	}
	return out
}

// plainFromItems reports a FROM list whose bare star is the stars of its
// items in order: no USING / NATURAL join merges columns, and every item
// has a name to qualify its star by.
func plainFromItems(s *SelectStmt) bool {
	for _, f := range s.FromExprs {
		for _, j := range f.Joins {
			if j.Natural || len(j.Using) > 0 {
				return false
			}
		}
	}
	for _, rv := range topLevelRangeVars(s) {
		if cmp.Or(rv.Alias, rv.Name) == "" {
			return false
		}
	}
	return true
}

// literalTypeName is the type PG gives an AexprConst; "" when e is not one
// the parser can type.
func literalTypeName(e Expr) string {
	switch x := e.(type) {
	case *BooleanConst:
		return "boolean"
	case *IntegerConst:
		if x.Value != int64(int32(x.Value)) {
			return "bigint"
		}
		return "integer"
	case *NumericConst:
		return "numeric"
	case *StringConst:
		if x.BitString {
			return "bit"
		}
		return "unknown"
	case *TypedStringLit:
		return x.Type
	case *CastExpr:
		return strings.ToLower(x.Type.Name)
	}
	return ""
}

func typeCategoryOf(t string) string {
	switch t {
	case "integer", "bigint", "smallint", "numeric", "int2", "int4", "int8", "float4", "float8", "real":
		return "N"
	case "boolean", "bool":
		return "B"
	}
	return t
}

// noEqualityTypes are the built-in types with no default btree or hash
// equality operator.
var noEqualityTypes = map[string]bool{
	"point": true, "line": true, "lseg": true, "box": true, "path": true,
	"polygon": true, "circle": true, "json": true, "xml": true,
}
