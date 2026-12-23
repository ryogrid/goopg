package optimizer

import (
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
	keep, pruned := partitionSet{}, false
	var walk func(t *catalog.Table, clauses, bound []Expr)
	walk = func(t *catalog.Table, clauses, bound []Expr) {
		desc := describePartitions(cat, t)
		live := []bool(nil)
		if partitionsSound(desc) {
			g := newPruneGen(im, env, desc, target)
			all := clauses
			if desc.Bounds.DefaultIndex >= 0 {
				// The default partition is for the keys no other one takes, and
				// the table itself does not get all keys.
				all = append(all[:len(all):len(all)], bound...)
			}
			g.steps(all)
			switch {
			case g.contradictory:
				live = make([]bool, len(desc.Parts))
			case len(g.list.Steps) > 0:
				var err error
				if live, err = desc.Matching(env, g.list.Steps, func(i int, a *partition.Arg) (partition.Arg, error) {
					if x, ok := a.Expr.(*PruneArg); ok {
						return EvalPruneArg(env, desc.Key, i, x.Expr, x.From, x.To)
					}
					return *a, nil
				}); err != nil {
					live = nil
				}
			}
		}
		for _, child := range im.PartitionChildren(t.OID, catalog.NamespaceDBOid(t.DBOid)) {
			at := -1
			if desc != nil {
				at = desc.Index(child.OID)
			}
			if live != nil && at >= 0 && !live[at] {
				pruned = true
				continue
			}
			if len(child.PartitionKey) == 0 {
				keep[child.OID] = true
				continue
			}
			own := bound
			if at >= 0 && partitionsSound(desc) {
				own = append(own[:len(own):len(own)], boundQual(im, desc, at)...)
			}
			walk(child, clausesFor(clauses, t, child), clausesFor(own, t, child))
		}
	}
	walk(root, clauses, nil)
	if !pruned {
		return nil
	}
	return keep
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
	g := newPruneGen(im, nil, d, pruneInPlanner)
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
	// rels are the partitioned tables that are expanded to several scans.
	rels []*partitionedRel
	// keep is what the planner found in a first pass.
	keep map[prunedScan]partitionSet
	// dropped is the number of range table entries of pruned partitions.
	dropped int
}

// prunedScan names a FROM item in both passes. Two of one name, in different
// views, share what is left.
type prunedScan struct {
	table uint32
	pos   int
	alias string
}

// partitionedRel is a FROM item that is a partitioned table.
type partitionedRel struct {
	root *catalog.Table
	scan prunedScan
	all  []*catalog.Table
	left partitionSet // after pruning
}

func (r *partitionedRel) allOf(leaves []*catalog.Table) []*catalog.Table {
	if r == nil {
		return leaves
	}
	return r.all
}

func pruneKey(tbl *catalog.Table, rv *parser.RangeVar) prunedScan {
	return prunedScan{tbl.OID, rv.Pos(), rv.Alias}
}

// expanded returns the leaves of tbl to scan for rv.
func (st *planState) expanded(tbl *catalog.Table, rv *parser.RangeVar, leaves []*catalog.Table) ([]*catalog.Table, *partitionedRel) {
	if st == nil {
		return leaves, nil
	}
	rel := &partitionedRel{root: tbl, scan: pruneKey(tbl, rv), all: leaves}
	if keep := st.prune.keep[rel.scan]; keep != nil {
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
	}
	return leaves, rel
}

// second returns what is left of each FROM item if a table is left with one
// partition. PostgreSQL prunes before it makes paths; here the scan is made
// first, and a single partition, which is scanned without an Append, is another
// kind of leaf. So the statement is planned again.
func (p *pruneState) second() map[prunedScan]partitionSet {
	keep := map[prunedScan]partitionSet{}
	for _, rel := range p.rels {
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
	for _, k := range keep {
		if len(k) == 1 {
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
	st.prune = pruneState{nested: true}
	node, size, err := planOnce(stmt, cat, plannerSet)
	keep := st.prune.second()
	if err != nil || keep == nil {
		return node, size, err
	}
	first := *st
	*st = before
	st.prune = pruneState{nested: true, keep: keep}
	again, sizeAgain, err := planOnce(stmt, cat, plannerSet)
	if err != nil {
		*st = first
		return node, size, nil
	}
	return again, sizeAgain, nil
}

// pruneAppendRel leaves out the partitions of an append relation that preds,
// over its output, exclude. Any other node stays as it is.
func pruneAppendRel(n Node, preds []Expr, cat catalog.Catalog, ps PlannerSettings) Node {
	top, ok := n.(*SetOp)
	if !ok || top.partitioned == nil || len(preds) == 0 || !ps.EnablePartitionPruning {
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
	keep := prunePartitions(cat, nil, root, clauses, pruneInPlanner)
	if keep == nil || len(members) == 0 {
		return n
	}
	var left []Node
	var parts []*catalog.Table
	parents := map[uint32]bool{}
	for _, m := range members {
		leaf, ok := appendRelMemberOf(m)
		if !ok {
			return n
		}
		tbl := scannedTable(leaf.scan)
		if tbl == nil {
			return n
		}
		if keep[tbl.OID] {
			left = append(left, m)
			parts = append(parts, tbl)
			for t := tbl; t != nil && t.PartitionParentOID != 0 && t.PartitionParentOID != root.OID; t = partitionParentOf(cat, t) {
				parents[t.PartitionParentOID] = true
			}
		}
	}
	if len(left) == len(members) {
		return n
	}
	if top.partitioned.left == nil {
		top.partitioned.left = keep
		st.prune.dropped += len(members) - len(left) + len(top.subpartRTIDs) - len(parents)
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

// prunePlan prunes the append relations that the join search did not see, by the
// conditions right above them.
func prunePlan(root Node, cat catalog.Catalog) Node {
	st := planStateOf(cat)
	if !slices.ContainsFunc(st.prune.rels, func(r *partitionedRel) bool { return r.left == nil }) {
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
			if top, ok := f.Child.(*SetOp); ok && top.partitioned != nil && top.partitioned.left == nil {
				var preds []Expr
				for _, c := range splitAnd(f.Predicate) {
					if appendRelConjunctPushable(c, top.Output()) {
						preds = append(preds, c)
					}
				}
				f.Child = pruneAppendRel(top, preds, cat, st.settings)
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

// singlePartScheme is the scheme of a partitioned table of which pruning has
// left only the partition leaf, nil if leaf is a table of the query itself.
func singlePartScheme(cat catalog.Catalog, leaf *catalog.Table) *partScheme {
	st, im := planStateOf(cat), inMemoryCat(cat)
	if st == nil || im == nil || leaf == nil || leaf.PartitionParentOID == 0 {
		return nil
	}
	for _, left := range st.prune.keep {
		if len(left) != 1 || !left[leaf.OID] {
			continue
		}
		root := partitionParentOf(cat, leaf)
		if root == nil {
			return nil
		}
		all := collectAllPartitionLeaves(im, root, currentPartitionDetachEpoch(cat))
		return newPartScheme(describePartitions(cat, root), root, []*catalog.Table{leaf}, all)
	}
	return nil
}

func scannedTable(n Node) *catalog.Table {
	switch x := n.(type) {
	case *SeqScan:
		return x.Table
	case *ForeignScan:
		return x.Table
	}
	return nil
}
