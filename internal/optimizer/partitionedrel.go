package optimizer

import (
	"maps"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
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
	ps := relPartScheme(rel)
	if ps == nil && so == nil {
		ps = singlePartScheme(s.cat, s.relInfos[i].table)
	}
	if ps == nil {
		return nil
	}
	p := &relPartition{ps: ps, members: make([]*relMember, len(ps.all)), nullable: make([][]Expr, len(ps.keyPos))}
	if p.keys = s.partitionKeyExprs(rel, i, ps); p.keys == nil {
		return nil
	}
	set := func(j int, m *relMember) bool {
		at := slices.IndexFunc(ps.all, func(t *catalog.Table) bool { return t.OID == ps.parts[j].OID })
		if m == nil || at < 0 {
			return false
		}
		m.tables = map[int]placeTable{i: {table: ps.parts[j], rows: childScanRows(m.rel.baseLeaf, ps.parts[j])}}
		m.foreign = foreignPartOf(m.rel)
		if m.foreign != nil && len(m.foreign.rel.foreign.rowCopies()) > 0 {
			return false // the row mark needs the whole row, see consider_partitionwise_join
		}
		p.members[at] = m
		return true
	}
	if so == nil { // the one partition that is left is the relation
		if !set(0, &relMember{rel: rel}) {
			return nil
		}
		rel.part = p
		return p
	}
	members := unionAllMembers(so)
	if len(members) != len(ps.parts) {
		return nil
	}
	p.parents = []*SetOp{so}
	for j, m := range members {
		if !set(j, s.partitionMember(rel, i, m, f, so, ps, j)) {
			return nil
		}
	}
	rel.part = p
	return p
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
			out.members[at] = &relMember{rel: c, tables: map[int]placeTable{i: {below: below}}}
		}
		return &out
	}
}

// partitionMember is the relation of partition j of the base relation rel.
func (s *searchCtx) partitionMember(rel *RelOptInfo, i int, member Node, f *Filter, so *SetOp, ps *partScheme, j int) *relMember {
	if top, ok := member.(*Project); ok && isTableoidWrapper(top) && !isForeignMember(member) && !s.tableoidBelowJoin(rel, i) {
		if c, fill := s.appendChildRel(rel, member, f, so.Output(), s.relInfos[i], ps, j); c != nil {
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
		case parser.JoinLeft:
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

// partitionKeyExprs is set_baserel_partition_key_exprs.
func (s *searchCtx) partitionKeyExprs(rel *RelOptInfo, i int, ps *partScheme) [][]Expr {
	src := s.relInfos[i].sourceIdx
	column := func(at int) Expr {
		c := ps.parent.Columns[at]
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

// joinPartition is build_joinrel_partition_info: a join of two relations with
// the same bounds, on their partition keys, is partitioned like them.
func (s *searchCtx) joinPartition(rel1, rel2 *RelOptInfo, clauses []*restrictInfo, sj *SpecialJoinInfo) *relPartition {
	if !s.cp.enablePartitionwiseJoin || sj != nil && sj.NullAware {
		return nil
	}
	p1, p2 := s.partitionOf(rel1), s.partitionOf(rel2)
	if !s.joinedOnPartitions(p1, p2, clauses, sj) {
		return nil
	}
	n := len(p1.keys)
	p := &relPartition{ps: p1.ps, members: make([]*relMember, len(p1.members)),
		keys: make([][]Expr, n), nullable: make([][]Expr, n), parents: append(slices.Clone(p1.parents), p2.parents...)}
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

// joinedOnPartitions reports that a row of partition i of one relation joins only
// with rows of partition i of the other: the same scheme, equal bounds, and
// have_partkey_equi_join.
func (s *searchCtx) joinedOnPartitions(p1, p2 *relPartition, clauses []*restrictInfo, sj *SpecialJoinInfo) bool {
	if p1 == nil || p2 == nil || !partitionBoundsEqual(p1.ps, p2.ps) {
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
		if !matched[k] && !s.sameClassKeys(p1.keys[k], p2.keys[k]) {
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
			return c.SourceTableIdx == d.SourceTableIdx && strings.EqualFold(c.Name, d.Name)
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
		info.baseRows = t.rows
	}
	own.builder, own.memberClauses = newJoinRelBuilder(&own, s.cat), clauses
	copies := make([]*restrictInfo, len(clauses))
	for i, ri := range clauses {
		if ri != nil {
			cp := *ri
			cp.normSelecValid = false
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
	for at := range p.members {
		m1, m2 := p1.members[at], p2.members[at]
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
			joinrel.part = nil // nothing can stand for the pruned partition
			return nil
		}
		if err := s.joinMembers(joinrel, at, m1, m2, clauses, sj); err != nil {
			return err
		}
	}
	return nil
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
	}
	if err := own.builder.addPaths(m.rel, c1, c2, ownClauses, sj); err != nil {
		return err
	}
	if err := own.builder.addPaths(m.rel, c2, c1, ownClauses, sj); err != nil {
		return err
	}
	return own.joinForeignMembers(m, m1, m2, ownClauses, sj)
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
		pa := newPartitionwiseAppendPath(rel, children, s.cp)
		pa.pwParents, pa.pwFills = parents, fills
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
	for _, keys := range s.childOrderings(rels) {
		// An Append in the order of the partitions is for base relations only
		// (generate_orderedappend_paths).
		s.addMergeAppendRelChildPaths(rel, parents, rels, fills, keys)
	}
}
