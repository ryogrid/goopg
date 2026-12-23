package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// checkLockedNullable is the check of make_outerjoininfo (initsplan.c): no
// locked relation may be on the nullable side of an outer join that
// reduceOuterJoins has left.
func checkLockedNullable(it parser.FromExpr, lock lockScope, bindings []rangeBinding, cat catalog.Catalog) error {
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
			if m := rowMarkOf(rv, lock, bindings, cat); m.strength != 0 {
				return &PlanError{Pos: -1, Code: "0A000",
					Message: lockStrengthSQL(m.parsed) + " cannot be applied to the nullable side of an outer join"}
			}
		}
		if inner, ok := j.Right.GroupedJoin(); ok {
			if err := checkLockedNullable(inner, lock, bindings, cat); err != nil {
				return err
			}
		}
		left = append(left, j.Right)
	}
	return nil
}

// rowMarkOf is the lock on a FROM item, or on one inside it for a join in
// parentheses.
func rowMarkOf(rv parser.RangeVar, lock lockScope, bindings []rangeBinding, cat catalog.Catalog) inheritedLock {
	if rv.GroupedJoinUnaliased {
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
