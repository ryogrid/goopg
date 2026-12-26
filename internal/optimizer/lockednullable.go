package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// checkLockedNullable is the check of make_outerjoininfo (initsplan.c): no
// locked relation may be on the nullable side of an outer join that
// reduceOuterJoins has left. A WHERE clause outside of this subquery or view would
// count, too; there the error is left out.
func checkLockedNullable(it parser.FromExpr, lock lockScope, bindings []rangeBinding, cat catalog.Catalog, scope *rtableScope) error {
	if lock.inherited.filtered {
		return nil
	}
	left := []parser.RangeVar{it.Base}
	for _, j := range it.Joins {
		var nullable []parser.RangeVar
		if j.Type == parser.JoinRight || j.Type == parser.JoinFull {
			nullable = left
		}
		if j.Type == parser.JoinLeft || j.Type == parser.JoinFull || j.Type == parser.JoinAnti {
			nullable = append(slices.Clip(nullable), j.Right)
		}
		for _, rv := range nullable {
			if m := rowMarkOf(rv, lock, bindings, cat, scope); m.strength != 0 {
				return &PlanError{Pos: -1, Code: "0A000",
					Message: m.parsed.String() + " cannot be applied to the nullable side of an outer join"}
			}
		}
		if inner, ok := j.Right.GroupedJoin(); ok {
			if err := checkLockedNullable(inner, lock, bindings, cat, scope); err != nil {
				return err
			}
		}
		left = append(left, j.Right)
	}
	return nil
}

// rowMarkOf is the lock on a FROM item, or on one inside it for a join in
// parentheses.
func rowMarkOf(rv parser.RangeVar, lock lockScope, bindings []rangeBinding, cat catalog.Catalog, scope *rtableScope) inheritedLock {
	if rv.InParentheses() || rv.GroupedJoinUnaliased {
		if !rv.GroupedJoinUnaliased {
			// An alias does not hide the tables from OF.
			lock = lockScope{inherited: lock.passTo(rv.Alias), clauses: lock.clauses}
		}
		for _, in := range rv.Subquery.From {
			if m := rowMarkOf(in, lock, bindings, cat, scope); m.strength != 0 {
				return m
			}
		}
		return inheritedLock{}
	}
	if leaf := scope.chainLeaf(rv); leaf != nil {
		return rowMarkOf(leaf.rv, leaf.body.lockIn(lock), nil, leaf.cat, nil)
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
		_, cte := plannedCTEsOf(cat)[rv.Name]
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
