package optimizer

import (
	"maps"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// Pruning when a plan runs (make_partition_pruneinfo).

// PartitionPrune is PartitionPruneInfo, on the SetOp at the top of an Append.
type PartitionPrune struct {
	// Initial is evaluated once, before the plan starts, and Exec each time the
	// Append does. Either can be nil.
	Initial, Exec *PruneLevel
	// Members is set instead if the Append has members of several partitioned
	// tables: for each of AppendMembers what applies to it, or nil.
	Members []*PartitionPrune
}

// initially evaluates Initial: what is left for all members, nil for all, or for
// those in byMember.
func (p *PartitionPrune) initially(so *SetOp, env partition.Env) (left partitionSet, byMember map[Node]partitionSet) {
	if p.Members == nil {
		return p.Initial.Matching(env), nil
	}
	done := map[*PartitionPrune]partitionSet{}
	for i, m := range AppendMembers(so) {
		own := p.Members[i]
		if own == nil {
			continue
		}
		set, ok := done[own]
		if !ok {
			set = own.Initial.Matching(env)
			done[own] = set
		}
		if set != nil {
			if byMember == nil {
				byMember = map[Node]partitionSet{}
			}
			byMember[m] = set
		}
	}
	return nil, byMember
}

func (p *PartitionPrune) hasInitial() bool {
	return p.Initial != nil || slices.ContainsFunc(p.Members, func(m *PartitionPrune) bool { return m != nil && m.hasInitial() })
}

// PruneLevel is PartitionedRelPruneInfo: the steps for one partitioned table.
type PruneLevel struct {
	desc     *partition.Desc
	steps    []partition.Step // none: all partitions
	none     bool             // the conditions contradict each other
	children []pruneChild
}

type pruneChild struct {
	at    int // in desc.Parts, -1 if that is not known
	leaf  uint32
	level *PruneLevel
}

// match adds the leaves that are left to keep, and returns whether one is not.
func (l *PruneLevel) match(env partition.Env, keep partitionSet) (pruned bool) {
	var live []bool
	switch {
	case l.none:
		live = make([]bool, len(l.desc.Parts))
	case len(l.steps) > 0:
		var err error
		live, err = l.desc.Matching(env, l.steps, func(i int, a *partition.Arg) (partition.Arg, error) {
			if x, ok := a.Expr.(*PruneArg); ok {
				return EvalPruneArg(env, l.desc.Key, i, x.Expr, x.From, x.To)
			}
			return *a, nil
		})
		if err != nil {
			// The scans evaluate the condition too, and raise the error.
			live = nil
		}
	}
	for _, c := range l.children {
		switch {
		case live != nil && c.at >= 0 && !live[c.at]:
			pruned = true
		case c.level != nil:
			pruned = c.level.match(env, keep) || pruned
		default:
			keep[c.leaf] = true
		}
	}
	return pruned
}

// Matching returns the partitions that are left, nil for all.
func (l *PruneLevel) Matching(env partition.Env) map[uint32]bool {
	if l == nil {
		return nil
	}
	keep := partitionSet{}
	if !l.match(env, keep) {
		return nil
	}
	return keep
}

// pruneUse says what the steps of a tree of levels depend on.
type pruneUse struct{ steps, mutable, exec bool }

// pruneLevels makes the steps for clauses over the columns of root.
func pruneLevels(cat catalog.Catalog, env partition.Env, root *catalog.Table, clauses []Expr, target pruneTarget) (*PruneLevel, pruneUse) {
	im := inMemoryCat(cat)
	var use pruneUse
	var walk func(t *catalog.Table, clauses, bound []Expr) *PruneLevel
	walk = func(t *catalog.Table, clauses, bound []Expr) *PruneLevel {
		l := &PruneLevel{desc: describePartitions(cat, t)}
		sound := partitionsSound(l.desc)
		if sound {
			g := newPruneGen(im, cat, env, l.desc, target)
			all := clauses
			if l.desc.Bounds.DefaultIndex >= 0 {
				// The default partition is for the keys no other one takes, and
				// the table itself does not get all keys.
				all = append(all[:len(all):len(all)], bound...)
			}
			g.steps(all)
			mutable := g.mutableOp || g.mutableArg
			switch {
			case g.contradictory:
				l.none, use.steps = true, true
			case len(g.list.Steps) > 0:
				l.steps, use.steps = g.list.Steps, true
			}
			use.mutable = use.mutable || mutable
			use.exec = use.exec || g.hasExecArgs
		}
		for _, child := range im.PartitionChildren(t.OID, catalog.NamespaceDBOid(t.DBOid)) {
			c := pruneChild{at: -1, leaf: child.OID}
			if l.desc != nil {
				c.at = l.desc.Index(child.OID)
			}
			if len(child.PartitionKey) > 0 {
				own := bound
				if c.at >= 0 && sound {
					own = append(own[:len(own):len(own)], boundQual(im, l.desc, c.at)...)
				}
				c.level = walk(child, clausesFor(clauses, t, child), clausesFor(own, t, child))
			}
			l.children = append(l.children, c)
		}
		return l
	}
	return walk(root, clauses, nil), use
}

// attachPartitionPruning gives the Appends over partitions what they need to
// leave out members at run time. It reads the conditions from the finished plan:
// from a Filter above the Append and from its first member, whose columns have
// the names of the partitioned table's.
func attachPartitionPruning(root Node, cat catalog.Catalog) {
	seen := map[Node]bool{}
	var walk func(n Node, above Expr) Node
	walk = func(n Node, above Expr) Node {
		if n == nil || seen[n] {
			return n
		}
		seen[n] = true
		switch x := n.(type) {
		case *Filter:
			if so, ok := x.Child.(*SetOp); ok {
				walk(so, x.Predicate)
			}
		case *SetOp:
			if x.partitioned != nil {
				x.Prune = partitionPruneFor(x.partitioned, AppendMembers(x)[0], above, x, cat)
			} else if x.memberOf != nil {
				x.Prune = memberPruning(x, above, cat)
			}
		}
		for _, sp := range NodeSubplans(n) {
			walk(sp, nil)
		}
		setPlanChildrenInPlace(n, func(c Node) Node { return walk(c, nil) })
		return n
	}
	walk(root, nil)
}

// memberPruning is the pruning of an Append with the partitions of several tables.
func memberPruning(top *SetOp, above Expr, cat catalog.Catalog) *PartitionPrune {
	members := AppendMembers(top)
	if len(members) != len(top.memberOf) {
		return nil
	}
	own := make([]*PartitionPrune, len(members))
	found := false
	for i, rel := range top.memberOf {
		switch {
		case rel == nil:
		case i > 0 && rel == top.memberOf[i-1]:
			own[i] = own[i-1]
		default:
			own[i] = partitionPruneFor(rel, members[i], above, members[i], cat)
			found = found || own[i] != nil
		}
	}
	if !found {
		return nil
	}
	return &PartitionPrune{Members: own}
}

// partitionPruneFor is the pruning of the partitions of rel, of which first is the
// first one in the Append. above is a condition on the columns of below.
func partitionPruneFor(rel *partitionedRel, first Node, above Expr, below Node, cat catalog.Catalog) *PartitionPrune {
	tbl, im := rel.root, inMemoryCat(cat)
	st := planStateOf(cat)
	if im == nil || st == nil || !st.settings.EnablePartitionPruning || EvalPruneArg == nil {
		return nil
	}
	// That of a partition which is partitioned itself is only a description.
	if t, ok := im.LookupTableByOID(tbl.OID); ok {
		tbl = t
	}
	var clauses []Expr
	add := func(e Expr, below Node) {
		for _, c := range splitAnd(e) {
			if c, ok := overTable(c, below, tbl); ok {
				clauses = append(clauses, c)
			}
		}
	}
	add(above, below)
	for n := first; n != nil; {
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *Sort:
			n = x.Child
		case *Result: // EXPLAIN comes here again with its finished plan
			n = x.Child
		case *Filter:
			add(x.Predicate, x.Child)
			n = x.Child
		case *SetOp: // the merged leaves of a partition
			n = AppendMembers(x)[0]
		case *IndexScan:
			add(x.Cond, x)
			clauses = append(clauses, probeClauses(x.Index, x.SkipPrefix, x.Key, x.Keys, x.RangePrefix, x.boundColumn(), x.LowKey, x.HighKey, x.LowOp, x.HighOp, tbl)...)
			n = nil
		case *IndexOnlyScan:
			add(x.Cond, x)
			clauses = append(clauses, probeClauses(x.Index, x.SkipPrefix, x.Key, x.Keys, nil, x.boundColumn(), x.LowKey, x.HighKey, x.LowOp, x.HighOp, tbl)...)
			n = nil
		case *BitmapHeapScan:
			add(x.Cond, x)
			for _, q := range x.BitmapQual {
				add(q, x)
			}
			n = nil
		case *TidScan:
			n = nil // ctid does not select partitions
		case *ForeignScan:
			if x.ctx != nil {
				for _, c := range x.ctx.Restrict {
					// The others are not what lowering has made of them.
					if ownLevelOnly(c) {
						add(c, x.ctx.Scan)
					}
				}
				// Those are in recheck, with the join clauses of a parameterized scan.
				for _, c := range x.recheck {
					if !slices.ContainsFunc(x.ctx.Restrict, func(r Expr) bool { return ownLevelOnly(r) && exprEqual(r, c) }) {
						add(c, x.ctx.Scan)
					}
				}
			}
			n = nil
		default:
			n = nil
		}
	}
	if len(clauses) == 0 {
		return nil
	}
	env := PruneEnv(im, st.settings)
	out := &PartitionPrune{}
	// What only has constants was of use to the planner already.
	initial, use := pruneLevels(cat, env, tbl, clauses, pruneInitially)
	if use.steps && use.mutable {
		out.Initial = initial
	}
	if use.exec {
		if exec, use := pruneLevels(cat, env, tbl, clauses, pruneInExec); use.steps {
			out.Exec = exec
		}
	}
	if out.Initial == nil && out.Exec == nil {
		return nil
	}
	return out
}

// ownLevelOnly reports whether e has no reference to another query
// level and no sublink.
func ownLevelOnly(e Expr) bool {
	own := true
	known := walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
		if _, outer := n.(*OuterColumnRef); outer || len(ExprSubplans(n)) > 0 {
			own = false
		}
		return own
	}})
	return known && own
}

// overTable is the condition e over the output of below as one over the columns
// of tbl.
func overTable(e Expr, below Node, tbl *catalog.Table) (Expr, bool) {
	return replaceMemberColumns(e, func(c *ColumnRef) (Expr, bool) {
		at := columnNamed(tbl, scannedColumn(below, c.Index))
		if at < 0 {
			return nil, false
		}
		return &ColumnRef{pos: c.pos, Index: at, Name: tbl.Columns[at].Name, Type: tbl.Columns[at].Type}, true
	})
}

// scannedColumn is the name of the table's column that column i of n is, in the
// first member of an Append, or "". The query can have its own names.
func scannedColumn(n Node, i int) string {
	for n != nil && i >= 0 {
		var cols []catalog.Column
		switch x := n.(type) {
		case *Project:
			if i >= len(x.Targets) {
				return ""
			}
			c, ok := x.Targets[i].(*ColumnRef)
			if !ok {
				return ""
			}
			n, i = x.Child, c.Index
			continue
		case *Filter:
			n = x.Child
			continue
		case *Sort:
			n = x.Child
			continue
		case *Result:
			n = x.Child
			continue
		case *SetOp:
			n = x.Left
			continue
		case *IndexOnlyScan:
			cols = x.Covered
		default:
			if t := memberTable(n); t != nil {
				cols = t.Columns
			}
		}
		if i < len(cols) {
			return cols[i].Name
		}
		return ""
	}
	return ""
}

func columnNamed(tbl *catalog.Table, name string) int {
	for i, c := range tbl.Columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

// boundColumn is the column of the index that LowKey and HighKey are on: behind the
// equalities, the array and the columns that a skip scan goes through.
func (n *IndexScan) boundColumn() int {
	return boundColumn(len(n.RangePrefix), len(n.SAOPKeys) > 0, n.SkipPrefix) + len(n.SAOPTail)
}

func (n *IndexOnlyScan) boundColumn() int {
	return boundColumn(len(n.Keys), len(n.SAOPKeys) > 0, n.SkipPrefix) + len(n.SAOPTail)
}

func boundColumn(equalities int, array bool, skipped int) int {
	if array {
		equalities++
	}
	return skipped + equalities
}

// probeClauses are the comparisons an index scan makes with its keys.
func probeClauses(idx *catalog.Index, skip int, key Expr, keys, prefix []Expr, rangeCol int, low, high Expr, lowOp, highOp parser.OpCode, tbl *catalog.Table) []Expr {
	var out []Expr
	add := func(i int, op parser.OpCode, v Expr) {
		if v == nil || idx == nil || i >= len(idx.Columns) {
			return
		}
		if at := columnNamed(tbl, idx.Columns[i]); at >= 0 {
			c := &ColumnRef{Index: at, Name: tbl.Columns[at].Name, Type: tbl.Columns[at].Type}
			out = append(out, &BinaryOp{Op: op, Left: c, Right: v})
		}
	}
	add(0, parser.OpEq, key)
	for i, k := range keys {
		add(skip+i, parser.OpEq, k)
	}
	for i, k := range prefix {
		add(i, parser.OpEq, k)
	}
	if lowOp != parser.OpGt {
		lowOp = parser.OpGe
	}
	if highOp != parser.OpLt {
		highOp = parser.OpLe
	}
	add(rangeCol, lowOp, low)
	add(rangeCol, highOp, high)
	return out
}

// PruneInitially is ExecDoInitialPruning for EXPLAIN: a copy of the plan without
// the members that are not needed. moved returns what a node or expression of the
// plan has become in the copy.
func PruneInitially(root Node, env partition.Env) (out Node, moved func(any) any) {
	found := false
	forEachPlanNodeDeep(root, func(n Node) {
		if so, ok := n.(*SetOp); ok && so.Prune != nil && so.Prune.hasInitial() {
			found = true
		}
	})
	if !found {
		return root, nil
	}
	r := newPlanRewriter(func(e Expr, _ int) (Expr, bool) { return e, false })
	r.flat = true
	gone := map[Node]bool{}
	r.node1 = func(n Node) Node {
		switch x := n.(type) {
		case *Update:
			if t := r.withoutMembers(x.Tree, gone); t != x.Tree {
				cp := *x
				cp.Tree = t
				return &cp
			}
		case *Delete:
			if t := r.withoutMembers(x.Tree, gone); t != x.Tree {
				cp := *x
				cp.Tree = t
				return &cp
			}
		case *Merge:
			if t := r.withoutMembers(x.Tree, gone); t != x.Tree {
				cp := *x
				cp.Tree = t
				return &cp
			}
		}
		so, ok := n.(*SetOp)
		if !ok || so.Prune == nil {
			return n
		}
		left, byMember := so.Prune.initially(so, env)
		if left == nil && byMember == nil {
			return n
		}
		out, _ := removeMembers(so, left, byMember, gone)
		return out
	}
	out = r.node(root, 0)
	return out, func(old any) any {
		if x, ok := r.seen[levelKey{old, 0}]; ok {
			return x
		}
		return old
	}
}

// withoutMembers leaves out the targets whose scans are gone, but not all of them
// (ExecInitModifyTable).
func (r *planRewriter) withoutMembers(t *ModifyTree, gone map[Node]bool) *ModifyTree {
	if t == nil || len(gone) == 0 {
		return t
	}
	left := slices.DeleteFunc(slices.Clone(t.List), func(m ModifyMember) bool {
		at := m.Scan
		if x, ok := r.seen[levelKey{at, 0}]; ok {
			at = x.(Node)
		}
		return gone[at]
	})
	if len(left) == 0 {
		left = t.List[:1]
	}
	if len(left) == len(t.List) {
		return t
	}
	cp := *t
	cp.List, cp.Pruned = left, true
	return &cp
}

// removeMembers takes the scans of other partitions than those of left, or of
// byMember for the members there, out of the Append so, and returns whether
// something of it is left. gone gets the nodes below those it takes out.
func removeMembers(so *SetOp, left partitionSet, byMember map[Node]partitionSet, gone map[Node]bool) (*SetOp, bool) {
	cp := *so
	some := false
	for i, side := range []*Node{&cp.Left, &cp.Right} {
		left := left
		if own, ok := byMember[*side]; ok {
			left = own
		}
		if l, ok := (*side).(*SetOp); ok {
			sub, any := removeMembers(l, left, byMember, gone)
			*side = sub
			if (len(l.MergeKeys) > 0) == (len(so.MergeKeys) > 0) {
				cp.SubplansRemoved += sub.SubplansRemoved // a link of the same Append
			} else if !any {
				cp.SubplansRemoved++
				cp.removed[i] = true
			}
			some = some || any
			continue
		}
		if tbl := memberTable(*side); tbl != nil && !left.has(tbl) {
			cp.SubplansRemoved++
			cp.removed[i] = true
			forEachPlanNodeDeep(*side, func(n Node) { gone[n] = true })
			continue
		}
		some = true
	}
	return &cp, some
}

// PrunedPartitions are the partitions that no node of the plan reads, as initial
// pruning leaves them out (ExecDoInitialPruning).
func PrunedPartitions(root Node, env partition.Env) map[uint32]bool {
	var out map[uint32]bool
	left := map[Node]bool{} // members that are not read
	read := map[uint32]bool{}
	forEachPlanNodeDeep(root, func(n Node) {
		so, ok := n.(*SetOp)
		if !ok || so.Prune == nil {
			return
		}
		all, byMember := so.Prune.initially(so, env)
		if all == nil && byMember == nil {
			return
		}
		for _, m := range AppendMembers(so) {
			keep := all
			if own, ok := byMember[m]; ok {
				keep = own
			}
			if oid := MemberTable(m); oid != 0 && keep != nil && !keep[oid] {
				if out == nil {
					out = map[uint32]bool{}
				}
				out[oid] = true
				forEachPlanNodeDeep(m, func(n Node) { left[n] = true })
			}
		}
	})
	if out == nil {
		return nil
	}
	forEachPlanNodeDeep(root, func(n Node) {
		if t := ScanTable(n); t != nil && !left[n] {
			read[t.OID] = true
		}
	})
	maps.DeleteFunc(out, func(oid uint32, _ bool) bool { return read[oid] })
	return out
}

// memberTable is the partition that a member of an Append scans.
func memberTable(n Node) *catalog.Table {
	for n != nil {
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *Filter:
			n = x.Child
		case *Sort:
			n = x.Child
		case *IncrementalSort:
			n = x.Child
		case *Result:
			n = x.Child
		case *IndexScan:
			return x.Table
		case *IndexOnlyScan:
			return x.Table
		case *BitmapHeapScan:
			return x.Table
		case *TidScan:
			return x.Table
		default:
			return scannedTable(n)
		}
	}
	return nil
}

// MemberTable is the partition that a member of an Append scans, 0 if it is
// something else.
func MemberTable(n Node) uint32 {
	if t := memberTable(n); t != nil {
		return t.OID
	}
	return 0
}
