package parser

import (
	"fmt"
	"reflect"
	"slices"
)

// The part of parse_cte.c that works on the raw tree: the order of the items of WITH
// RECURSIVE, and what a query that refers to itself may look like.

// WithItem is an item of a WITH clause.
type WithItem struct {
	*CommonTableExpr
	// Recursive says that the query refers to itself. It is Left UNION [ALL] Right
	// then, Left being the non-recursive term, and With is the WITH clause of both.
	Recursive   bool
	With        *WithClause
	Left, Right *SelectStmt
	UnionAll    bool
	UnionPos    int
	// Level is the query whose FROM has the reference.
	Level *SelectStmt
}

// WithError is an error of Items.
type WithError struct {
	Pos           int // -1 if there is none
	Code, Message string
}

func (e *WithError) Error() string { return e.Message }

// Items are the items in an order in which each refers only to those before it
// (transformWithClause).
func (w *WithClause) Items() ([]WithItem, error) {
	items := make([]WithItem, len(w.CTEs))
	for i, c := range w.CTEs {
		for _, other := range w.CTEs[i+1:] {
			if c.Name == other.Name {
				return nil, &WithError{other.pos, "42712", fmt.Sprintf("WITH query name %q specified more than once", c.Name)}
			}
		}
		items[i] = WithItem{CommonTableExpr: c}
	}
	if !w.Recursive {
		return items, nil
	}
	dependsOn := map[*CommonTableExpr]map[*CommonTableExpr]bool{}
	for i := range items {
		it, deps := &items[i], map[*CommonTableExpr]bool{}
		walk := cteWalk{ref: func(rv RangeVar) error {
			if rv.Name == it.Name {
				it.Recursive = true
			} else if n := slices.IndexFunc(w.CTEs, func(c *CommonTableExpr) bool { return c.Name == rv.Name }); n >= 0 {
				deps[w.CTEs[n]] = true
			}
			return nil
		}}
		if err := walk.body(it.CommonTableExpr); err != nil {
			return nil, err
		}
		dependsOn[it.CommonTableExpr] = deps
	}
	for i := range items { // TopologicalSort
		n := slices.IndexFunc(items[i:], func(it WithItem) bool { return len(dependsOn[it.CommonTableExpr]) == 0 })
		if n < 0 {
			return nil, &WithError{items[i].pos, "0A000", "mutual recursion between WITH items is not implemented"}
		}
		items[i], items[i+n] = items[i+n], items[i]
		for _, it := range items[i+1:] {
			delete(dependsOn[it.CommonTableExpr], items[i].CommonTableExpr)
		}
	}
	for i := range items {
		if items[i].Recursive {
			if err := items[i].checkRecursion(); err != nil {
				return nil, err
			}
		}
	}
	return items, nil
}

// checkRecursion is checkWellFormedRecursion for one item.
func (it *WithItem) checkRecursion() error {
	fail := func(pos int, code, message string) error {
		return &WithError{pos, code, message}
	}
	if it.Query == nil {
		return fail(it.pos, "42P19", fmt.Sprintf("recursive query %q must not contain data-modifying statements", it.Name))
	}
	q := it.Query.withoutParentheses()
	left, op, right := q.SetOperands()
	if op == nil || op.Type != SetOpUnion {
		return fail(it.pos, "42P19", fmt.Sprintf("recursive query %q does not have the form non-recursive-term UNION [ALL] recursive-term", it.Name))
	}
	w := cteWalk{context: recursionSublink}
	refs := 0
	w.ref = func(rv RangeVar) error {
		if rv.Name != it.Name {
			return nil
		}
		if where := recursionPlaces[w.context]; where != "" {
			return fail(rv.pos, "42P19", fmt.Sprintf("recursive reference to query %q must not appear within %s", it.Name, where))
		}
		it.Level = w.level
		if refs++; refs > 1 {
			return fail(rv.pos, "42P19", fmt.Sprintf("recursive reference to query %q must not appear more than once", it.Name))
		}
		return nil
	}
	if q.With != nil {
		for _, c := range q.With.CTEs {
			if err := w.body(c); err != nil {
				return err
			}
		}
	}
	last := right // the clause written behind it is of the whole
	for last.SetOp != nil && !last.Parenthesized {
		last = last.SetOp.Right
	}
	switch {
	case len(q.OrderBy) > 0:
		return fail(q.OrderBy[0].Expr.Pos(), "0A000", "ORDER BY in a recursive query is not implemented")
	case q.Offset != nil:
		return fail(q.Offset.Pos(), "0A000", "OFFSET in a recursive query is not implemented")
	case q.Limit != nil:
		return fail(q.Limit.Pos(), "0A000", "LIMIT in a recursive query is not implemented")
	case len(q.Locking) > 0 || len(last.Locking) > 0 && !last.Parenthesized:
		return fail(-1, "0A000", "FOR UPDATE/SHARE in a recursive query is not implemented")
	}
	w.context = recursionLeftTerm
	if err := w.query(left); err != nil {
		return err
	}
	w.context = recursionOK
	if err := w.query(right); err != nil {
		return err
	}
	if refs != 1 {
		return fail(-1, "XX000", "missing recursive reference")
	}
	it.With, it.Left, it.Right, it.UnionAll, it.UnionPos = q.With, left, right, op.All, op.pos
	return nil
}

// withoutParentheses is the query in parentheses that have nothing around them.
func (s *SelectStmt) withoutParentheses() *SelectStmt {
	for s.SetOp == nil && s.SetOpOperand != nil && s.With == nil && len(s.OrderBy) == 0 && s.Limit == nil && s.Offset == nil && len(s.Locking) == 0 {
		s = s.SetOpOperand
	}
	return s
}

// SetOperands are the operands of the outermost set operation of s, without the clauses
// of s that belong to its result: INTERSECT binds tighter than the others, which are
// evaluated from left to right. op is nil if there is none. s is not changed.
func (s *SelectStmt) SetOperands() (left *SelectStmt, op *SetOpClause, right *SelectStmt) {
	var arms []*SelectStmt
	var ops []*SetOpClause
	for cur := s; ; {
		arms = append(arms, cur)
		if cur.SetOp == nil || cur != s && cur.Parenthesized {
			break
		}
		ops = append(ops, cur.SetOp)
		cur = cur.SetOp.Right
	}
	if len(ops) == 0 {
		return s, nil, nil
	}
	at := len(ops) - 1
	for i := at; i >= 0; i-- {
		if ops[i].Type != SetOpIntersect {
			at = i
			break
		}
	}
	chain := func(from, to int) *SelectStmt {
		var next *SelectStmt
		for i := to; i >= from; i-- {
			arm := *arms[i]
			if i < to {
				link := *ops[i]
				link.Right = next
				arm.SetOp = &link
			} else if i < len(ops) {
				arm.SetOp = nil
			}
			arm.Parenthesized = arm.Parenthesized && i == len(ops)
			next = &arm
		}
		return next
	}
	left, right = chain(0, at), chain(at+1, len(ops))
	left.With, left.OrderBy, left.Limit, left.Offset, left.WithTies, left.Locking = nil, nil, nil, nil, false, nil
	return left, ops[at], right
}

type recursionContext int

const (
	recursionOK recursionContext = iota
	recursionLeftTerm
	recursionSublink
	recursionOuterJoin
	recursionIntersect
	recursionExcept
)

var recursionPlaces = [...]string{"", "its non-recursive term", "a subquery", "an outer join", "INTERSECT", "EXCEPT"}

// cteWalk calls ref for the names in FROM that no WITH clause between them and the
// start of the walk has.
type cteWalk struct {
	ref     func(RangeVar) error
	inner   [][]string // names of the WITH clauses around
	context recursionContext
	level   *SelectStmt // the innermost query
}

// in runs f in another context if the current one allows a reference.
func (w *cteWalk) in(c recursionContext, f func() error) error {
	defer func(was recursionContext) { w.context = was }(w.context)
	if w.context == recursionOK || c == recursionSublink {
		w.context = c
	}
	return f()
}

func (w *cteWalk) body(c *CommonTableExpr) error {
	if c.Query != nil {
		return w.query(c.Query)
	}
	return w.value(reflect.ValueOf(c.DMLBody))
}

// with visits the queries of a WITH clause and then f, which sees their names.
func (w *cteWalk) with(with *WithClause, f func() error) error {
	if with == nil {
		return f()
	}
	var names []string
	if with.Recursive {
		for _, c := range with.CTEs {
			names = append(names, c.Name)
		}
	}
	w.inner = append(w.inner, names)
	defer func(n int) { w.inner = w.inner[:n] }(len(w.inner) - 1)
	for _, c := range with.CTEs {
		if err := w.body(c); err != nil {
			return err
		}
		if !with.Recursive {
			w.inner[len(w.inner)-1] = append(w.inner[len(w.inner)-1], c.Name)
		}
	}
	return f()
}

func (w *cteWalk) query(s *SelectStmt) error {
	s = s.withoutParentheses()
	return w.with(s.With, func() error {
		left, op, right := s.SetOperands()
		if op == nil {
			return w.selectClauses(s)
		}
		// Everything but the operands: the clauses of the result.
		if err := w.resultClauses(s); err != nil {
			return err
		}
		inLeft, inRight := w.context, w.context
		if w.context == recursionOK {
			switch {
			case op.Type == SetOpIntersect && op.All:
				inLeft, inRight = recursionIntersect, recursionIntersect
			case op.Type == SetOpExcept:
				inRight = recursionExcept
				if op.All {
					inLeft = recursionExcept
				}
			}
		}
		if err := w.in(inLeft, func() error { return w.query(left) }); err != nil {
			return err
		}
		return w.in(inRight, func() error { return w.query(right) })
	})
}

func (w *cteWalk) resultClauses(s *SelectStmt) error {
	for _, v := range []any{s.OrderBy, &s.Offset, &s.Limit} {
		if err := w.value(reflect.ValueOf(v)); err != nil {
			return err
		}
	}
	return nil
}

// selectClauses visits a query without set operations.
func (w *cteWalk) selectClauses(s *SelectStmt) error {
	defer func(was *SelectStmt) { w.level = was }(w.level)
	w.level = s
	if s.SetOpOperand != nil {
		if err := w.resultClauses(s); err != nil {
			return err
		}
		return w.query(s.SetOpOperand)
	}
	for _, v := range []any{s.DistinctOn, s.Targets} {
		if err := w.value(reflect.ValueOf(v)); err != nil {
			return err
		}
	}
	if len(s.FromExprs) > 0 {
		for _, f := range s.FromExprs {
			if err := w.join(f.Base, f.Joins); err != nil {
				return err
			}
		}
	} else {
		for _, rv := range s.From {
			if err := w.fromItem(rv); err != nil {
				return err
			}
		}
	}
	for _, v := range []any{&s.Where, s.GroupBy, &s.Having, s.WindowClause, s.ValuesRows} {
		if err := w.value(reflect.ValueOf(v)); err != nil {
			return err
		}
	}
	return w.resultClauses(s)
}

func (w *cteWalk) join(base RangeVar, joins []JoinExpr) error {
	if len(joins) == 0 {
		return w.fromItem(base)
	}
	j := joins[len(joins)-1]
	inLeft, inRight := w.context, w.context
	if w.context == recursionOK {
		switch j.Type {
		case JoinLeft:
			inRight = recursionOuterJoin
		case JoinRight:
			inLeft = recursionOuterJoin
		case JoinFull:
			inLeft, inRight = recursionOuterJoin, recursionOuterJoin
		}
	}
	if err := w.in(inLeft, func() error { return w.join(base, joins[:len(joins)-1]) }); err != nil {
		return err
	}
	if err := w.in(inRight, func() error { return w.fromItem(j.Right) }); err != nil {
		return err
	}
	return w.value(reflect.ValueOf(&j.On))
}

func (w *cteWalk) fromItem(rv RangeVar) error {
	switch {
	case rv.Subquery != nil:
		return w.query(rv.Subquery)
	case rv.TableFunc != nil:
		return w.value(reflect.ValueOf(rv.TableFunc))
	case rv.Schema == "" && !slices.ContainsFunc(w.inner, func(names []string) bool { return slices.Contains(names, rv.Name) }):
		if err := w.ref(rv); err != nil {
			return err
		}
	}
	return w.value(reflect.ValueOf(rv.TableSample))
}

// value visits an expression or a statement that changes a table.
func (w *cteWalk) value(v reflect.Value) error {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			return w.value(v.Elem())
		}
	case reflect.Slice, reflect.Array:
		if canHoldName(v.Type().Elem()) {
			for i := range v.Len() {
				if err := w.value(v.Index(i)); err != nil {
					return err
				}
			}
		}
	case reflect.Struct:
		switch x := v.Interface().(type) {
		case WithClause:
			return nil
		case SelectStmt: // of an expression
			return w.in(recursionSublink, func() error { return w.query(&x) })
		case RangeVar:
			return w.fromItem(x)
		case FromExpr:
			return w.join(x.Base, x.Joins)
		}
		fields := func() error {
			for i := range v.NumField() {
				if f := v.Type().Field(i); f.IsExported() && canHoldName(f.Type) {
					if err := w.value(v.Field(i)); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if f := v.FieldByName("With"); f.IsValid() && f.Type() == reflect.TypeFor[*WithClause]() {
			return w.with(f.Interface().(*WithClause), fields)
		}
		return fields()
	}
	return nil
}
