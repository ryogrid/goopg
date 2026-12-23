package optimizer

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// ModifyTree describes the target of an UPDATE or DELETE that has foreign tables
// among its partitions or inheritance children. The statement's own node changes
// the local members, and each foreign one has a node in Members, planned like
// that of a statement on this table alone.
type ModifyTree struct {
	// List is every table to change, in the order of PostgreSQL's append
	// relation. Partitions that the condition excludes are left out.
	List []ModifyMember
	// CheckRole is ForeignTarget.PrivilegeCheckRole for rows moved to foreign
	// partitions.
	CheckRole    string
	CheckRoleSet bool

	root *catalog.Table
	pred Expr
	scan []Node
}

// Pruned returns whether the statement can change rows of a partition, now that
// the parameters are known (ExecDoInitialPruning).
func (t *ModifyTree) Pruned(cat catalog.Catalog, env partition.Env) func(*catalog.Table) bool {
	return PruneTargets(cat, env, t.root, t.pred)
}

// Scan is what EXPLAIN shows as the source of the rows: an append of a scan per
// member. local is the scan of the local ones.
func (t *ModifyTree) Scan(local Node) []Node {
	if t.scan != nil || len(t.List) == 0 {
		return t.scan
	}
	var all Node
	for i, m := range t.List {
		var n Node
		switch x := m.Node.(type) {
		case *Update:
			n = x.Child
		case *Delete:
			n = x.Child
		default:
			n = memberScan(local, t.root, m, int16(1000+i)) // names of its own
		}
		if all != nil {
			n = &SetOp{Left: all, Right: n, Op: parser.SetOpUnion, All: true}
		}
		all = n
	}
	t.scan = []Node{all}
	return t.scan
}

// memberScan is n, a scan of root, for a member. It is only shown.
func memberScan(n Node, root *catalog.Table, m ModifyMember, src int16) Node {
	switch x := n.(type) {
	case *Filter:
		c := *x
		c.Child = memberScan(x.Child, root, m, src)
		if p, err := toMember(x.Predicate, root, m.Table); err == nil {
			c.Predicate = p
			if p, ok := CloneExprReplacingColumnRefs(p, func(ref *ColumnRef) Expr {
				named := *ref
				named.SourceTableIdx = src
				return &named
			}); ok {
				c.Predicate = p
			}
		}
		return &c
	case *SeqScan:
		c := *x
		c.Table, c.Alias, c.RTID = m.Table, m.Alias, 1_000_000+int32(src)
		c.schema = slices.Clone(x.schema)
		for i := range c.schema {
			c.schema[i].SourceTableIdx = src
		}
		return &c
	}
	return n
}

// ModifyMember is one table of a ModifyTree.
type ModifyMember struct {
	Table *catalog.Table
	Alias string // as EXPLAIN shows it
	Node  Node   // of a foreign table, nil for a local one
}

// Foreign is the target that the member's node has.
func (m ModifyMember) Foreign() *ForeignTarget {
	switch x := m.Node.(type) {
	case *Update:
		return x.Foreign
	case *Delete:
		return x.Foreign
	}
	return nil
}

// HasForeignLeaf reports whether tbl has a foreign table among its partitions.
func HasForeignLeaf(im *catalog.InMemory, tbl *catalog.Table, detachEpoch uint64) bool {
	return tbl.PartitionMethod != "" && im.HasForeignServers() &&
		slices.ContainsFunc(collectAllPartitionLeaves(im, tbl, detachEpoch), func(t *catalog.Table) bool { return t.ForeignServerName != "" })
}

// capturesRows reports a trigger of tbl that has a transition table for event
// (MakeTransitionCaptureState): for the new rows, or for any if old is set.
func capturesRows(tbl *catalog.Table, event string, old bool) bool {
	return slices.ContainsFunc(tbl.Triggers, func(t catalog.Trigger) bool {
		return (t.NewTransitionTable != "" || old && t.OldTransitionTable != "") &&
			slices.ContainsFunc(t.Events, func(e string) bool { return strings.EqualFold(e, event) })
	})
}

// CapturesNewRows reports a trigger of tbl that has the new rows of event as a
// transition table.
func CapturesNewRows(tbl *catalog.Table, event string) bool { return capturesRows(tbl, event, false) }

// modifyTreeOf is expand_inherited_rtentry for a target: tbl's members if one of
// them is a foreign table, else nil.
func modifyTreeOf(cat catalog.Catalog, tbl *catalog.Table, only bool) []*catalog.Table {
	im := inMemoryCat(cat)
	if im == nil || only || planStateOf(cat).schemaOnlyPlan() || !im.HasForeignServers() {
		return nil
	}
	var members []*catalog.Table
	if tbl.PartitionMethod != "" {
		members = collectAllPartitionLeaves(im, tbl, currentPartitionDetachEpoch(cat))
	} else {
		members = append([]*catalog.Table{tbl}, im.AllInheritors(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid), currentTempOwner(cat))...)
		if len(members) == 1 {
			return nil
		}
	}
	if !slices.ContainsFunc(members, func(t *catalog.Table) bool { return t.ForeignServerName != "" }) {
		return nil
	}
	return members
}

// conditionOn resolves the condition of a statement.
func conditionOn(where parser.Expr, viewQual Expr, ctx *resolveContext) (Expr, error) {
	if where == nil {
		return viewQual, nil
	}
	pred, err := resolveExpr(where, ctx)
	return andExpr(where.Pos(), viewQual, pred), err
}

// constantsThroughColumns returns `b = 1` for `a = b AND a = 1` and integer
// columns. Unlike inferEquivClassConstants it takes two different integer
// types: a literal of VALUES is an int8 here.
func constantsThroughColumns(conjuncts []Expr) []Expr {
	known := map[columnIdent]Expr{}
	for _, c := range conjuncts {
		if col, value, ok := isColumnRefConstEquality(c); ok {
			known[identOf(col)] = value
		}
	}
	var added []Expr
	for again := len(known) > 0; again; {
		again = false
		for _, c := range conjuncts {
			eq, ok := c.(*BinaryOp)
			if !ok || eq.Op != parser.OpEq {
				continue
			}
			l, ok1 := eq.Left.(*ColumnRef)
			r, ok2 := eq.Right.(*ColumnRef)
			if !ok1 || !ok2 || !isIntegerType(l.Type) || !isIntegerType(r.Type) {
				continue
			}
			if known[identOf(l)] == nil {
				l, r = r, l
			}
			if value := known[identOf(l)]; value != nil && known[identOf(r)] == nil {
				known[identOf(r)], again = value, true
				added = append(added, &BinaryOp{pos: eq.pos, Op: parser.OpEq, Left: r, Right: value})
			}
		}
	}
	return added
}


// planForeignMembers plans the changes of the foreign tables below root. scope
// has root's columns under the names the statement uses. in is for a statement
// on root, and pred its condition, both in root's coordinates.
func planForeignMembers(op ForeignOp, root, scopeTbl *catalog.Table, in foreignChangeInput, pred Expr, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (*ModifyTree, []Node, error) {
	all := modifyTreeOf(cat, root, in.only)
	if all == nil {
		return nil, nil, nil
	}
	base := strings.ToLower(in.target.Alias)
	name := strings.ToLower(root.Name)
	if len(in.chain) > 0 {
		name = strings.ToLower(in.chain[0].Name)
	}
	if base == "" {
		base = name
	}
	explainBase := base
	if len(in.chain) > 0 {
		explainBase = strings.ToLower(root.Name)
	}
	taken := func(alias string) bool {
		return slices.ContainsFunc(in.from, func(rv parser.RangeVar) bool {
			return strings.EqualFold(rv.Alias, alias) || rv.Alias == "" && strings.EqualFold(rv.Name, alias)
		})
	}
	if pred != nil {
		for _, c := range constantsThroughColumns(splitAnd(pred)) {
			pred = andExpr(pred.Pos(), pred, c)
		}
	}
	tree := &ModifyTree{root: root}
	WalkExprHostScope(pred, func(e Expr) {
		if _, ok := e.(*ParamRef); ok {
			tree.pred = pred
		}
	})
	tree.CheckRole, tree.CheckRoleSet = viewCheckRole(in.chain)
	var left partitionSet
	if ps.EnablePartitionPruning {
		left = prunePartitions(cat, nil, root, splitAnd(pred), pruneInPlanner)
	}
	var nodes []Node
	n := 0
	for _, leaf := range all {
		if !left.has(leaf) {
			continue
		}
		n++
		for taken(explainBase + "_" + strconv.Itoa(n)) {
			n++
		}
		m := ModifyMember{Table: leaf, Alias: explainBase + "_" + strconv.Itoa(n)}
		if leaf.ForeignServerName == "" {
			tree.List = append(tree.List, m)
			continue
		}
		leaf = readThrough(root, leaf)
		m.Table = leaf
		t, err := newForeignTarget(cat, leaf, true, op)
		if err != nil {
			return nil, nil, err
		}
		t.Root, t.Captured = root, capturesRows(root, op.event(), true)
		mem := in
		mem.member = &foreignMember{alias: base, scanAlias: m.Alias}
		mem.proxy, mem.star = memberProxy(scopeTbl, root, leaf, in.star)
		mem.cols = memberViewColumns(in.cols, root, leaf)
		if mem.qual, err = toMember(in.qual, root, leaf); err != nil {
			return nil, nil, err
		}
		if mem.check, err = toMember(in.check, root, leaf); err != nil {
			return nil, nil, err
		}
		child, ch, err := planForeignChange(t, mem, cat, ps, scope)
		if err != nil {
			return nil, nil, err
		}
		if op == ForeignUpdate {
			m.Node = &Update{pos: in.pos, Table: t.Table, Child: child, Returning: ch.outExprs, ReturningSchema: ch.outSchema, OldNewAt: t.OldNewAt,
				ViewCheckQual: mem.check, ViewCheckNames: in.checkNames, Foreign: t}
		} else {
			m.Node = &Delete{pos: in.pos, Table: t.Table, Child: child, Returning: ch.outExprs, ReturningSchema: ch.outSchema, OldNewAt: t.OldNewAt, Foreign: t}
		}
		nodes = append(nodes, m.Node)
		tree.List = append(tree.List, m)
	}
	return tree, nodes, nil
}

// foreignMember is what a statement on a member of a tree has in addition to
// one on a table of its own.
type foreignMember struct {
	alias, scanAlias string
}

// memberProxy names leaf's columns as the statement on root does: a column that
// only leaf has cannot be named.
func memberProxy(scopeTbl, root, leaf *catalog.Table, rootStar []int) (*catalog.Table, []int) {
	proxy := *leaf
	proxy.Columns = slices.Clone(leaf.Columns)
	for i := range proxy.Columns {
		proxy.Columns[i].Name = ""
	}
	var star []int
	for i, c := range root.Columns {
		if at := memberColumn(leaf, c); at >= 0 {
			proxy.Columns[at].Name = scopeTbl.Columns[i].Name
			if rootStar == nil && scopeTbl.Columns[i].Name != "" {
				star = append(star, at)
			}
		}
	}
	for _, i := range rootStar {
		if i >= 0 {
			i = memberColumn(leaf, root.Columns[i])
		}
		star = append(star, i)
	}
	return &proxy, star
}

// memberViewColumns are the columns of a view on root for its member leaf.
func memberViewColumns(cols []viewColumn, root, leaf *catalog.Table) []viewColumn {
	out := slices.Clone(cols)
	for i := range out {
		from := *out[i].from
		from.table, from.star = memberProxy(from.table, root, leaf, from.star)
		if from.base != nil {
			from.base = leaf
		}
		from.viewCols = memberViewColumns(from.viewCols, root, leaf)
		out[i].from = &from
	}
	return out
}

// memberColumn finds a parent's column in a child, by name (make_inh_translation_list).
func memberColumn(leaf *catalog.Table, c catalog.Column) int {
	if c.Dropped {
		return -1
	}
	return slices.IndexFunc(leaf.Columns, func(l catalog.Column) bool { return !l.Dropped && strings.EqualFold(l.Name, c.Name) })
}

// MemberColumns maps root's columns to leaf's, -1 if there is none.
func MemberColumns(root, leaf *catalog.Table) []int {
	out := make([]int, len(root.Columns))
	for i, c := range root.Columns {
		out[i] = memberColumn(leaf, c)
	}
	return out
}

// toMember translates an expression on root to one on leaf (adjust_appendrel_attrs).
func toMember(e Expr, root, leaf *catalog.Table) (Expr, error) {
	if e == nil {
		return nil, nil
	}
	cols := MemberColumns(root, leaf)
	out, ok := CloneExprReplacingColumnRefs(e, func(c *ColumnRef) Expr {
		if c.Index < 0 || c.Index >= len(cols) || cols[c.Index] < 0 || cols[c.Index] == c.Index {
			return nil
		}
		moved := *c
		moved.Index = cols[c.Index]
		return &moved
	})
	if !ok || exprHasSublinkPlan(e) && !slices.Equal(cols, identity(len(cols))) {
		return nil, &PlanError{Code: "0A000", Message: fmt.Sprintf("condition of the view cannot be translated for foreign table \"%s\"", leaf.Name)}
	}
	return out, nil
}

func identity(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// withPartitionTriggers returns tbl with the row-level triggers of the
// partitioned tables above it. PostgreSQL has a copy of them on each partition
// (CloneRowTriggersToPartition).
func withPartitionTriggers(cat catalog.Catalog, tbl *catalog.Table) *catalog.Table {
	im := inMemoryCat(cat)
	if im == nil {
		return tbl
	}
	out := tbl
	oid := tbl.OID
	for range 64 {
		parentOID, ok := im.PartitionParentOf(oid)
		if !ok {
			break
		}
		parent, ok := im.LookupTableByOID(parentOID, catalog.NamespaceDBOid(tbl.DBOid))
		if !ok {
			break
		}
		for _, trig := range parent.Triggers {
			if !trig.ForEachRow || slices.ContainsFunc(out.Triggers, func(t catalog.Trigger) bool { return t.Name == trig.Name }) {
				continue
			}
			if out == tbl {
				merged := *tbl
				merged.Triggers = slices.Clone(tbl.Triggers)
				out = &merged
			}
			out.Triggers = append(out.Triggers, trig)
		}
		oid = parentOID
	}
	return out
}

// RetargetTableOid returns exprs with to as the tableoid of a row from
// partition or child to of from, the target of the statement. Other relations
// of the statement keep theirs.
func RetargetTableOid(exprs []Expr, from, to uint32) []Expr {
	out := make([]Expr, len(exprs))
	for i, e := range exprs {
		out[i] = e
		reads := false
		walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
			_, is := n.(*TableOidExpr)
			reads = reads || is
			return true
		}})
		if !reads {
			continue
		}
		if c, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
			if t, ok := n.(*TableOidExpr); ok && t.TableOID == from && t.SourceTableIdx <= 1 {
				return &TableOidExpr{pos: t.pos, TableOID: to, SourceTableIdx: t.SourceTableIdx}
			}
			return n
		}}); ok {
			out[i] = c
		}
	}
	return out
}

func isIntegerType(t catalog.Type) bool {
	switch strings.ToLower(t.Name) {
	case "int2", "smallint", "int4", "int", "integer", "int8", "bigint":
		return !t.IsArray
	}
	return false
}
