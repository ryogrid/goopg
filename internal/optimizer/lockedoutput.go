package optimizer

import (
	"slices"
)

// The target lists of a plan that LockRows computes again, for EXPLAIN. The
// scans of goopg return all columns and the marks of the rows; PostgreSQL shows
// what is needed above each node.

// RelOutput is a column of the relation with the range table index RTID, or with
// the column "*" its row.
type RelOutput struct {
	RTID   int32
	Column string
}

type relOutputs map[Node][]RelOutput

// ColumnOrigin finds the column of a table that is output column i of n.
func ColumnOrigin(n Node, i int) (RelOutput, bool) {
	if i < 0 || i >= len(n.Output()) {
		return RelOutput{}, false
	}
	switch x := n.(type) {
	case *Project:
		if c, ok := x.Targets[i].(*ColumnRef); ok {
			return ColumnOrigin(x.Child, c.Index)
		}
		return RelOutput{}, false
	case *Join:
		return pairOrigin(x.Left, x.Right)(i)
	case *NestedLoopIndexJoin:
		return pairOrigin(x.Outer, x.Inner)(i)
	case *ForeignScan:
		if rel, col := x.RelColumn(i); rel != nil && col < len(rel.schema) {
			return RelOutput{rel.RTID, rel.schema[col].Name}, true
		}
		return RelOutput{}, false
	}
	kids, leaf, _ := recheckChildren(n)
	if leaf {
		return RelOutput{leafRTID(n), n.Output()[i].Name}, true
	}
	if len(kids) != 1 {
		return RelOutput{}, false
	}
	return ColumnOrigin(kids[0], i)
}

type originFunc func(i int) (RelOutput, bool)

func originIn(n Node) originFunc {
	return func(i int) (RelOutput, bool) { return ColumnOrigin(n, i) }
}

// pairOrigin is for a row of two inputs side by side.
func pairOrigin(left, right Node) originFunc {
	return func(i int) (RelOutput, bool) {
		if w := len(left.Output()); i >= w {
			return ColumnOrigin(right, i-w)
		}
		return ColumnOrigin(left, i)
	}
}

// RowMarkOutputs are the junk columns of the plan in the order of
// PlannerInfo.rowMarks.
func RowMarkOutputs(root Node, locks []LockedRel) []RelOutput {
	var locked, others []RelOutput
	add := func(isLocked bool, m RelOutput) {
		if isLocked {
			locked = append(locked, m)
		} else {
			others = append(others, m)
		}
	}
	for _, leaf := range RecheckLeaves(root) {
		if fs, ok := leaf.(*ForeignScan); ok {
			rels := fs.rowCopies
			if fs.Rels == nil && fs.marked {
				rels = []*ForeignScan{fs}
			}
			for _, r := range rels {
				add(r.RowMark != 0, RelOutput{r.RTID, "*"})
			}
			continue
		}
		mark := RowMarkColumn(leaf.Output())
		if mark == "" {
			continue
		}
		add(slices.ContainsFunc(locks, func(l LockedRel) bool { return l.CtidName() == mark }), RelOutput{leafRTID(leaf), "ctid"})
	}
	byIndex := func(a, b RelOutput) int { return int(a.RTID - b.RTID) }
	slices.SortStableFunc(locked, byIndex)
	slices.SortStableFunc(others, byIndex)
	return append(locked, others...)
}

func leafRTID(leaf Node) int32 {
	if f := rtidField(leaf); f.IsValid() {
		return int32(f.Int())
	}
	return 0
}

// TargetExpr is an expression over the rows of the node Over.
type TargetExpr struct {
	Expr Expr
	Over Node
}

// NodeOutputs are the target lists of the nodes below root, which computes the
// expressions top and passes marks on.
func NodeOutputs(root Node, top []TargetExpr, marks []RelOutput) map[Node][]RelOutput {
	r := relOutputs{}
	leaves := RecheckLeaves(root)
	var need []RelOutput
	for _, e := range top {
		need = addOutputs(need, e.Expr, originIn(e.Over))
	}
	need = append(need, marks...)
	r.walk(root, need)

	// A table's columns in conditions that a constant took the place of are
	// needed too.
	implied := map[*ColumnRef]bool{}
	for _, leaf := range leaves {
		if fs, ok := leaf.(*ForeignScan); ok && fs.need != nil {
			for _, e := range fs.need.implied {
				walkExprTree(e, func(x Expr) {
					if c, ok := x.(*ColumnRef); ok {
						implied[c] = true
					}
				})
			}
		}
	}
	for _, leaf := range leaves {
		if _, ok := leaf.(*ForeignScan); ok || leaf == root {
			continue
		}
		schema := leaf.Output()
		for c := range implied {
			if len(schema) > 0 && schema[0].SourceTableIdx == c.SourceTableIdx && schemaHasColumn(schema, c.Name) {
				r[leaf] = appendOutput(r[leaf], RelOutput{leafRTID(leaf), c.Name})
			}
		}
	}
	return r
}

func appendOutput(list []RelOutput, c RelOutput) []RelOutput {
	if slices.Contains(list, c) {
		return list
	}
	return append(list, c)
}

// addOutputs adds the columns that e reads from a row with the columns of origin.
func addOutputs(list []RelOutput, e Expr, origin originFunc) []RelOutput {
	add := func(i int) {
		if c, ok := origin(i); ok {
			list = appendOutput(list, c)
		}
	}
	walkExprTreeDeep(e, 0, func(x Expr, depth int) {
		if c, ok := x.(*ColumnRef); ok && depth == 0 {
			add(c.Index)
		}
		if c, ok := x.(*OuterColumnRef); ok && c.Level == depth {
			add(c.Index)
		}
	})
	return list
}

// walk sets the lists of n and the nodes below, of what is needed above n.
func (r relOutputs) walk(n Node, need []RelOutput) []RelOutput {
	need = slices.Clip(need)
	var out []RelOutput
	switch x := n.(type) {
	case *Filter:
		out = r.walk(x.Child, addOutputs(need, x.Predicate, originIn(x.Child)))
	case *Sort:
		below := need
		for _, k := range x.Keys {
			below = addOutputs(below, k.Expr, originIn(x.Child))
		}
		out = r.walk(x.Child, below)
	case *Join:
		var quals []Expr
		for _, e := range []Expr{x.Predicate, x.LeftKey, x.RightKey} {
			if e != nil {
				quals = append(quals, e)
			}
		}
		for _, k := range x.HashKeys {
			quals = append(quals, k.Left, k.Right)
		}
		out = r.join(x.Left, x.Right, quals, need)
	case *NestedLoopIndexJoin:
		var quals []Expr
		if x.Predicate != nil {
			quals = append(quals, x.Predicate)
		}
		out = r.join(x.Outer, x.Inner, quals, need)
	case *ForeignScan:
		out = x.targetOutputs()
	default:
		if kids, leaf, _ := recheckChildren(n); !leaf {
			for _, k := range kids {
				out = append(out, r.walk(k, need)...)
			}
			break
		}
		for _, c := range need {
			if c.RTID == leafRTID(n) {
				out = append(out, c)
			}
		}
	}
	r[n] = out
	return out
}

func (r relOutputs) join(left, right Node, quals []Expr, need []RelOutput) []RelOutput {
	below := need
	for _, q := range quals {
		below = addOutputs(below, q, pairOrigin(left, right))
	}
	// The parameters of the right side.
	walkPlanExprsDeep(right, 1, func(e Expr, depth int) {
		if o, ok := e.(*OuterColumnRef); ok && o.Level == depth {
			if c, ok := ColumnOrigin(left, o.Index); ok {
				below = appendOutput(below, c)
			}
		}
	})
	var out []RelOutput
	for _, c := range append(slices.Clone(r.walk(left, below)), r.walk(right, below)...) {
		if slices.Contains(need, c) {
			out = append(out, c)
		}
	}
	return out
}

// targetOutputs is the target list the wrapper was asked for.
func (n *ForeignScan) targetOutputs() []RelOutput {
	if n.ctx == nil {
		return nil
	}
	shown := func(int) bool { return true }
	if n.Rels == nil && n.ctx.Scan.copiesRow() {
		// The other columns are fetched for the copy only.
		read := n.ctx.Scan.need.columnsBut(n.ctx.Scan, n.ctx.Restrict, nil)
		shown = func(i int) bool { return i < len(read) && read[i] }
	}
	var out []RelOutput
	for _, i := range n.ctx.Target() {
		if i >= 0 {
			if !shown(i) {
				continue
			}
			if rel, col := n.RelColumn(i); rel != nil {
				out = append(out, RelOutput{rel.RTID, rel.schema[col].Name})
			}
			continue
		}
		rels := n.Rels
		if rels == nil {
			rels = []*ForeignScan{n}
		}
		for _, b := range rels {
			if b.RTIndex == -i {
				out = append(out, RelOutput{b.RTID, "*"})
			}
		}
	}
	return out
}

// LocalJoinOutputs is NodeOutputs of the scan's local join, with that of its
// first node.
func (n *ForeignScan) LocalJoinOutputs() map[Node][]RelOutput {
	r := relOutputs{}
	top := n.targetOutputs()
	r.walk(n.localJoin, top)
	for at := n.localJoin; at != nil; {
		r[at] = top
		kids, leaf, _ := recheckChildren(at)
		if _, ok := at.(*Join); ok || leaf || len(kids) != 1 {
			break
		}
		at = kids[0]
	}
	return r
}
