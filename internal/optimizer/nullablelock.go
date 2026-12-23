package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// checkNullableLocks refuses a row lock on the nullable side of an outer join,
// as make_outerjoininfo does. from is reduced, but reduceOuterJoins knows less
// than reduce_outer_joins: not the ON clauses of joins further up, nor the
// tables of a join in parentheses. They count here. A WHERE clause outside of a
// subquery or view would count too; there the error is left out.
func checkNullableLocks(from []parser.FromExpr, where parser.Expr, cat catalog.Catalog) error {
	lock := mustPlanState(cat).lock
	if lock.inherited.strength == 0 && len(lock.clauses) == 0 || lock.inherited.filtered {
		return nil
	}
	tables := map[string]*catalog.Table{}
	addTableNames(from, cat, tables)
	needed := func(rvs []parser.RangeVar, quals []parser.Expr) bool {
		for _, q := range quals {
			names := collectNonNullableTableNames(q, tables, cat)
			for _, rv := range rvs {
				for _, name := range tableNamesIn(rv) {
					if names[name] {
						return true
					}
				}
			}
		}
		return false
	}
	for _, fe := range from {
		left := []parser.RangeVar{fe.Base}
		for i, j := range fe.Joins {
			quals := []parser.Expr{where}
			for _, up := range fe.Joins[i+1:] {
				if up.Type == parser.JoinRight || up.Type == parser.JoinFull {
					quals = nil // what is above sees rows without this side
					break
				}
				if up.Type == parser.JoinInner && up.On != nil {
					quals = append(quals, up.On)
				}
			}
			var nullable []parser.RangeVar
			right := []parser.RangeVar{j.Right}
			if (j.Type == parser.JoinLeft || j.Type == parser.JoinFull) && !needed(right, quals) || j.Type == parser.JoinAnti {
				nullable = right
			}
			if (j.Type == parser.JoinRight || j.Type == parser.JoinFull) && !needed(left, quals) {
				nullable = append(nullable, left...)
			}
			for _, rv := range nullable {
				if l := markedLock(rv, lock, cat); l.strength != 0 {
					return &PlanError{Code: "0A000", Message: l.parsed.String() + " cannot be applied to the nullable side of an outer join"}
				}
			}
			left = append(left, j.Right)
		}
	}
	return nil
}

// addTableNames is buildTableMap with the tables of joins in parentheses.
func addTableNames(from []parser.FromExpr, cat catalog.Catalog, dst map[string]*catalog.Table) {
	for i := range from {
		collectTableNames(&from[i], cat, dst)
		for _, rv := range append([]parser.RangeVar{from[i].Base}, joinedRangeVars(from[i])...) {
			if rv.GroupedJoinUnaliased {
				addTableNames(rv.Subquery.FromExprs, cat, dst)
			}
		}
	}
}

func tableNamesIn(rv parser.RangeVar) []string {
	if !rv.GroupedJoinUnaliased {
		return rangeVarNames(rv)
	}
	var names []string
	for _, fe := range rv.Subquery.FromExprs {
		for _, in := range append([]parser.RangeVar{fe.Base}, joinedRangeVars(fe)...) {
			names = append(names, tableNamesIn(in)...)
		}
	}
	return names
}

// markedLock is the row mark of a table or subquery, or of one inside a join in
// parentheses.
func markedLock(rv parser.RangeVar, lock lockScope, cat catalog.Catalog) inheritedLock {
	switch {
	case rv.GroupedJoin():
		if !rv.GroupedJoinUnaliased {
			lock = lockScope{inherited: lock.passTo(rv.Alias), clauses: lock.clauses}
		}
		for _, fe := range rv.Subquery.FromExprs {
			for _, in := range append([]parser.RangeVar{fe.Base}, joinedRangeVars(fe)...) {
				if l := markedLock(in, lock, cat); l.strength != 0 {
					return l
				}
			}
		}
		return inheritedLock{}
	case rv.TableFunc != nil, rv.Subquery != nil && len(rv.Subquery.ValuesRows) > 0:
		return inheritedLock{}
	case rv.Subquery == nil && rv.Schema == "":
		if _, cte := plannedCTEsOf(cat)[strings.ToLower(rv.Name)]; cte {
			return inheritedLock{}
		}
	}
	return lock.passTo(rangeVarPrimaryName(rv))
}

func joinedRangeVars(fe parser.FromExpr) []parser.RangeVar {
	out := make([]parser.RangeVar, len(fe.Joins))
	for i, j := range fe.Joins {
		out[i] = j.Right
	}
	return out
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
