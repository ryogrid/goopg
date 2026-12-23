package optimizer

import (
	"fmt"
	"slices"
)

// The target lists of a plan that LockRows computes again, for EXPLAIN. The
// scans of goopg return all columns and the marks of the rows; PostgreSQL shows
// what is needed above each node.

// RelOutput is a column of the relation with the range table index RTID, or with
// the column "*" its row. The columns of an Append of members are those of their
// parent. Rel is the scan of a relation that has no index here.
type RelOutput struct {
	RTID   int32
	Rel    Node
	Column string
}

// relOutputs has the lists by node. members has the inheritance parents of the
// scans (LockRows.members).
type relOutputs struct {
	lists   map[Node][]RelOutput
	members map[int32]int32
}

// leafOutput is a column of a scan.
func leafOutput(leaf Node, column string) RelOutput {
	if p, ok := leaf.(*Project); ok && p.rowCopy {
		leaf = p.Child
	}
	if id := leafRTID(leaf); id != 0 {
		return RelOutput{RTID: id, Column: column}
	}
	return RelOutput{Rel: leaf, Column: column}
}

// appendParents are the relations whose members x returns, side by side.
func appendParents(x *SetOp) []*SetOp {
	if len(x.PartitionwiseParents) > 0 {
		return x.PartitionwiseParents
	}
	return []*SetOp{x}
}

func visibleWidth(s Schema) int {
	n := 0
	for _, c := range s {
		if !c.Resjunk {
			n++
		}
	}
	return n
}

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
		if x.Type.IsRightSemiAnti() {
			return markedOrigin(x.Right, x.Left, x.marks)(i)
		}
		if len(x.marks) > 0 {
			return markedOrigin(x.Left, x.Right, x.marks)(i)
		}
		return pairOrigin(x.Left, x.Right)(i)
	case *NestedLoopIndexJoin:
		if len(x.marks) > 0 {
			return markedOrigin(x.Outer, x.Inner, x.marks)(i)
		}
		return pairOrigin(x.Outer, x.Inner)(i)
	case *ForeignScan:
		if rel, col := x.RelColumn(i); rel != nil && col < len(rel.schema) {
			return RelOutput{RTID: rel.RTID, Column: rel.schema[col].Name}, true
		}
		return RelOutput{}, false
	case *SetOp:
		if !isMemberAppend(x) || n.Output()[i].Resjunk {
			break
		}
		for _, parent := range appendParents(x) {
			w := visibleWidth(parent.Output())
			if i < w {
				return RelOutput{RTID: parent.RTID, Column: parent.Output()[i].Name}, true
			}
			i -= w
		}
		return RelOutput{}, false
	case *Values:
		return leafOutput(n, fmt.Sprintf("column%d", i+1)), true
	}
	kids, leaf, _ := recheckChildren(n)
	if leaf {
		return leafOutput(n, n.Output()[i].Name), true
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

// markedOrigin is for a row of a semi join, with the junk columns marks of inner.
func markedOrigin(outer, inner Node, marks []int) originFunc {
	return func(i int) (RelOutput, bool) {
		w := len(outer.Output())
		if i < w {
			return ColumnOrigin(outer, i)
		}
		if i-w < len(marks) {
			return ColumnOrigin(inner, marks[i-w])
		}
		return RelOutput{}, false
	}
}

// RowMarkOutputs are the junk columns of the plan in the order of
// PlannerInfo.rowMarks, and then the tableoids of rows from an inheritance tree.
func (n *LockRows) RowMarkOutputs() []RelOutput {
	var locked, others, tableoids []RelOutput
	add := func(isLocked bool, m RelOutput) {
		if isLocked {
			locked = appendOutput(locked, m)
		} else {
			others = appendOutput(others, m)
		}
	}
	appended := appendedRels(n.Child)
	for _, leaf := range RecheckLeaves(n.Child) {
		if fs, ok := leaf.(*ForeignScan); ok {
			rels := fs.rowCopies
			if fs.Rels == nil && fs.marked {
				rels = []*ForeignScan{fs}
			}
			for _, r := range rels {
				id := r.RTID
				if parent := n.members[id]; appended[parent] {
					id = parent
				}
				add(r.RowMark != 0, RelOutput{RTID: id, Column: "*"})
			}
			continue
		}
		if p, ok := leaf.(*Project); ok && p.rowCopy {
			add(false, leafOutput(leaf, "*"))
			continue
		}
		mark := RowMarkColumn(leaf.Output())
		if mark == "" {
			continue
		}
		id := leafRTID(leaf)
		if parent := n.members[id]; parent != 0 {
			if appended[parent] {
				id = parent
			}
			tableoids = appendOutput(tableoids, RelOutput{RTID: id, Column: "tableoid"})
		}
		add(slices.ContainsFunc(n.Locks, func(l LockedRel) bool { return l.CtidName() == mark }), RelOutput{RTID: id, Column: "ctid"})
	}
	byIndex := func(a, b RelOutput) int { return int(a.RTID - b.RTID) }
	slices.SortStableFunc(locked, byIndex)
	// The locking clauses name their relations in the order of the marks.
	place := func(m RelOutput) int {
		return slices.IndexFunc(n.Locks, func(l LockedRel) bool { return l.RTID == m.RTID })
	}
	if !slices.ContainsFunc(locked, func(m RelOutput) bool { return place(m) < 0 }) {
		slices.SortStableFunc(locked, func(a, b RelOutput) int { return place(a) - place(b) })
	}
	slices.SortStableFunc(others, byIndex)
	slices.SortStableFunc(tableoids, byIndex)
	return slices.Concat(locked, others, tableoids)
}

// appendedRels are the relations whose members an Append in the plan returns.
func appendedRels(n Node) map[int32]bool {
	out := map[int32]bool{}
	var walk func(Node)
	walk = func(n Node) {
		if x, ok := n.(*SetOp); ok && isMemberAppend(x) {
			for _, p := range appendParents(x) {
				out[p.RTID] = true
			}
		}
		kids, _, _ := recheckChildren(n)
		for _, k := range kids {
			walk(k)
		}
	}
	walk(n)
	delete(out, 0)
	return out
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

// NodeOutputs are the target lists of the nodes below root, a node of n's plan
// that computes the expressions top and passes marks on.
func (n *LockRows) NodeOutputs(root Node, top []TargetExpr, marks []RelOutput) map[Node][]RelOutput {
	r := relOutputs{map[Node][]RelOutput{}, n.members}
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
				r.lists[leaf] = appendOutput(r.lists[leaf], leafOutput(leaf, c.Name))
			}
		}
	}
	return r.lists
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

func (r relOutputs) sort(keys []SortKey, child Node, need []RelOutput) []RelOutput {
	for _, k := range keys {
		need = addOutputs(need, k.Expr, originIn(child))
	}
	return r.walk(child, need)
}

// walk sets the lists of n and the nodes below, of what is needed above n.
func (r relOutputs) walk(n Node, need []RelOutput) []RelOutput {
	need = slices.Clip(need)
	var out []RelOutput
	switch x := n.(type) {
	case *Filter:
		// The condition of a scan reads the tuple.
		if _, leaf, _ := recheckChildren(x.Child); !leaf {
			need = addOutputs(need, x.Predicate, originIn(x.Child))
		}
		out = r.walk(x.Child, need)
	case *Sort:
		out = r.sort(x.Keys, x.Child, need)
	case *IncrementalSort:
		out = r.sort(x.Keys, x.Child, need)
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
	case *SetOp:
		if !isMemberAppend(x) {
			break
		}
		for _, m := range AppendMembers(x) {
			r.walk(m, r.memberNeed(x, m, need))
		}
		for _, c := range need {
			if slices.ContainsFunc(appendParents(x), func(p *SetOp) bool { return p.RTID == c.RTID && c.RTID != 0 }) {
				out = append(out, c)
			}
		}
	default:
		if kids, leaf, _ := recheckChildren(n); !leaf {
			for _, k := range kids {
				out = append(out, r.walk(k, need)...)
			}
			break
		}
		for _, c := range need {
			if c == leafOutput(n, c.Column) {
				out = append(out, c)
			}
		}
		if r.members[leafRTID(n)] != 0 {
			// expand_inherited_rtentry adds it after all others.
			if at := slices.IndexFunc(out, func(c RelOutput) bool { return c.Column == "tableoid" }); at >= 0 {
				oid := out[at]
				out = append(slices.Delete(out, at, at+1), oid)
			}
		}
		if p, ok := n.(*Project); ok {
			r.lists[p.Child] = out
		}
	}
	r.lists[n] = out
	return out
}

// memberNeed has the columns of a member for those of the parents of x.
func (r relOutputs) memberNeed(x *SetOp, member Node, need []RelOutput) []RelOutput {
	var out []RelOutput
	for _, c := range need {
		at := 0
		for _, p := range appendParents(x) {
			schema := p.Output()
			w := visibleWidth(schema)
			if p.RTID != c.RTID {
				at += w
				continue
			}
			col := slices.IndexFunc(schema, func(s SchemaColumn) bool { return !s.Resjunk && s.Name == c.Column })
			if col >= 0 {
				if o, ok := ColumnOrigin(member, at+col); ok {
					out = appendOutput(out, o)
					break
				}
			}
			// A column that is not in the tuple.
			for _, leaf := range RecheckLeaves(member) {
				if len(x.PartitionwiseParents) == 0 || r.members[leafRTID(leaf)] == p.RTID {
					out = appendOutput(out, leafOutput(leaf, c.Column))
				}
			}
			break
		}
	}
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
				out = append(out, RelOutput{RTID: rel.RTID, Column: rel.schema[col].Name})
			}
			continue
		}
		rels := n.Rels
		if rels == nil {
			rels = []*ForeignScan{n}
		}
		for _, b := range rels {
			if b.RTIndex == -i {
				out = append(out, RelOutput{RTID: b.RTID, Column: "*"})
			}
		}
	}
	return out
}

// LocalJoinOutputs is NodeOutputs of the scan's local join, with that of its
// first node.
func (n *ForeignScan) LocalJoinOutputs() map[Node][]RelOutput {
	r := relOutputs{lists: map[Node][]RelOutput{}}
	top := n.targetOutputs()
	r.walk(n.localJoin, top)
	for at := n.localJoin; at != nil; {
		r.lists[at] = top
		kids, leaf, _ := recheckChildren(at)
		if _, ok := at.(*Join); ok || leaf || len(kids) != 1 {
			break
		}
		at = kids[0]
	}
	return r.lists
}
