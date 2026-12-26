package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// The target lists of INSERT, UPDATE and DELETE.

// insert is expand_insert_targetlist: an entry for every column of the table.
// The list of the node itself is RETURNING.
func (w *targetWalker) insert(x *Insert) {
	w.level.lists[x] = w.returning(x, x.Returning)
	null := func(t catalog.Type) OutputEntry { return OutputEntry{Expr: &NullConst{}, Type: &t} }
	var list []OutputEntry
	dropped := func(at int) {
		for _, before := range x.Table.DroppedBefore {
			if before == at {
				list = append(list, null(catalog.Type{Name: "int4"}))
			}
		}
	}
	for i := range x.Table.Columns {
		dropped(i)
		c := &x.Table.Columns[i]
		from := slices.Index(x.ColumnIndex, i)
		switch {
		case c.Dropped:
			list = append(list, null(catalog.Type{Name: "int4"}))
		case c.GeneratedAlways || from < 0 && x.omitted[i] == nil:
			list = append(list, null(c.Type))
		case from < 0:
			list = append(list, OutputEntry{Expr: x.omitted[i], Type: &c.Type})
		default:
			e := w.source(x.Source, from)
			if e.Expr != nil && e.Type == nil {
				e.Type = &c.Type
			}
			list = append(list, e)
		}
	}
	dropped(len(x.Table.Columns))
	for i := range list {
		if list[i].Home == nil && list[i].Expr != nil {
			list[i].Home = projector(x.Source)
		}
	}
	w.walk(x.Source, list, nil, listExact, true)
}

func (w *targetWalker) returning(home Node, exprs []Expr) []OutputEntry {
	var out []OutputEntry
	for _, x := range exprs {
		if c, ok := TargetColumn(home, x); ok {
			out = append(out, OutputEntry{Column: c})
			continue
		}
		e, ok := exprEntry(x, home, home)
		w.level.unknown = w.level.unknown || !ok
		out = append(out, e)
	}
	return out
}

// changedRow describes the table that a node changes, as RETURNING reads it.
type changedRow struct {
	node  Node
	table *catalog.Table
	name  RelOutput // of a column of it
	at    int       // OldNewAt
	names [2]string
	// The nodes that find the rows of an UPDATE or DELETE, and the foreign table.
	rows    Node
	foreign *ForeignTarget
	tree    *ModifyTree
}

// changedRowOf is false for a node without one, and for an UPDATE or DELETE that
// reads other tables or partitions itself, as its plan is not PostgreSQL's, or
// that has foreign members, whose lists PlanTargets does not cover.
func changedRowOf(n Node) (r changedRow, ok bool) {
	switch x := n.(type) {
	case *Insert:
		r = changedRow{node: x, table: x.Table, name: RelOutput{RTID: x.RTID}, at: x.OldNewAt, names: x.OldNewNames}
		if x.RTID == 0 {
			r.name = RelOutput{Rel: x}
		}
		return r, true
	case *Update:
		r, ok = changedRow{table: x.Table, at: x.OldNewAt, names: x.OldNewNames, rows: x.Child, foreign: x.Foreign, tree: x.Tree}, len(x.FromScans) == 0
	case *Delete:
		r, ok = changedRow{table: x.Table, at: x.OldNewAt, names: x.OldNewNames, rows: x.Child, foreign: x.Foreign, tree: x.Tree}, len(x.UsingScans) == 0
	}
	if !ok || r.rows == nil {
		return r, false
	}
	r.node, r.name = n, RelOutput{Rel: n}
	if r.tree != nil {
		// The columns of the target are shown as those of the first member.
		if len(r.tree.List) > 0 {
			r.name = leafOutput(r.tree.List[0].Scan, "")
		}
		return r, true
	}
	for _, leaf := range targetLeaves(r.rows) {
		if fs, isForeign := leaf.(*ForeignScan); isForeign {
			for _, rel := range fs.BaseRels() {
				if rel.target {
					r.name = leafOutput(rel, "")
				}
			}
		} else if r.foreign == nil {
			r.name = leafOutput(leaf, "")
		}
	}
	return r, true
}

func (r *changedRow) column(name string) OutputEntry {
	c := r.name
	c.Column = name
	return OutputEntry{Column: c}
}

// TargetColumn says which column of the table that n changes e is, if it is one
// that RETURNING does not read from the row.
func TargetColumn(n Node, e Expr) (RelOutput, bool) {
	whole, isRow := e.(*MergeWholeRowRef)
	_, isCtid := e.(*CTIDExpr)
	oid, isOid := e.(*TableOidExpr)
	if !isRow && !isCtid && !isOid {
		return RelOutput{}, false
	}
	r, ok := changedRowOf(n)
	if !ok {
		return RelOutput{}, false
	}
	if isCtid {
		return r.column("ctid").Column, true
	} else if isOid {
		c := r.column("tableoid").Column
		if oid.OldNew > 0 {
			c.Row = r.names[oid.OldNew-1]
		}
		return c, true
	}
	c := r.column("*").Column
	c.Row = r.names[1]
	if whole.IsOld {
		c.Row = r.names[0]
	}
	return c, len(whole.Computed) == 0
}

// returned finds column i of the row that RETURNING reads.
func (r *changedRow) returned(i int) (OutputEntry, bool) {
	n, row := len(r.table.Columns), ""
	if r.tree != nil {
		if at := slices.Index(r.tree.Extras, i); at >= 0 {
			return EntryOf(r.rows, len(r.tree.SetColumns)+at)
		}
		if i == r.tree.TableoidColumn {
			return r.column("tableoid"), true
		}
	}
	if r.at > 0 && i >= r.at {
		i -= r.at
		row = r.names[0]
		if i > n {
			i -= n + 1
			row = r.names[1]
		}
	}
	name := "ctid"
	switch {
	case i < 0:
		return OutputEntry{}, false
	case i < n:
		name = r.table.Columns[i].Name
	case i > n:
		// A column of another relation, which the rows have at their end.
		at := -1
		if r.foreign != nil && row == "" {
			at = slices.Index(r.foreign.Extras, i)
		}
		if r.foreign != nil && r.foreign.Direct {
			// The scan has the row, its ctid and Extras.
			return EntryOf(r.rows, n+1+at)
		}
		if at < 0 {
			return OutputEntry{}, false
		}
		return EntryOf(r.rows, r.foreign.extrasAt()+at)
	}
	e := r.column(name)
	e.Column.Row = row
	return e, true
}

// change is expand_targetlist for UPDATE and DELETE: what is assigned, in the
// order of the columns, what identifies the row (add_row_identity_columns), the
// row marks of the other relations, and what RETURNING reads of them.
func (w *targetWalker) change(r changedRow, set, returning []Expr) {
	out := w.returning(r.node, returning)
	w.level.lists[r.node] = out
	if r.foreign != nil && r.foreign.Direct {
		return // EXPLAIN shows no list of the scan
	}
	var list []OutputEntry
	var rows []*MultiAssignSubqRow
	home := projector(r.rows)
	assign := func(e OutputEntry, t *catalog.Type) {
		if x, ok := e.Expr.(*MultiAssignSubqElem); ok && !slices.Contains(rows, x.Row) {
			rows = append(rows, x.Row)
		}
		if e.Expr != nil {
			if e.Home == nil {
				e.Home = home
			}
			if e.Type == nil {
				e.Type = t
			}
		}
		list = append(list, e)
	}
	if t := r.foreign; t != nil {
		for i, c := range t.SetColumns {
			assign(w.source(r.rows, i), &t.Table.Columns[c].Type)
		}
	} else if r.tree != nil {
		for i, c := range r.tree.SetColumns {
			assign(w.source(r.rows, i), &r.table.Columns[c].Type)
		}
	} else {
		for i, x := range set {
			if x != nil && !r.table.Columns[i].GeneratedAlways {
				e, ok := exprEntry(x, r.rows, home)
				w.level.unknown = w.level.unknown || !ok
				assign(e, &r.table.Columns[i].Type)
			}
		}
	}
	// The subqueries for several columns come after the columns.
	slices.SortStableFunc(rows, func(a, b *MultiAssignSubqRow) int { return a.pos - b.pos })
	for _, x := range rows {
		list = append(list, OutputEntry{Expr: x, Over: r.rows, Home: home})
	}
	if r.tree != nil {
		lock := r.tree.Locked(r.rows)
		marks, identity := lock.RowMarkOutputs()
		add := func(columns []RelOutput) {
			for _, c := range columns {
				list = addEntries(list, markEntry(c))
			}
		}
		add(marks)
		list = addEntries(list, w.othersIn(out, r)...)
		add(identity)
		w.addedLate(identity)
		w.members, w.roots, w.tree = lock.members, foreignRoots(r.rows, lock.members), r.tree
		if proj, _ := r.tree.Result(r.rows); proj != nil {
			w.level.lists[proj] = list
			list = w.inputsOf(list, home)
		}
		w.walk(r.rows, list, nil, listExact, true)
		return
	}
	list = append(list, r.column("ctid"))
	if r.foreign != nil && r.foreign.OldRow >= 0 {
		list = append(list, r.column("*"))
	}
	var marks []RelOutput
	for _, leaf := range targetLeaves(r.rows) {
		rels := []Node{leaf}
		mark := "*"
		switch x := leaf.(type) {
		case *Result:
			if r.foreign != nil && r.name.Rel == r.node && r.foreign.Width <= len(r.table.Columns)+1 {
				continue // it stands for the target
			}
		case *ForeignScan:
			rels = nil
			for _, rel := range x.BaseRels() {
				rels = append(rels, rel)
			}
		case *SeqScan, *IndexScan, *IndexOnlyScan, *BitmapHeapScan, *TidScan:
			mark = "ctid"
		}
		for _, rel := range rels {
			if m := leafOutput(rel, mark); m.RTID != r.name.RTID || m.Rel != r.name.Rel {
				marks = append(marks, m)
			}
		}
	}
	slices.SortStableFunc(marks, func(a, b RelOutput) int { return int(a.RTID - b.RTID) })
	for _, m := range marks {
		list = addEntries(list, OutputEntry{Column: m})
	}
	list = addEntries(list, w.othersIn(out, r)...)
	w.walk(r.rows, list, nil, listExact, true)
}

// othersIn is what the RETURNING list returning reads of other relations.
func (w *targetWalker) othersIn(returning []OutputEntry, r changedRow) []OutputEntry {
	return slices.DeleteFunc(w.inputsOf(returning, r.node), func(e OutputEntry) bool {
		return e.Column.Column != "" && e.Column.RTID == r.name.RTID && e.Column.Rel == r.name.Rel
	})
}

// nameTarget gives the scan of the rows to change the alias of the statement and
// returns it. If the statement names a view, the table has none.
func (d *dmlTarget) nameTarget(rows Node) string {
	if len(d.chain) > 0 || d.alias == d.tbl.Name {
		return ""
	}
	if f, ok := rows.(*Filter); ok {
		rows = f.Child
	}
	switch x := rows.(type) {
	case *SeqScan:
		x.Alias = d.alias
	case *IndexScan:
		x.Alias = d.alias
	case *TidScan:
		x.Alias = d.alias
	}
	return d.alias
}

// targetLeaves are the relations below n. A sublink that became a join is one
// before preprocess_rowmarks.
func targetLeaves(n Node) []Node {
	var out []Node
	forEachPlanNode(n, func(at Node) bool {
		if isTargetLeaf(at) {
			out = append(out, at)
			return false
		}
		return true
	})
	return out
}
