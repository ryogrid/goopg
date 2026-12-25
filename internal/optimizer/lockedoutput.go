package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/parser/sqlkeywords"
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
	// Row is the name that RETURNING has for the old or the new row, if it is a
	// column of one.
	Row string
}

// relOutputs has the lists by node. members has the inheritance parents of the
// scans (LockRows.members).
type relOutputs struct {
	lists   map[Node][]RelOutput
	members map[int32]int32
	tree    *ModifyTree
	roots   map[int32]bool // foreignRoots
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

// RowMarkOutputs are the junk columns of the plan: marks in the order of
// PlannerInfo.rowMarks, and then identity, which the members of inheritance trees
// add (expand_inherited_rtentry, add_row_identity_columns).
func (n *LockRows) RowMarkOutputs() (marks, identity []RelOutput) {
	type markedRel struct {
		row          RelOutput // its row, for the relation
		member       bool
		ctid, copied bool
		locked       bool
		target       bool
		foreign      bool // the relation is a foreign table: its own mark is a copy
	}
	roots := foreignRoots(n.Child, n.members)
	var rels []*markedRel
	appended := appendedRels(n.Child)
	add := func(row RelOutput, m markedRel) {
		if parent := n.members[row.RTID]; parent != 0 {
			m.member, m.foreign = true, roots[parent]
			if appended[parent] {
				row.RTID = parent
			}
		}
		for _, r := range rels {
			if r.row == row {
				r.ctid, r.copied, r.locked = r.ctid || m.ctid, r.copied || m.copied, r.locked || m.locked
				return
			}
		}
		m.row = row
		rels = append(rels, &m)
	}
	for _, leaf := range RecheckLeaves(n.Child) {
		if fs, ok := leaf.(*ForeignScan); ok {
			copies := fs.rowCopies
			if fs.Rels == nil && fs.marked {
				copies = []*ForeignScan{fs}
			}
			for _, r := range copies {
				add(RelOutput{RTID: r.RTID, Column: "*"}, markedRel{ctid: r.MarkCtid, copied: r.tree == nil || r.tree.oldRow, locked: r.RowMark != 0, target: r.tree != nil})
			}
			continue
		}
		if rows := distinctRows(leaf); rows != nil {
			// PostgreSQL has the marks of the relations below.
			mark := func(below Node) {
				tbl, _, _ := heapScanOf(below)
				add(leafOutput(below, "*"), markedRel{ctid: tbl != nil, copied: tbl == nil})
			}
			for _, below := range targetLeaves(rows) {
				tree, ok := below.(*SetOp)
				if !ok || len(appendParents(tree)) != 1 || appendParents(tree)[0].RTID == 0 {
					mark(below)
					continue
				}
				parent := appendParents(tree)[0].RTID
				appended[parent] = true
				if n.members == nil {
					n.members = map[int32]int32{}
				}
				for _, m := range AppendMembers(tree) {
					n.members[leafRTID(PrintedNode(m))] = parent
					mark(PrintedNode(m))
				}
			}
			continue
		}
		if p, ok := leaf.(*Project); ok && p.rowCopy {
			add(leafOutput(leaf, "*"), markedRel{copied: true})
			continue
		}
		if mark := RowMarkColumn(leaf.Output()); mark != "" {
			add(RelOutput{RTID: leafRTID(leaf), Column: "*"}, markedRel{ctid: true,
				locked: slices.ContainsFunc(n.Locks, func(l LockedRel) bool { return l.CtidName() == mark }),
				target: n.tree != nil && mark == n.tree.Ctid})
		}
	}
	slices.SortStableFunc(rels, func(a, b *markedRel) int { return int(a.row.RTID - b.row.RTID) })
	with := func(r *markedRel, column string) RelOutput {
		c := r.row
		c.Column = column
		return c
	}
	for _, r := range rels {
		switch {
		case r.target && !r.member: // preprocess_targetlist, before the marks
			marks = append(marks, with(r, "ctid"))
		case !r.member:
		case r.target:
			identity = append(identity, with(r, "tableoid"), with(r, "ctid"))
			if n.tree.oldRow && slices.ContainsFunc(n.tree.List, func(m ModifyMember) bool { return m.Foreign != nil }) {
				identity = append(identity, r.row)
			}
		default:
			if r.foreign {
				if r.ctid {
					identity = append(identity, with(r, "ctid"))
				}
			} else if r.copied {
				identity = append(identity, r.row)
			}
			identity = append(identity, with(r, "tableoid"))
		}
	}
	// The locking clauses name their relations in the order of the marks.
	place := func(r *markedRel) int {
		return slices.IndexFunc(n.Locks, func(l LockedRel) bool { return l.RTID == r.row.RTID })
	}
	named := !slices.ContainsFunc(rels, func(r *markedRel) bool { return r.locked && place(r) < 0 })
	slices.SortStableFunc(rels, func(a, b *markedRel) int {
		switch {
		case a.locked != b.locked && a.locked:
			return -1
		case a.locked != b.locked:
			return 1
		case a.locked && named:
			return place(a) - place(b)
		}
		return 0
	})
	for _, r := range rels {
		switch {
		case r.target:
		case r.ctid && !r.foreign:
			marks = append(marks, with(r, "ctid"))
		default:
			marks = append(marks, r.row)
		}
	}
	return marks, identity
}

// distinctRows is what the leaf of a plan makes unique: a sublink that became an
// inner join (create_unique_path). It is nil for a relation of the query.
func distinctRows(leaf Node) Node {
	if p, ok := leaf.(*Project); ok && p.rowCopy {
		leaf = p.Child
	}
	if u, ok := PrintedNode(leaf).(*DistinctOn); ok && u.semiJoin {
		return u.Child
	}
	return nil
}

// RowText is the text of c, the row of a relation, whose name is rel: a member's
// row is converted to the type of the partitioned table above its scan, and a local
// table to change has none.
func (n *LockRows) RowText(c RelOutput, rel string, atScan bool) string {
	parent := func(id int32) int32 {
		if p := n.members[id]; p != 0 {
			return p
		}
		return id
	}
	if n.tree != nil {
		for i, m := range n.tree.List {
			id := leafRTID(m.Scan)
			if id != c.RTID && (i > 0 || parent(id) != c.RTID) {
				continue
			}
			switch {
			case m.Foreign != nil:
				return rel + ".*"
			case atScan:
				return "NULL::record"
			}
			return "(NULL::record)"
		}
	}
	if !atScan && c.RTID != 0 {
		for id, name := range n.rowTypes {
			if id == c.RTID || parent(id) == c.RTID {
				return "((" + rel + ".*)::" + sqlkeywords.QuoteIdentifier(name) + ")"
			}
		}
	}
	return rel + ".*"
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

// TargetExpr is an expression over the rows of the node Over, or the column Mark.
type TargetExpr struct {
	Expr Expr
	Over Node
	Mark *RelOutput
}

// PlanTargets is the target list of the plan, whose top projection is proj, with
// the keys of the Sort below it.
func (n *LockRows) PlanTargets(proj *Project, keys []TargetExpr) []TargetExpr {
	marks, identity := n.RowMarkOutputs()
	columns := func(list []RelOutput) (out []TargetExpr) {
		for i := range list {
			out = append(out, TargetExpr{Mark: &list[i]})
		}
		return out
	}
	var targets []TargetExpr
	for i, c := range proj.Output() {
		if !c.Resjunk {
			e, over := PlacedTarget(proj, i)
			targets = append(targets, TargetExpr{Expr: e, Over: over})
		}
	}
	targets = append(targets, keys...)
	if n.tree == nil {
		return slices.Concat(targets, columns(marks), columns(identity))
	}
	// The others are for RETURNING, if the list does not have them yet.
	set := len(n.tree.SetColumns)
	out := append(targets[:set:set], columns(marks)...)
	has := map[RelOutput]bool{}
	for i, t := range targets {
		c, ok := t.Expr.(*ColumnRef)
		var origin RelOutput
		if ok {
			origin, ok = ColumnOrigin(t.Over, c.Index)
		}
		if i >= set && !(ok && has[origin]) {
			out = append(out, t)
		}
		if ok {
			has[origin] = true
		}
	}
	return append(out, columns(identity)...)
}

// MemberTargets are the targets of the scan leaf, a partition of the table that
// append returns the rows of, if PostgreSQL evaluates the target list there.
func (n *LockRows) MemberTargets(append Node, leaf Node, targets []TargetExpr) ([]TargetExpr, bool) {
	so, ok := append.(*SetOp)
	if !ok || !isMemberAppend(so) || len(appendParents(so)) > 1 {
		return nil, false
	}
	for _, m := range AppendMembers(so) {
		if !slices.Contains(RecheckLeaves(m), leaf) {
			continue
		}
		if n.rowTypes[leafRTID(leaf)] == "" {
			return nil, false
		}
		out := slices.Clone(targets)
		for i := range out {
			if c := out[i].Mark; c != nil {
				own := leafOutput(leaf, c.Column)
				out[i].Mark = &own
			} else {
				out[i].Over = m
			}
		}
		return out, true
	}
	return nil, false
}

// Projection is the projection of the target list, and first the node below it that
// computes it in PostgreSQL.
func (n *LockRows) Projection() (proj *Project, first Node) {
	for first = n.Child; ; {
		switch x := first.(type) {
		case *Project:
			if proj == nil {
				proj = x
			}
			first = x.Child
			continue
		case *Filter:
			first = x.Child
			continue
		}
		return proj, first
	}
}

// NeedsResult reports whether PostgreSQL has a Result above the Append of an
// inheritance tree to compute the target list.
func (n *LockRows) NeedsResult(first Node, targets []TargetExpr) bool {
	so, ok := first.(*SetOp)
	if !ok || n.tree == nil || !isMemberAppend(so) || len(appendParents(so)) > 1 {
		return false
	}
	for _, name := range n.rowTypes {
		if name == n.tree.root.Name && n.tree.root.PartitionMethod != "" {
			return false
		}
	}
	seen := map[int]bool{}
	return slices.ContainsFunc(targets, func(t TargetExpr) bool {
		if t.Mark != nil {
			return false
		}
		c, ok := t.Expr.(*ColumnRef)
		if !ok || seen[c.Index] {
			return true
		}
		seen[c.Index] = true
		return false
	})
}

// NodeOutputs are the target lists of the nodes below root, a node of n's plan
// that computes top.
func (n *LockRows) NodeOutputs(root Node, top []TargetExpr) map[Node][]RelOutput {
	r := relOutputs{map[Node][]RelOutput{}, n.members, n.tree, foreignRoots(n.Child, n.members)}
	leaves := RecheckLeaves(root)
	var need []RelOutput
	for _, e := range top {
		if e.Mark != nil {
			need = appendOutput(need, *e.Mark)
		} else {
			need = addOutputs(need, e.Expr, originIn(e.Over))
		}
	}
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
		if x.tree == nil && !x.MarkCtid {
			out = x.targetOutputs()
			break
		}
		out = r.member(x, need)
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
		out = r.member(n, need)
		if p, ok := n.(*Project); ok {
			r.lists[p.Child] = out
		}
	}
	r.lists[n] = out
	return out
}

// member is the part of need that the scan leaf returns. What
// expand_inherited_rtentry adds comes after all others.
func (r relOutputs) member(leaf Node, need []RelOutput) []RelOutput {
	var out []RelOutput
	for _, c := range need {
		if c == leafOutput(leaf, c.Column) {
			out = append(out, c)
		}
	}
	if r.members[leafRTID(leaf)] == 0 {
		return out
	}
	late := lateMarks(leaf, r.roots[r.members[leafRTID(leaf)]], r.tree)
	slices.SortStableFunc(out, func(a, b RelOutput) int {
		return slices.Index(late, a.Column) - slices.Index(late, b.Column)
	})
	return out
}

// lateMarks are the columns that expand_inherited_rtentry adds to those of leaf,
// a member of an inheritance tree, after all others. foreign says that the root of
// the tree is a foreign table.
func lateMarks(leaf Node, foreign bool, tree *ModifyTree) []string {
	fs, ok := leaf.(*ForeignScan)
	switch {
	case ok && fs.tree != nil || tree != nil && RowMarkColumn(leaf.Output()) == tree.Ctid:
		return []string{"tableoid", "ctid", "*"}
	case foreign:
		return []string{"ctid", "tableoid"}
	case ok:
		return []string{"*", "tableoid"}
	}
	return []string{"tableoid"}
}

// foreignRoots are the parents, among those of members, that are foreign tables.
func foreignRoots(n Node, members map[int32]int32) map[int32]bool {
	out := map[int32]bool{}
	for _, leaf := range RecheckLeaves(n) {
		if rows := distinctRows(leaf); rows != nil {
			for _, below := range targetLeaves(rows) {
				tree, ok := below.(*SetOp)
				if !ok || len(appendParents(tree)) != 1 {
					continue
				}
				for _, m := range AppendMembers(tree) {
					if fs, ok := PrintedNode(m).(*ForeignScan); ok && fs.foreignRoot {
						out[appendParents(tree)[0].RTID] = true
					}
				}
			}
			continue
		}
		fs, ok := leaf.(*ForeignScan)
		if !ok {
			continue
		}
		for _, r := range fs.BaseRels() {
			if r.foreignRoot {
				out[members[r.RTID]] = true
			}
		}
	}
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
