package optimizer

import (
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// Which partitions a plan scans (prune_append_rel_partitions).

// partitionSet has the partitions that are left, by OID; nil means all.
type partitionSet map[uint32]bool

func (s partitionSet) has(t *catalog.Table) bool { return s == nil || s[t.OID] }

// prunePartitions returns the leaf partitions of root that can hold a row for
// which clauses, over the columns of root, are all true. env is nil in the
// planner.
func prunePartitions(cat catalog.Catalog, env partition.Env, root *catalog.Table, clauses []Expr, target pruneTarget) partitionSet {
	im := inMemoryCat(cat)
	if im == nil || len(clauses) == 0 || EvalPruneArg == nil || describePartitions(cat, root) == nil {
		return nil
	}
	if env == nil {
		settings := DefaultPlannerSettings()
		if st := planStateOf(cat); st != nil {
			settings = st.settings
		}
		env = PruneEnv(im, settings)
	}
	levels, use := pruneLevels(cat, env, root, clauses, target)
	if !use.steps {
		return nil
	}
	return levels.Matching(env)
}

// PruneTargets returns whether a statement with the condition cond, over the
// columns of root first, can change rows of a partition of root. env is what it
// is executed in.
func PruneTargets(cat catalog.Catalog, env partition.Env, root *catalog.Table, cond Expr) func(*catalog.Table) bool {
	if cond == nil || root.PartitionMethod == "" {
		return func(*catalog.Table) bool { return true }
	}
	return prunePartitions(cat, env, root, splitAnd(cond), pruneInitially).has
}

// clausesFor translates clauses on parent to its partition child.
func clausesFor(clauses []Expr, parent, child *catalog.Table) []Expr {
	var out []Expr
	for _, c := range clauses {
		if e, err := toMember(c, parent, child); err == nil {
			out = append(out, e)
		}
	}
	return out
}

// boundQual is get_qual_from_partbound without the hash function, which no
// clause can be matched with.
func boundQual(im *catalog.InMemory, d *partition.Desc, at int) []Expr {
	if d.Key.Strategy == partition.Hash {
		return nil
	}
	g := newPruneGen(im, im, nil, d, pruneInPlanner)
	keys := make([]Expr, len(g.keys))
	for i, c := range d.Key.Cols {
		keys[i] = g.keys[i]
		if c.AttNum >= 0 {
			keys[i] = &ColumnRef{Index: c.AttNum, Name: c.Name, Type: c.Type}
		} else if keys[i] == nil {
			return nil
		}
	}
	value := func(v partition.Value) Expr { return &StringConst{Value: v.Text} }
	not := func(e Expr) Expr { return &UnaryOp{Op: parser.OpNot, Operand: e} }
	join := func(op parser.OpCode, all []Expr) Expr {
		out := all[0]
		for _, e := range all[1:] {
			out = &BinaryOp{Op: op, Left: out, Right: e}
		}
		return out
	}
	compare := func(i int, op parser.OpCode, v partition.Value) Expr {
		return &BinaryOp{Op: op, Left: keys[i], Right: value(v)}
	}

	spec := d.Spec(at)
	if d.Key.Strategy == partition.List {
		values, null := spec.Values, false
		if spec.Default {
			values = nil
			for i := range d.Parts {
				values = append(values, d.Spec(i).Values...)
			}
		}
		in := &InExpr{Operand: keys[0]}
		for _, v := range values {
			if v.Kind == partition.Null {
				null = true
			} else {
				in.List = append(in.List, value(v))
			}
		}
		var q Expr
		switch isNull := (&IsNullExpr{Operand: keys[0], Negated: !null}); {
		case len(in.List) == 0 && !null:
			return nil
		case len(in.List) == 0:
			q = isNull
		case null:
			q = join(parser.OpOr, []Expr{isNull, in})
		default:
			q = join(parser.OpAnd, []Expr{isNull, in})
		}
		if spec.Default {
			q = not(q)
		}
		return splitAnd(q)
	}

	// get_qual_for_range.
	ofRange := func(b *partition.Bound) []Expr {
		var out []Expr
		for i := range keys {
			out = append(out, &IsNullExpr{Operand: keys[i], Negated: true})
		}
		n := 0
		for ; n < len(keys); n++ {
			l, u := b.Lower[n], b.Upper[n]
			if l.Kind != partition.Finite || u.Kind != partition.Finite || l.Text != u.Text {
				break
			}
			out = append(out, compare(n, parser.OpEq, l))
		}
		side := func(bound []partition.Value, op, orEqual parser.OpCode, open partition.Kind) {
			var arms, equal []Expr
			for i := n; i < len(keys); i++ {
				if bound[i].Kind != partition.Finite {
					if bound[i].Kind == open && i == n {
						return // no limit on this side
					}
					break
				}
				o, last := op, i == len(keys)-1
				if !last && bound[i+1].Kind == open || last && op == parser.OpGt {
					o, last = orEqual, true
				}
				arms = append(arms, join(parser.OpAnd, append(equal[:len(equal):len(equal)], compare(i, o, bound[i]))))
				if last {
					break
				}
				equal = append(equal, compare(i, parser.OpEq, bound[i]))
			}
			if len(arms) > 0 {
				out = append(out, join(parser.OpOr, arms))
			}
		}
		side(b.Lower, parser.OpGt, parser.OpGe, partition.MinValue)
		side(b.Upper, parser.OpLt, parser.OpLe, partition.MaxValue)
		return out
	}
	if !spec.Default {
		return ofRange(spec)
	}
	var others []Expr
	for i := range d.Parts {
		if i != at {
			others = append(others, join(parser.OpAnd, ofRange(d.Spec(i))))
		}
	}
	if len(others) == 0 {
		return nil
	}
	return []Expr{not(join(parser.OpOr, others))}
}

// pruneState is what the planning of a statement finds out about partitions.
type pruneState struct {
	// nested is set while a statement is planned: the plans made for its views
	// are part of its own.
	nested bool
	// pulled is set while the body of a sublink is planned for a join.
	pulled bool
	// rels are the partitioned tables that are expanded to several scans.
	rels []*partitionedRel
	// keep is what the planner found in a first pass.
	keep map[prunedScan]partitionSet
	// only has the tables that are scanned as their one partition, by its OID.
	only map[uint32]*catalog.Table
	// dropped is the number of range table entries of pruned partitions.
	dropped int
	// excluded is the number of tables that the second pass does not see, though
	// PostgreSQL has range table entries for them.
	excluded int
	// first is the statement in its first planning, which stopWhenPruned can end;
	// then stopped is set.
	first   parser.Stmt
	stopped bool
	// queries says that a view was replaced by its query or that the statement has
	// set operations, which are cut out of it while the branches are planned.
	queries bool
}

// prunedScan names a FROM item in both passes. Two of one name, in different
// views, share what is left.
type prunedScan struct {
	table uint32
	pos   int
	alias string
	// pulled is set below a sublink that is made a join. The sublink is planned
	// as a query of its own too, where less can be pruned.
	pulled bool
}

// partitionedRel is a FROM item that is a partitioned table or has inheritance
// children.
type partitionedRel struct {
	root *catalog.Table
	scan prunedScan
	all  []*catalog.Table
	left partitionSet // after pruning and constraint exclusion
	// live has the leaves that were not pruned and the partitioned tables above
	// them. It is nil before the pruning.
	live partitionSet
	// single says that the scan was made for the only partition left.
	single bool
	// excluded is how many the constraints have excluded.
	excluded int
}

func (r *partitionedRel) allOf(leaves []*catalog.Table) []*catalog.Table {
	if r == nil {
		return leaves
	}
	return r.all
}

func (p *pruneState) key(tbl *catalog.Table, rv *parser.RangeVar) prunedScan {
	return prunedScan{tbl.OID, rv.Pos(), rv.Alias, p.pulled}
}

// expanded returns the leaves of tbl to scan for rv.
func (st *planState) expanded(tbl *catalog.Table, rv *parser.RangeVar, leaves []*catalog.Table, early partitionSet) ([]*catalog.Table, *partitionedRel) {
	if st == nil {
		return leaves, nil
	}
	rel := &partitionedRel{root: tbl, scan: st.prune.key(tbl, rv), all: leaves}
	for _, keep := range []partitionSet{st.prune.keep[rel.scan], early} {
		if keep == nil {
			continue
		}
		var left []*catalog.Table
		for _, l := range leaves {
			if keep[l.OID] {
				left = append(left, l)
			}
		}
		if len(left) > 0 {
			leaves = left
		}
	}
	if len(leaves) > 1 {
		st.prune.rels = append(st.prune.rels, rel)
	} else if len(leaves) == 1 && len(rel.all) > 1 {
		// Another use of the table can have other partitions.
		rel.left, rel.single = partitionSet{leaves[0].OID: true}, true
		st.prune.rels = append(st.prune.rels, rel)
	}
	if len(leaves) == 1 && len(tbl.PartitionKey) > 0 {
		if st.prune.only == nil {
			st.prune.only = map[uint32]*catalog.Table{}
		}
		st.prune.only[leaves[0].OID] = tbl
	}
	return leaves, rel
}

// pruneBeforeScan prunes the partitions of rv, which ctx is for, by the WHERE
// clause of a query that reads nothing else. This saves the second planning.
func pruneBeforeScan(tbl *catalog.Table, rv *parser.RangeVar, scope *rtableScope, ctx *resolveContext, cat catalog.Catalog) partitionSet {
	st := planStateOf(cat)
	if scope == nil || st == nil || st.schemaOnlyPlan() || !ctx.settings.EnablePartitionPruning {
		return nil
	}
	s, ok := scope.ctidStmt.(*parser.SelectStmt)
	if !ok || s.Where == nil || len(s.FromExprs) > 1 || len(s.From) > 1 ||
		len(s.FromExprs) == 1 && (len(s.FromExprs[0].Joins) > 0 || s.FromExprs[0].Base.Pos() != rv.Pos()) ||
		len(s.FromExprs) == 0 && (len(s.From) == 0 || s.From[0].Pos() != rv.Pos()) {
		return nil
	}
	at := *ctx
	at.cat = cat
	var clauses []Expr
	for _, c := range splitParserAnd(s.Where) {
		// Resolving a sublink would plan it, and a function can be inlined.
		if parserExprHasNode(reflect.ValueOf(c), 0, func(x any) bool {
			_, call := x.(*parser.FuncCall)
			return call || parserNodeIsSelect(x)
		}) {
			continue
		}
		// An error is found again where all of WHERE is resolved.
		if e, err := resolveExpr(c, &at); err == nil {
			clauses = append(clauses, splitAnd(e)...)
		}
	}
	return prunePartitions(cat, nil, tbl, clauses, pruneInPlanner)
}

// second returns what is left of each FROM item if a table is left with one
// table. PostgreSQL prunes before it makes paths; here the scan is made
// first, and a single partition, which is scanned without an Append, is another
// kind of leaf. So the statement is planned again.
func (p *pruneState) second() map[prunedScan]partitionSet {
	keep, open := map[prunedScan]partitionSet{}, map[prunedScan]bool{}
	for _, rel := range p.rels {
		open[rel.scan] = open[rel.scan] || !rel.single
		scan, found := rel.scan, rel.left
		old, seen := keep[scan]
		switch {
		case !seen:
			keep[scan] = found
		case old == nil || found == nil:
			keep[scan] = nil
		default:
			all := partitionSet{}
			for _, s := range []partitionSet{old, found} {
				for oid := range s {
					all[oid] = true
				}
			}
			keep[scan] = all
		}
	}
	for scan, k := range keep {
		if len(k) == 1 && open[scan] {
			return keep
		}
	}
	return nil
}

// planPruned plans a statement, twice if that is needed for its partitions.
func planPruned(stmt parser.Stmt, cat catalog.Catalog, plannerSet PlannerSettings) (Node, int, error) {
	st := planStateOf(cat)
	if _, isExplain := stmt.(*parser.ExplainStmt); isExplain || st.prune.nested {
		return planOnce(stmt, cat, plannerSet)
	}
	before := *st
	defer func() { st.prune = before.prune }()
	st.prune = pruneState{nested: true, first: stmt}
	node, size, err := planUntilPruned(stmt, cat, plannerSet)
	if st.prune.stopped {
		keep, excluded := st.prune.second(), st.prune.excludedMembers()
		*st = before
		st.prune = pruneState{nested: true, keep: keep, excluded: excluded}
		node, size, err = planOnce(stmt, cat, plannerSet)
		if err != nil {
			*st = before
			st.prune = pruneState{nested: true}
			node, size, err = planOnce(stmt, cat, plannerSet)
		}
	}
	keep := st.prune.second()
	if err != nil || keep == nil {
		return node, size, err
	}
	first := *st
	excluded := st.prune.excluded + st.prune.excludedMembers()
	*st = before
	st.prune = pruneState{nested: true, keep: keep, excluded: excluded}
	again, sizeAgain, err := planOnce(stmt, cat, plannerSet)
	if err != nil {
		*st = first
		return node, size, nil
	}
	return again, sizeAgain, nil
}

// planningStopped is the panic of stopWhenPruned.
type planningStopped struct{}

// stopWhenPruned ends the first planning before paths are made if a table is left
// with one partition, since the statement is planned again then. It must have one
// query level only: another one that is not planned yet can use the same FROM item
// of a view with other partitions.
func (st *planState) stopWhenPruned() {
	if st == nil || st.prune.first == nil || st.prune.queries || st.inView {
		return
	}
	for _, rel := range st.prune.rels {
		if len(rel.left) == 1 && !rel.single && !parser.HasSubquery(st.prune.first) {
			st.prune.stopped = true
			panic(planningStopped{})
		}
	}
}

// planUntilPruned is planOnce, which stopWhenPruned can end.
func planUntilPruned(stmt parser.Stmt, cat catalog.Catalog, plannerSet PlannerSettings) (node Node, size int, err error) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(planningStopped); !ok {
				panic(r)
			}
		}
	}()
	return planOnce(stmt, cat, plannerSet)
}

func (p *pruneState) excludedMembers() (n int) {
	for _, rel := range p.rels {
		n += rel.excluded
	}
	return n
}

// pruneAppendRel leaves out the partitions of an append relation that preds,
// over its output, exclude. Any other node stays as it is.
func pruneAppendRel(n Node, preds []Expr, cat catalog.Catalog, ps PlannerSettings) Node {
	// The nullable side of an outer join has its part of the ON clause already.
	if f, ok := n.(*Filter); ok && f.LeafLocal {
		if top, ok := f.Child.(*SetOp); ok && top.partitioned != nil {
			for _, c := range splitAnd(f.Predicate) {
				if appendRelConjunctPushable(c, top.Output()) {
					preds = append(slices.Clip(preds), c)
				}
			}
			if child := pruneAppendRel(top, preds, cat, ps); child != top {
				cp := *f
				cp.Child = child
				return &cp
			}
		}
		return n
	}
	if onlyPartitionExcluded(n, preds, cat, ps) {
		return dummyRelResult(n)
	}
	top, ok := n.(*SetOp)
	if !ok || top.partitioned == nil || len(preds) == 0 {
		return n
	}
	st := planStateOf(cat)
	if st == nil || st.schemaOnlyPlan() {
		return n
	}
	root := top.partitioned.root
	members := unionAllMembers(top)
	var clauses []Expr
	for _, p := range preds {
		clauses = append(clauses, splitAnd(p)...)
	}
	var keep partitionSet
	if ps.EnablePartitionPruning {
		keep = prunePartitions(cat, nil, root, clauses, pruneInPlanner)
	}
	tables := make([]*catalog.Table, len(members))
	var scanned []*catalog.Table
	for i, m := range members {
		leaf, ok := appendRelMemberOf(m)
		if !ok {
			return n
		}
		if tables[i] = scannedTable(leaf.scan); tables[i] == nil {
			return n
		}
		if keep.has(tables[i]) {
			scanned = append(scanned, tables[i])
		}
	}
	excluded := excludedMembers(root, scanned, clauses, cat, ps.ConstraintExclusion)
	if len(scanned)-len(excluded) == len(members) || len(members) == 0 {
		return n
	}
	var left []Node
	var parts []*catalog.Table
	kept, parents := partitionSet{}, map[uint32]bool{}
	for i, tbl := range tables {
		if !keep.has(tbl) {
			continue
		}
		for t := tbl; t != nil && t.PartitionParentOID != 0 && t.PartitionParentOID != root.OID; t = partitionParentOf(cat, t) {
			parents[t.PartitionParentOID] = true
		}
		if !excluded[tbl] {
			left = append(left, members[i])
			parts = append(parts, tbl)
			kept[tbl.OID] = true
		}
	}
	live := partitionSet{}
	for _, tbl := range scanned {
		live[tbl.OID] = true
	}
	for oid := range parents {
		live[oid] = true
	}
	top.partitioned.live = live
	if top.partitioned.left == nil {
		top.partitioned.left, top.partitioned.excluded = kept, len(excluded)
		st.prune.dropped += len(members) - len(scanned) + len(top.subpartRTIDs) - len(parents)
	}
	switch len(left) {
	case 0:
		return dummyRelResult(top)
	case 1:
		return left[0]
	}
	out := rebuildUnionAllChain(top, left)
	if out.partScheme != nil {
		s := *out.partScheme
		s.parts = parts
		out.partScheme = &s
	}
	return out
}

// onlyPartitionExcluded is true if n scans the only partition of a table and
// preds, over its output, exclude it.
func onlyPartitionExcluded(n Node, preds []Expr, cat catalog.Catalog, ps PlannerSettings) bool {
	leaf := scannedTable(n)
	root := onlyPartitionOf(cat, leaf)
	if root == nil || len(preds) == 0 || planStateOf(cat).schemaOnlyPlan() {
		return false
	}
	var clauses []Expr
	for _, p := range preds {
		clauses = append(clauses, splitAnd(p)...)
	}
	if ps.EnablePartitionPruning && !prunePartitions(cat, nil, root, clauses, pruneInPlanner).has(leaf) {
		return true
	}
	return len(excludedMembers(root, []*catalog.Table{leaf}, clauses, cat, ps.ConstraintExclusion)) > 0
}

// prunePlan prunes the append relations that the join search did not see, by the
// conditions right above them.
func prunePlan(root Node, cat catalog.Catalog) Node {
	st := planStateOf(cat)
	if len(st.prune.only) == 0 && !slices.ContainsFunc(st.prune.rels, func(r *partitionedRel) bool { return r.left == nil }) {
		return root
	}
	seen := map[Node]bool{}
	var walk func(Node) Node
	walk = func(n Node) Node {
		if n == nil || seen[n] {
			return n
		}
		seen[n] = true
		if f, ok := n.(*Filter); ok {
			top, ok := f.Child.(*SetOp)
			if ok && top.partitioned != nil && top.partitioned.left == nil || onlyPartitionOf(cat, scannedTable(f.Child)) != nil {
				var preds []Expr
				for _, c := range splitAnd(f.Predicate) {
					if appendRelConjunctPushable(c, f.Child.Output()) {
						preds = append(preds, c)
					}
				}
				f.Child = pruneAppendRel(f.Child, preds, cat, st.settings)
			}
		}
		for _, sp := range NodeSubplans(n) {
			walk(sp)
		}
		setPlanChildrenInPlace(n, walk)
		return n
	}
	return walk(root)
}

// onlyPartitionOf is the partitioned table that is scanned as leaf, its only
// partition or the only one that pruning has left.
func onlyPartitionOf(cat catalog.Catalog, leaf *catalog.Table) *catalog.Table {
	st := planStateOf(cat)
	if st == nil || leaf == nil || leaf.PartitionParentOID == 0 {
		return nil
	}
	return st.prune.only[leaf.OID]
}

// visiblePartitions are the direct partitions of parent, described by desc.
func visiblePartitions(cat catalog.Catalog, desc *partition.Desc, parent *catalog.Table) []*catalog.Table {
	im := inMemoryCat(cat)
	if im == nil {
		return nil
	}
	return partitionDescOrder(desc, catalog.VisiblePartitionChildren(im.PartitionChildren(parent.OID, catalog.NamespaceDBOid(parent.DBOid)), currentPartitionDetachEpoch(cat)))
}

// scannedTable is the table that the scan n reads.
func scannedTable(n Node) *catalog.Table {
	switch x := n.(type) {
	case *SeqScan:
		return x.Table
	case *ForeignScan:
		return x.Table
	}
	return nil
}
