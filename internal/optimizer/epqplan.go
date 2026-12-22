package optimizer

import (
	"fmt"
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
	ctidMarkPrefix = "ctid"
	copyMarkPrefix = "wholerow"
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
	case *Project:
		cp := *x
		cp.Child = withLocalJoins(x.Child)
		return &cp
	}
	return n
}

// rowCopies are the relations whose rows the scan of c copies. The inner side of
// a semi join has no row marks.
func (c *FdwRelContext) rowCopies() []*FdwRelContext {
	switch {
	case c.Upper != nil:
		return nil
	case c.Join != nil:
		out := c.Join.Outer.rowCopies()
		if c.Join.Type != parser.JoinSemi {
			out = append(out, c.Join.Inner.rowCopies()...)
		}
		return out
	case c.Scan.copiesRow():
		return []*FdwRelContext{c}
	}
	return nil
}

// localJoinPath is GetExistingLocalJoinPath: the first path of the join that is
// computed here and has no parameters. Its inputs are such paths too.
func localJoinPath(rel *RelOptInfo) *Path {
	for _, p := range rel.Pathlist {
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
			if c != nil && c.Kind == PathForeign && c.Rel.foreign != nil && c.Rel.foreign.localPath != nil {
				out.Children[i] = c.Rel.foreign.localPath
			}
		}
		return &out
	}
	return nil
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
	switch x := n.(type) {
	case *Project:
		return []Node{x.Child}, false, true
	case *Filter:
		return []Node{x.Child}, false, true
	case *Sort:
		return []Node{x.Child}, false, true
	case *Limit:
		return []Node{x.Child}, false, true
	case *Materialize:
		return []Node{x.Child}, false, true
	case *Memoize:
		return []Node{x.Child}, false, true
	case *Join:
		if x.NullAware {
			return nil, false, false
		}
		if x.Type == JoinTypeSemi || x.Type == JoinTypeAnti {
			// No row mark is on the inner side, and it is read again. With the
			// outer row bound that needs nodes that find it on the stack.
			if x.Lateral && !recheckable(x.Right) {
				return nil, false, false
			}
			return []Node{x.Left}, false, true
		}
		if x.Type.IsRightSemiAnti() {
			return []Node{x.Right}, false, !x.Lateral
		}
		return []Node{x.Left, x.Right}, false, true
	case *NestedLoopIndexJoin:
		inner, isScan := x.Inner.(*IndexScan)
		if !isScan || inner.RowCompare != nil || x.Type == JoinTypeSemi || x.Type == JoinTypeAnti ||
			x.Type == JoinTypeRight || x.Type == JoinTypeFull {
			return nil, false, false
		}
		return []Node{x.Outer, x.Inner}, false, true
	case *SeqScan:
		return nil, true, isRecheckedHeap(x.Table, x.schema)
	case *IndexScan:
		return nil, true, isRecheckedHeap(x.Table, x.schema) && x.LeadingNullTest == IndexNullTestNone && len(x.ExtraNullTests) == 0 &&
			len(x.ExtraBounds) == 0 && x.TrailingSAOP == nil && x.SkipPrefix == 0
	case *BitmapHeapScan:
		return nil, true, isRecheckedHeap(x.Table, x.schema)
	case *ForeignScan:
		if !x.Planned || x.CtidColumn || x.NeedCtid || x.Operation != ForeignSelect || x.grouping != nil {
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

// canRecheckRows reports whether LockRows can compute its child again, and
// whether every locked table has a scan in it.
func canRecheckRows(root Node, locks []LockedRel) bool {
	if !recheckable(root) {
		return false
	}
	leaves := RecheckLeaves(root)
	for i := range locks {
		found := false
		for _, l := range leaves {
			tbl, alias, _ := heapScanOf(l)
			found = found || tbl != nil && locks[i].Table != nil && tbl.OID == locks[i].Table.OID &&
				markedName(alias, tbl) == markedName(locks[i].Alias, tbl)
		}
		if !found {
			return false
		}
	}
	return true
}

// CtidName is the name of the junk column with the ctid of the relation's rows.
func (l *LockedRel) CtidName() string { return ctidMarkPrefix + strconv.Itoa(l.RowMarkId) }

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
	}
	return nil, "", nil
}

// addRecheckMark adds the junk column to a scan that has none.
func addRecheckMark(leaf Node, id int) bool {
	add := func(s *Schema, prefix, typ string) {
		*s = append((*s)[:len(*s):len(*s)], SchemaColumn{Name: fmt.Sprintf("%s%d", prefix, id),
			Type: catalog.Type{Name: typ}, SourceTableIdx: -1, Resjunk: true})
		id++
	}
	if fs, ok := leaf.(*ForeignScan); ok {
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

// rebaseLateralRefs moves the references of a lateral join's right side to the
// columns of its left side, whose positions changed as remap says.
func rebaseLateralRefs(right Node, remap []int) {
	seen := map[*OuterColumnRef]bool{}
	var walk func(n Node, depth int)
	walk = func(n Node, depth int) {
		visit := func(e Expr) {
			walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(x Expr) bool {
				if o, ok := x.(*OuterColumnRef); ok && o.Level == depth && !seen[o] && o.Index >= 0 && o.Index < len(remap) {
					o.Index = remap[o.Index]
					seen[o] = true
				}
				for _, p := range ExprSubplans(x) {
					walk(p, depth+1)
				}
				return true
			}})
		}
		hook := func(n Node) (bool, bool) {
			j, ok := n.(*Join)
			if !ok || !j.Lateral {
				return false, true
			}
			for _, e := range []Expr{j.Predicate, j.LeftKey, j.RightKey} {
				if e != nil {
					visit(e)
				}
			}
			walk(j.Left, depth)
			walk(j.Right, depth+1)
			return true, true
		}
		if !lowerTraverseNodeHooked(n, func(e Expr) (Expr, bool, bool) {
			visit(e)
			return e, true, true
		}, hook) {
			walkPlanExprs(n, visit) // a kind of node that walk does not know
		}
	}
	walk(right, 1)
}
