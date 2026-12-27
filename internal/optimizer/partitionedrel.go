package optimizer

import (
	"maps"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// Partitioned relations of a join search, with enable_partitionwise_join: the
// part_scheme, partexprs and part_rels of a RelOptInfo.

// relPartition is the partitioning of a base or join relation.
type relPartition struct {
	ps *partScheme // of one of the tables; the others have equal bounds
	// keys has, for each partition key, the expressions that are equal to it in
	// every row, and nullable those that an outer join below may have made null
	// (partexprs, nullable_partexprs). They are in the search's coordinates.
	keys, nullable [][]Expr
	// members are the relations of the partitions, in the order of ps.all. nil:
	// pruned, or no row can come from it.
	members []*relMember
	// bounds are those of the members. merged: they are not the bounds of the
	// tables (partbounds_merged), so that members of two relations at one place
	// need not belong together.
	bounds *partition.BoundInfo
	merged bool
	// pairs are the places of the members that make each one, for the first
	// two relations that were joined.
	pairs   [][2]int
	of      [2]*RelOptInfo
	parents []*SetOp // the appendrels below, whose names EXPLAIN gives away
}

// relMember is one partition of a relation, or the join of the partitions at one
// place. It has the relids, coordinates and clauses of the whole relation.
type relMember struct {
	rel *RelOptInfo
	// fill are the tableoids, which the scan of the partition does not emit.
	fill   map[int]Expr
	tables map[int]placeTable // by position in the search
	foreign *foreignPart
}

// placeTable is what stands at the place of a relation: a partition, or for a
// relation that is a join search of its own those of its tables.
type placeTable struct {
	table *catalog.Table
	rows  int64 // rel->tuples, guessed if the table was never analyzed
	left  int64 // rel->rows
	below map[int16]subproblemBaseVar
}

// partitionOf is the partitioning of rel, or nil. That of a join is set when the
// join is made.
func (s *searchCtx) partitionOf(rel *RelOptInfo) *relPartition {
	if rel == nil || rel.partKnown {
		if rel == nil {
			return nil
		}
		return rel.part
	}
	rel.partKnown = true
	i, ok := s.baseRelIndex(rel)
	if !ok || rel.foreign != nil && rel.foreign.Join != nil {
		return nil
	}
	if rel.partItem != nil {
		rel.part = rel.partItem(s, rel, i)
		return rel.part
	}
	so, f := appendRelLeaf(rel)
	alias := ""
	if so != nil {
		alias = so.AppendRelName
	} else if scan, _, ok := scanLeafFor(rel.baseLeaf); ok {
		alias = scan.alias
	}
	if s.nrels > 1 && s.neededCols[neededWholeRowKey(alias)] {
		return nil // consider_partitionwise_join
	}
	b := partitionBuilder{s: s, rel: rel, i: i, so: so, f: f}
	if so == nil { // the one partition that is left is the relation
		root := onlyPartitionOf(s.cat, s.relInfos[i].table)
		if root == nil {
			return nil
		}
		b.root, b.parts, b.leaves = root, []Node{nil}, []*catalog.Table{s.relInfos[i].table}
	} else {
		if so.partitioned == nil {
			return nil
		}
		b.root, b.parts = so.partitioned.root, unionAllMembers(so)
		for _, m := range b.parts {
			leaf, ok := appendRelMemberOf(m)
			if !ok || scannedTable(leaf.scan) == nil {
				return nil
			}
			b.leaves = append(b.leaves, scannedTable(leaf.scan))
		}
	}
	rel.part = b.level(b.root, 0, len(b.leaves))
	return rel.part
}

// sameConstantKeys reports that a key of each list is compared with the same
// constant. There is no clause of the two then: an equivalence class with a
// constant compares each member with that.
func (s *searchCtx) sameConstantKeys(a, b []Expr) bool {
	constants := func(list []Expr) (out []Expr) {
		for _, k := range list {
			c, ok := k.(*ColumnRef)
			if !ok {
				continue
			}
			i := slices.IndexFunc(s.relInfos, func(r baseRelInfo) bool { return r.sourceIdx == c.SourceTableIdx })
			if i < 0 {
				continue
			}
			rel := s.findRel(RelSet(1) << uint(i))
			if rel == nil {
				continue
			}
			for _, q := range restrictionsOf(rel) {
				if m, value, _ := memberIsFixed(q, true); m != nil {
					if cr, ok := m.(*ColumnRef); ok && cr.Name == c.Name {
						out = append(out, value)
					}
				}
			}
		}
		return out
	}
	left := constants(a)
	return len(left) > 0 && slices.ContainsFunc(constants(b), func(e Expr) bool {
		return slices.ContainsFunc(left, func(o Expr) bool { return exprEqual(o, e) || sameInitPlan(o, e) })
	})
}

// restrictionsOf are the conditions on the rows of the base relation rel.
func restrictionsOf(rel *RelOptInfo) []Expr {
	leaf := rel.baseLeaf
	if so, f := appendRelLeaf(rel); so != nil && f == nil {
		leaf = unionAllMembers(so)[0] // each has them
	}
	var out []Expr
	for {
		switch x := leaf.(type) {
		case *Filter:
			out, leaf = append(out, splitAnd(x.Predicate)...), x.Child
		case *Project:
			leaf = x.Child
		default:
			if rel.foreign != nil {
				out = append(out, rel.foreign.Restrict...)
			}
			return out
		}
	}
}

// partitionBuilder makes the relations of the partitions of rel, of which parts
// are the leaves.
type partitionBuilder struct {
	s      *searchCtx
	rel    *RelOptInfo
	i      int
	so     *SetOp
	f      *Filter
	root   *catalog.Table
	parts  []Node
	leaves []*catalog.Table
}

// children are the partitions of parent that have the leaves from lo to hi, and
// where the leaves of each end; nil if a leaf is not one of parent.
func (b *partitionBuilder) children(parent *catalog.Table, lo, hi int) (live []*catalog.Table, ends []int) {
	for at := lo; at < hi; at++ {
		child := b.leaves[at]
		for child != nil && child.PartitionParentOID != parent.OID {
			child = partitionParentOf(b.s.cat, child)
		}
		if child == nil {
			return nil, nil
		}
		if n := len(live); n > 0 && live[n-1].OID == child.OID {
			ends[n-1] = at + 1
			continue
		}
		live, ends = append(live, child), append(ends, at+1)
	}
	return live, ends
}

// level is the partitioning of parent, whose leaves are those from lo to hi.
func (b *partitionBuilder) level(parent *catalog.Table, lo, hi int) *relPartition {
	s := b.s
	live, ends := b.children(parent, lo, hi)
	if live == nil {
		return nil
	}
	desc := describePartitions(s.cat, parent)
	ps := newPartScheme(desc, parent, live, visiblePartitions(s.cat, desc, parent))
	if ps == nil {
		return nil
	}
	p := &relPartition{ps: ps, members: make([]*relMember, len(ps.all)), nullable: make([][]Expr, len(ps.keyPos))}
	if desc.Sound() && slices.EqualFunc(desc.Parts, ps.all, func(a, b *catalog.Table) bool { return a.OID == b.OID }) {
		p.bounds = desc.Bounds
	}
	if b.so != nil {
		p.parents = []*SetOp{b.appendOf(parent)}
	}
	if p.keys = s.partitionKeyExprs(b.rel, b.i, b.root, ps); p.keys == nil {
		return nil
	}
	keys := make([]any, len(live))
	if b.so != nil && !slices.ContainsFunc(live, func(t *catalog.Table) bool { return len(t.PartitionKey) > 0 }) {
		keys = memberWaits(b.parts[lo:hi]) // each has one leaf
		if slices.ContainsFunc(b.parts[lo:hi], func(m Node) bool {
			scan, _ := foreignLeafOf(memberScanRoot(m))
			return scan != nil && scan.copiesRow()
		}) {
			clear(keys) // member refuses the first one
		}
	}
	if !planStateOf(s.cat).overlapped(keys, func(j int) bool {
		at := slices.IndexFunc(ps.all, func(t *catalog.Table) bool { return t.OID == live[j].OID })
		if at < 0 {
			return false
		}
		from := lo
		if j > 0 {
			from = ends[j-1]
		}
		p.members[at] = b.member(live[j], from, ends[j])
		return p.members[at] != nil
	}) {
		return nil
	}
	return p
}

// appendOf is the appendrel of the partition tbl, which is partitioned itself,
// in the columns of the root.
func (b *partitionBuilder) appendOf(tbl *catalog.Table) *SetOp {
	if tbl == b.root {
		return b.so
	}
	view := inheritedStats(tbl)
	if cols := b.root.Columns; !sameColumns(tbl.Columns, cols) {
		stats := view.Stats
		view.Columns, view.Stats = cols, nil
		if stats != nil {
			view.Stats = &catalog.TableStats{Columns: make([]catalog.ColumnStats, len(cols)), Analyzed: true}
			for i, c := range cols {
				at := slices.IndexFunc(tbl.Columns, func(o catalog.Column) bool { return o.Name == c.Name })
				if at >= 0 && at < len(stats.Columns) {
					view.Stats.Columns[i] = stats.Columns[at]
				}
			}
		}
	}
	if view.Stats != nil {
		view.Stats.InhColumns = view.Stats.Columns
	}
	so, rel := *b.so, *b.so.partitioned
	view.OID, rel.root = tbl.OID, view
	so.partScheme, so.partitioned = nil, &rel
	return &so
}

// member is the relation of the partition tbl with the leaves from lo to hi.
func (b *partitionBuilder) member(tbl *catalog.Table, lo, hi int) *relMember {
	s := b.s
	if len(tbl.PartitionKey) == 0 {
		own := *b.rel // which is not partitioned
		own.part, own.partKnown = nil, true
		m := &relMember{rel: &own}
		if b.so != nil {
			m = s.partitionMember(b.rel, b.i, b.parts[lo], b.f, b.so, tbl)
		}
		if m == nil {
			return nil
		}
		m.tables = map[int]placeTable{b.i: {table: tbl, rows: m.rel.memberTuples(m.rel.baseLeaf, tbl), left: int64(m.rel.Rows)}}
		m.foreign = foreignPartOf(m.rel)
		if m.foreign != nil && len(m.foreign.rel.foreign.rowCopies()) > 0 {
			return nil // the row mark needs the whole row, see consider_partitionwise_join
		}
		return m
	}
	part := b.level(tbl, lo, hi)
	if part == nil {
		return nil
	}
	var rels []*RelOptInfo
	var fills []map[int]Expr
	tuples, rows := int64(0), 0.0
	for _, m := range part.members {
		if m != nil {
			rels, fills = append(rels, m.rel), append(fills, m.fill)
			tuples += m.tables[b.i].rows
			rows += m.rel.Rows
		}
	}
	rel := *b.rel
	rel.Rows, rel.Pathlist, rel.PartialPathlist, rel.CheapestTotal, rel.CheapestStartup = rows, nil, nil, nil, nil
	rel.foreign, rel.part, rel.partKnown = nil, part, true
	if b.so != nil {
		leaves := b.parts[lo:hi]
		rel.baseLeaf = leaves[0]
		if len(leaves) > 1 {
			own := rebuildUnionAllChain(b.so, leaves)
			own.partScheme, own.partitioned = nil, nil
			rel.baseLeaf = own
		}
		if b.f != nil {
			rel.baseLeaf = &Filter{pos: b.f.pos, Child: rel.baseLeaf, Predicate: b.f.Predicate, LeafLocal: b.f.LeafLocal}
		}
	}
	s.addMemberAppends(&rel, part.parents, rels, fills)
	s.baseRelNarrowedWidths(b.rel).applyToPathsOf(&rel)
	setCheapest(&rel)
	return &relMember{rel: &rel, tables: map[int]placeTable{b.i: {table: tbl, rows: tuples, left: int64(rows)}}}
}

// asItem is the partitioning of whole, which a join search of its own has made, for
// the search that has whole as its item. build makes the plan of a path in the
// columns of the item; the members are plans there, as the item itself is.
func (p *relPartition) asItem(sub *searchCtx, whole *RelOptInfo, build func(*Path) Node) func(s *searchCtx, rel *RelOptInfo, i int) *relPartition {
	return func(s *searchCtx, rel *RelOptInfo, i int) *relPartition {
		out := *p
		out.members = make([]*relMember, len(p.members))
		for at, m := range p.members {
			if m == nil {
				continue
			}
			path := newPartitionwiseAppendPath(whole, []*Path{cheapestUnparameterized(m.rel)}, s.cp)
			path.pwParents, path.pwFills = p.parents, []map[int]Expr{m.fill}
			node := build(path)
			if node == nil {
				return nil
			}
			below := map[int16]subproblemBaseVar{}
			for j, t := range m.tables {
				if t.below != nil {
					maps.Copy(below, t.below)
					continue
				}
				tuples, all := float64(t.rows), sub.relInfos[j]
				v := subproblemBaseVar{table: t.table, tuples: tuples, rows: tuples}
				if r := sub.findRel(RelSet(1) << uint(j)); r != nil && all.baseRows > 0 {
					v.rows = clampRowEstF(r.Rows * tuples / float64(all.baseRows))
				}
				below[all.sourceIdx] = v
			}
			c, pathlist := s.memberRel(rel, node, nil, node.Output(), s.relInfos[i])
			if c == nil || !pathlist() {
				return nil
			}
			if m.rel.part != nil {
				c.partItem = m.rel.part.asItem(sub, whole, build)
			}
			out.members[at] = &relMember{rel: c, tables: map[int]placeTable{i: {below: below}}}
		}
		return &out
	}
}

// partitionMember is the relation of partition j of the base relation rel.
func (s *searchCtx) partitionMember(rel *RelOptInfo, i int, member Node, f *Filter, so *SetOp, tbl *catalog.Table) *relMember {
	if top, ok := member.(*Project); ok && isTableoidWrapper(top) && !isForeignMember(member) && !s.tableoidBelowJoin(rel, i) {
		if c, fill := s.appendChildRel(rel, member, f, so.Output(), s.relInfos[i], tbl); c != nil {
			return &relMember{rel: c, fill: fill}
		}
		return nil
	}
	c, pathlist := s.memberRel(rel, member, f, so.Output(), s.relInfos[i])
	if c == nil || !pathlist() {
		return nil
	}
	return &relMember{rel: c}
}

// tableoidBelowJoin reports that the tableoid of rel cannot be added above the
// joins of its partitions: a join condition reads it, or an outer join may make
// it null.
func (s *searchCtx) tableoidBelowJoin(rel *RelOptInfo, i int) bool {
	if !s.neededCols["tableoid"] && (s.neededColsKnown || s.neededCols[neededBareStarOnlyKey]) {
		return false
	}
	for _, sj := range s.joinInfoList {
		switch sj.Jointype {
		case parser.JoinLeft, parser.JoinAnti:
			if relsOverlap(sj.SynRighthand, rel.Relids) {
				return true
			}
		case parser.JoinRight:
			if relsOverlap(sj.SynLefthand, rel.Relids) {
				return true
			}
		case parser.JoinFull:
			if relsOverlap(sj.SynLefthand|sj.SynRighthand, rel.Relids) {
				return true
			}
		}
	}
	src, reads := s.relInfos[i].sourceIdx, false
	for _, ri := range s.clausesAll() {
		if ri == nil || !relsOverlap(ri.relids, rel.Relids) {
			continue
		}
		visitColumnRefNodes(ri.clause, func(c *ColumnRef) {
			reads = reads || c.SourceTableIdx == src && strings.EqualFold(c.Name, "tableoid")
		}, func() { reads = true })
	}
	return reads
}

// partitionKeyExprs is set_baserel_partition_key_exprs, in the columns of root,
// of which the table of ps is a partition or the same table.
func (s *searchCtx) partitionKeyExprs(rel *RelOptInfo, i int, root *catalog.Table, ps *partScheme) [][]Expr {
	src := s.relInfos[i].sourceIdx
	column := func(at int) Expr {
		c := ps.parent.Columns[at]
		if ps.parent != root {
			at = slices.IndexFunc(root.Columns, func(o catalog.Column) bool { return o.Name == c.Name })
		}
		return &ColumnRef{Index: rel.baseOffset + at, Name: c.Name, Type: c.Type, SourceTableIdx: src}
	}
	keys := make([][]Expr, len(ps.keyPos))
	for k, pos := range ps.keyPos {
		if pos >= 0 {
			keys[k] = []Expr{column(pos)}
			continue
		}
		rc := singleBindingContext(ps.parent, "", DefaultPlannerSettings())
		rc.cat = s.cat
		e, err := resolveExpr(ps.parent.PartitionKeyExprs[k], rc)
		if err != nil || e == nil {
			return nil
		}
		ok := true
		e, cloned := cloneExprRefs(e, scopeVeto, exprRewriter{Rewrite: func(n Expr) Expr {
			c, isColumn := n.(*ColumnRef)
			if !isColumn {
				return n
			}
			if c.Index < 0 || c.Index >= len(ps.parent.Columns) {
				ok = false
				return n
			}
			return column(c.Index)
		}})
		if !ok || !cloned {
			return nil
		}
		keys[k] = []Expr{e}
	}
	return keys
}

// joinPartition is build_joinrel_partition_info and compute_partition_bounds: a
// join of two relations on their partition keys is partitioned if a partition of
// one side joins with at most one of the other.
func (s *searchCtx) joinPartition(rel1, rel2 *RelOptInfo, clauses []*restrictInfo, sj *SpecialJoinInfo) *relPartition {
	if !s.cp.enablePartitionwiseJoin || sj != nil && sj.NullAware {
		return nil
	}
	p1, p2 := s.partitionOf(rel1), s.partitionOf(rel2)
	if !s.joinedOnPartitions(p1, p2, clauses, sj) {
		return nil
	}
	n := len(p1.keys)
	p := &relPartition{ps: p1.ps, bounds: p1.bounds, of: [2]*RelOptInfo{rel1, rel2},
		keys: make([][]Expr, n), nullable: make([][]Expr, n), parents: append(slices.Clone(p1.parents), p2.parents...)}
	if !p1.merged && !p2.merged && partitionBoundsEqual(p1.ps, p2.ps) {
		p.members = make([]*relMember, len(p1.members))
	} else if p.merge(p1, p2, sj); p.bounds == nil {
		return nil
	}
	for k := range n {
		// set_joinrel_partition_key_exprs
		switch sizingJointype(sj) {
		case parser.JoinSemi, parser.JoinAnti:
			p.keys[k], p.nullable[k] = p1.keys[k], p1.nullable[k]
		case parser.JoinLeft:
			p.keys[k] = p1.keys[k]
			p.nullable[k] = slices.Concat(p1.nullable[k], p2.keys[k], p2.nullable[k])
		case parser.JoinRight:
			p.keys[k] = p2.keys[k]
			p.nullable[k] = slices.Concat(p2.nullable[k], p1.keys[k], p1.nullable[k])
		case parser.JoinFull:
			left, right := slices.Concat(p1.keys[k], p1.nullable[k]), slices.Concat(p2.keys[k], p2.nullable[k])
			p.nullable[k] = slices.Concat(left, right)
			// The merged column of USING.
			for _, l := range left {
				for _, r := range right {
					p.nullable[k] = append(p.nullable[k], &FuncCall{Name: "coalesce", Args: []Expr{l, r}, ReturnType: exprType(l).Name})
				}
			}
		default:
			p.keys[k] = slices.Concat(p1.keys[k], p2.keys[k])
			p.nullable[k] = slices.Concat(p1.nullable[k], p2.nullable[k])
		}
	}
	return p
}

// merge gives p the bounds that p1 and p2 make together, or none.
func (p *relPartition) merge(p1, p2 *relPartition, sj *SpecialJoinInfo) {
	p.bounds = nil
	if p1.bounds == nil || p2.bounds == nil {
		return
	}
	side := func(q *relPartition) partition.Side {
		return partition.Side{Bounds: q.bounds, Parts: len(q.members), Empty: func(i int) bool { return q.members[i] == nil }}
	}
	outer, inner, join := side(p1), side(p2), partition.Inner
	switch sizingJointype(sj) {
	case parser.JoinLeft, parser.JoinAnti:
		join = partition.Left
	case parser.JoinRight:
		outer, inner, join = inner, outer, partition.Left
	case parser.JoinFull:
		join = partition.Full
	}
	bounds, pairs, err := p1.ps.desc.Key.Merge(nil, outer, inner, join)
	if err != nil || bounds == nil {
		return // an error of a comparison comes when rows are compared
	}
	if sizingJointype(sj) == parser.JoinRight {
		for i, pair := range pairs {
			pairs[i] = [2]int{pair[1], pair[0]}
		}
	}
	p.bounds, p.pairs, p.merged, p.members = bounds, pairs, true, make([]*relMember, len(pairs))
}

// pairOf are the members of p1 and p2, the partitionings of rel1 and rel2, that
// make the member of p at one place. ok is false if there are none for a member
// that p has (get_matching_part_pairs).
func (p *relPartition) pairOf(at int, rel1, rel2 *RelOptInfo, p1, p2 *relPartition) (m1, m2 *relMember, ok bool) {
	if !p.merged {
		if len(p1.members) != len(p.members) || len(p2.members) != len(p.members) {
			return nil, nil, false
		}
		return p1.members[at], p2.members[at], true
	}
	if p.of == [2]*RelOptInfo{rel1, rel2} {
		if i := p.pairs[at][0]; i >= 0 {
			m1 = p1.members[i]
		}
		if i := p.pairs[at][1]; i >= 0 {
			m2 = p2.members[i]
		}
		return m1, m2, true
	}
	if p.members[at] == nil {
		return nil, nil, true
	}
	m1, m2 = p1.memberOf(p.members[at].tables), p2.memberOf(p.members[at].tables)
	return m1, m2, m1 != nil && m2 != nil
}

// memberOf is the member that is made of some of tables.
func (p *relPartition) memberOf(tables map[int]placeTable) *relMember {
	for _, m := range p.members {
		if m == nil {
			continue
		}
		same := true
		for i, t := range m.tables {
			same = same && t.same(tables[i])
		}
		if same {
			return m
		}
	}
	return nil
}

func (t placeTable) same(o placeTable) bool {
	if t.below == nil || o.below == nil {
		return t.table != nil && o.table != nil && t.table.OID == o.table.OID
	}
	return maps.EqualFunc(t.below, o.below, func(a, b subproblemBaseVar) bool { return a.table.OID == b.table.OID })
}

// joinedOnPartitions reports that a row of a partition of one relation joins only
// with rows that have the same key: the same scheme, and have_partkey_equi_join.
func (s *searchCtx) joinedOnPartitions(p1, p2 *relPartition, clauses []*restrictInfo, sj *SpecialJoinInfo) bool {
	if p1 == nil || p2 == nil || !samePartitionScheme(p1.ps, p2.ps) {
		return false
	}
	outer := false
	switch sizingJointype(sj) {
	case parser.JoinLeft, parser.JoinRight, parser.JoinFull, parser.JoinAnti:
		outer = true
	}
	matched := make([]bool, len(p1.keys))
	for _, ri := range clauses {
		if ri == nil || !ri.isEquijoin || ri.leftKey == nil || ri.rightKey == nil || outer && ri.pushedDown {
			continue
		}
		for k := range matched {
			// "=" is strict, so that a null does not join with anything.
			has := func(p *relPartition, e Expr) bool { return hasKeyExpr(p.keys[k], e) || hasKeyExpr(p.nullable[k], e) }
			matched[k] = matched[k] || has(p1, ri.leftKey) && has(p2, ri.rightKey) || has(p1, ri.rightKey) && has(p2, ri.leftKey)
		}
	}
	for k := range matched {
		// exprs_known_equal: an equivalence class can have both without a clause.
		// That a constant is on both sides of an outer join does not put them into
		// one class, as the classes have different join domains.
		if !matched[k] && !s.sameClassKeys(p1.keys[k], p2.keys[k]) && (outer || !s.sameConstantKeys(p1.keys[k], p2.keys[k])) {
			return false
		}
	}
	return true
}

func hasKeyExpr(list []Expr, e Expr) bool {
	return slices.ContainsFunc(list, func(k Expr) bool {
		c, ok1 := k.(*ColumnRef)
		d, ok2 := e.(*ColumnRef)
		if ok1 && ok2 {
			return c.SourceTableIdx == d.SourceTableIdx && c.Name == d.Name
		}
		return ok1 == ok2 && exprEqual(k, e)
	})
}

func (s *searchCtx) sameClassKeys(a, b []Expr) bool {
	in := func(list []Expr) map[int]bool {
		out := map[int]bool{}
		for _, ri := range s.clausesAll() {
			if ri != nil && ri.isEquijoin && !ri.ojHeld && ri.ecID != noEquivClass && (hasKeyExpr(list, ri.leftKey) || hasKeyExpr(list, ri.rightKey)) {
				out[ri.ecID] = true
			}
		}
		return out
	}
	left := in(a)
	for id := range in(b) {
		if left[id] {
			return true
		}
	}
	return false
}

// forMembers is the search as the join of the members at one place sees it: with
// the partitions at their parents' places, for the statistics, sizes and unique
// indexes. The clauses keep a selectivity, so they are copied.
func (s *searchCtx) forMembers(tables map[int]placeTable, clauses []*restrictInfo) (*searchCtx, []*restrictInfo) {
	own := *s
	own.innerUniqueMemo = nil
	own.relInfos = slices.Clone(s.relInfos)
	for i, t := range tables {
		info := &own.relInfos[i]
		if t.below != nil {
			info.subproblemBaseVars = t.below
			continue
		}
		info.table, info.statsTable, info.appendrel = t.table, nil, false
		if len(t.table.PartitionKey) > 0 {
			info.statsTable, info.appendrel = inheritedStats(t.table), true
		}
		info.baseRows, info.filteredRows = t.rows, t.left
	}
	own.builder = newJoinRelBuilder(&own, s.cat)
	if s.memberClauses == nil {
		own.memberClauses = clauses
	}
	copies := make([]*restrictInfo, len(clauses))
	for i, ri := range clauses {
		if ri != nil {
			cp := *ri
			cp.normSelecValid, cp.scanSelValid = false, false
			if cp.origin == nil {
				cp.origin = ri
			}
			copies[i] = &cp
		}
	}
	return &own, copies
}

// tryPartitionwiseJoin is try_partitionwise_join: it joins the members of rel1
// and rel2 place by place and collects the joins as the members of joinrel.
func (s *searchCtx) tryPartitionwiseJoin(joinrel, rel1, rel2 *RelOptInfo, clauses []*restrictInfo, sj *SpecialJoinInfo) error {
	p := joinrel.part
	if p == nil {
		return nil
	}
	p1, p2 := s.partitionOf(rel1), s.partitionOf(rel2)
	if !s.joinedOnPartitions(p1, p2, clauses, sj) {
		return nil
	}
	type pair struct {
		at     int
		m1, m2 *relMember
	}
	var pairs []pair
	var keys []any
	nested, whole := false, true
	for at := range p.members {
		m1, m2, ok := p.pairOf(at, rel1, rel2, p1, p2)
		if !ok {
			whole = false
			break
		}
		skip := false
		switch sizingJointype(sj) {
		case parser.JoinLeft, parser.JoinAnti:
			skip = m1 == nil
		case parser.JoinRight:
			skip = m2 == nil
		case parser.JoinFull:
			skip = m1 == nil && m2 == nil
		default:
			skip = m1 == nil || m2 == nil
		}
		if skip {
			continue
		}
		if m1 == nil || m2 == nil {
			whole = false // nothing can stand for the pruned partition
			break
		}
		nested = nested || m1.rel.part != nil || m2.rel.part != nil
		pairs, keys = append(pairs, pair{at, m1, m2}), append(keys, joinWaits(m1, m2))
	}
	// build_child_join_rel adds to join_rel_list, whose length is a number in the
	// remote SQL (RelationIndex): each pair has the length that it would find
	// without the overlap. Of nested partitions that is not known here.
	counts := make([]int, len(pairs))
	count := 0
	if s.memberJoins != nil {
		count = *s.memberJoins
	}
	for i, m := range pairs {
		if p.members[m.at] == nil {
			count++
		}
		counts[i] = count
	}
	if nested {
		clear(keys)
	}
	err := planStateOf(s.cat).overlappedErr(keys, func(i int) error {
		own, m := s, pairs[i]
		if !nested && s.memberJoins != nil {
			cp := *s
			cp.memberJoins = &counts[i]
			if own = &cp; p.members[m.at] == nil {
				counts[i]-- // joinMembers counts it
			}
		}
		return own.joinMembers(joinrel, m.at, m.m1, m.m2, clauses, sj)
	})
	if !nested && s.memberJoins != nil {
		*s.memberJoins = count
	}
	if err == nil && !whole {
		joinrel.part = nil
	}
	return err
}

// joinWaits is waitsFor for the join of m1 and m2.
func joinWaits(m1, m2 *relMember) any {
	if m1.foreign == nil || m2.foreign == nil || !sameForeignServer(m1.foreign.rel.foreign, m2.foreign.rel.foreign) {
		return nil
	}
	if key := m1.foreign.rel.foreign.waitsFor(); key != nil {
		return key
	}
	return m2.foreign.rel.foreign.waitsFor()
}

// joinMembers adds the paths of m1 ⋈ m2 to the member of joinrel at one place.
func (s *searchCtx) joinMembers(joinrel *RelOptInfo, at int, m1, m2 *relMember, clauses []*restrictInfo, sj *SpecialJoinInfo) error {
	tables := maps.Clone(m1.tables)
	maps.Copy(tables, m2.tables)
	own, ownClauses := s.forMembers(tables, clauses)
	c1, c2 := m1.rel, m2.rel
	m := joinrel.part.members[at]
	if m == nil {
		// build_child_join_rel
		if s.memberJoins != nil {
			*s.memberJoins++
		}
		rows, width := own.builder.sizeJoinRel(c1, c2, ownClauses, sj)
		if !(rows >= 1) {
			rows = 1
		}
		child := newRelOptInfo(joinrel.Relids, rows, width)
		child.NCols = joinrel.NCols
		child.AvgVarBytes = joinrel.AvgVarBytes
		child.ConsiderStartup = joinrel.ConsiderStartup
		child.NeededCols, child.NeededColsKnown = joinrel.NeededCols, joinrel.NeededColsKnown
		child.OutputCols, child.OutputColsKnown = joinrel.OutputCols, joinrel.OutputColsKnown
		child.usefulKeys, child.pathkeyClass = joinrel.usefulKeys, joinrel.pathkeyClass
		child.joinNarrow = joinrel.joinNarrow
		child.nullsInner = joinrel.nullsInner
		child.memberRels = slices.Concat(c1.baseMembers(), c2.baseMembers())
		child.publishedMembers = slices.Clone(c1.publishedBaseMembers())
		child.colVarFrom, child.colVarPending = [2]*RelOptInfo{c1, nil}, true
		m = &relMember{rel: child, tables: tables, fill: map[int]Expr{}}
		maps.Copy(m.fill, m1.fill)
		if joinPublishesInner(sj) {
			child.publishedMembers = append(child.publishedMembers, c2.publishedBaseMembers()...)
			child.colVarFrom[1] = c2
			maps.Copy(m.fill, m2.fill)
		}
		child.partKnown = true
		joinrel.part.members[at] = m
		child.part = own.joinPartition(c1, c2, ownClauses, sj)
	}
	if err := own.builder.addPaths(m.rel, c1, c2, ownClauses, sj); err != nil {
		return err
	}
	// A wrapper can set the rows, for the paths that follow.
	if err := own.joinForeignMembers(m, m1, m2, ownClauses, sj); err != nil {
		return err
	}
	if err := own.builder.addPaths(m.rel, c2, c1, ownClauses, sj); err != nil {
		return err
	}
	return own.tryPartitionwiseJoin(m.rel, c1, c2, ownClauses, sj)
}

// addPartitionwiseJoinPaths is generate_partitionwise_join_paths: the appends of
// the joined members, when all pairs of relations have been joined.
func (s *searchCtx) addPartitionwiseJoinPaths(joinrel *RelOptInfo) {
	p := joinrel.part
	if p == nil {
		return
	}
	var rels []*RelOptInfo
	var fills []map[int]Expr
	for _, m := range p.members {
		if m == nil {
			continue
		}
		s.addPartitionwiseJoinPaths(m.rel)
		setCheapest(m.rel)
		if cheapestUnparameterized(m.rel) == nil {
			joinrel.part = nil
			return
		}
		rels, fills = append(rels, m.rel), append(fills, m.fill)
	}
	if len(rels) == 0 {
		joinrel.part = nil
		return
	}
	if s.queryTopRelids != 0 && joinrel.Relids == s.queryTopRelids {
		// apply_scanjoin_target_to_paths: the other paths of a partitioned
		// relation are dropped where the target list is put on.
		joinrel.Pathlist = nil
	}
	s.addMemberAppends(joinrel, p.parents, rels, fills)
}

// addMemberAppends is add_paths_to_append_rel for rel, whose partitions are rels.
func (s *searchCtx) addMemberAppends(rel *RelOptInfo, parents []*SetOp, rels []*RelOptInfo, fills []map[int]Expr) {
	add := func(pick func(*RelOptInfo) *Path) {
		children := make([]*Path, len(rels))
		for i, r := range rels {
			children[i] = pick(r)
		}
		children, own := flattenAppends(children, fills)
		pa := newPartitionwiseAppendPath(rel, children, s.cp)
		pa.pwParents, pa.pwFills = parents, own
		addPath(rel, pa, "partitionwise-append")
	}
	add(cheapestUnparameterized)
	if rel.ConsiderStartup {
		add(func(r *RelOptInfo) *Path {
			best := cheapestUnparameterized(r)
			f := s.tupleFraction
			if f >= 1 && best.Rows > 0 {
				f /= best.Rows
			}
			for _, c := range r.Pathlist {
				if c != nil && c.RequiredOuter == 0 && compareFractionalPathCosts(c, best, f) < 0 {
					best = c
				}
			}
			return best
		})
	}
	for _, keys := range s.childOrderings(rel, rels) {
		// An Append in the order of the partitions is for base relations only
		// (generate_orderedappend_paths).
		s.addMergeAppendRelChildPaths(rel, parents, rels, fills, keys)
	}
}
