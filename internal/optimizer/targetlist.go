package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The target lists of a finished plan as PostgreSQL would have them, for
// EXPLAIN VERBOSE (design postgres-fdw/14 §7). The rows of goopg's nodes have
// all columns of their inputs, and expressions are computed by a Project that
// EXPLAIN does not show. PlanTargets goes down the plan once, as
// create_plan_recurse does, with what each node has to return.

// OutputEntry is an entry of the target list of a node. It is a column of a
// relation, or else what the node Home computes: Expr over the rows of Over, or
// output column Index of the aggregation Agg or the window functions Window.
// Remote says that a foreign server computes all of it.
type OutputEntry struct {
	Column RelOutput
	Expr   Expr
	Over   Node
	Agg    *Aggregate
	Window *WindowAgg
	Index  int
	Home   Node
	Remote bool
	// Nullable says that an outer join above Home can put NULL in its place: a
	// constant is then a value of Home too.
	Nullable bool
	// Type is what a constant is coerced to.
	Type *catalog.Type
}

// The flags of create_plan_recurse. A scan may return the whole row of its
// table unless listExact or listSmall says otherwise; with listLabel only if
// the columns to sort or group by are plain and distinct.
const (
	listExact = 1 << iota
	listSmall
	listLabel
	// listMerged: the Materialize below is one that a merge join puts above its
	// inner input, and asks its input for nothing (create_mergejoin_plan).
	listMerged
)

type targetWalker struct {
	lists map[Node][]OutputEntry
	done  map[Node]bool // roots of query levels
	level *targetLevel
	// members has the inheritance parents of the scans under LockRows.
	members map[int32]int32
	roots   map[int32]bool // foreignRoots
	// joinedMembers: below the Append of a partitionwise join.
	joinedMembers bool
	// late are the columns that expand_inherited_rtentry adds after all others, and
	// tree is the target of the UPDATE or DELETE.
	late map[RelOutput]bool
	tree *ModifyTree
	// used is what the level above reads of a subquery.
	used map[*SubqueryScan][]OutputEntry
	// unused are the columns that the next subquery returns as NULL.
	unused map[int]bool
	// physicalOf are the subquery scans that return all of the subquery.
	physicalOf []*SubqueryScan
}

// targetLevel is what the walk knows of a query level.
type targetLevel struct {
	root  Node
	lists map[Node][]OutputEntry
	// attrs are the columns in the order in which PostgreSQL enters them in the
	// target lists of the relations, once a join needs that.
	attrs map[RelOutput]int
	// parents are the keys of attrs that stand for the columns of other members of
	// an Append of partial groups.
	parents map[RelOutput]RelOutput
	// labels are the columns that the node above sorts or groups by.
	labels []OutputEntry
	// windows are the keys of all windows and groups, below the first WindowAgg.
	windows []OutputEntry
	// unknown says that the level has a node that is not handled here.
	unknown bool
}

// PlanTargets returns the target lists of the nodes that are below root. A node
// without an entry is not covered.
func PlanTargets(root Node) map[Node][]OutputEntry {
	w := &targetWalker{lists: map[Node][]OutputEntry{}, done: map[Node]bool{}, used: map[*SubqueryScan][]OutputEntry{}}
	w.root(root, false)
	forEachPlanNodeDeep(root, func(n Node) {
		for _, l := range NodeSublinks(n) {
			_, exists := l.Expr.(*ExistsExpr)
			w.root(l.Plan, exists)
		}
		switch x := n.(type) {
		case *CTEScan:
			w.root(x.Child, false)
		case *SubqueryScan:
			if _, known := w.lists[x]; known && !w.done[x.Child] {
				w.unused = unusedColumns(x, w.used[x])
			}
			w.root(x.Child, false)
			w.unused = nil
		}
	})
	w.sortMembers(root)
	for _, x := range w.physicalOf {
		// build_physical_tlist also takes the entries that only sort or group.
		if below, own := w.lists[PrintedNode(x.Child)], w.lists[x]; x.resjunk && own != nil && len(below) > len(own) {
			w.lists[x] = append(slices.Clip(own), below[len(own):]...)
		}
	}
	return w.lists
}

// unusedColumns are the columns of a subquery that remove_unused_subquery_outputs
// makes NULL.
func unusedColumns(x *SubqueryScan, used []OutputEntry) map[int]bool {
	var key []OutputEntry
	for n := x.Child; ; {
		var keys []SortKey
		switch y := n.(type) {
		case *Limit:
			n = y.Child
			continue
		case *Project:
			for _, k := range y.orderBy {
				k, ok := relocated(k.Expr, y.Child.Output())
				if e, found := exprEntry(k, y.Child, nil); ok && found {
					key = append(key, e)
				}
			}
			n = y.Child
			continue
		case *LockRows:
			n = y.Child
			continue
		case *Filter:
			n = y.Child
			continue
		case *DistinctOn:
			for _, i := range y.KeyCols {
				e, _ := EntryOf(y, i)
				key = append(key, e)
			}
			n = y.Child
			continue
		case *Aggregate:
			for i := range y.GroupExprs {
				e, _ := EntryOf(y, i)
				key = append(key, e)
			}
			n = y.Child
			continue
		case *WindowAgg, *Distinct, *SetOp, *RecursiveUnion, *ProjectSet:
			return nil
		case *Sort:
			keys, n = y.Keys, y.Child
		case *IncrementalSort:
			keys, n = y.Keys, y.Child
		}
		if keys == nil {
			break
		}
		for i := range keys {
			if e, ok := exprEntry(keys[i].Source(), n, nil); ok {
				key = append(key, e)
			}
		}
	}
	out := map[int]bool{}
	for i, c := range x.schema {
		e, ok := EntryOf(x.Child, i)
		if _, null := e.Expr.(*NullConst); null {
			continue
		}
		if ok && (e.Column.Column != "" || e.Expr != nil && !targetIsVolatile(e.Expr, nil) || e.Agg != nil && e.Index >= len(e.Agg.GroupExprs) && !volatileAggregate(e)) && !hasEntry(key, e) && !slices.ContainsFunc(used, func(u OutputEntry) bool {
			return u.Column.Column == "*" || u.Column.Column == c.Name
		}) {
			out[i] = true
		}
	}
	return out
}

// volatileAggregate reports an aggregate that has to be computed.
func volatileAggregate(e OutputEntry) bool {
	i := e.Index - len(e.Agg.GroupExprs)
	return i < len(e.Agg.Aggs) && slices.ContainsFunc(aggregateArgExprs(&e.Agg.Aggs[i]), func(a Expr) bool { return targetIsVolatile(a, nil) })
}

// root handles the plan n of a query level.
func (w *targetWalker) root(n Node, exists bool) {
	if n == nil || w.done[n] {
		return
	}
	w.done[n] = true
	switch n.(type) {
	case *Update, *Delete:
		if _, ok := changedRowOf(n); !ok {
			return
		}
	case *Merge, *WorkTableScan:
		return
	}
	if d, ok := n.(*CTEDMLPrefix); ok {
		for _, q := range d.DMls {
			w.root(q, false)
		}
		w.root(d.Body, false)
		return
	}
	outer := w.level
	w.level = &targetLevel{root: n, lists: map[Node][]OutputEntry{}}
	defer func() { w.level = outer }()
	if r, ok := changedRowOf(n); ok {
		switch x := n.(type) {
		case *Insert:
			w.insert(x)
		case *Update:
			w.change(r, x.Set, x.Returning)
		case *Delete:
			w.change(r, nil, x.Returning)
		}
		w.keep()
		return
	}
	var list []OutputEntry
	if !exists || !dropsExistsTargets(n) {
		list = w.all(n)
		if isElided(n) {
			for i := range list {
				list[i], _ = entryOf(n, i)
			}
		}
		if w.unused != nil {
			home := computer(n)
			for d, ok := home.(*DistinctOn); ok; d, ok = home.(*DistinctOn) {
				home = computer(d.Child)
			}
			for i := range w.unused {
				list[i] = OutputEntry{Expr: &NullConst{}, Home: home, Type: &n.Output()[i].Type}
			}
		}
		w.unused = nil
		list = w.orderedBy(list, n)
	}
	w.walk(n, append(list, unlockedMarks(n)...), nil, listExact, true)
	w.keep()
}

// keep stores the lists of the level, if it is all known.
func (w *targetWalker) keep() {
	if !w.level.unknown {
		for at, l := range w.level.lists {
			w.lists[at] = l
		}
	}
}

// dropsExistsTargets is the part of simplify_EXISTS_query about the select list,
// which nobody reads.
func dropsExistsTargets(n Node) bool {
	for {
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *Filter:
			n = x.Child
		case *Limit:
			if x.Offset != nil {
				return false
			}
			n = x.Child
		case *Values:
			return x.VirtualSource != nil || len(x.Rows) == 1
		case *Aggregate, *WindowAgg, *SetOp, *ProjectSet, *RecursiveUnion, *LockRows:
			return false
		default:
			return true
		}
	}
}

// unlockedMarks are the row marks of a foreign relation that the server locks,
// so that the plan has no LockRows.
func unlockedMarks(n Node) []OutputEntry {
	for {
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *Filter:
			n = x.Child
		case *Limit:
			n = x.Child
		case *Sort:
			n = x.Child
		case *ForeignScan:
			var out []OutputEntry
			if x.Operation != ForeignSelect || x.target ||
				!slices.ContainsFunc(x.BaseRels(), func(r *ForeignScan) bool { return r.RowMark != 0 }) {
				return nil
			}
			for _, rel := range x.BaseRels() {
				if !rel.target {
					out = append(out, markEntry(leafOutput(rel, "*")))
				}
			}
			return out
		default:
			return nil
		}
	}
}

// orderedBy adds the keys of the level's ORDER BY to the select list, if there
// is no Sort that does it: the rows can come in this order.
func (w *targetWalker) orderedBy(list []OutputEntry, n Node) []OutputEntry {
	for {
		switch x := n.(type) {
		case *Limit:
			n = x.Child
		case *LockRows:
			n = x.Child
		case *Project:
			sorted := PrintedNode(x.Child)
			if l, ok := sorted.(*Limit); ok {
				sorted = PrintedNode(l.Child)
			}
			keys, below, _ := levelSort(sorted)
			for _, k := range x.orderBy {
				if !k.Constant && len(keys) > 0 {
					list, keys = w.sortKeys(list, keys[:1], *below), keys[1:]
				} else if e, ok := planned(k.Expr, x.Child, computer(x.Child)); ok {
					list = addEntries(list, e)
				}
			}
			return list
		default:
			return list
		}
	}
}

// planned is the entry for e, which is over n as n was when the query was
// planned. A column that n does not return any more is one of the scan.
func planned(e Expr, n, home Node) (OutputEntry, bool) {
	if moved, ok := relocated(e, n.Output()); ok {
		out, ok := exprEntry(moved, n, home)
		if out.Expr != nil {
			t := exprType(e)
			out.Type = &t
			reads := false
			walkExprTreeDeep(e, 0, func(x Expr, _ int) { _, col := x.(*ColumnRef); reads = reads || col })
			if !reads {
				out.Over = nil // the same over the input of n
			}
		}
		return out, ok
	}
	if c, ok := e.(*ColumnRef); ok && c.SourceTableIdx != 0 {
		if leaf := scanOfSource(n, c.SourceTableIdx); leaf != nil {
			return OutputEntry{Column: leafOutput(leaf, c.Name)}, true
		}
	}
	return OutputEntry{}, false
}

// relocated is e with its columns looked up by name in schema: e was not kept up
// to date while the plan was changed.
func relocated(e Expr, schema Schema) (Expr, bool) {
	found := true
	out, ok := moveColumns(e, func(int) (int, bool) { return 0, true })
	if !ok {
		return nil, false
	}
	var names []*ColumnRef
	walkExprTree(e, func(x Expr) {
		if c, ok := x.(*ColumnRef); ok {
			names = append(names, c)
		}
	})
	i := 0
	walkExprTree(out, func(x Expr) {
		c, ok := x.(*ColumnRef)
		if !ok {
			return
		}
		same := func(s SchemaColumn) bool { return s.Name == names[i].Name && s.SourceTableIdx == names[i].SourceTableIdx }
		c.Index = names[i].Index
		if c.Index >= len(schema) || !same(schema[c.Index]) {
			// A column of a view has another source.
			if at := slices.IndexFunc(schema, same); at >= 0 || c.Index >= len(schema) || schema[c.Index].Name != c.Name {
				c.Index = at
			}
			found = found && c.Index >= 0
		}
		i++
	})
	return out, found && i == len(names)
}

// all are the entries of the whole row of n.
func (w *targetWalker) all(n Node) []OutputEntry {
	var out []OutputEntry
	for i, c := range n.Output() {
		if !c.Resjunk {
			out = append(out, w.source(n, i))
		}
	}
	return out
}

// source finds what output column i of n is.
func (w *targetWalker) source(n Node, i int) OutputEntry {
	e, ok := EntryOf(n, i)
	if !ok {
		w.level.unknown = true
	}
	return e
}

// isResult says that n is a Result in PostgreSQL's plan, since a Sort cannot
// compute it. EXPLAIN does not show the node.
func (n *Project) isResult() bool {
	if !n.late {
		return false
	}
	switch PrintedNode(n.Child).(type) {
	case *Sort, *IncrementalSort:
		return true
	}
	return false
}

// PrintedNode is the node that EXPLAIN shows for n.
func PrintedNode(n Node) Node {
	for {
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *Filter:
			if cs, ok := x.Child.(*CTEScan); ok {
				return cs
			}
			n = x.Child
		case *CTEScan:
			if !x.Inlined() {
				return n
			}
			n = x.Child
		default:
			return n
		}
	}
}

// computer is the node that computes what a projection over n has in addition
// to the columns of n: a Limit or LockRows does not.
func computer(n Node) Node {
	for {
		n = projector(n)
		switch x := n.(type) {
		case *Limit:
			n = x.Child
		case *LockRows:
			n = x.Child
		default:
			return n
		}
	}
}

// computerOf is computer for the expression e, which a Gather computes if the
// workers may not.
func computerOf(e Expr, n Node) Node {
	if isParallelSafeExpr(e, nil) {
		return computer(n)
	}
	for {
		n = PrintedNode(n)
		switch x := n.(type) {
		case *Sort:
			n = x.Child
		case *IncrementalSort:
			n = x.Child
		case *Materialize:
			n = x.Child
		case *Limit:
			n = x.Child
		case *LockRows:
			n = x.Child
		default:
			return n
		}
	}
}

// projector is the node below n that computes what n sorts or groups by.
func projector(n Node) Node {
	for {
		n = PrintedNode(n)
		switch x := n.(type) {
		case *Sort:
			n = x.Child
		case *IncrementalSort:
			n = x.Child
		case *Materialize:
			n = x.Child
		case *GatherMerge:
			n = x.Child
		case *Gather:
			n = x.Child
		default:
			return n
		}
	}
}

// EntryOfExpr is EntryOf for an expression over the rows of n.
func EntryOfExpr(e Expr, n Node) (OutputEntry, bool) { return exprEntry(e, n, PrintedNode(n)) }

// exprEntry is e over the rows of over, computed by home.
func exprEntry(e Expr, over, home Node) (OutputEntry, bool) {
	e = SortOperand(e) // the operator is a part of the sort operation
	if c, ok := e.(*CastExpr); ok && c.Assigned != nil {
		e = c.Operand // the node above has the assignment
	}
	if c, ok := e.(*ColumnRef); ok && over != nil {
		return EntryOf(over, c.Index)
	}
	if o, ok := e.(*TableOidExpr); ok && over != nil && o.SourceTableIdx != 0 {
		if leaf := scanOfSource(over, o.SourceTableIdx); leaf != nil {
			return OutputEntry{Column: leafOutput(leaf, "tableoid")}, true
		}
	}
	if _, ok := e.(*CTIDExpr); ok && over != nil {
		if leaf := PrintedNode(over); isTargetLeaf(leaf) { // withCtidColumn
			return OutputEntry{Column: leafOutput(leaf, "ctid")}, true
		}
	}
	if r, ok := e.(*RowExpr); ok && over != nil {
		if c, ok := wholeRow(r, func(i int) OutputEntry { c, _ := EntryOf(over, i); return c }); ok {
			return c, true
		}
	}
	if fs, ok := home.(*ForeignScan); ok {
		// The columns below a projection over a grouping are those of the Aggregate.
		if up, agg := fs.Grouping(); up != nil && over != nil && len(over.Output()) == len(agg.schema) {
			for i, o := range up.Out {
				if o.Expr != nil && exprEqual(o.Expr, e) {
					return EntryOf(fs, i)
				}
			}
		}
	}
	if h, ok := holderEntry(e, over); ok {
		return h, true
	}
	return OutputEntry{Expr: e, Over: sameRow(over), Home: home}, true
}

// holderEntry is a PlaceHolder over the rows of over that the scan below the outer
// join computes, where that is all of the subquery.
func holderEntry(e Expr, over Node) (OutputEntry, bool) {
	c, ok := e.(*CaseExpr)
	if !ok || !c.PlaceHolder || over == nil {
		return OutputEntry{}, false
	}
	marker := -1
	walkExprTree(c.Whens[0].When, func(x Expr) {
		if r, ok := x.(*ColumnRef); ok {
			marker = r.Index
		}
	})
	if marker < 0 {
		return OutputEntry{}, false
	}
	// The input of the lowest outer join that can remove the marker.
	var home Node
	for n, i := over, marker; ; {
		if i >= len(n.Output()) {
			return OutputEntry{}, false // the row of a member of an Append has not the marker's place
		}
		var typ JoinType
		switch x := n.(type) {
		case *Project:
			if r, ok := x.Targets[i].(*ColumnRef); ok {
				n, i = x.Child, r.Index
				continue
			}
		case *Filter:
			n = x.Child
			continue
		case *Sort:
			n = x.Child
			continue
		case *IncrementalSort:
			n = x.Child
			continue
		case *Materialize:
			n = x.Child
			continue
		case *Memoize:
			n = x.Child
			continue
		case *Join:
			typ = x.Type
		case *NestedLoopIndexJoin:
			typ = x.Type
		}
		side, at := Node(nil), 0
		switch n.(type) {
		case *Join, *NestedLoopIndexJoin:
			side, at = joinColumn(n, i)
		}
		if side == nil {
			break
		}
		kids, _ := planChildNodes(n)
		if typ == JoinTypeFull || typ == JoinTypeLeft && side != kids[0] || typ == JoinTypeRight && side == kids[0] {
			home = side
		}
		n, i = side, at
	}
	if home == nil {
		return OutputEntry{}, false
	}
	for home = PrintedNode(home); ; home = PrintedNode(home) {
		switch x := home.(type) {
		case *Sort:
			home = x.Child
			continue
		case *IncrementalSort:
			home = x.Child
			continue
		case *Materialize:
			home = x.Child
			continue
		case *Memoize:
			home = x.Child
			continue
		}
		break
	}
	own := true
	walkExprTree(c.Whens[0].Then, func(x Expr) {
		if r, ok := x.(*ColumnRef); ok {
			column, found := EntryOf(over, r.Index)
			own = own && found && returns(home, column)
		}
	})
	return OutputEntry{Expr: c.Whens[0].Then, Over: sameRow(over), Home: home, Nullable: true}, own
}

// sameRow is the node below n that makes the row n passes on, so that one
// expression over both is one entry.
func sameRow(n Node) Node {
	for {
		switch x := n.(type) {
		case *Sort:
			n = x.Child
		case *IncrementalSort:
			n = x.Child
		case *Limit:
			n = x.Child
		case *Materialize:
			n = x.Child
		case *Gather:
			n = x.Child
		case *GatherMerge:
			n = x.Child
		default:
			return n
		}
	}
}

// wholeRow is the entry for a reference to the row of a relation.
func wholeRow(r *RowExpr, column func(int) OutputEntry) (OutputEntry, bool) {
	if r.Constructor || r.Pulled || len(r.Elems) == 0 {
		return OutputEntry{}, false
	}
	c, ok := r.Elems[0].(*ColumnRef)
	if !ok {
		return OutputEntry{}, false
	}
	e := column(c.Index)
	if e.Column.Column == "" {
		return OutputEntry{}, false
	}
	// The row of a subquery that was joined in place is an expression over the
	// relations in it.
	for i, el := range r.Elems {
		c, ok := el.(*ColumnRef)
		if !ok {
			continue
		}
		o := column(c.Index).Column
		if o.Column != "" && (o.RTID != e.Column.RTID || o.Rel != e.Column.Rel || r.RowTypeOID == 0 && i < len(r.FieldNames) && o.Column != r.FieldNames[i]) {
			return OutputEntry{}, false
		}
	}
	e.Column.Column = "*"
	return e, true
}

// WholeRow says which relation's row r is, for an expression over the rows of
// over.
func WholeRow(r *RowExpr, over Node) (RelOutput, bool) {
	e, ok := wholeRow(r, func(i int) OutputEntry { c, _ := EntryOf(over, i); return c })
	return e.Column, ok
}

// scanOfSource finds the scan whose columns have the number src.
func scanOfSource(n Node, src int16) Node {
	if so, ok := n.(*SetOp); ok && !isMemberAppend(so) {
		return nil
	}
	if s := n.Output(); isTargetLeaf(n) {
		if len(s) > 0 && s[0].SourceTableIdx == src {
			return n
		}
		return nil
	}
	kids, _ := planChildNodes(n)
	for _, k := range kids {
		if found := scanOfSource(k, src); found != nil {
			return found
		}
	}
	return nil
}

func isTargetLeaf(n Node) bool {
	switch x := n.(type) {
	case *SetOp:
		return isMemberAppend(x)
	case *SubqueryScan, *CTEScan, *BitmapHeapScan:
		return true
	}
	kids, _ := planChildNodes(n)
	return len(kids) == 0
}

// joinColumn finds output column i of a join in one of its inputs.
func joinColumn(n Node, i int) (Node, int) {
	var outer, inner Node
	var marks []int
	switch x := n.(type) {
	case *Join:
		outer, inner, marks = x.Left, x.Right, x.marks
		if x.Type.IsRightSemiAnti() {
			outer, inner = x.Right, x.Left
		}
	case *NestedLoopIndexJoin:
		outer, inner, marks = x.Outer, x.Inner, x.marks
	}
	w := len(outer.Output())
	switch {
	case i < w:
		return outer, i
	case len(marks) == 0:
		return inner, i - w
	case i-w < len(marks):
		return inner, marks[i-w]
	}
	return nil, 0
}

// EntryOf finds what output column i of n is: it goes down to the relation that
// has the column, or to the node that computes it.
func EntryOf(n Node, i int) (OutputEntry, bool) {
	e, ok := entryOf(n, i)
	if e.Expr != nil && isElided(n) {
		e.Nullable = true // a Var of the subquery, also if it is constant
	}
	return e, ok
}

// entryOf is EntryOf as the query of n itself sees it.
func entryOf(n Node, i int) (OutputEntry, bool) {
	none := OutputEntry{}
	if r, ok := changedRowOf(n); ok {
		return r.returned(i)
	}
	if n == nil || i < 0 || i >= len(n.Output()) {
		return none, false
	}
	switch x := n.(type) {
	case *Project:
		if i >= len(x.Targets) {
			return none, false
		}
		if x.isResult() {
			return exprEntry(x.Targets[i], x.Child, x)
		}
		return exprEntry(x.Targets[i], x.Child, computerOf(x.Targets[i], x.Child))
	case *Result:
		if len(x.Targets) == 0 && x.Child != nil {
			return EntryOf(x.Child, i)
		}
		if i < len(x.Targets) {
			if _, ok := x.Targets[i].(*ColumnRef); ok && x.Child == nil {
				break // a column of the relation that it stands for
			}
			return exprEntry(x.Targets[i], x.Child, x)
		}
	case *Filter:
		if cs, ok := x.Child.(*CTEScan); ok {
			if b, isConst := x.Predicate.(*BooleanConst); !isConst || !b.Value {
				return OutputEntry{Column: leafOutput(cs, cs.schema[i].Name)}, true
			}
		}
		return EntryOf(x.Child, i)
	case *CTEScan:
		if x.Inlined() {
			e, ok := EntryOf(x.Child, i)
			e.Nullable = e.Nullable || e.Expr != nil
			return e, ok
		}
	case *Sort:
		return EntryOf(x.Child, i)
	case *IncrementalSort:
		return EntryOf(x.Child, i)
	case *Limit:
		return EntryOf(x.Child, i)
	case *Materialize:
		return EntryOf(x.Child, i)
	case *Memoize:
		return EntryOf(x.Child, i)
	case *Gather:
		return EntryOf(x.Child, i)
	case *GatherMerge:
		return EntryOf(x.Child, i)
	case *Distinct:
		return EntryOf(x.Child, i)
	case *DistinctOn:
		return EntryOf(x.Child, i)
	case *LockRows:
		for at, c := range x.Child.Output() {
			if c.Resjunk {
				continue
			}
			if i == 0 {
				return EntryOf(x.Child, at)
			}
			i--
		}
		return none, false
	case *Join, *NestedLoopIndexJoin:
		side, at := joinColumn(n, i)
		e, ok := EntryOf(side, at)
		if e.Expr != nil && nullableSide(n, side) {
			e.Nullable = true
		}
		return e, ok
	case *Aggregate:
		switch g := len(x.GroupExprs); {
		case i < g && x.Mode == AggModeFinal && x.PartialSource != nil:
			return EntryOf(x.Child, i) // the keys are written for the input of the partial groups
		case i < g:
			return exprEntry(x.GroupExprs[i], x.Child, projector(x.Child))
		case i < x.GroupingMaskColOffset()+len(x.GroupingMasks):
			return OutputEntry{Agg: x, Index: i, Home: n}, true
		default:
			if at := i - x.GroupingMaskColOffset() - len(x.GroupingMasks); at < len(x.Passthrough) {
				return exprEntry(x.Passthrough[at], x.Child, n)
			}
		}
		return none, false
	case *WindowAgg:
		if i < len(x.Child.Output()) {
			return EntryOf(x.Child, i)
		}
		return OutputEntry{Window: x, Index: i - len(x.Child.Output()), Home: n}, true
	case *SetOp:
		if !isMemberAppend(x) {
			return EntryOf(x.Left, i)
		}
		if GroupsMembers(x) {
			// The Append of the partial results of a partition's partitions prints
			// the names of the first one, that of the query's table its own.
			e, ok := EntryOf(x.Left, i)
			if p := appendParents(x); ok && !x.SubpartitionMerge && len(p) == 1 && p[0].RTID != 0 && e.Column.Column != "" {
				e.Column = RelOutput{RTID: p[0].RTID, Column: e.Column.Column}
			}
			return e, ok
		}
		if n.Output()[i].Resjunk {
			return none, false
		}
		if c := n.Output()[i]; len(x.PartitionwiseParents) > 0 && c.SourceTableIdx != 0 {
			// The layout need not have the order of the parents: that of a
			// partitionwise join, or of index-only scans.
			for _, parent := range x.PartitionwiseParents {
				if parent.RTID != 0 && slices.ContainsFunc(parent.Output(), func(p SchemaColumn) bool {
					return p.SourceTableIdx == c.SourceTableIdx && p.Name == c.Name
				}) {
					return OutputEntry{Column: RelOutput{RTID: parent.RTID, Column: c.Name}}, true
				}
			}
		}
		for _, parent := range appendParents(x) {
			w := visibleWidth(parent.Output())
			if i < w {
				if parent.RTID == 0 {
					return EntryOf(x.Left, i)
				}
				return OutputEntry{Column: RelOutput{RTID: parent.RTID, Column: parent.Output()[i].Name}}, true
			}
			i -= w
		}
		return none, false
	case *RecursiveUnion:
		return EntryOf(x.Anchor, i)
	case *ForeignScan:
		if up, agg := x.Grouping(); up != nil {
			if i >= len(up.Out) {
				return none, false
			}
			if c, ok := up.Out[i].Expr.(*ColumnRef); ok {
				e, ok := none, false
				if at := c.Index - len(agg.GroupExprs) - len(agg.Aggs); c.Index < len(agg.schema) {
					e, ok = EntryOf(agg, c.Index)
				} else if up.pinnedInputs[at] >= 0 {
					e, ok = EntryOf(agg.Child, up.pinnedInputs[at])
				}
				if e.Home != nil {
					e.Home, e.Remote = n, true
				}
				return e, ok
			}
			e := OutputEntry{Expr: up.Out[i].Expr, Over: agg, Home: n, Remote: true}
			if !readsRow(e.Expr) {
				e.Type = &up.Out[i].Type
			}
			return e, true
		}
		if rel, col := x.RelColumn(i); rel != nil && col < len(rel.schema) {
			return OutputEntry{Column: leafOutput(rel, rel.schema[col].Name)}, true
		}
		if x.Rels != nil {
			return none, false
		}
	case *Values:
		if x.VirtualSource != nil {
			break
		}
		if (len(x.Rows) == 1 || x.defaultsFrom > 0 && i >= x.defaultsFrom) && i < len(x.Rows[0]) {
			return OutputEntry{Expr: x.Rows[0][i], Home: n}, true
		}
		return OutputEntry{Column: leafOutput(n, fmt.Sprintf("column%d", i+1))}, true
	case *ProjectSet:
		return x.entry(i)
	case *Merge, *CTEDMLPrefix:
		return none, false
	}
	return OutputEntry{Column: leafOutput(n, n.Output()[i].Name)}, true
}

// nullableSide says that the outer join n can return NULLs for side.
func nullableSide(n, side Node) bool {
	switch x := n.(type) {
	case *Join:
		return x.Type == JoinTypeFull || side == x.Right && x.Type == JoinTypeLeft || side == x.Left && x.Type == JoinTypeRight
	case *NestedLoopIndexJoin:
		return side != x.Outer && x.Type == JoinTypeLeft
	}
	return false
}

// NestLoopConstant says that column i of the input row of n, a constant, went
// through no outer join, and that n is a nested loop: it evaluates the constant
// itself, where a sort or a hash table refers to the input's.
func NestLoopConstant(n Node, i int) bool {
	var left, right Node
	switch x := n.(type) {
	case *Join:
		left, right = x.Left, x.Right
		if x.Algo == JoinAlgoHash || x.Algo == JoinAlgoMerge {
			return false
		}
	case *NestedLoopIndexJoin:
		left, right = x.Outer, x.Inner
	default:
		return false
	}
	if w := len(left.Output()); i >= w {
		left, i = right, i-w
	}
	e, ok := EntryOf(left, i)
	return ok && !e.Nullable
}

func sameEntry(a, b OutputEntry) bool {
	a.Nullable, b.Nullable = false, false
	return a == b || a.Expr != nil && b.Expr != nil && (a.Over == b.Over || !readsRow(a.Expr)) && a.Home == b.Home && exprEqual(a.Expr, b.Expr)
}

func hasEntry(list []OutputEntry, e OutputEntry) bool {
	return slices.ContainsFunc(list, func(o OutputEntry) bool { return sameEntry(o, e) })
}

func addEntries(list []OutputEntry, more ...OutputEntry) []OutputEntry {
	for _, e := range more {
		if !hasEntry(list, e) {
			list = append(list, e)
		}
	}
	return list
}

// reads adds what e reads from a row of over.
func (w *targetWalker) reads(list []OutputEntry, e Expr, over Node) []OutputEntry {
	return w.readsFrom(list, e, over, func(i int) OutputEntry { return w.source(over, i) })
}

// readsFrom adds what e reads: column gives the columns of over, or of the two sides
// of the join over.
func (w *targetWalker) readsFrom(list []OutputEntry, e Expr, over Node, column func(int) OutputEntry) []OutputEntry {
	if e == nil {
		return list
	}
	var row map[Expr]bool // read as a part of a whole row
	walkExprTreeDeep(e, 0, func(x Expr, depth int) {
		if c, ok := x.(*CaseExpr); ok && c.PlaceHolder && depth == 0 {
			if h, ok := holderEntry(c, over); ok {
				list = addEntries(list, h)
				if row == nil {
					row = map[Expr]bool{}
				}
				walkExprTree(c, func(part Expr) { row[part] = true })
			}
		}
		if r, ok := x.(*RowExpr); ok && depth == 0 {
			if c, ok := wholeRow(r, column); ok {
				list = addEntries(list, c)
				if row == nil {
					row = map[Expr]bool{}
				}
				for _, el := range r.Elems {
					row[el] = true
				}
			}
		}
		if c, ok := x.(*ColumnRef); ok && depth == 0 && !row[x] {
			list = addEntries(list, column(c.Index))
		}
		if c, ok := x.(*OuterColumnRef); ok && c.Level == depth && depth > 0 {
			list = addEntries(list, column(c.Index))
		}
	})
	return list
}

// FinishesPartitions says that the partial groups below are those of partitions.
func (n *Aggregate) FinishesPartitions() bool {
	return n.Mode == AggModeFinal && finalOverPartitions(n)
}

// Input is the node that the arguments of the aggregates are written for.
func (n *Aggregate) Input() Node {
	if n.Mode == AggModeFinal && n.PartialSource != nil {
		return n.PartialSource.Child
	}
	return n.Child
}

// callExprs are the expressions of an aggregate call.
func (a *AggregateCall) callExprs() []Expr {
	out := append([]Expr{a.Arg, a.Arg2}, a.ExtraArgs...)
	for _, k := range a.OrderBy {
		out = append(out, k.Expr)
	}
	for _, k := range a.WithinGroupOrderBy {
		out = append(out, k.Expr)
	}
	return append(out, a.Filter)
}

// inputs adds what is read from below home to compute e there.
func (w *targetWalker) inputs(list []OutputEntry, e OutputEntry, home Node) []OutputEntry {
	switch {
	case e.Home != home || home == nil:
		return addEntries(list, e)
	case e.Agg != nil:
		at := e.Index - len(e.Agg.GroupExprs)
		if at >= 0 && at < len(e.Agg.Aggs) {
			for _, x := range e.Agg.Aggs[at].callExprs() {
				list = w.reads(list, x, e.Agg.Input())
			}
		}
	case e.Window != nil:
		f := &e.Window.Funcs[e.Index]
		for _, x := range append(slices.Clone(f.Args), f.Filter) {
			list = w.reads(list, x, e.Window.Child)
		}
	case e.Over != nil:
		for _, r := range w.reads(nil, e.Expr, e.Over) {
			list = w.inputs(list, r, home)
		}
	}
	return list
}

func (w *targetWalker) inputsOf(list []OutputEntry, home Node) []OutputEntry {
	var out []OutputEntry
	for _, e := range list {
		out = w.inputs(out, e, home)
	}
	return out
}

// owns says that the scan leaf returns e.
func owns(leaf Node, e OutputEntry) bool {
	if e.Column.Column == "" {
		return e.Home == leaf
	}
	if fs, ok := leaf.(*ForeignScan); ok && fs.Rels != nil {
		return slices.ContainsFunc(fs.Rels, func(rel *ForeignScan) bool { return owns(rel, e) })
	}
	if _, ok := leaf.(*Result); ok {
		// It can stand for the table to change.
		switch e.Column.Rel.(type) {
		case *Update, *Delete:
			return true
		}
	}
	return e.Column == leafOutput(leaf, e.Column.Column)
}

// elided handles the plan n of a subquery that has no Subquery Scan. need and extra
// are what the query around it reads.
func (w *targetWalker) elided(n Node, need, extra []OutputEntry) []OutputEntry {
	var used []OutputEntry
	for i, c := range n.Output() {
		if e, ok := EntryOf(n, i); !ok || hasEntry(need, e) || hasEntry(extra, e) {
			used = append(used, OutputEntry{Column: RelOutput{Column: c.Name}})
		}
	}
	w.unused = unusedColumns(&SubqueryScan{Child: n, schema: n.Output()}, used)
	w.root(n, false)
	top := PrintedNode(n)
	if list := slices.Clone(w.lists[top]); list != nil {
		for i := range list {
			list[i].Nullable = list[i].Nullable || list[i].Expr != nil
		}
		w.lists[HashAbove{top}] = list
	}
	return w.all(n)
}

// walk sets the lists of n and the nodes below it. need has what is read above
// n, extra what a condition above the node that n stands for reads. With target,
// need is the list to return; else it is about more relations than n has, and
// the order is that of the relations.
func (w *targetWalker) walk(n Node, need, extra []OutputEntry, flags int, target bool) []OutputEntry {
	if n != w.level.root && isElided(n) {
		f, ok := n.(*ForeignScan)
		if ok {
			up, _ := f.Grouping()
			ok = up != nil // w.foreign gives its list
		}
		if !ok {
			return w.elided(n, need, extra)
		}
	}
	need = slices.Clip(need)
	var out []OutputEntry
	switch n.(type) {
	case *Aggregate, *WindowAgg, *Distinct, *DistinctOn:
		u, _ := n.(*DistinctOn)
		if !target && (u == nil || !u.semiJoin) {
			// A subquery that has no node of its own: the list is the subquery's.
			var own []OutputEntry
			agg, _ := n.(*Aggregate)
			for i, e := range w.all(n) {
				if hasEntry(need, e) || agg != nil && i < len(agg.GroupExprs) {
					own = append(own, e)
				}
			}
			for _, e := range need {
				if e.Home == n || (agg == nil || !agg.FinishesPartitions()) && returns(n, e) {
					own = addEntries(own, e)
				}
			}
			need = own
		}
	}
	switch x := n.(type) {
	case nil:
		return nil
	case *Project:
		if x.isResult() {
			// make_sort_input_target: first what is not left to the Result.
			var below, late []OutputEntry
			for _, e := range need {
				if e.Home == Node(x) {
					late = append(late, e)
				} else {
					below = addEntries(below, e)
				}
			}
			w.walk(x.Child, addEntries(below, w.inputsOf(late, x)...), extra, flags, true)
			return need
		}
		return w.walk(x.Child, need, extra, flags, target)
	case *Filter:
		if cs, ok := x.Child.(*CTEScan); ok {
			out = w.leaf(cs, need, flags, target)
			w.level.lists[cs] = out
			break
		}
		return w.walk(x.Child, need, w.reads(slices.Clip(extra), x.Predicate, x.Child), flags, target)
	case *Sort:
		out = w.walk(x.Child, w.sortKeys(need, x.Keys, x.Child), extra, flags|listSmall, target)
	case *IncrementalSort:
		out = w.walk(x.Child, w.sortKeys(need, x.Keys, x.Child), extra, flags|listSmall, target)
	case *Limit:
		out = w.walk(x.Child, need, extra, flags, target)
	case *Materialize:
		if flags&listMerged != 0 {
			flags &^= listMerged
		} else {
			flags |= listSmall
		}
		out = w.walk(x.Child, need, extra, flags, target)
	case *Memoize:
		out = w.walk(x.Child, need, extra, flags|listSmall, target)
	case *Gather:
		out = w.gather(n, x.Child, need, extra, target)
	case *GatherMerge:
		out = w.gather(n, x.Child, w.sortKeys(need, x.Keys, x.Child), extra, target)
	case *LockRows:
		w.members, w.roots = x.members, foreignRoots(x.Child, x.members)
		if keys, below, ok := levelSort(PrintedNode(x.Child)); ok {
			need = w.sortKeys(need, keys, *below) // ORDER BY is in the list before the marks
		}
		marks, identity := x.RowMarkOutputs()
		w.addedLate(identity)
		for _, m := range slices.Concat(marks, identity) {
			need = append(need, markEntry(m)) // again if the query selects it too
		}
		out = w.walk(x.Child, need, extra, listExact, target)
	case *Distinct:
		w.level.labels = w.all(n)
		out = addEntries(w.all(n), need...)
		below := w.walk(x.Child, out, extra, listLabel, true)
		switch c := PrintedNode(x.Child).(type) {
		case *WindowAgg:
			out = addEntries(out, below...) // the target of the input is that of DISTINCT
		case *ForeignScan:
			if up, _ := c.Grouping(); up != nil {
				out = addEntries(out, below...)
			}
		}
		// A sort-group reference makes a Var also of a constant, only here
		// (set_upper_references).
		own := slices.Clone(out)
		for i := range own {
			own[i].Nullable = own[i].Nullable || own[i].Expr != nil
		}
		w.level.lists[n] = own
		return out
	case *DistinctOn:
		var keys []OutputEntry
		for _, i := range x.KeyCols {
			keys = append(keys, w.source(n, i))
		}
		w.level.labels = keys
		out = w.walk(x.Child, addEntries(need, keys...), extra, flags|listLabel, target)
	case *Aggregate:
		out = w.aggregate(x, need, extra)
	case *WindowAgg:
		out = w.window(x, need, extra)
	case *Join:
		out = w.join(x, x.Left, x.Right, need, extra, target)
	case *NestedLoopIndexJoin:
		inner := x.Inner
		if x.InnerMemo != nil {
			inner = x.InnerMemo
		}
		out = w.join(x, x.Outer, inner, need, extra, target)
	case *Result:
		if x.Child == nil {
			out = w.leaf(n, need, listExact, target)
			break
		}
		out = need
		if !target {
			out = w.ordered(need, nil, func(e OutputEntry) bool { return returns(x.Child, e) || e.Home == n })
		}
		// The plan below a gating Result keeps the target of its relation
		// (create_gating_plan).
		w.walk(x.Child, w.inputsOf(out, n), extra, 0, target && x.OneTimeFilter == nil)
	case *SetOp:
		out = w.setOp(x, need, target)
	case *RecursiveUnion:
		w.root(x.Anchor, false)
		w.root(x.Recursive, false)
		out = need
	case *CTEScan:
		if !x.Inlined() {
			out = w.leaf(n, need, flags, target)
			break
		}
		w.root(x.Child, false)
		return w.all(n)
	case *ProjectSet:
		if !isSelectListProjectSet(x) || ProjectSetNeedsResult(x) {
			w.level.unknown = true
			break
		}
		out = w.setList(x, need, extra)
	case *ForeignScan:
		out = w.foreign(x, need, flags, target)
	default:
		if sq, ok := n.(*SubqueryScan); ok {
			for _, e := range append(need, extra...) {
				if owns(sq, e) {
					w.used[sq] = append(w.used[sq], e)
				}
			}
		}
		out = w.leaf(n, need, flags, target)
	}
	w.level.lists[n] = out
	return out
}

// markEntry is the junk column c. The row of a UNION ALL that is pulled up is an
// expression, which each member computes.
func markEntry(c RelOutput) OutputEntry {
	if c.Column == "*" && c.Rel != nil {
		if u := PrintedNode(c.Rel); simpleUnionAll(u) {
			row := &RowExpr{pos: u.Pos(), Constructor: true}
			for i, col := range u.Output() {
				if !col.Resjunk {
					row.Elems = append(row.Elems, &ColumnRef{pos: u.Pos(), Index: i, Name: col.Name, Type: col.Type, SourceTableIdx: col.SourceTableIdx})
					row.Types = append(row.Types, col.Type)
				}
			}
			return OutputEntry{Expr: row, Over: u, Home: u}
		}
	}
	return OutputEntry{Column: c}
}

// attr is the column that e is: a row that a UNION ALL returns is one, too.
func (e OutputEntry) attr() RelOutput {
	if _, row := e.Expr.(*RowExpr); row && simpleUnionAll(e.Home) {
		return RelOutput{Rel: e.Home, Column: "*"}
	}
	return e.Column
}

// sortKeys adds the keys to the list of a node that sorts the rows of child.
func (w *targetWalker) sortKeys(list []OutputEntry, keys []SortKey, child Node) []OutputEntry {
	for i := range keys {
		e, ok := w.keyEntry(keys[i], child)
		if !ok {
			w.level.unknown = true
		}
		list = addEntries(list, e)
	}
	return list
}

// keyEntry is the column of child's list by which it is sorted.
func (w *targetWalker) keyEntry(key SortKey, child Node) (OutputEntry, bool) {
	over := child
	if key.Input == nil {
		over = UnplacedInput(child)
	}
	e, ok := exprEntry(key.Source(), over, projector(child))
	if c, isCollate := e.Expr.(*CollateExpr); isCollate {
		// A collation is part of the sort operation. Another one than that
		// of the operand also needs a RelabelType, which is not the column.
		// A name has collation "C".
		t, known := ExprResultType(c.Operand)
		if !known || t.Name == "name" && c.CollationName == "C" {
			var operand bool
			e, operand = exprEntry(c.Operand, over, projector(child))
			ok = ok && operand
		}
	}
	return e, ok
}

// addedLate notes columns that are in the target list of a relation after all others.
func (w *targetWalker) addedLate(columns []RelOutput) {
	w.late = map[RelOutput]bool{}
	for _, c := range columns {
		w.late[c] = true
	}
}

// ordered are the entries of list that keep wants, in the order of the
// relation's columns. Those of a foreign join are its relations' one after the
// other.
func (w *targetWalker) ordered(list []OutputEntry, joined *ForeignScan, keep func(OutputEntry) bool) []OutputEntry {
	var out []OutputEntry
	for _, e := range list {
		if keep(e) {
			out = append(out, e)
		}
	}
	at := func(e OutputEntry) int {
		if i, ok := w.level.attrs[w.attr(e)]; ok {
			return i
		}
		return len(w.level.attrs)
	}
	if joined != nil {
		attr := at
		at = func(e OutputEntry) int {
			rel := slices.IndexFunc(joined.Rels, func(r *ForeignScan) bool { return owns(r, e) })
			if rel < 0 {
				rel = len(joined.Rels) // computed from the join
			}
			return rel*(len(w.level.attrs)+1) + attr(e)
		}
	}
	slices.SortStableFunc(out, func(a, b OutputEntry) int { return at(a) - at(b) })
	return out
}

// leaf is the list of a scan.
func (w *targetWalker) leaf(n Node, need []OutputEntry, flags int, target bool) []OutputEntry {
	var out []OutputEntry
	if target {
		for _, e := range need {
			if owns(n, e) {
				out = append(out, e)
			}
		}
	} else {
		joined, _ := n.(*ForeignScan)
		if joined != nil && joined.Rels == nil {
			joined = nil
		}
		out = w.ordered(need, joined, func(e OutputEntry) bool { return owns(n, e) })
	}
	if w.members[leafRTID(n)] != 0 {
		// expand_inherited_rtentry adds these after all others.
		late := lateMarks(n, w.roots[w.members[leafRTID(n)]], w.tree)
		slices.SortStableFunc(out, func(a, b OutputEntry) int {
			return slices.Index(late, a.Column.Column) - slices.Index(late, b.Column.Column)
		})
	}
	if row, ok := w.physical(n, out, flags); ok {
		return row
	}
	return out
}

// foreign is the list of a foreign scan. That of a grouping has all that the
// query computes from the groups.
func (w *targetWalker) foreign(x *ForeignScan, need []OutputEntry, flags int, target bool) []OutputEntry {
	up, _ := x.Grouping()
	if up == nil {
		out := w.leaf(x, need, flags, target)
		if _, all := w.physical(x, out, flags); !all && !target {
			// attr_needed: also the columns of join clauses that the plan does
			// not have here. Those of a value that is computed here are not above.
			var own []OutputEntry
			for _, e := range out {
				if e.Expr != nil && e.Home == Node(x) {
					own = w.inputs(own, e, x)
				}
			}
			for i, c := range x.Output() {
				if i < len(x.Above) && x.Above[i] && !c.Resjunk && !systemColumn(c.Name) {
					if e := w.source(x, i); !hasEntry(own, e) {
						out = addEntries(out, e)
					}
				}
			}
		}
		if x.localJoin != nil {
			// It returns all that is fetched: also what the conditions above the
			// join read (build_tlist_to_deparse).
			fetched := slices.Clone(out)
			for i, c := range x.Output() {
				if i < len(x.Needed) && x.Needed[i] && !c.Resjunk && !systemColumn(c.Name) {
					fetched = addEntries(fetched, w.source(x, i))
				}
			}
			columns := w.inputsOf(fetched, x)
			if so, ok := PrintedNode(x.localJoin).(*Sort); ok {
				// The path has the values that the scan computes, but the server
				// sends only columns: change_plan_targetlist, and a Sort does not
				// project.
				list := slices.Clone(fetched)
				for i, e := range list {
					if e.Expr != nil && e.Home == Node(x) {
						list[i].Home = PrintedNode(so.Child)
					}
				}
				if list = addEntries(list, columns...); len(list) > len(columns) {
					w.level.lists[ResultAbove{Node: so}] = columns
					columns = list
				}
			}
			w.walk(x.localJoin, columns, nil, listExact, true)
		}
		return out
	}
	whole := func(e OutputEntry) bool {
		if _, null := e.Expr.(*NullConst); null && !slices.Contains(up.TargetAt, -1) {
			return true // a column that is not read
		}
		for i := range up.Out {
			if sameEntry(w.source(x, i), e) {
				return true
			}
		}
		return false
	}
	var out, here []OutputEntry
	for _, e := range need {
		if !whole(e) && e.Home == Node(x) {
			here = append(here, e)
		}
	}
	for _, at := range up.TargetAt {
		switch {
		case at >= 0:
			out = append(out, w.source(x, at)) // a column can be selected twice
		case len(here) > 0:
			out, here = append(out, here[0]), here[1:]
		}
	}
	return append(out, here...)
}

// physical is the row of the table that is scanned, if use_physical_tlist takes
// that for the list.
func (w *targetWalker) physical(n Node, list []OutputEntry, flags int) ([]OutputEntry, bool) {
	if flags&(listExact|listSmall) != 0 || w.joinedMembers {
		return nil, false
	}
	if x, ok := n.(interface{ isLoneMember() bool }); ok && x.isLoneMember() {
		return nil, false
	}
	dropped := false
	switch x := n.(type) {
	case *SeqScan:
		if x.LockParentOID != 0 || x.InheritParentOID != 0 {
			return nil, false // RELOPT_OTHER_MEMBER_REL
		}
		dropped = tableDropsColumn(x.Table)
	case *TidScan:
		if x.LockParentOID != 0 {
			return nil, false
		}
		dropped = tableDropsColumn(x.Table)
	case *IndexScan:
		dropped = tableDropsColumn(x.Table)
	case *BitmapHeapScan:
		if len(list) == 0 {
			return nil, false
		}
		dropped = tableDropsColumn(x.Table)
	case *ForeignScan:
		if x.Rels != nil || x.alone || x.LockParentOID != 0 || x.InheritParentOID != 0 {
			return nil, false
		}
		dropped = tableDropsColumn(x.Table)
		if up, _ := x.Grouping(); up != nil {
			return nil, false
		}
	case *IndexOnlyScan, *Values, *SubqueryScan, *CTEScan, *MaterializedCTEScan, *WorkTableScan, *GenerateSeries,
		*GenerateSubscripts, *FromUnnest, *UserSrfScan:
	default:
		return nil, false
	}
	labels := map[RelOutput]bool{}
	for _, e := range list {
		if e.Column.Column == "" || systemColumn(e.Column.Column) {
			return nil, false
		}
	}
	if flags&listLabel != 0 {
		for _, e := range w.level.labels {
			if e.Column.Column == "" || labels[e.Column] {
				return nil, false
			}
			labels[e.Column] = true
		}
	}
	if dropped {
		// build_physical_tlist gives up: the list the relation has by itself.
		if w.level.attrs == nil {
			w.level.attrs = w.attrs(n, list, nil)
		}
		return w.ordered(list, nil, func(OutputEntry) bool { return true }), true
	}
	if sq, ok := n.(*SubqueryScan); ok {
		w.physicalOf = append(w.physicalOf, sq)
	}
	var out []OutputEntry
	for i, c := range n.Output() {
		if c.Resjunk || systemColumn(c.Name) {
			continue
		}
		if cs, ok := n.(*CTEScan); ok {
			out = append(out, OutputEntry{Column: leafOutput(cs, c.Name)})
			continue
		}
		out = append(out, w.source(n, i))
	}
	return out, len(out) > 0
}

func systemColumn(name string) bool {
	switch name {
	case "*", "ctid", "tableoid", "xmin", "xmax", "cmin", "cmax":
		return true
	}
	return false
}

// returns says that e comes out of n.
func returns(n Node, e OutputEntry) bool {
	found := false
	forEachPlanNode(n, func(at Node) bool {
		if so, ok := at.(*SetOp); ok {
			found = found || e.Home == at
			if isMemberAppend(so) {
				for _, p := range appendParents(so) {
					found = found || p.RTID != 0 && p.RTID == e.Column.RTID
				}
			} else if kids, _ := planChildNodes(so); len(kids) > 0 {
				found = found || returns(kids[0], e)
			}
			return false
		}
		if cs, ok := at.(*CTEScan); ok && !cs.Inlined() || isTargetLeaf(at) {
			found = found || owns(at, e)
			return ok && cs.Inlined()
		}
		found = found || e.Home != nil && e.Home == at
		return !found
	})
	return found
}

// forEachPlanNode visits n and what is below it while visit returns true.
func forEachPlanNode(n Node, visit func(Node) bool) {
	if n == nil || !visit(n) {
		return
	}
	kids, _ := planChildNodes(n)
	for _, k := range kids {
		forEachPlanNode(k, visit)
	}
}

// grouped adds the items of GROUP BY to the select list, also those that x does
// not group by since they are constant.
func (w *targetWalker) grouped(list []OutputEntry, x *Aggregate, groups []OutputEntry) []OutputEntry {
	for _, it := range x.Written {
		if it.Key >= 0 && it.Key < len(groups) {
			list = addEntries(list, groups[it.Key])
			continue
		}
		if it.Target >= 0 {
			continue
		}
		if e, ok := planned(it.Expr, x.Child, x); ok {
			list = addEntries(list, e)
		}
	}
	return addEntries(list, groups...)
}

// groupedBelow is grouped for a grouping n below windows, here or remote.
func (w *targetWalker) groupedBelow(list []OutputEntry, n Node) []OutputEntry {
	switch x := n.(type) {
	case *Aggregate:
		var groups []OutputEntry
		for i := range x.GroupExprs {
			groups = append(groups, w.source(x, i))
		}
		return w.grouped(list, x, groups)
	case *ForeignScan:
		up, _ := x.Grouping()
		if up == nil {
			break
		}
		for _, g := range up.Clause {
			if at := up.TargetAt[g.Target]; at >= 0 {
				list = addEntries(list, w.source(x, at))
			}
		}
	}
	return list
}

func (w *targetWalker) aggregate(x *Aggregate, need, extra []OutputEntry) []OutputEntry {
	var groups []OutputEntry
	for i := range x.GroupExprs {
		groups = append(groups, w.source(x, i))
	}
	list := w.grouped(need, x, groups)
	if x.Mode == AggModePartial {
		list = w.all(x)
	}
	var input []OutputEntry
	if x.Mode == AggModeFinal && x.PartialSource != nil {
		if input = w.all(x.PartialSource); finalOverPartitions(x) {
			input = w.all(x.Child)
		}
	} else {
		// make_group_input_target: first the keys, in the order of the select
		// list, then what the rest is computed from.
		for _, e := range list {
			if hasEntry(groups, e) {
				input = addEntries(input, e)
			}
		}
		for _, e := range slices.Concat(list, extra) {
			if !hasEntry(groups, e) {
				input = w.inputs(input, e, x)
			}
		}
	}
	w.level.labels = groups
	w.walk(x.Child, input, nil, listLabel, true)
	return list
}

// windowKeys are the columns of ORDER BY and PARTITION BY.
func (w *targetWalker) windowKeys(x *WindowAgg) []OutputEntry {
	keys := w.sortKeys(nil, x.OrderBy, x.Child)
	for _, e := range x.PartitionBy {
		k, _ := exprEntry(e, x.Child, projector(x.Child))
		keys = addEntries(keys, k)
	}
	return keys
}

// constantKeys are the items of PARTITION BY that x does not group by.
func (x *WindowAgg) constantKeys() []OutputEntry {
	if len(x.partition) == len(x.PartitionBy) {
		return nil
	}
	var out []OutputEntry
	for _, e := range x.partition {
		if k, ok := planned(e, x.Child, x); ok {
			out = addEntries(out, k)
		}
	}
	return out
}

// allWindowKeys are the keys of x, the first window, of those below it and of the
// groups.
func (w *targetWalker) allWindowKeys(x *WindowAgg) []OutputEntry {
	first := w.windowKeys(x)
	for below := projector(x.Child); ; {
		if b, ok := below.(*WindowAgg); ok {
			first = append(first, w.windowKeys(b)...)
			below = projector(b.Child)
			continue
		}
		if agg, ok := below.(*Aggregate); ok {
			for i := range agg.GroupExprs {
				first = append(first, w.source(agg, i))
			}
		} else if fs, ok := below.(*ForeignScan); ok {
			if up, agg := fs.Grouping(); up != nil {
				for i, o := range up.Out {
					if c, ok := o.Expr.(*ColumnRef); ok && c.Index < len(agg.GroupExprs) {
						first = append(first, w.source(fs, i))
					}
				}
			}
		}
		return first
	}
}

// window is make_window_input_target: the keys of the windows and the columns
// of the select list, then what else is needed.
func (w *targetWalker) window(x *WindowAgg, need, extra []OutputEntry) []OutputEntry {
	keys := w.windowKeys(x)
	if w.level.windows == nil {
		// The keys of all windows are in the query's list (transformWindowDefinitions).
		w.level.windows = append([]OutputEntry{}, w.allWindowKeys(x)...) // not nil for OVER ()
		defer func() { w.level.windows = nil }()
		below := projector(x.Child)
		for {
			b, ok := below.(*WindowAgg)
			if !ok {
				break
			}
			below = projector(b.Child)
		}
		need = addEntries(w.groupedBelow(need, below), keys...)
		need = addEntries(need, x.constantKeys()...)
		for below = projector(x.Child); ; {
			b, ok := below.(*WindowAgg)
			if !ok {
				break
			}
			need = addEntries(addEntries(need, w.windowKeys(b)...), b.constantKeys()...)
			below = projector(b.Child)
		}
	}
	// make_window_input_target: first the keys of windows and groups, in the
	// order of the query's list.
	var input []OutputEntry
	for _, e := range need {
		if hasEntry(w.level.windows, e) {
			input = append(input, e)
		}
	}
	input = addEntries(input, keys...)
	// The functions of the windows below come after all columns.
	var below []OutputEntry
	for _, e := range slices.Concat(need, extra) {
		if e.Window != nil && e.Window != x {
			below = append(below, e)
			continue
		}
		input = w.inputs(input, e, x)
	}
	for i := range x.Funcs {
		input = w.inputs(input, OutputEntry{Window: x, Index: i, Home: x}, x)
	}
	input = addEntries(input, below...)
	w.level.labels = keys
	w.walk(x.Child, input, nil, listLabel|listSmall, true)
	return need
}

// gather is for a Gather, which computes what the workers may not.
func (w *targetWalker) gather(n, child Node, need, extra []OutputEntry, target bool) []OutputEntry {
	here := func(e OutputEntry) bool { return e.Home == n }
	if !slices.ContainsFunc(need, here) {
		return w.walk(child, need, extra, listExact, target)
	}
	below := w.walk(child, w.inputsOf(need, n), extra, listExact, target)
	var out []OutputEntry
	for _, e := range need {
		if target || here(e) || hasEntry(below, e) {
			out = append(out, e)
		}
	}
	return out
}

func (w *targetWalker) join(n, left, right Node, need, extra []OutputEntry, target bool) []OutputEntry {
	if w.level.attrs == nil {
		w.level.attrs = w.attrs(n, need, extra)
	}
	below := addEntries(w.inputsOf(need, n), extra...)
	for _, q := range joinQuals(n) {
		below = w.readsFrom(below, q, n, w.pair(left, right))
	}
	below = w.constJoinReads(below, constJoinsAt(n), left, right)
	below = w.parameters(below, left, right)
	leftFlags, rightFlags := 0, 0
	first, second := left, right
	inner := true
	if j, ok := n.(*Join); ok {
		inner = j.Type == JoinTypeInner
		if j.Algo == JoinAlgoHash {
			if j.BuildLeft {
				leftFlags = listSmall
			} else {
				rightFlags = listSmall
			}
		}
		if _, ok := PrintedNode(right).(*Materialize); ok && j.Algo == JoinAlgoMerge {
			rightFlags = listMerged
		}
		switch j.Type {
		case JoinTypeRight, JoinTypeRightSemi, JoinTypeRightAnti:
			first, second = right, left
		}
	} else if nl, ok := n.(*NestedLoopIndexJoin); ok {
		inner = nl.Type == JoinTypeInner
	}
	if inner && rightFirst(n, left, right) {
		first, second = right, left
	}
	lists := map[Node][]OutputEntry{
		left:  w.walk(left, below, nil, leftFlags, false),
		right: w.walk(right, below, nil, rightFlags, false),
	}
	if target {
		return need
	}
	var out []OutputEntry
	for _, side := range []Node{first, second} {
		list := lists[side]
		if isTargetLeaf(PrintedNode(side)) {
			// The row of the table that a scan returns is not its reltarget.
			list = w.ordered(list, nil, func(OutputEntry) bool { return true })
		}
		for _, e := range list {
			if hasEntry(need, e) {
				out = append(out, e)
			}
		}
	}
	for _, e := range need {
		if e.Home == n {
			out = append(out, e)
		}
	}
	return out
}

// pair finds the columns of the row of two inputs.
func (w *targetWalker) pair(left, right Node) func(int) OutputEntry {
	return func(i int) OutputEntry {
		if at := len(left.Output()); i >= at {
			return w.source(right, i-at)
		}
		return w.source(left, i)
	}
}

// parameters adds what right reads from the current row of left.
func (w *targetWalker) parameters(list []OutputEntry, left, right Node) []OutputEntry {
	walkPlanExprsDeep(right, 1, func(e Expr, depth int) {
		if o, ok := e.(*OuterColumnRef); ok && o.Level == depth && o.Index < len(left.Output()) {
			list = addEntries(list, w.source(left, o.Index))
		}
	})
	return w.paramColumns(list, left, right, 1)
}

// paramColumns adds the columns of the scans below n that a clause with a
// parameter of the join compares. The scan checks the clause, but it is a join
// clause: attr_needed has its columns. The keys of an index scan directly below
// the join are ColumnRefs over left.
func (w *targetWalker) paramColumns(list []OutputEntry, left, n Node, depth int) []OutputEntry {
	outer := func(e Expr) bool {
		found := false
		walkExprTree(e, func(x Expr) {
			o, ok := x.(*OuterColumnRef)
			found = found || ok && o.Level == depth
		})
		return found
	}
	keys := func(idx *catalog.Index, keys []Expr, first int) {
		for i, k := range keys {
			if at := first + i; k != nil && at < len(idx.Columns) && idx.Columns[at] != "" {
				read := outer(k)
				if depth == 1 && len(left.Output()) > 0 {
					for _, e := range w.reads(nil, k, left) {
						list, read = addEntries(list, e), true
					}
				}
				if !read {
					continue
				}
				list = addEntries(list, OutputEntry{Column: leafOutput(n, idx.Columns[at])})
			}
		}
	}
	arrays := func(idx *catalog.Index, array []Expr, tail []SAOPTailKey, first int) {
		for _, k := range array {
			keys(idx, []Expr{k}, first)
		}
		for i, t := range tail {
			for _, k := range t.Keys {
				keys(idx, []Expr{k}, first+1+i)
			}
		}
	}
	switch x := n.(type) {
	case nil:
		return list
	case *NestedLoopIndexJoin:
		return w.paramColumns(w.paramColumns(list, left, x.Outer, depth), left, x.Inner, depth+1)
	case *Filter:
		for _, q := range splitConjuncts(x.Predicate, nil) {
			if outer(q) {
				list = w.reads(list, q, x.Child)
			}
		}
	case *IndexScan:
		keys(x.Index, []Expr{x.Key}, 0)
		keys(x.Index, x.Keys, x.SkipPrefix)
		keys(x.Index, x.RangePrefix, 0)
		arrays(x.Index, x.SAOPKeys, x.SAOPTail, len(x.RangePrefix))
		keys(x.Index, []Expr{x.LowKey}, x.boundColumn())
		keys(x.Index, []Expr{x.HighKey}, x.boundColumn())
	case *IndexOnlyScan:
		keys(x.Index, []Expr{x.Key}, 0)
		keys(x.Index, x.Keys, 0)
		arrays(x.Index, x.SAOPKeys, x.SAOPTail, len(x.Keys))
		keys(x.Index, []Expr{x.LowKey}, x.boundColumn())
		keys(x.Index, []Expr{x.HighKey}, x.boundColumn())
	}
	kids, _ := planChildNodes(n)
	for _, k := range kids {
		list = w.paramColumns(list, left, k, depth)
	}
	return list
}

func joinQuals(n Node) []Expr {
	var quals []Expr
	add := func(e Expr) {
		for _, c := range splitConjuncts(e, nil) {
			if c != nil && !slices.Contains(quals, c) {
				quals = append(quals, c)
			}
		}
	}
	switch x := n.(type) {
	case *Join:
		add(x.Predicate)
		add(x.LeftKey)
		add(x.RightKey)
		for _, k := range x.HashKeys {
			add(k.Left)
			add(k.Right)
		}
	case *NestedLoopIndexJoin:
		add(x.Predicate)
	}
	return quals
}

func constJoinsAt(n Node) []constJoin {
	switch x := n.(type) {
	case *Join:
		return x.constJoins
	case *NestedLoopIndexJoin:
		return x.constJoins
	}
	return nil
}

// tableDropsColumn reports a dropped column: build_physical_tlist gives up then.
func tableDropsColumn(t *catalog.Table) bool {
	return t == nil || t.ForeignDroppedColumn || len(t.DroppedBefore) > 0 || slices.ContainsFunc(t.Columns, func(c catalog.Column) bool { return c.Dropped })
}

// plain adds the columns of relations that e is computed from.
func (w *targetWalker) plain(list []OutputEntry, e OutputEntry) []OutputEntry {
	if e.Home == nil || e.attr() != e.Column {
		return addEntries(list, e)
	}
	for _, r := range w.inputs(nil, e, e.Home) {
		list = w.plain(list, r)
	}
	return list
}

// sameAttrs makes the columns of the member m of an Append those of its first
// member for targetLevel.attrs: PostgreSQL translates the target lists of the
// parents.
func (w *targetWalker) sameAttrs(m, first Node, columns int) {
	if w.level.parents == nil {
		w.level.parents = map[RelOutput]RelOutput{}
	}
	for i := range columns {
		from, to := w.plain(nil, w.source(first, i)), w.plain(nil, w.source(m, i))
		if len(from) != len(to) {
			continue
		}
		for j := range to {
			if a, b := w.attr(from[j]), to[j].attr(); a != b {
				w.level.parents[b] = a
			}
		}
	}
}

// attr is the key of e in targetLevel.attrs.
func (w *targetWalker) attr(e OutputEntry) RelOutput {
	if p, ok := w.level.parents[e.attr()]; ok {
		return p
	}
	return e.attr()
}

// attrs numbers the columns in the order in which they get into the target lists
// of their relations: those of the select list, then those of the join clauses
// as written (build_base_rel_tlists, deconstruct_jointree).
func (w *targetWalker) attrs(top Node, need, extra []OutputEntry) map[RelOutput]int {
	var list, holders []OutputEntry
	late := false
	var plain func(OutputEntry)
	plain = func(e OutputEntry) {
		if e.Expr != nil && e.Nullable && !late {
			// fix_placeholder_input_needed_levels comes after all clauses.
			holders = append(holders, e)
			return
		}
		if e.Home == nil || e.attr() != e.Column {
			list = addEntries(list, e)
			return
		}
		for _, r := range w.inputs(nil, e, e.Home) {
			plain(r)
		}
	}
	if row, ok := changedRowOf(w.level.root); !ok || row.rows == nil { // or need has all of them
		for _, e := range w.all(w.level.root) {
			plain(e)
		}
	}
	for _, e := range slices.Concat(need, extra) {
		plain(e)
	}
	type clause struct {
		pos   int
		reads []OutputEntry
	}
	var clauses []clause
	add := func(e Expr, over Node, column func(int) OutputEntry) {
		pos := 0
		walkExprTree(e, func(x Expr) {
			if c, ok := x.(*ColumnRef); ok && c.pos > 0 && (pos == 0 || c.pos < pos) {
				pos = c.pos
			}
		})
		clauses = append(clauses, clause{pos, w.readsFrom(nil, e, over, column)})
	}
	var visit func(n Node) bool
	visit = func(n Node) bool {
		switch x := n.(type) {
		case *ForeignScan:
			if x.localJoin != nil {
				forEachPlanNode(x.localJoin, visit)
			}
		case *Join:
			for _, q := range joinQuals(x) {
				add(q, n, w.pair(x.Left, x.Right))
			}
			for i, c := range x.constJoins {
				clauses = append(clauses, clause{c.pos, w.constJoinReads(nil, x.constJoins[i:i+1], x.Left, x.Right)})
			}
		case *NestedLoopIndexJoin:
			for _, q := range joinQuals(x) {
				add(q, n, w.pair(x.Outer, x.Inner))
			}
			for i, c := range x.constJoins {
				clauses = append(clauses, clause{c.pos, w.constJoinReads(nil, x.constJoins[i:i+1], x.Outer, x.Inner)})
			}
			clauses = append(clauses, clause{reads: w.parameters(nil, x.Outer, x.Inner)})
		case *Filter:
			for _, q := range splitConjuncts(x.Predicate, nil) {
				add(q, x.Child, func(i int) OutputEntry { return w.source(x.Child, i) })
			}
		}
		return !isTargetLeaf(n)
	}
	forEachPlanNode(top, visit)
	slices.SortStableFunc(clauses, func(a, b clause) int { return a.pos - b.pos })
	for _, c := range clauses {
		for _, e := range c.reads {
			plain(e)
		}
	}
	late = true
	for _, e := range holders {
		plain(e)
	}
	out := map[RelOutput]int{}
	for _, e := range list {
		if _, ok := out[w.attr(e)]; !ok && !w.late[e.Column] {
			out[w.attr(e)] = len(out)
		}
	}
	return out
}

// GroupsMembers reports an Append of the groups of the members, not of their rows.
func GroupsMembers(x *SetOp) bool {
	left := x
	for {
		l, ok := left.Left.(*SetOp)
		if !ok || !isMemberAppend(x) {
			break
		}
		left = l
	}
	_, ok := projector(left.Left).(*Aggregate)
	return ok && isMemberAppend(x)
}

func (w *targetWalker) setOp(x *SetOp, need []OutputEntry, target bool) []OutputEntry {
	if !x.All || x.Op != parser.SetOpUnion {
		w.root(x.Left, false)
		w.root(x.Right, false)
		return w.all(x)
	}
	member, columns := isMemberAppend(x), w.all(x)
	mine := func(e OutputEntry) bool {
		if e.Home == Node(x) {
			return e.Expr != nil
		}
		if GroupsMembers(x) {
			return hasEntry(columns, e)
		}
		if !member {
			return returns(x, e) || hasEntry(columns, e)
		}
		return slices.ContainsFunc(appendParents(x), func(p *SetOp) bool { return p.RTID == e.Column.RTID && p.RTID != 0 })
	}
	var out []OutputEntry
	if target {
		for _, e := range need {
			if mine(e) {
				out = append(out, e)
			}
		}
	} else {
		out = w.ordered(need, nil, mine)
	}
	below, result := w.belowResult(x, out, target)
	if result {
		w.level.lists[ResultAbove{Node: x}] = out
	} else {
		below = w.sortKeys(out, x.MergeKeys, x)
		out = below
	}
	defer func(old bool) { w.joinedMembers = old }(w.joinedMembers)
	w.joinedMembers = w.joinedMembers || len(x.PartitionwiseParents) > 1
	members := AppendMembers(x)
	if len(members) == 0 {
		return out
	}
	if partial, ok := projector(members[0]).(*Aggregate); ok && partial.Mode == AggModePartial {
		for _, m := range members[1:] {
			w.sameAttrs(m, members[0], len(columns))
		}
	}
	for _, m := range members {
		var list []OutputEntry
		for _, e := range below {
			if e.Home == Node(x) { // computed by each member
				list = append(list, OutputEntry{Expr: overAppend(e, x, columns), Over: sameRow(m), Home: PrintedNode(m), Type: e.Type})
				continue
			}
			at := slices.IndexFunc(columns, func(c OutputEntry) bool { return sameEntry(c, e) })
			if at >= 0 && !(member && systemColumn(e.Column.Column)) {
				list = append(list, w.source(m, at))
				continue
			}
			// A column that is not in the row.
			for _, leaf := range RecheckLeaves(m) {
				if len(x.PartitionwiseParents) < 2 || appendMemberRTIDs(x)[leafRTID(leaf)] == e.Column.RTID {
					list = addEntries(list, OutputEntry{Column: leafOutput(leaf, e.Column.Column)})
				}
			}
		}
		w.walk(m, list, nil, listExact, true)
	}
	return out
}

// overAppend is the expression of e over the row of x, whose entries are columns.
// It can be over another row with the columns of x: that of a projection above it.
func overAppend(e OutputEntry, x *SetOp, columns []OutputEntry) Expr {
	if e.Over == nil || e.Over == Node(x) {
		return e.Expr
	}
	moved, ok := moveColumns(e.Expr, func(i int) (int, bool) {
		c, known := EntryOf(e.Over, i)
		at := slices.IndexFunc(columns, func(o OutputEntry) bool { return sameEntry(o, c) })
		return at, known && at >= 0
	})
	if !ok {
		return e.Expr
	}
	return moved
}

// appendMemberRTIDs has the RTIDs of the partitioned tables of x for those of the
// scans of their partitions.
func appendMemberRTIDs(x *SetOp) map[int32]int32 {
	out := map[int32]int32{}
	for _, p := range appendParents(x) {
		forEachPlanNode(p, func(n Node) bool {
			if isTargetLeaf(n) {
				out[leafRTID(n)] = p.RTID
			}
			return true
		})
	}
	return out
}

// ResultAbove stands in PlanTargets for the Result above an Append or a Sort.
type ResultAbove struct{ Node }

// HashAbove stands in PlanTargets for the Hash over a subquery that has no Subquery
// Scan.
type HashAbove struct{ Node }

// belowResult is the target list of x if a Result above it computes the list
// target: an Append does not project (create_projection_plan). For a partitioned
// table apply_scanjoin_target_to_paths gives target to the partitions.
func (w *targetWalker) belowResult(x *SetOp, list []OutputEntry, target bool) ([]OutputEntry, bool) {
	parents := appendParents(x)
	if !target || !isMemberAppend(x) && !x.IsUnionAllAppendRel() || len(parents) > 1 || x.SubpartitionMerge || parents[0].partitionsTable() {
		return nil, false
	}
	below := w.inputsOf(list, x)
	if slices.ContainsFunc(list, func(e OutputEntry) bool { return e.Home == Node(x) && e.Expr != nil }) {
		if w.level.attrs == nil {
			w.level.attrs = w.attrs(x, list, nil)
		}
		below = w.ordered(below, nil, func(OutputEntry) bool { return true })
	}
	below = w.sortKeys(below, x.MergeKeys, x)
	return below, !slices.EqualFunc(below, list, sameEntry)
}

// partitionsTable says that x has the partitions of a table, not its children.
func (x *SetOp) partitionsTable() bool {
	return x.partitioned != nil && len(x.partitioned.root.PartitionKey) > 0
}
