package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// SortMembers stands in PlanTargets for the keys of Node as PostgreSQL names them:
// an entry for each key, empty if that is the key itself.
type SortMembers struct{ Node }

// sortMembers finds the names of the keys of the Sorts below root. A Sort is made
// for equivalence classes, of which prepare_sort_from_pathkeys takes the first
// column in the target list that is a member.
func (w *targetWalker) sortMembers(root Node) {
	forEachPlanNodeDeep(root, func(n Node) {
		var keys []SortKey
		var child Node
		switch x := n.(type) {
		case *Sort:
			keys, child = x.Keys, x.Child
		case *IncrementalSort:
			keys, child = x.Keys, x.Child
		}
		list := w.lists[n]
		if len(keys) == 0 || len(list) == 0 {
			return
		}
		classes := entryClasses{}
		w.equalBelow(child, &classes)
		sets := makesSets(child)
		if len(classes) == 0 && !sets {
			return
		}
		var out []OutputEntry
		for i, k := range keys {
			e, ok := w.keyEntry(k, child)
			if !ok {
				continue
			}
			at := slices.IndexFunc(list, func(l OutputEntry) bool { return sameEntry(l, e) || classes.equal(l, e) })
			if at >= 0 && (sets || !sameEntry(list[at], e)) {
				if out == nil {
					out = make([]OutputEntry, len(keys))
				}
				out[i] = list[at]
			}
		}
		if out != nil {
			w.lists[SortMembers{n}] = out
		}
	})
}

// entryClasses are columns that are equal in every row.
type entryClasses [][]RelOutput

func (c entryClasses) of(e RelOutput) int {
	return slices.IndexFunc(c, func(l []RelOutput) bool { return slices.Contains(l, e) })
}

func (c entryClasses) equal(a, b OutputEntry) bool {
	if a.Expr != nil || b.Expr != nil || a.Agg != nil || b.Agg != nil || a.Window != nil || b.Window != nil {
		return false
	}
	at := c.of(a.Column)
	return at >= 0 && at == c.of(b.Column)
}

func (c *entryClasses) add(a, b OutputEntry) {
	if a.Column == (RelOutput{}) || b.Column == (RelOutput{}) || a.Expr != nil || b.Expr != nil {
		return
	}
	i, j := c.of(a.Column), c.of(b.Column)
	switch {
	case i < 0 && j < 0:
		*c = append(*c, []RelOutput{a.Column, b.Column})
	case i < 0:
		(*c)[j] = append((*c)[j], a.Column)
	case j < 0:
		(*c)[i] = append((*c)[i], b.Column)
	case i != j:
		(*c)[i] = append((*c)[i], (*c)[j]...)
		*c = slices.Delete(*c, j, j+1)
	}
}

// equalBelow adds what the conditions of n make equal. Above an outer join a
// column of its nullable side is not the member of a class below it.
func (w *targetWalker) equalBelow(n Node, classes *entryClasses) {
	conditions := func(quals []Expr, column func(int) OutputEntry) {
		for _, q := range quals {
			b, ok := q.(*BinaryOp)
			if !ok || b.Op != parser.OpEq {
				continue
			}
			l, lok := b.Left.(*ColumnRef)
			r, rok := b.Right.(*ColumnRef)
			if lok && rok && comparedAsIs(l.Type, r.Type) {
				classes.add(column(l.Index), column(r.Index))
			}
		}
	}
	switch x := n.(type) {
	case *Join:
		if x.Type == JoinTypeInner || x.Type == JoinTypeCross {
			conditions(joinQuals(x), w.pair(x.Left, x.Right))
			for _, k := range x.HashKeys {
				conditions([]Expr{&BinaryOp{Op: parser.OpEq, Left: k.Left, Right: k.Right}}, w.pair(x.Left, x.Right))
			}
			if x.LeftKey != nil && x.RightKey != nil {
				conditions([]Expr{&BinaryOp{Op: parser.OpEq, Left: x.LeftKey, Right: x.RightKey}}, w.pair(x.Left, x.Right))
			}
			w.equalBelow(x.Left, classes)
			w.equalBelow(x.Right, classes)
			return
		}
		switch x.Type {
		case JoinTypeLeft, JoinTypeSemi, JoinTypeAnti:
			w.equalBelow(x.Left, classes)
		case JoinTypeRight, JoinTypeRightSemi, JoinTypeRightAnti:
			w.equalBelow(x.Right, classes)
		}
	case *NestedLoopIndexJoin:
		w.equalBelow(x.Outer, classes)
		if x.Type == JoinTypeInner {
			conditions(joinQuals(x), w.pair(x.Outer, x.Inner))
			w.equalBelow(x.Inner, classes)
		}
	case *ForeignScan:
		w.equalOnServer(x, x.ctx, classes)
	case *Filter:
		conditions(splitConjuncts(x.Predicate, nil), func(i int) OutputEntry { return w.source(x.Child, i) })
		w.equalBelow(x.Child, classes)
	case *Project:
		w.equalBelow(x.Child, classes)
	case *Sort:
		w.equalBelow(x.Child, classes)
	case *IncrementalSort:
		w.equalBelow(x.Child, classes)
	case *Materialize:
		w.equalBelow(x.Child, classes)
	case *Memoize:
		w.equalBelow(x.Child, classes)
	case *Gather:
		w.equalBelow(x.Child, classes)
	case *GatherMerge:
		w.equalBelow(x.Child, classes)
	case *Limit:
		w.equalBelow(x.Child, classes)
	case *Aggregate:
		w.equalBelow(x.Child, classes)
	case *Distinct:
		w.equalBelow(x.Child, classes)
	case *DistinctOn:
		w.equalBelow(x.Child, classes)
	case *WindowAgg:
		w.equalBelow(x.Child, classes)
	}
}

// equalOnServer is equalBelow for a join that the server computes.
func (w *targetWalker) equalOnServer(x *ForeignScan, c *FdwRelContext, classes *entryClasses) {
	if c == nil || c.Join == nil || x.ctx.Join == nil {
		return
	}
	j := c.Join
	if j.Type == parser.JoinInner {
		for _, q := range slices.Concat(j.On, j.Filters) {
			own, err := x.ctx.ToOutput([]Expr{q})
			if err != nil || len(own) != 1 {
				continue
			}
			if b, ok := own[0].(*BinaryOp); ok && b.Op == parser.OpEq {
				l, lok := b.Left.(*ColumnRef)
				r, rok := b.Right.(*ColumnRef)
				if lok && rok && comparedAsIs(l.Type, r.Type) {
					classes.add(w.source(x, l.Index), w.source(x, r.Index))
				}
			}
		}
	}
	if j.Type == parser.JoinInner || j.Type == parser.JoinLeft || j.Type == parser.JoinSemi {
		w.equalOnServer(x, j.Outer, classes)
	}
	if j.Type == parser.JoinInner {
		w.equalOnServer(x, j.Inner, classes)
	}
}

// makesSets reports a ProjectSet of the level of n. A key can then be a column of
// it that sortKeyParts knows no name for.
func makesSets(n Node) bool {
	found := false
	forEachPlanNode(n, func(c Node) bool {
		if s, ok := c.(*ProjectSet); ok {
			found = found || !ProjectSetNeedsResult(s)
		}
		_, query := c.(*SubqueryScan)
		return !query && !found
	})
	return found
}
