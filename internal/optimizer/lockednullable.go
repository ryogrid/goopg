package optimizer

import (
	"maps"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// checkLockedNullable is the check of make_outerjoininfo (initsplan.c): no
// locked relation may be on the nullable side of an outer join that is left when
// where and the ON clauses have reduced the others. A WHERE clause outside of
// this subquery or view would count, too; there the error is left out.
func checkLockedNullable(it parser.FromExpr, where parser.Expr, lock lockScope, bindings []rangeBinding, cat catalog.Catalog) error {
	if len(it.Joins) == 0 || lock.inherited.filtered {
		return nil
	}
	tables := map[string]*catalog.Table{}
	addTableNames([]parser.FromExpr{it}, cat, tables)
	strict := collectNonNullableTableNames(where, tables, cat)
	left := make([][]parser.RangeVar, len(it.Joins))
	rels := []parser.RangeVar{it.Base}
	for i, j := range it.Joins {
		left[i] = rels[:len(rels):len(rels)]
		rels = append(rels, j.Right)
	}
	names := func(rvs []parser.RangeVar) (out []string) {
		for _, rv := range rvs {
			out = append(out, tableNamesIn(rv)...)
		}
		return out
	}
	// From the top join down, as reduce_outer_joins_pass2.
	for i := len(it.Joins) - 1; i >= 0; i-- {
		j := it.Joins[i]
		right := []parser.RangeVar{j.Right}
		leftNullable := (j.Type == parser.JoinRight || j.Type == parser.JoinFull) && !anyNameIn(names(left[i]), strict)
		rightNullable := j.Type == parser.JoinAnti || (j.Type == parser.JoinLeft || j.Type == parser.JoinFull) && !anyNameIn(names(right), strict)
		for _, side := range []struct {
			nullable bool
			rels     []parser.RangeVar
		}{{leftNullable, left[i]}, {rightNullable, right}} {
			if !side.nullable {
				continue
			}
			for _, rv := range side.rels {
				if m := rowMarkOf(rv, lock, bindings, cat); m.strength != 0 {
					return &PlanError{Pos: -1, Code: "0A000",
						Message: m.parsed.String() + " cannot be applied to the nullable side of an outer join"}
				}
			}
		}
		// What is left of strict holds for the left side.
		switch on := collectNonNullableTableNames(j.On, tables, cat); {
		case leftNullable && rightNullable:
			strict = nil
		case leftNullable:
			strict = on
		case !rightNullable:
			strict = maps.Clone(strict)
			if strict == nil {
				strict = map[string]bool{}
			}
			maps.Copy(strict, on)
		}
	}
	return nil
}

// addTableNames is buildTableMap with the tables of joins in parentheses.
func addTableNames(from []parser.FromExpr, cat catalog.Catalog, dst map[string]*catalog.Table) {
	for i := range from {
		collectTableNames(&from[i], cat, dst)
		if rv := from[i].Base; rv.GroupedJoinUnaliased {
			addTableNames(rv.Subquery.FromExprs, cat, dst)
		}
		for _, j := range from[i].Joins {
			if j.Right.GroupedJoinUnaliased {
				addTableNames(j.Right.Subquery.FromExprs, cat, dst)
			}
		}
	}
}

func tableNamesIn(rv parser.RangeVar) []string {
	if !rv.GroupedJoinUnaliased {
		return rangeVarNames(rv)
	}
	var names []string
	for _, in := range rv.Subquery.From {
		names = append(names, tableNamesIn(in)...)
	}
	return names
}

// rowMarkOf is the lock on a FROM item, or on one inside it for a join in
// parentheses.
func rowMarkOf(rv parser.RangeVar, lock lockScope, bindings []rangeBinding, cat catalog.Catalog) inheritedLock {
	if rv.GroupedJoin() {
		if !rv.GroupedJoinUnaliased {
			// An alias does not hide the tables from OF.
			lock = lockScope{inherited: lock.passTo(rv.Alias), clauses: lock.clauses}
		}
		for _, in := range rv.Subquery.From {
			if m := rowMarkOf(in, lock, bindings, cat); m.strength != 0 {
				return m
			}
		}
		return inheritedLock{}
	}
	name := rv.Alias
	if name == "" {
		name = rv.Name
	}
	if b, ok := findBindingByName(bindings, name); ok && b.cteRef || !locksRows(rv, cat) {
		return inheritedLock{}
	}
	return lock.passTo(name)
}

// locksRows reports whether a locking clause makes a row mark for rv or for what
// its subquery is pulled up to. Functions, WITH queries and VALUES have none.
func locksRows(rv parser.RangeVar, cat catalog.Catalog) bool {
	switch sub := rv.Subquery; {
	case rv.TableFunc != nil:
		return false
	case sub == nil:
		if rv.Schema != "" {
			return true
		}
		_, cte := plannedCTEsOf(cat)[strings.ToLower(rv.Name)]
		return !cte
	case sub.Limit != nil || sub.Offset != nil || sub.SetOp != nil || sub.SetOpOperand != nil:
		return true
	default:
		for _, in := range sub.From {
			if locksRows(in, cat) {
				return true
			}
		}
		return false
	}
}

// withClausesOf adds the locking clauses with names to s.
func withClausesOf(s *parser.SelectStmt, clauses []*parser.LockingClause) *parser.SelectStmt {
	out := *s
	for _, lc := range clauses {
		if len(lc.Targets) > 0 {
			out.Locking = append(slices.Clone(out.Locking), lc)
		}
	}
	return &out
}
