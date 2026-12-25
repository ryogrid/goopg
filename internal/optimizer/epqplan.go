package optimizer

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Planning for EvalPlanQual. If a row to lock was updated concurrently, the plan
// below LockRows runs again with the new version of that row and the same rows
// of the other tables (executor/epq.go). A junk column of every scan says which
// row that is: the ctid (ROW_MARK_REFERENCE), or for a foreign table a copy of
// the row (ROW_MARK_COPY).

const (
	ctidMarkPrefix     = "ctid"
	tableoidMarkPrefix = "tableoid"
	copyMarkPrefix     = "wholerow"
	// The columns of a row that a node of this server computed are carried one
	// by one, after a column that is not null.
	nodeCopyMarkPrefix = "row"
)

// IsRowCopyMark reports a junk column that is a copy of a row.
func (c SchemaColumn) IsRowCopyMark() bool {
	return c.Resjunk && strings.HasPrefix(c.Name, copyMarkPrefix)
}

// RowMarkColumn is the name of the scan's junk column, or "".
func RowMarkColumn(schema Schema) string {
	if len(schema) == 0 || !schema[len(schema)-1].Resjunk {
		return ""
	}
	return schema[len(schema)-1].Name
}

// copiesRow reports a row mark of the scan's query on its table.
func (n *ForeignScan) copiesRow() bool {
	if n.tree != nil {
		return n.tree.oldRow
	}
	return n.RowMark != 0 && !n.target || n.need != nil && n.need.rowCopies
}

// markOrder is the order of PlannerInfo.rowMarks: the locked tables first.
func (n *ForeignScan) markOrder() int {
	if n.RowMark != 0 {
		return n.RTIndex
	}
	return n.RTIndex + 1<<30
}

// RowCopies are the relations of a join whose rows the wrapper returns, as text
// of a composite value, behind the columns of the table.
func (n *ForeignScan) RowCopies() []*ForeignScan { return n.rowCopies }

// Marked says that the output ends with copies of rows: those of RowCopies or
// the scan's own.
func (n *ForeignScan) Marked() bool { return n.marked }

// Identified says that the output ends with the ctid of a row that the statement
// changes, and copied that a copy of the row follows.
func (n *ForeignScan) Identified() (identified, copied bool) {
	if n.tree == nil || !n.marked {
		return false, false
	}
	return true, n.tree.oldRow
}

// RecheckQuals is fdw_recheck_quals.
func (n *ForeignScan) RecheckQuals() []Expr { return n.recheck }

// LocalJoin is fdw_outerplan, and which of its columns are those of the scan.
func (n *ForeignScan) LocalJoin() (Node, []int) { return n.localJoin, n.localCols }

// setLocalJoin takes a plan of the same join. coords and columns are the
// coordinates of its output and of the scan's.
func (n *ForeignScan) setLocalJoin(join Node, coords, columns []int) {
	join = withLocalJoins(join)
	at := map[int]int{}
	for i, c := range coords {
		if _, dup := at[c]; !dup && c >= 0 {
			at[c] = i
		}
	}
	n.localCols = make([]int, len(columns))
	for i, c := range columns {
		from, ok := at[c]
		if !ok {
			from = -1
		}
		n.localCols[i] = from
	}
	n.localJoin = join
}

// withLocalJoins puts the local joins in the place of the foreign joins in n.
func withLocalJoins(n Node) Node {
	switch x := n.(type) {
	case *ForeignScan:
		if x.localJoin == nil {
			return x
		}
		p := &Project{pos: x.pos, Child: x.localJoin, schema: x.schema}
		from := x.localJoin.Output()
		for i, c := range x.schema {
			if at := x.localCols[i]; at >= 0 {
				p.Targets = append(p.Targets, &ColumnRef{pos: x.pos, Index: at, Name: from[at].Name, Type: from[at].Type, SourceTableIdx: from[at].SourceTableIdx})
			} else {
				p.Targets = append(p.Targets, &NullConst{Type: c.Type})
			}
		}
		return p
	case *Join:
		cp := *x
		cp.Left, cp.Right = withLocalJoins(x.Left), withLocalJoins(x.Right)
		return &cp
	case *Filter:
		cp := *x
		cp.Child = withLocalJoins(x.Child)
		return &cp
	case *Sort:
		cp := *x
		cp.Child = withLocalJoins(x.Child)
		return &cp
	case *Project:
		cp := *x
		cp.Child = withLocalJoins(x.Child)
		return &cp
	}
	return n
}

// CopiesRows reports row marks in the relation: rows of its tables are needed
// above it as a whole.
func (c *FdwRelContext) CopiesRows() bool { return len(c.rowCopies()) > 0 }

// rowCopies are the relations whose rows the scan of c copies.
func (c *FdwRelContext) rowCopies() []*FdwRelContext {
	switch {
	case c.Upper != nil:
		return nil
	case c.Join != nil:
		return append(c.Join.Outer.rowCopies(), c.Join.Inner.rowCopies()...)
	case c.Scan.copiesRow():
		return []*FdwRelContext{c}
	}
	return nil
}

// localJoinPath is GetExistingLocalJoinPath: the first path of the join that is
// computed here and has no parameters. Its inputs are such paths too. PostgreSQL
// has the paths in the order of their costs.
func localJoinPath(rel *RelOptInfo) *Path {
	paths := slices.Clone(rel.Pathlist)
	slices.SortStableFunc(paths, func(a, b *Path) int {
		return cmp.Or(cmp.Compare(a.DisabledNodes, b.DisabledNodes), cmp.Compare(a.Cost.Total, b.Cost.Total))
	})
	for _, p := range paths {
		switch p.Kind {
		case PathHashJoin, PathMergeJoin, PathNestLoop:
		default:
			continue
		}
		if p.RequiredOuter != 0 {
			continue
		}
		out := *p
		out.Children = append([]*Path(nil), p.Children...)
		for i, c := range out.Children {
			from := c
			if c != nil && c.Kind == PathSort && len(c.Children) == 1 {
				from = c.Children[0]
			}
			if from != nil && from.Kind == PathForeign && from.Rel.foreign != nil && from.Rel.foreign.localPath != nil {
				// A sort for the merge join is of no use above a local path that
				// has the order.
				out.Children[i] = from.Rel.foreign.localPathOf(c)
			}
		}
		return &out
	}
	return nil
}

// localPathOf is the local path for p, one of the join's foreign paths: a merge
// join above p needs its order (add_paths_with_pathkeys_for_rel).
func (c *FdwRelContext) localPathOf(p *Path) *Path {
	if len(p.Pathkeys) == 0 || pathkeysContainedIn(c.localPath.Pathkeys, p.Pathkeys) {
		return c.localPath
	}
	return sortPathFor(cmp.Or(c.joinPath, c.localPath), p.Pathkeys, c.search.cp)
}

// withoutQuals leaves out the conditions of a join that are checked above it
// (postgresGetForeignPlan).
func withoutQuals(p *Path, quals []Expr) *Path {
	out := *p
	out.Residual = nil
	for _, ri := range p.Residual {
		if !slices.ContainsFunc(quals, func(q Expr) bool { return exprEqual(q, ri.clause) }) {
			out.Residual = append(out.Residual, ri)
		}
	}
	return &out
}

// recheckQuals are the conditions of a scan that only the server checks: the
// others are in a filter above it.
func (c *FdwRelContext) recheckQuals(best *Path, fp *ForeignPlan) ([]Expr, error) {
	var out []Expr
	among := func(e Expr, list []Expr) bool {
		for _, o := range list {
			if o == e {
				return true
			}
		}
		return false
	}
	for _, q := range c.Restrict {
		if !among(q, fp.LocalQuals) {
			out = append(out, q)
		}
	}
	if best.fdwParam == nil {
		return out, nil
	}
	for _, jc := range best.fdwParam.Clauses {
		if among(jc.Expr, fp.LocalJoinQuals) {
			continue
		}
		q, err := c.localJoinQual(jc.Expr)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, nil
}

// planForeignMarks plans the foreign scans that the join search left for the end
// of planning, before columns are added to them.
func planForeignMarks(root Node, cat catalog.Catalog) error {
	if !planStateOf(cat).hasForeignLeaves() {
		return nil
	}
	var err error
	var walk func(n Node)
	plan := false
	walk = func(n Node) {
		if fs, ok := n.(*ForeignScan); ok {
			plan = plan || !fs.Planned
			if fs.localJoin != nil && err == nil {
				err = planForeignLeaves(fs.localJoin, cat)
			}
			return
		}
		if f, ok := n.(*Filter); ok {
			pushFilterToOnlyMember(f)
		}
		for _, k := range boundaryWalkChildren(n) {
			walk(k)
		}
	}
	walk(root)
	if plan && err == nil {
		err = planForeignLeaves(root, cat)
	}
	return err
}

// recheckChildren returns the inputs of n that a recheck computes for one row
// each. ok is false for nodes it does not know, whose rows LockRows can only
// compare with their own scan's condition.
func recheckChildren(n Node) (kids []Node, leaf, ok bool) {
	if copiedLeaf(n) {
		return nil, true, true
	}
	switch x := n.(type) {
	case *Project:
		if x.rowCopy {
			return nil, true, true
		}
		return []Node{x.Child}, false, true
	case *Result:
		return []Node{x.Child}, false, true
	case *ProjectSet:
		return []Node{x.Child}, false, true
	case *SetOp:
		return AppendMembers(x), false, true
	case *Filter:
		return []Node{x.Child}, false, true
	case *Sort:
		return []Node{x.Child}, false, true
	case *IncrementalSort:
		return []Node{x.Child}, false, true
	case *Limit:
		return []Node{x.Child}, false, true
	case *Materialize:
		return []Node{x.Child}, false, true
	case *Memoize:
		return []Node{x.Child}, false, true
	case *Join:
		// The marks are there once the leaves have them.
		if x.Type == JoinTypeSemi && (len(x.marks) > 0 || markable(x.Right)) {
			return []Node{x.Left, x.Right}, false, true
		}
		if x.Type == JoinTypeRightSemi && (len(x.marks) > 0 || markable(x.Left)) {
			return []Node{x.Right, x.Left}, false, !x.Lateral
		}
		if x.Type == JoinTypeSemi || x.Type == JoinTypeAnti {
			return []Node{x.Left}, false, true // the inner side is read again
		}
		if x.Type.IsRightSemiAnti() {
			return []Node{x.Right}, false, !x.Lateral
		}
		return []Node{x.Left, x.Right}, false, true
	case *NestedLoopIndexJoin:
		marked := len(x.marks) > 0
		switch inner := x.Inner.(type) {
		case *IndexScan:
			marked = marked || inner.RowCompare == nil && (x.Type != JoinTypeSemi || isRecheckedHeap(inner.Table, inner.schema))
		case *BitmapHeapScan:
			marked = marked || len(inner.BitmapQual) > 0 && (x.Type != JoinTypeSemi || isRecheckedHeap(inner.Table, inner.schema))
		}
		switch x.Type {
		case JoinTypeAnti:
			return []Node{x.Outer}, false, true
		case JoinTypeSemi:
			if !marked {
				return []Node{x.Outer}, false, true // the inner side is read again
			}
		case JoinTypeInner, JoinTypeLeft:
		default:
			return nil, false, false
		}
		return []Node{x.Outer, x.Inner}, false, marked
	case *SeqScan:
		return nil, true, isRecheckedHeap(x.Table, x.schema)
	case *IndexScan:
		return nil, true, isRecheckedHeap(x.Table, x.schema)
	case *BitmapHeapScan:
		return nil, true, isRecheckedHeap(x.Table, x.schema)
	case *TidScan:
		return nil, true, isRecheckedHeap(x.Table, x.schema)
	case *ForeignScan:
		if !x.Planned || x.CtidColumn || x.NeedCtid && x.tree == nil || x.Operation != ForeignSelect || x.grouping != nil {
			return nil, false, false
		}
		if x.Rels == nil {
			return nil, true, true
		}
		return nil, true, x.localJoin != nil && recheckable(x.localJoin)
	}
	return nil, false, false
}

// isRecheckedHeap reports a scan of a table with tuples of its own, which
// returns the table's columns.
func isRecheckedHeap(t *catalog.Table, schema Schema) bool {
	return t.OID >= catalog.FirstNormalObjectId && len(schema) == len(t.Columns)
}

func recheckable(n Node) bool {
	kids, _, ok := recheckChildren(n)
	for _, k := range kids {
		ok = ok && recheckable(k)
	}
	return ok
}

// markable says whether the inner side of a semi join gets marks. PostgreSQL has
// one for a UNION ALL too, but its members do not find it and are read again.
func markable(inner Node) bool {
	if !recheckable(inner) {
		return false
	}
	for _, leaf := range RecheckLeaves(inner) {
		if s, ok := leaf.(*SetOp); ok && s.All && s.Op == parser.SetOpUnion {
			return false
		}
	}
	return true
}

// RecheckLeaves are the scans of a plan that is recheckable.
func RecheckLeaves(n Node) []Node {
	kids, leaf, _ := recheckChildren(n)
	if leaf {
		return []Node{n}
	}
	var out []Node
	for _, k := range kids {
		out = append(out, RecheckLeaves(k)...)
	}
	return out
}

// copiedLeaf reports a node whose rows are carried to LockRows as a whole
// (ROW_MARK_COPY), as those of subqueries, functions and WITH queries: there is
// no tuple to read them from again.
func copiedLeaf(n Node) bool {
	switch x := n.(type) {
	case *SetOp:
		return !isMemberAppend(x)
	case *Result:
		return x.Child == nil
	case *SubqueryScan, *CTEScan, *MaterializedCTEScan, *WorkTableScan, *RecursiveUnion, *LockRows,
		*Aggregate, *WindowAgg, *Distinct, *DistinctOn, *OrdinalityWrap, *Values,
		*GenerateSeries, *UserSrfScan, *FromUnnest, *ScalarFuncScan, *BuiltinSRFScan:
		return true
	}
	return false
}

// isMemberAppend reports the top link of an Append of the members of a relation,
// or of their joins.
func isMemberAppend(s *SetOp) bool {
	return isInheritanceAppendRel(s) || len(s.PartitionwiseParents) > 0 || s.SubpartitionMerge
}

// lockOf is the entry of locks for the relation whose rows a heap scan returns.
func lockOf(leaf Node, locks []LockedRel, scope *rtableScope) *LockedRel {
	tbl, alias, _ := heapScanOf(leaf)
	if tbl == nil {
		return nil
	}
	return lockOfRel(tbl, alias, leafRTID(leaf), locks, scope)
}

func lockOfRel(tbl *catalog.Table, alias string, rtid int32, locks []LockedRel, scope *rtableScope) *LockedRel {
	rtid = scope.markedRel(rtid)
	for i := range locks {
		lk := &locks[i]
		if lk.Table == nil {
			continue
		}
		if rtid != 0 && lk.RTID != 0 {
			if rtid == lk.RTID {
				return lk
			}
			continue
		}
		if lk.CtidResno == -1 && tbl.OID == lk.Table.OID && markedName(alias, tbl) == markedName(lk.Alias, tbl) {
			return lk
		}
	}
	return nil
}

// canRecheckRows reports whether LockRows can compute its child again, and
// whether each scan of a locked table is one of the leaves.
func canRecheckRows(root Node, locks []LockedRel, scope *rtableScope) bool {
	if !recheckable(root) {
		return false
	}
	isLeaf := map[Node]bool{}
	for _, l := range RecheckLeaves(root) {
		isLeaf[l] = true
	}
	found := map[*LockedRel]bool{}
	hidden := false
	forEachPlanNodeDeep(root, func(n Node) {
		if lk := lockOf(n, locks, scope); lk != nil {
			found[lk] = true
			hidden = hidden || !isLeaf[n]
		}
	})
	for i := range locks {
		// A relation without a scan returns no rows. A catalog has no tuples.
		if !found[&locks[i]] && (locks[i].Table == nil || locks[i].Table.OID < catalog.FirstNormalObjectId) {
			return false
		}
	}
	return !hidden
}

// CtidName is the name of the junk column with the ctid of the relation's rows.
func (l *LockedRel) CtidName() string { return ctidMarkPrefix + strconv.Itoa(l.RowMarkId) }

// TableoidName is the name of the junk column with the OID of the member of an
// Append that the relation's row is from.
func (l *LockedRel) TableoidName() string { return tableoidMark(l.CtidName()) }

// tableoidMark is the name of the column that goes with a ctid column.
func tableoidMark(ctid string) string {
	return tableoidMarkPrefix + strings.TrimPrefix(ctid, ctidMarkPrefix)
}

// TableoidMark is the position in schema of the tableoid column for the scan's
// junk column named ctid, or -1.
func TableoidMark(schema Schema, ctid string) int {
	name := tableoidMark(ctid)
	return slices.IndexFunc(schema, func(c SchemaColumn) bool { return c.Resjunk && c.Name == name })
}

// ScanTable is the table of a heap scan among RecheckLeaves.
func ScanTable(n Node) *catalog.Table {
	t, _, _ := heapScanOf(n)
	return t
}

func markedName(alias string, t *catalog.Table) string {
	if alias == "" {
		return t.Name
	}
	return alias
}

func heapScanOf(n Node) (*catalog.Table, string, *Schema) {
	switch x := n.(type) {
	case *SeqScan:
		return x.Table, x.Alias, &x.schema
	case *IndexScan:
		return x.Table, x.Alias, &x.schema
	case *BitmapHeapScan:
		return x.Table, x.Alias, &x.schema
	case *TidScan:
		return x.Table, x.Alias, &x.schema
	}
	return nil, "", nil
}

// RowCopyWidth is the number of columns of the node whose rows the projection
// copies to junk columns, which begin with one that is not null; -1 if it copies
// none.
func (p *Project) RowCopyWidth() int {
	if !p.rowCopy {
		return -1
	}
	return len(p.Child.Output())
}

// ReadsUnionAgain says whether the recheck of a join reads its inner side again:
// a UNION ALL that PostgreSQL pulls up, if its members have the condition of a
// lateral join, or if a semi join made its rows unique. The copy of the row is of
// no use then. In the one case nothing checks it against another version of the
// outer row, in the other it stands for rows that can fit as well.
func ReadsUnionAgain(inner Node, lateral bool) bool {
	for {
		switch x := inner.(type) {
		case *Materialize:
			inner = x.Child
			continue
		case *Memoize:
			inner = x.Child
			continue
		case *Project:
			if !x.rowCopy {
				return false
			}
			child := x.Child
			if u, ok := child.(*DistinctOn); ok && u.semiJoin {
				child, lateral = belowSort(u.Child), true
			}
			if sub, ok := child.(*SubqueryScan); ok {
				child = sub.Child
			}
			return lateral && simpleUnionAll(child)
		}
		return false
	}
}

func belowSort(n Node) Node {
	for {
		switch x := n.(type) {
		case *Sort:
			n = x.Child
		case *Project:
			n = x.Child
		default:
			return n
		}
	}
}

// simpleUnionAll is is_simple_union_all for a plan. The Append of a table's
// partitions or children is none: they have the table's row mark.
func simpleUnionAll(n Node) bool {
	s, ok := n.(*SetOp)
	if !ok || !s.All || s.Op != parser.SetOpUnion || s.TlistTypesDiffer || isMemberAppend(s) {
		return false
	}
	for _, m := range [...]Node{s.Left, s.Right} {
		var unique Node // of a UNION without ALL
		switch d := m.(type) {
		case *Distinct:
			unique = d.Child
		case *DistinctOn:
			unique = d.Child
		}
		if _, ok := belowSort(unique).(*SetOp); ok {
			return false
		}
		if s, ok := m.(*SetOp); ok && !isMemberAppend(s) && !simpleUnionAll(s) {
			return false
		}
	}
	return true
}

// copyRows is a projection of n that carries its rows for EvalPlanQual.
func copyRows(n Node, id int) *Project {
	in := n.Output()
	p := &Project{pos: n.Pos(), Child: n, rowCopy: true, schema: slices.Clone(in)}
	for i, c := range in {
		p.Targets = append(p.Targets, &ColumnRef{pos: p.pos, Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
	}
	name := nodeCopyMarkPrefix + strconv.Itoa(id)
	p.Targets = append(p.Targets, &BooleanConst{pos: p.pos, Value: true})
	p.schema = append(p.schema, SchemaColumn{Name: name, Type: catalog.Type{Name: "bool"}, SourceTableIdx: -1, Resjunk: true})
	for i, c := range in {
		carryMark(&p.Targets, &p.schema, p.pos, i, SchemaColumn{Name: fmt.Sprintf("%s_%d", name, i+1), Type: c.Type})
	}
	return p
}

// markOtherLeaves gives junk columns, numbered from next, to the leaves of the
// relations that are not locked, and returns the number of relations.
func markOtherLeaves(root Node, next int, oldW map[Node]int, scope *rtableScope) int {
	first := next
	appendIDs := map[int32]int{}
	var walk func(n Node)
	walk = func(n Node) {
		kids, leaf, _ := recheckChildren(n)
		if leaf {
			id := next
			rtid := leafRTID(n)
			if parent := scope.markedRel(rtid); parent != rtid && ScanTable(n) != nil {
				if at, ok := appendIDs[parent]; ok {
					id = at
				} else {
					appendIDs[parent] = id
				}
			}
			if addRecheckMark(n, id) && id == next {
				next++
			}
			return
		}
		for _, k := range kids {
			if copiedLeaf(k) {
				p := copyRows(k, next)
				next++
				oldW[p] = len(k.Output())
				setPlanChildrenInPlace(n, func(c Node) Node {
					if c == k {
						return p
					}
					return c
				})
				continue
			}
			walk(k)
		}
	}
	walk(root)
	return next - first
}

// alignAppendMarks gives all members of an Append the same junk columns: those
// that one of them has, and with a ctid the member's tableoid
// (expand_single_inheritance_child). rebase moves the references in a member to
// the columns that got another position.
func alignAppendMarks(top *SetOp, rebase func(Node) []int) {
	var slots []*Node
	var collect func(s *SetOp)
	collect = func(s *SetOp) {
		for _, side := range [...]*Node{&s.Left, &s.Right} {
			if l, ok := (*side).(*SetOp); ok && l.All && l.Op == parser.SetOpUnion {
				collect(l)
			} else {
				slots = append(slots, side)
			}
		}
	}
	collect(top)
	var marks Schema
	remaps := make([][]int, len(slots))
	for i, side := range slots {
		remaps[i] = rebase(*side)
		for _, c := range (*side).Output() {
			if c.Resjunk && !slices.ContainsFunc(marks, func(m SchemaColumn) bool { return m.Name == c.Name }) {
				marks = append(marks, c)
			}
		}
	}
	if len(marks) == 0 {
		return
	}
	for i, side := range slots {
		*side = withMarks(*side, remaps[i], marks)
	}
}

// withMarks is a projection of a member to the columns that remap has the
// positions of, and to marks.
func withMarks(member Node, remap []int, marks Schema) Node {
	in := member.Output()
	p, ok := member.(*Project)
	var own []Expr // its targets, if there is no need for another projection
	if ok && !p.rowCopy && len(p.Targets) == len(in) && slices.Equal(remap, identityRemap(len(remap))) {
		own = p.Targets
		p.Targets, p.schema = slices.Clip(own[:len(remap)]), slices.Clip(in[:len(remap)])
	} else {
		p = &Project{pos: member.Pos(), Child: member}
		for _, at := range remap {
			c := in[at]
			p.Targets = append(p.Targets, &ColumnRef{pos: p.pos, Index: at, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
			p.schema = append(p.schema, c)
		}
	}
	add := func(e Expr, c SchemaColumn) {
		p.Targets = append(p.Targets, e)
		p.schema = append(p.schema, SchemaColumn{Name: c.Name, Type: c.Type, SourceTableIdx: -1, Resjunk: true})
	}
	for _, m := range marks {
		at := slices.IndexFunc(in, func(c SchemaColumn) bool { return c.Resjunk && c.Name == m.Name })
		e := Expr(&NullConst{pos: p.pos, Type: m.Type})
		if at >= 0 && own != nil {
			e = own[at]
		} else if at >= 0 {
			e = markRef(p.pos, at, m)
		}
		add(e, m)
		if !strings.HasPrefix(m.Name, ctidMarkPrefix) {
			continue
		}
		oid := SchemaColumn{Name: tableoidMark(m.Name), Type: catalog.Type{Name: "oid"}}
		e = &NullConst{pos: p.pos, Type: oid.Type}
		if tbl := tableOfMark(member, m.Name); tbl != nil {
			e = &IntegerConst{pos: p.pos, Value: int64(tbl.OID)}
		}
		add(e, oid)
	}
	return p
}

// tableOfMark is the table of the scan below n that returns the ctid column.
func tableOfMark(n Node, ctid string) *catalog.Table {
	if tbl, _, schema := heapScanOf(n); tbl != nil && RowMarkColumn(*schema) == ctid {
		return tbl
	}
	if fs, ok := n.(*ForeignScan); ok && fs.tree != nil {
		return fs.Table
	}
	for _, k := range boundaryWalkChildren(n) {
		if tbl := tableOfMark(k, ctid); tbl != nil {
			return tbl
		}
	}
	return nil
}

// addRecheckMark adds the junk column to a scan that has none.
func addRecheckMark(leaf Node, id int) bool {
	add := func(s *Schema, prefix, typ string) {
		*s = append((*s)[:len(*s):len(*s)], SchemaColumn{Name: fmt.Sprintf("%s%d", prefix, id),
			Type: catalog.Type{Name: typ}, SourceTableIdx: -1, Resjunk: true})
		id++
	}
	if fs, ok := leaf.(*ForeignScan); ok {
		if fs.tree != nil {
			return false // by wireRowMarks
		}
		fs.marked = true
		if fs.Rels == nil {
			add(&fs.schema, copyMarkPrefix, "record")
		} else {
			// One for each relation. The number is that of the leaf.
			for i := range fs.rowCopies {
				add(&fs.schema, fmt.Sprintf("%s%d_", copyMarkPrefix, i), "record")
				id--
			}
		}
		return true
	}
	_, _, schema := heapScanOf(leaf)
	if schema == nil || RowMarkColumn(*schema) != "" {
		return false
	}
	add(schema, ctidMarkPrefix, "tid")
	return true
}

// copyOfTarget is the place among the copies of rows that n returns of that of the
// table to change, or -1.
func (n *ForeignScan) copyOfTarget() int {
	if n.Rels == nil && n.target && n.tree == nil && n.copiesRow() {
		return 0
	}
	return slices.IndexFunc(n.rowCopies, func(r *ForeignScan) bool { return r.target && r.tree == nil })
}

// keepMarkedSubqueries keeps the scans of subqueries whose rows have marks: a mark
// is not a column of the subquery.
func keepMarkedSubqueries(root Node) {
	for _, leaf := range RecheckLeaves(root) {
		if sq, ok := leaf.(*SubqueryScan); ok {
			sq.kept = true
		}
	}
}

// wireOldRow adds the copy of the row to change to the columns of root.
func (t *ForeignTarget) wireOldRow(root Node, cat catalog.Catalog) error {
	if err := planForeignMarks(root, cat); err != nil {
		return err
	}
	var scan *ForeignScan
	for _, fs := range foreignLeavesOf(root) {
		if fs.copyOfTarget() >= 0 {
			scan = fs
		}
	}
	if scan == nil {
		if len(foreignLeavesOf(root)) == 0 { // no row can be found
			return nil
		}
		return &PlanError{Code: "XX000", Message: "the plan has no row for the foreign table to change"}
	}
	width := len(scan.schema)
	if _, _, oldW := wireMarks(root, nil, false, nil); len(scan.schema) == width || !rebaseRowMarkPlan(root, oldW) {
		return &PlanError{Code: "XX000", Message: "could not move the columns of the row to change"}
	}
	mark := scan.schema[width+scan.copyOfTarget()]
	if t.OldRow = surfaceRowMarkCtid(root, mark.Name, mark.Type); t.OldRow < 0 {
		return &PlanError{Code: "XX000", Message: "the plan does not return the row to change"}
	}
	return nil
}

// surfaceRecheckMarks passes the junk columns of all scans up to root, and
// reports whether they arrived.
func surfaceRecheckMarks(root Node) bool {
	for _, leaf := range RecheckLeaves(root) {
		for _, c := range leaf.Output() {
			if c.Resjunk && surfaceRowMarkCtid(root, c.Name, c.Type) < 0 {
				return false
			}
		}
	}
	return true
}

// rebaseLateralRefs moves the references of right to the columns of the row one
// level up, whose positions changed as remap says: the left side of a lateral join,
// or the row that a sublink is evaluated for.
func rebaseLateralRefs(right Node, remap []int) (Node, bool) {
	r := newPlanRewriter(func(e Expr, depth int) (Expr, bool) {
		o, ok := e.(*OuterColumnRef)
		if !ok || o.Level != depth+1 || o.Index < 0 || o.Index >= len(remap) || remap[o.Index] == o.Index {
			return e, false
		}
		o.Index = remap[o.Index]
		return o, true
	})
	right = r.node(right, 0)
	return right, !r.failed
}
