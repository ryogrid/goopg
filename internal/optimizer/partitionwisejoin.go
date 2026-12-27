package optimizer

import (
	"maps"
	"math/bits"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// Partitionwise join (M0148-0001c3a9 slice 3).
//
// try_partitionwise_join (joinrels.c) joins two partitioned rels partition
// by partition when their schemes match, their bounds are equal and the join
// equates every partition key: partition i of one side can only join rows of
// partition i of the other, so the join is the Append of the n child joins.
// Each child join is an ordinary joinrel of the two child rels, given every
// join path the parent pair would get (populate_joinrel_with_paths), and
// generate_partitionwise_join_paths (allpaths.c) adds an Append over the
// cheapest child joins to the parent joinrel, where it competes in add_path
// with the whole-rel joins.
//
// goopg's appendrel is a pre-built UNION ALL leaf. A member's output layout
// is the appendrel's own (the parent's columns, then tableoid), and the
// search's clauses address a leaf by its pre-search offset, so a child rel is
// the parent rel with its leaf swapped for member i: the same relids, offset
// and clauses, the member's own rows and scan cost. Every child join then
// goes through the same addPaths the parent pair used.
//
// Scope: an inner join (no SpecialJoinInfo) of two base appendrels of
// one-level partitioned tables (partScheme), whose bounds are equal. A child
// rel carries only its sequential scan (no index, bitmap or partial paths
// yet), and outer / semi / anti joins, N-way partitionwise joins (a child
// join joined again) and partition_bounds_merge are later slices.

// baseRelIndex is the search position of a base rel (its one relid bit).
func (s *searchCtx) baseRelIndex(rel *RelOptInfo) (int, bool) {
	if rel == nil || rel.baseLeaf == nil || bits.OnesCount32(uint32(rel.Relids)) != 1 {
		return 0, false
	}
	i := bits.TrailingZeros32(uint32(rel.Relids))
	if i >= len(s.relInfos) {
		return 0, false
	}
	return i, true
}

// appendChildRel is the child rel of partition i: parent's relids, offset and
// width, the member leaf, and that leaf's rows and sequential-scan cost
// (set_append_rel_size / set_rel_pathlist on the child).
func (s *searchCtx) appendChildRel(parent *RelOptInfo, member Node, restrict *Filter, out Schema, pinfo baseRelInfo, tbl *catalog.Table) (*RelOptInfo, map[int]Expr) {
	if _, isScan := leafBaseScan(memberScanRoot(member)).(*SeqScan); !isScan {
		return nil, nil
	}
	if restrict != nil && restrict.Predicate != nil {
		// The parent's restriction, given to the child as its own
		// (adjust_appendrel_attrs over baserestrictinfo): the member chain is
		// copied so the parent's shared member nodes stay untouched, then the
		// translatable conjuncts move onto the member scan as the finished
		// plan's pushdown does (appendrel_pushdown.go). A conjunct that does
		// not translate stays above the member.
		member = cloneMemberChain(member)
		m, ok := appendRelMemberOf(member)
		if !ok {
			return nil, nil
		}
		f := &Filter{pos: restrict.pos, Child: member, Predicate: restrict.Predicate, LeafLocal: restrict.LeafLocal}
		pushFilterIntoMembers(f, out, []appendRelMember{m})
		if bc, isTrue := f.Predicate.(*BooleanConst); !isTrue || !bc.Value {
			member = f
		}
	}
	// A member whose only projection is the tableoid wrapper is planned on
	// its bare `[Filter →] scan`, as PG plans a child rel on the child
	// table itself: every base-rel scan producer (index, parameterised
	// index) then applies unchanged, and the tableoid column — the one
	// output the scan does not carry — is filled with the partition's OID
	// above the child join (createPartitionwiseAppendPlan).
	var fill map[int]Expr
	if top, ok := member.(*Project); ok && isTableoidWrapper(top) {
		scanOut := top.Child.Output()
		fill = map[int]Expr{parent.baseOffset + len(scanOut): top.Targets[len(scanOut)]}
		member = top.Child
	}
	rows := float64(EstimateRows(member))
	if !(rows >= 1) {
		rows = 1
	}
	rel := newRelOptInfo(parent.Relids, rows, parent.Width)
	rel.NCols = parent.NCols
	rel.AvgVarBytes = parent.AvgVarBytes
	rel.ConsiderStartup = parent.ConsiderStartup
	rel.NeededCols, rel.NeededColsKnown = parent.NeededCols, parent.NeededColsKnown
	rel.OutputCols, rel.OutputColsKnown = parent.OutputCols, parent.OutputColsKnown
	rel.baseLeaf = member
	rel.baseOffset = parent.baseOffset
	rel.ConsiderParallel = parent.ConsiderParallel
	cinfo := pinfo
	cinfo.table = tbl
	cinfo.statsTable, cinfo.appendrel = nil, false
	cinfo.baseRows = childRelTuples(member, tbl)
	cinfo.localFilter = memberLocalFilter(member)
	cinfo.hasLocalFilter = cinfo.localFilter != nil
	p := newPrebuiltPath(rel, member)
	pages, tuples, qualOps := baseSeqScanCostInputs(cinfo, memberScanRoot(member), rows, parent.Width)
	p.Cost = costSeqscan(s.cp, pages, tuples, qualOps)
	p.DisabledNodes = prebuiltLeafDisabledNodes(s.cp, memberScanRoot(member))
	addPath(rel, p, "partitionwise-join.child")
	if fill != nil {
		rel.NCols = len(member.Output())
		s.addChildIndexPaths(rel, tbl)
	}
	// The reltarget of the parent is that of the child (set_append_rel_size).
	s.baseRelNarrowedWidths(parent).applyToPathsOf(rel)
	setCheapest(rel)
	return rel, fill
}

// childScanRows is a child rel's tuple count as set_append_rel_size sizes
// each member: its own scan's estimate_rel_size (with the 10-page floor for a
// never-vacuumed, empty-looking partition), as a single-leaf base rel is sized
// (cardinality.go). The raw pg_class count (tableRows) is 0 for such a
// partition and priced its index paths as if it held one row, where PG prices
// the 10-page estimate (M0148-0001c3a10 slice 6, regress aggregates' p_t1).
func childScanRows(member Node, tbl *catalog.Table) int64 {
	if scan := leafBaseScan(memberScanRoot(member)); scan != nil {
		if fs, ok := scan.(*ForeignScan); ok && fs.Rels == nil && fs.sized != nil {
			return int64(fs.sized.Tuples) // its rows are those that the server's conditions leave
		}
		if r := EstimateRows(scan); r >= 1 {
			return r
		}
	}
	if r := tableRows(tbl); r >= 1 {
		return r
	}
	return 1
}

// memberTuples is rel->tuples of the member rel of an appendrel, which scans tbl.
func (rel *RelOptInfo) memberTuples(member Node, tbl *catalog.Table) int64 {
	if rel.memberScan != nil && rel.memberScan.foreign != nil {
		return int64(rel.memberScan.foreign.Tuples)
	}
	return childScanRows(member, tbl)
}

// membersCarryFilters reports whether any appendrel member's scan already
// carries a local filter.
func membersCarryFilters(so *SetOp) bool {
	for _, m := range unionAllMembers(so) {
		if memberLocalFilter(m) != nil {
			return true
		}
	}
	return false
}

// childNeededColumns is check_index_only's attrs_used for a child rel. With a
// trustworthy statement-wide needed set it is that set read under the
// member's alias (neededColumnsOfRel). A bare `*` makes the statement-wide
// set untrustworthy (neededColumnNames), where PG's attr_needed is every
// column the star expands to: the child's own bare scan columns stand in —
// every column it emits must be covered, a superset of what the query reads,
// so an index-only path is offered only where it is certainly sound. A scan
// column that is not one of the table's (a system column) is carried as is
// and is never covered, so the producer declines (M0148-0001c3a10 slice 7,
// regress inherit's `select * from mclparted order by a`).
func (s *searchCtx) childNeededColumns(rel *RelOptInfo, tbl *catalog.Table) []catalog.Column {
	if rel.memberKeys != nil {
		return rel.memberNeeded
	}
	if s.neededColsKnown {
		return s.neededColumnsOfRel(rel, tbl)
	}
	// Only when the set is unknown solely through bare `*` targets
	// (addBareStarOnlyNeededColumns): the map then still names every other
	// column read, so a system column the statement reads (`select *,
	// ctid`) is seen and declines the index-only path.
	if !s.neededCols[neededBareStarOnlyKey] {
		return nil
	}
	scan := leafBaseScan(memberScanRoot(rel.baseLeaf))
	if scan == nil {
		return nil
	}
	out := make([]catalog.Column, 0, len(tbl.Columns))
	for _, sc := range scan.Output() {
		found := false
		for _, c := range tbl.Columns {
			if c.Name == sc.Name {
				out = append(out, c)
				found = true
				break
			}
		}
		if !found {
			out = append(out, catalog.Column{Name: sc.Name})
		}
	}
	// The system columns the rest of the statement reads (neededColumnsOfRel
	// appends them as never-covered entries).
	for _, c := range s.neededColumnsOfRel(rel, tbl) {
		for _, sys := range heapSystemColumnNames {
			if c.Name == sys {
				out = append(out, c)
			}
		}
	}
	return out
}

// childRelTuples is the tuple count the child producers price with. An
// unrestricted child (slice 6: an ordering-only child rel) takes PG's
// estimate_rel_size (childScanRows). A restricted one keeps the pg_class
// count slices 1-5 priced with: moving it to the scan estimate exposes a
// missing child index-only path for boolean-column quals (regress inherit's
// bool_rp: `Filter: b` instead of `Index Cond: (b = true)`), which turns
// PG's Index Only Scans into Seq Scans (ledgered).
func childRelTuples(member Node, tbl *catalog.Table) int64 {
	if len(extractFilterConjuncts(memberScanRoot(member))) == 0 {
		return childScanRows(member, tbl)
	}
	// Unclamped, as slices 1-5 passed it: a zero count makes the child's seq
	// scan cost fall back to the scan's own page estimate
	// (baseSeqScanCostInputs); the index producers clamp to one row.
	return tableRows(tbl)
}

// addChildIndexPaths runs the base-rel index producers over a child rel
// whose leaf is the partition's bare scan (create_index_paths on the child
// in set_append_rel_pathlist): the restriction and ordered index paths, and
// the parameterised index paths a nested loop over the child join binds
// (PG's partition_join plans are full of `Index Cond: (a = t1_1.a)` inner
// probes per partition). The index-only arm is not run: its coverage test
// reads the statement-wide needed-column set (ledgered).
func (s *searchCtx) addChildIndexPaths(rel *RelOptInfo, tbl *catalog.Table) {
	if s.cat == nil || tbl == nil {
		return
	}
	if _, _, ok := scanLeafFor(rel.baseLeaf); !ok {
		return
	}
	defer func(own bool) { s.cp.otherMemberRel = own }(s.cp.otherMemberRel)
	s.cp.otherMemberRel = true
	s.addTidScanPath(rel, s.cat)
	relTuples := float64(childRelTuples(rel.baseLeaf, tbl))
	if relTuples < 1 {
		relTuples = 1
	}
	relPages := baseRelPages(tbl, relTuples)
	totalPages := s.totalTablePages()
	conjuncts := extractFilterConjuncts(rel.baseLeaf)
	var colExprs map[string]Expr
	if rel.memberKeys != nil {
		colExprs = maps.Clone(rel.memberKeys)
		addConstEquatedColumns(colExprs, rel)
	} else if s.hasUsefulPathkeys(rel) {
		colExprs = mergeableColumnExprsFor(rel.Relids, s.clausesAll(), leafExprKeyOf(rel.baseLeaf))
		if i, ok := s.baseRelIndex2(rel.Relids); ok {
			addQueryPathkeyColumnExprs(colExprs, s.queryPathkeys, s.relInfos[i].sourceIdx)
		}
		addConstEquatedColumns(colExprs, rel)
	}
	var cands []paramIndexClause
	if s.clauses != nil && rel.memberKeys == nil {
		cands = indexableJoinClausesFor(rel.Relids, s.clauses.all, leafExprKeyOf(rel.baseLeaf))
	}
	// The index-only arm (check_index_only on the child): the parent's
	// needed columns, read under the member's alias, against the child
	// table — a partition carries the parent's column names. Run before the
	// other producers turn the statement-wide set off below. Without a
	// trustworthy statement-wide set (a bare `*`), the child's own scan
	// columns stand in (childNeededColumns).
	if !indexOnlyHardDisabled(s.cat) {
		s.addChildIndexOnlyPaths(rel, tbl, colExprs, relPages, relTuples, totalPages)
	}
	saved := s.neededColsKnown
	s.neededColsKnown = false
	defer func() { s.neededColsKnown = saved }()
	for _, idx := range plannerIndexes(s.cat, tbl) {
		if !idx.HasStorage() {
			continue
		}
		if len(conjuncts) > 0 {
			s.addRestrictionPathsOf(s.cat, rel, tbl, idx, conjuncts, colExprs, relPages, relTuples, totalPages)
		}
		if colExprs != nil && rel.memberKeys == nil {
			// The child's expression index columns name the query's
			// expression keys, as on a base rel (M0148-0001c3a8).
			if i, ok := s.baseRelIndex2(rel.Relids); ok {
				addQueryPathkeyIndexExprs(colExprs, s.cat, tbl, idx, s.queryPathkeys, s.relInfos[i].sourceIdx)
			}
		}
		if len(colExprs) > 0 {
			s.addOneOrderedIndexPath(rel, tbl, idx, colExprs, relPages, relTuples, totalPages)
		}
	}
	for _, req := range consideredParameterizations(cands) {
		s.addOneParameterizedIndexPath(rel, tbl, s.cat, cands, req, relPages, relTuples, totalPages)
	}
	// create_index_paths' bitmap half: one bitmap heap path per usable index
	// over the child's own restriction (M0148-0001c3a10).
	if len(conjuncts) > 0 {
		T := float64(relPages)
		if T < 1 {
			T = 1
		}
		maxEntries := bitmapMaxEntries(s.cp.workMem)
		for _, idx := range plannerIndexes(s.cat, tbl) {
			if !idx.HasStorage() {
				continue
			}
			if p := s.buildOneBitmapPath(rel, tbl, idx, relPages, relTuples, T, totalPages, maxEntries, rel.baseLeaf); p != nil {
				addPath(rel, p, "appendrel-child.bitmap")
			}
		}
	}
}

// addAppendRelChildPaths is set_append_rel_pathlist for a partitioned base
// rel (M0148-0001c3a10): every partition is planned as a child rel of its
// own — its bare scan, the parent's restriction moved onto it, and every
// index, parameterised index and bitmap path its indexes allow — and the
// appendrel gains an Append over the cheapest path of each child
// (add_paths_to_append_rel's cheapest-total arm). It competes in add_path
// with the pre-built UNION ALL of member seq scans, so a selective
// restriction now reaches the partitions' indexes:
// `Append -> Bitmap Heap Scan on pa_1 … Index Cond: (b = 'v12'::text)`.
// Statements that keep appendrels whole (row locks, DML) are skipped.
func (s *searchCtx) addAppendRelChildPaths(cat catalog.Catalog) {
	if s == nil || cat == nil || s.cp.keepAppendRelsWhole {
		return
	}
	single := s.nrels == 1
	if s.cat == nil {
		// The child producers read s.cat; the base-rel producer pass hands
		// the problem's catalog in, which a search built without the trace
		// context may not have stamped on s.
		s.cat = cat
	}
	for i, rel := range s.levelRels(1) {
		if i >= len(s.relInfos) {
			break
		}
		ps := relPartScheme(rel)
		so, f := appendRelLeaf(rel)
		if so == nil {
			continue
		}
		if s.relInfos[i].lateral != 0 {
			continue // the paths of the members would not have its parameters
		}
		members, numbers := childMembers(so)
		foreign := slices.ContainsFunc(members, isForeignMember)
		if len(members) < 2 || ps != nil && len(members) != len(ps.parts) {
			continue
		}
		// Without a restriction the child rels only matter for an ordering:
		// slice 6 files just the ordered Append / Merge Append over them, so
		// they compete with the Sort over the appendrel as PG's
		// generate_orderedappend_paths do. The unordered Append over the
		// children's cheapest paths is filed only with a restriction — an
		// unrestricted one would let the children's ordering-only index
		// paths undercut the appendrel's seq scans on goopg's cost model
		// where PG keeps them (regress aggregates' p_t1).
		unrestricted := f == nil || f.Predicate == nil
		ordered := len(s.queryPathkeys) > 0 || !single && len(mergeableColumnExprsFor(rel.Relids, s.clausesAll(), leafExprKeyOf(rel.baseLeaf))) > 0
		// Or for an index-only scan, which is cheaper than reading the table.
		indexOnly := unrestricted && !foreign && s.someIndexCovers(rel, memberTable(members[0]))
		if unrestricted && !foreign && (!ordered && !indexOnly || ps != nil && membersCarryFilters(so)) {
			// Members whose scans already carry the WHERE quals (pushed
			// down before the search) are a restricted appendrel without
			// the parent Filter slices 1-5 key on; they stay whole.
			continue
		}
		sized := s.sizedMembers[rel]
		if sized == nil {
			sized = s.sizeAppendMembers(i, rel, so, f, ps, members)
		}
		childRels, fills := sized.rels, sized.fills
		children := make([]*Path, len(childRels))
		// set_append_rel_pathlist comes after set_append_rel_size.
		if !sized.ok || !planStateOf(s.cat).overlapped(sized.waits, func(j int) bool {
			if sized.paths[j]() {
				children[j] = cheapestUnparameterized(childRels[j])
			}
			return children[j] != nil
		}) {
			continue
		}
		if foreign {
			// The appendrel's own plan was priced without the wrapper.
			rel.Pathlist = nil
		}
		if !unrestricted || foreign || indexOnly && slices.ContainsFunc(children, isIndexOnlyMember) {
			pa := newPartitionwiseAppendPath(rel, children, s.cp)
			pa.pwParents, pa.pwNumbers = []*SetOp{so}, numbers
			pa.pwFills = fills
			addPath(rel, pa, "appendrel-children")
		}
		if foreign && !slices.ContainsFunc(numbers, func(n int) bool { return n != 0 }) {
			scans := make([]*RelOptInfo, len(members))
			for j, m := range members {
				if isForeignMember(m) {
					scans[j] = childRels[j]
				}
			}
			s.addParamAppends(rel, so, restrictMembers(members, f, so.Output()), scans, cat, s.totalTablePages())
		}
		if !ordered {
			setCheapest(rel)
			continue
		}
		var restriction Expr
		if f != nil {
			restriction = f.Predicate
		} else if ms := unionAllMembers(so); len(ms) > 0 {
			restriction = memberLocalFilter(ms[0])
		}
		if ps == nil {
			for _, keys := range s.childOrderings(rel, childRels) {
				s.addMergeAppendRelChildPaths(rel, []*SetOp{so}, childRels, fills, keys)
				s.addNestedOrderedAppendPaths(rel, so, childRels, fills, keys, constPinnedColumns(restriction))
			}
			for _, p := range rel.Pathlist {
				p.pwNumbers = numbers
			}
		} else if single {
			s.addOrderedAppendRelChildPath(rel, so, ps, childRels, fills, s.queryPathkeys, unrestricted && !foreign, constPinnedColumns(restriction))
		} else {
			for _, keys := range s.childOrderings(rel, childRels) {
				s.addOrderedAppendRelChildPath(rel, so, ps, childRels, fills, keys, false, constPinnedColumns(restriction))
			}
		}
		setCheapest(rel)
	}
}

// someIndexCovers says that an index-only scan of tbl, a member of rel, can give what the
// statement reads.
func (s *searchCtx) someIndexCovers(rel *RelOptInfo, tbl *catalog.Table) bool {
	if tbl == nil || !s.neededColsKnown || indexOnlyHardDisabled(s.cat) {
		return false
	}
	needed := s.neededColumnsOfRel(rel, tbl)
	return needed != nil && slices.ContainsFunc(plannerIndexes(s.cat, tbl), func(idx *catalog.Index) bool {
		_, ok := indexCoversColumns(s.cat, idx, needed)
		return ok && !idx.HasPredicate
	})
}

func isIndexOnlyMember(p *Path) bool {
	return p.IndexOnly || p.Kind == PathAppendMember && isIndexOnlyMember(p.Children[0])
}

// sizedAppend has the relations of the members of an appendrel and what adds
// their paths; not ok if a wrapper refused.
type sizedAppend struct {
	rels  []*RelOptInfo
	fills []map[int]Expr
	paths []func() bool
	waits []any // for planState.overlapped
	ok    bool
}

// sizeForeignAppendRels is set_append_rel_size for the relations with foreign
// members. It comes before all paths, as a join selectivity is computed once and
// reads the sizes of both sides.
func (s *searchCtx) sizeForeignAppendRels(cat catalog.Catalog) {
	if st := planStateOf(cat); st == nil || !st.foreignLeaves || s.cp.keepAppendRelsWhole {
		return
	}
	if s.cat == nil {
		s.cat = cat
	}
	for i, rel := range s.levelRels(1) {
		if i >= len(s.relInfos) {
			break
		}
		ps := relPartScheme(rel)
		so, f := appendRelLeaf(rel)
		if so == nil {
			continue
		}
		members, _ := childMembers(so)
		if len(members) < 2 || ps != nil && len(members) != len(ps.parts) || !slices.ContainsFunc(members, isForeignMember) {
			continue
		}
		if s.sizedMembers == nil {
			s.sizedMembers = map[*RelOptInfo]*sizedAppend{}
		}
		s.sizedMembers[rel] = s.sizeAppendMembers(i, rel, so, f, ps, members)
	}
}

// memberWaits is waitsFor for the members of an appendrel.
func memberWaits(members []Node) []any {
	keys := make([]any, len(members))
	for i, m := range members {
		if scan, _ := foreignLeafOf(memberScanRoot(m)); scan != nil {
			keys[i] = waitsFor(scan)
		}
	}
	return keys
}

// sizeAppendMembers makes the relations of the members. With a foreign one among
// them they give the size of rel, the statistics of the parent do not.
func (s *searchCtx) sizeAppendMembers(i int, rel *RelOptInfo, so *SetOp, f *Filter, ps *partScheme, members []Node) *sizedAppend {
	n := len(members)
	out := &sizedAppend{rels: make([]*RelOptInfo, n), fills: make([]map[int]Expr, n), paths: make([]func() bool, n), waits: memberWaits(members)}
	foreign := slices.ContainsFunc(members, isForeignMember)
	out.ok = planStateOf(s.cat).overlapped(out.waits, func(j int) bool {
		m := members[j]
		var c *RelOptInfo
		var fill map[int]Expr
		pathlist := func() bool { return true }
		if top, isProject := m.(*Project); ps != nil && !foreign && isProject && isTableoidWrapper(top) {
			c, fill = s.appendChildRel(rel, m, f, so.Output(), s.relInfos[i], ps.parts[j])
		} else {
			c, pathlist = s.memberRel(rel, m, f, so.Output(), s.relInfos[i])
		}
		out.rels[j], out.fills[j], out.paths[j] = c, fill, pathlist
		return c != nil
	})
	if !out.ok {
		return out
	}
	tuples, rows := 0.0, 0.0
	for j, m := range members {
		rows += out.rels[j].Rows
		if tbl := memberTable(m); tbl != nil {
			tuples += float64(out.rels[j].memberTuples(m, tbl))
		}
	}
	if foreign {
		rel.Rows = rows
		s.relInfos[i].baseRows, s.relInfos[i].filteredRows = int64(tuples), int64(rows)
	}
	return out
}

// addOrderedAppendRelChildPath is generate_orderedappend_paths' plain-Append
// arm for partitions_are_ordered (allpaths.c / partbounds.c): a RANGE
// partitioned table without a default partition whose partition key leads
// the query's ordering delivers that ordering through an Append of child
// paths each sorted the same way — in bound order, or reversed (each child
// scanned backward) for a descending key. Each child contributes its
// cheapest-total path that satisfies the query pathkeys, or a Sort of its
// cheapest one if another child has the order (M0148-0001c3a10 slice 3). This is what PG's per-partition min / max
// rides: `Limit -> Append -> Index Only Scan Backward … (c = 3)`.
//
// An unrestricted appendrel (slice 6) with RANGE-ordered partitions takes only
// the Merge Append arm here: its plain Append is
// addOrderedPartitionAppendPaths' (orderedpartitionappend.go). An unrestricted
// ordered LIST table gets the plain Append here (slice 9).
func (s *searchCtx) addOrderedAppendRelChildPath(rel *RelOptInfo, so *SetOp, ps *partScheme, childRels []*RelOptInfo, fills []map[int]Expr, qk []PathKey, unrestricted bool, pinned map[string]bool) {
	if len(qk) == 0 || len(ps.keyPos) == 0 {
		return
	}
	// A leading query key pinned to a constant by the restriction orders
	// nothing (pathkey_is_redundant: its equivalence class holds a
	// constant); the partitions' order is judged on the keys after it
	// (slice 10).
	for len(qk) > 1 {
		c, ok := qk[0].Expr.(*ColumnRef)
		if !ok || !pinned[c.Name] {
			break
		}
		qk = qk[1:]
	}
	// Every query key must be a plain column of this appendrel: the child
	// rels' paths order by those columns only.
	src := appendRelLeafSource(so.Output())
	for _, pk := range qk {
		c, ok := pk.Expr.(*ColumnRef)
		if !ok {
			// An expression over this appendrel's columns: a child's
			// expression index can deliver it (M0148-0001c3a8).
			if !exprOverAppendRelSource(pk.Expr, src) {
				return
			}
			continue
		}
		if c.SourceTableIdx != src {
			return
		}
	}
	if _, ok := qk[0].Expr.(*ColumnRef); !ok {
		// partitions_are_ordered is judged on a leading column key only.
		for _, keys := range childOrderingPrefixes(childRels, qk) {
			s.addMergeAppendRelChildPaths(rel, []*SetOp{so}, childRels, fills, keys)
		}
		return
	}
	isList := strings.EqualFold(ps.parent.PartitionMethod, "LIST")
	if !rangePartitionsOrderedOn(ps, qk[0].Expr.(*ColumnRef), pinned) {
		// Not partitions_are_ordered on the leading key: the ordering is a
		// Merge Append of the children (slice 5), for every useful ordering
		// a child delivers.
		for _, keys := range childOrderingPrefixes(childRels, qk) {
			s.addMergeAppendRelChildPaths(rel, []*SetOp{so}, childRels, fills, keys)
		}
		return
	}
	// An unrestricted RANGE table's plain Append over full index scans is
	// addOrderedPartitionAppendPaths' (orderedpartitionappend.go); a LIST one
	// is filed here (slice 9, now that the appendrel's own cost is PG's).
	if unrestricted && !isList {
		return
	}
	// Without partition pathkeys every order fits the forward one.
	backward := !qk[0].SortAsc && slices.ContainsFunc(ps.keyPos, func(k int) bool { return !pinned[ps.parent.Columns[k].Name] })
	ordered, presorted := make([]*Path, len(childRels)), 0
	limit := -1.0
	if s.nrels == 1 && s.tupleFraction >= 1 {
		limit = s.tupleFraction
	}
	for j, c := range childRels {
		var best *Path
		for _, p := range c.Pathlist {
			if p == nil || p.RequiredOuter != 0 || !pathkeysContainedIn(stripPinnedPathkeys(p.Pathkeys, pinned), qk) {
				continue
			}
			if best == nil || p.DisabledNodes < best.DisabledNodes ||
				(p.DisabledNodes == best.DisabledNodes && p.Cost.Total < best.Cost.Total) {
				best = p
			}
		}
		if best != nil {
			presorted++
		} else if best = cheapestUnparameterized(c); best == nil {
			return
		} else {
			best = sortPathForBounded(best, qk, s.cp, limit) // cost_append, create_append_plan
		}
		ordered[j] = best
	}
	if presorted == 0 {
		return
	}
	ofills := append([]map[int]Expr(nil), fills...)
	if backward {
		for a, b := 0, len(ordered)-1; a < b; a, b = a+1, b-1 {
			ordered[a], ordered[b] = ordered[b], ordered[a]
			ofills[a], ofills[b] = ofills[b], ofills[a]
		}
	}
	pa := newPartitionwiseAppendPath(rel, ordered, s.cp)
	// cost_append: an ordered one starts with the sum of all startups, as a
	// LIMIT may need rows of several children.
	pa.Cost.Startup = 0
	for _, c := range ordered {
		pa.Cost.Startup += c.Cost.Startup
	}
	pa.pwParents = []*SetOp{so}
	pa.pwFills = ofills
	pa.Pathkeys = qk
	addPath(rel, pa, "appendrel-children.ordered")
}

// addNestedOrderedAppendPaths is generate_orderedappend_paths for a table with
// partitions that are partitioned too: an Append of the partitions, in the order
// of their bounds, where one with several leaves is a Merge Append of these. A
// LIMIT then reads the first partitions only.
func (s *searchCtx) addNestedOrderedAppendPaths(rel *RelOptInfo, so *SetOp, childRels []*RelOptInfo, fills []map[int]Expr, qk []PathKey, pinned map[string]bool) {
	if so.partitioned == nil {
		return
	}
	b := partitionBuilder{s: s, rel: rel, so: so, root: so.partitioned.root}
	for _, c := range childRels {
		tbl := memberTable(c.baseLeaf)
		if tbl == nil {
			return
		}
		b.leaves = append(b.leaves, tbl)
	}
	picks := []func(*RelOptInfo) *Path{func(c *RelOptInfo) *Path { return getCheapestPathForPathkeys(c.Pathlist, qk, totalCost) }}
	if f := s.tupleFraction; f > 0 {
		picks = append(picks, func(c *RelOptInfo) *Path { return getCheapestPathForPathkeys(c.Pathlist, qk, startupCost) })
	}
	for _, pick := range picks {
		p, ordered := s.orderedLevelPath(&b, b.root, childRels, fills, 0, len(childRels), qk, pinned, pick)
		if p == nil || !ordered {
			return
		}
		addPath(rel, p, "appendrel-children.nested")
	}
}

// orderedLevelPath has the rows of parent, whose leaves are those from lo to hi,
// in the order qk; ordered reports an Append in the order of the partitions. pick
// is the path of a leaf that has the order, or nil.
func (s *searchCtx) orderedLevelPath(b *partitionBuilder, parent *catalog.Table, childRels []*RelOptInfo, fills []map[int]Expr, lo, hi int,
	qk []PathKey, pinned map[string]bool, pick func(*RelOptInfo) *Path) (path *Path, ordered bool) {
	live, ends := b.children(parent, lo, hi)
	desc := describePartitions(s.cat, parent)
	ps := newPartScheme(desc, parent, live, visiblePartitions(s.cat, desc, parent))
	if ps == nil {
		return nil, false
	}
	limit := -1.0
	if s.nrels == 1 && s.tupleFraction >= 1 {
		limit = s.tupleFraction
	}
	lead, isColumn := qk[0].Expr.(*ColumnRef)
	if !isColumn || lead.SourceTableIdx != appendRelLeafSource(b.so.Output()) || !rangePartitionsOrderedOn(ps, lead, pinned) {
		if parent == b.root {
			return nil, false // addMergeAppendRelChildPaths
		}
		subs, presorted := make([]*Path, hi-lo), false
		for i, c := range childRels[lo:hi] {
			if subs[i] = pick(c); subs[i] != nil {
				presorted = true
			} else if subs[i] = cheapestUnparameterized(c); subs[i] == nil {
				return nil, false
			}
		}
		parents := []*SetOp{b.appendOf(parent)}
		if presorted {
			return s.mergeAppendRelChildPath(b.rel, parents, subs, fills[lo:hi], qk), false
		}
		whole := newPartitionwiseAppendPath(b.rel, subs, s.cp)
		whole.pwParents, whole.pwFills = parents, fills[lo:hi]
		return sortPathForBounded(whole, qk, s.cp, limit), false
	}
	subs, own := make([]*Path, len(live)), make([]map[int]Expr, len(live))
	startup := 0.0
	for i, tbl := range live {
		switch p := pick(childRels[lo]); {
		case ends[i] > lo+1:
			subs[i], _ = s.orderedLevelPath(b, tbl, childRels, fills, lo, ends[i], qk, pinned, pick)
		case p != nil:
			subs[i], own[i] = p, fills[lo]
		case cheapestUnparameterized(childRels[lo]) != nil:
			subs[i], own[i] = sortPathForBounded(cheapestUnparameterized(childRels[lo]), qk, s.cp, limit), fills[lo]
		}
		if subs[i] == nil {
			return nil, false
		}
		startup += subs[i].Cost.Startup
		lo = ends[i]
	}
	if !qk[0].SortAsc && slices.ContainsFunc(ps.keyPos, func(k int) bool { return !pinned[ps.parent.Columns[k].Name] }) {
		slices.Reverse(subs)
		slices.Reverse(own)
	}
	p := newPartitionwiseAppendPath(b.rel, subs, s.cp)
	p.Cost.Startup = startup
	p.pwParents, p.pwFills, p.Pathkeys = []*SetOp{b.appendOf(parent)}, own, qk
	return p, true
}

// rangePartitionsOrderedOn is partitions_are_ordered (partbounds.c) plus
// build_partition_pathkeys' leading-key test for the shapes goopg recognises:
// a RANGE table without a default partition, or a LIST table without
// interleaved partitions, whose (first)
// partition key column is col.
func rangePartitionsOrderedOn(ps *partScheme, col *ColumnRef, pinned map[string]bool) bool {
	if ps.exprKey {
		// partitions_are_ordered on an expression key needs the key
		// expressions matched to the query's (build_partition_pathkeys);
		// such a table's ordered plain Append is
		// addOrderedPartitionAppendPaths' and the Merge Append arm stays
		// open here. M0148-0001c3a8.
		return false
	}
	// build_partition_pathkeys drops a partition key column the restriction
	// pins to a constant (its pathkey is redundant): partitions in bound
	// order, restricted to that one value, are ordered on the next key
	// column. All key columns pinned leaves no partition pathkey, which
	// partitions_are_ordered then matches trivially (slice 10).
	k := 0
	for k < len(ps.keyPos) && pinned[ps.parent.Columns[ps.keyPos[k]].Name] {
		k++
	}
	if k < len(ps.keyPos) && col.Name != ps.parent.Columns[ps.keyPos[k]].Name {
		return false
	}
	// partitions_are_ordered: a default partition, or a LIST partition with a
	// value between two of another one, has rows for several places. ps.parts
	// is in the order of the bounds.
	last := -1
	for _, part := range ps.parts {
		i := ps.desc.Index(part.OID)
		if i <= last || i == ps.desc.Bounds.DefaultIndex || ps.desc.Bounds.Interleaved[i] {
			return false
		}
		last = i
	}
	return ps.desc.Key.Strategy != partition.Hash
}

// stripPinnedPathkeys drops the leading pathkeys on constant-pinned columns
// (pathkey_is_redundant): an index on (b, a) under `b = true` delivers the
// ordering a.
func stripPinnedPathkeys(keys []PathKey, pinned map[string]bool) []PathKey {
	for len(keys) > 0 {
		c, ok := keys[0].Expr.(*ColumnRef)
		if !ok || !pinned[c.Name] {
			break
		}
		keys = keys[1:]
	}
	return keys
}

// constPinnedColumns is the set of (lower-cased) column names the restriction
// pins to a single constant — `col = const` and match_boolean_index_clause's
// bare boolean column / NOT col / IS TRUE / IS FALSE — the columns whose
// equivalence class holds a constant (M0148-0001c3a10 slice 10).
func constPinnedColumns(restriction Expr) map[string]bool {
	if restriction == nil {
		return nil
	}
	out := map[string]bool{}
	for _, conj := range flattenExprAnd(restriction) {
		if name, _, ok := booleanIndexQual(conj); ok {
			out[name] = true
			continue
		}
		bin, ok := conj.(*BinaryOp)
		if !ok || bin.Op != parser.OpEq {
			continue
		}
		cr, val, _, ok := normalizeColumnIndexKey(bin.Left, bin.Right)
		if ok && cr.Name != "" && isLevelConstant(val) && !castColumn(bin.Left, bin.Right) {
			out[cr.Name] = true
		}
	}
	return out
}

// addMergeAppendRelChildPaths is generate_orderedappend_paths' Merge Append
// arm (allpaths.c) for the query ordering qk over a partitioned table's child
// rels when the partitions are not ordered on it (a default partition, LIST,
// a non-leading partition key). Per child it takes the cheapest-startup and
// cheapest-total paths delivering qk — or, when the child has none, its
// cheapest-total path, sorted (create_merge_append_path) — and under a LIMIT
// the cheapest fractional one too; it files the startup Merge Append, the
// total one when they differ, and the fractional one. As all_child_pathkeys
// only proposes orderings some child delivers, it declines when no child
// does. M0148-0001c3a10 slice 5.
func (s *searchCtx) addMergeAppendRelChildPaths(rel *RelOptInfo, parents []*SetOp, childRels []*RelOptInfo, fills []map[int]Expr, qk []PathKey) {
	n := len(childRels)
	startup, total := make([]*Path, n), make([]*Path, n)
	var fractional []*Path
	if s.tupleFraction > 0 {
		fractional = make([]*Path, n)
	}
	anyOrdered, neq := false, false
	for j, c := range childRels {
		st := getCheapestPathForPathkeys(c.Pathlist, qk, startupCost)
		tt := getCheapestPathForPathkeys(c.Pathlist, qk, totalCost)
		if st == nil || tt == nil {
			st = cheapestUnparameterized(c)
			tt = st
		} else {
			anyOrdered = true
		}
		if st == nil {
			return
		}
		if fractional != nil {
			f := s.tupleFraction
			if f >= 1 && tt.Rows > 0 {
				f /= tt.Rows
			}
			fr := cheapestFractionalPathForPathkeys(c.Pathlist, qk, f)
			if fr == nil {
				fr = tt
			}
			fractional[j] = fr
		}
		if st != tt {
			neq = true
		}
		startup[j], total[j] = st, tt
	}
	if !anyOrdered {
		return
	}
	addPath(rel, s.mergeAppendRelChildPath(rel, parents, startup, fills, qk), "appendrel-children.merge")
	if neq {
		addPath(rel, s.mergeAppendRelChildPath(rel, parents, total, fills, qk), "appendrel-children.merge")
	}
	if fractional != nil {
		addPath(rel, s.mergeAppendRelChildPath(rel, parents, fractional, fills, qk), "appendrel-children.merge")
	}
}

// mergeAppendRelChildPath is create_merge_append_path over subs: a child not
// already in qk order gets a Sort, bounded by the query's LIMIT as the rel is
// the whole query (pathnode->limit_tuples), and cost_merge_append prices the
// merge over the children's startup and total costs.
func (s *searchCtx) mergeAppendRelChildPath(rel *RelOptInfo, parents []*SetOp, subs []*Path, fills []map[int]Expr, qk []PathKey) *Path {
	subs, fills = flattenAppends(subs, fills)
	limit := -1.0
	if s.nrels == 1 && s.tupleFraction >= 1 {
		limit = s.tupleFraction
	}
	children := make([]*Path, len(subs))
	var st, tt, rows float64
	disabled := 0
	for j, p := range subs {
		if !pathkeysContainedInRel(p.Rel, p.Pathkeys, qk) {
			p = sortPathForBounded(p, qk, s.cp, limit)
		}
		children[j] = p
		st += p.Cost.Startup
		tt += p.Cost.Total
		rows += p.Rows
		disabled += p.DisabledNodes
	}
	pa := newPartitionwiseAppendPath(rel, children, s.cp)
	pa.Cost = mergeAppendCost(s.cp, len(children), rows, st, tt)
	pa.DisabledNodes = disabled
	pa.Pathkeys = qk
	pa.pwMerge = true
	pa.pwParents = parents
	pa.pwFills = append([]map[int]Expr(nil), fills...)
	return pa
}

// childOrderings is all_child_pathkeys. In a join these are the orders of the
// members' paths, which only have keys that a merge join or the query can use.
func (s *searchCtx) childOrderings(rel *RelOptInfo, childRels []*RelOptInfo) [][]PathKey {
	if s.nrels == 1 {
		return childOrderingPrefixes(childRels, s.queryPathkeys)
	}
	var out [][]PathKey
	for _, c := range childRels {
		for _, p := range c.Pathlist {
			if p == nil || p.RequiredOuter != 0 || len(p.Pathkeys) == 0 {
				continue
			}
			keys := rel.usefulKeys.readAbove(p.Pathkeys)
			if !slices.ContainsFunc(out, func(o []PathKey) bool { return len(o) == len(keys) && pathkeysContainedIn(keys, o) }) {
				out = append(out, keys)
			}
		}
	}
	return out
}

// childOrderingPrefixes is all_child_pathkeys (add_paths_to_append_rel,
// allpaths.c) cut to what the one-relation query can use: each distinct
// leading part of qk some child's unparameterised path delivers. A Merge
// Append on a strict prefix leaves the rest of the ORDER BY to an Incremental
// Sort above it (PG's `Presorted Key: pm.a` over `Merge Append`).
func childOrderingPrefixes(childRels []*RelOptInfo, qk []PathKey) [][]PathKey {
	seen := make([]bool, len(qk)+1)
	for _, c := range childRels {
		for _, p := range c.Pathlist {
			if p == nil || p.RequiredOuter != 0 {
				continue
			}
			n := 0
			for n < len(p.Pathkeys) && n < len(qk) && pathKeyEqual(p.Pathkeys[n], qk[n]) {
				n++
			}
			seen[n] = true
		}
	}
	var out [][]PathKey
	for n := len(qk); n > 0; n-- {
		if seen[n] {
			out = append(out, qk[:n])
		}
	}
	return out
}

// cheapestFractionalPathForPathkeys is
// get_cheapest_fractional_path_for_pathkeys (pathkeys.c): the unparameterised
// path delivering keys that is cheapest to fetch fraction of its rows from.
func cheapestFractionalPathForPathkeys(paths []*Path, keys []PathKey, fraction float64) *Path {
	var best *Path
	for _, p := range paths {
		if p == nil || p.RequiredOuter != 0 {
			continue
		}
		if best != nil && compareFractionalPathCosts(best, p, fraction) <= 0 {
			continue
		}
		if pathkeysContainedInRel(p.Rel, p.Pathkeys, keys) {
			best = p
		}
	}
	return best
}

// appendRelLeafSource is the binding id an appendrel's output columns carry.
func appendRelLeafSource(out Schema) int16 {
	for _, c := range out {
		if c.SourceTableIdx != 0 {
			return c.SourceTableIdx
		}
	}
	return 0
}

// baseRelIndex2 is the search position of the base rel with relids.
func (s *searchCtx) baseRelIndex2(relids RelSet) (int, bool) {
	if bits.OnesCount32(uint32(relids)) != 1 {
		return 0, false
	}
	i := bits.TrailingZeros32(uint32(relids))
	return i, i < len(s.relInfos)
}

// isTableoidWrapper reports whether p is wrapWithTableoid's Project: its
// child's columns in order, then one constant. The child is the scan itself.
func isTableoidWrapper(p *Project) bool {
	if _, remap := p.Child.(*Project); remap {
		return false
	}
	in := p.Child.Output()
	if len(p.Targets) != len(in)+1 {
		return false
	}
	for i := range in {
		cr, ok := p.Targets[i].(*ColumnRef)
		if !ok || cr.Index != i {
			return false
		}
	}
	_, ok := p.Targets[len(in)].(*IntegerConst)
	return ok
}

// memberScanRoot peels an appendrel member's projections (the tableoid
// wrapper and a column remap) down to its `[Filter →] scan`.
func memberScanRoot(n Node) Node {
	for {
		p, ok := n.(*Project)
		if !ok {
			return n
		}
		n = p.Child
	}
}

// memberLocalFilter is the restriction a member scan carries (the parent's
// WHERE quals moved onto it, appendrel_pushdown.go).
func memberLocalFilter(n Node) Expr {
	if f, ok := memberScanRoot(n).(*Filter); ok {
		return f.Predicate
	}
	return nil
}

// cheapestUnparameterized is the cheapest-total path of rel that needs no
// outer parameter.
func cheapestUnparameterized(rel *RelOptInfo) *Path {
	var best *Path
	for _, p := range rel.Pathlist {
		if p == nil || p.RequiredOuter != 0 {
			continue
		}
		if best == nil || p.DisabledNodes < best.DisabledNodes ||
			(p.DisabledNodes == best.DisabledNodes && p.Cost.Total < best.Cost.Total) {
			best = p
		}
	}
	return best
}

// flattenAppends is accumulate_append_subpath: the Append or Merge Append of a
// partition that is partitioned itself gives way to its children.
func flattenAppends(subs []*Path, fills []map[int]Expr) ([]*Path, []map[int]Expr) {
	if !slices.ContainsFunc(subs, func(p *Path) bool { return p.Kind == PathPartitionwiseAppend }) {
		return subs, fills
	}
	var out []*Path
	var outFills []map[int]Expr
	fillOf := func(list []map[int]Expr, i int) map[int]Expr {
		if i < len(list) {
			return list[i]
		}
		return nil
	}
	for i, p := range subs {
		if p.Kind != PathPartitionwiseAppend {
			out, outFills = append(out, p), append(outFills, fillOf(fills, i))
			continue
		}
		for j, c := range p.Children {
			fill := fillOf(p.pwFills, j)
			if above := fillOf(fills, i); len(above) > 0 {
				both := maps.Clone(above)
				maps.Copy(both, fill)
				fill = both
			}
			out, outFills = append(out, c), append(outFills, fill)
		}
	}
	return out, outFills
}

// newPartitionwiseAppendPath is create_append_path over the child joins,
// costed as cost_append's unordered arm (costsize.c): the first child's
// startup, the sum of the children's totals and rows, plus cpu_tuple_cost *
// APPEND_CPU_COST_MULTIPLIER per row.
func newPartitionwiseAppendPath(joinrel *RelOptInfo, children []*Path, cp costParams) *Path {
	p := &Path{Kind: PathPartitionwiseAppend, Rel: joinrel, Children: children}
	var rows, total float64
	disabled := 0
	for i, c := range children {
		if i == 0 {
			p.Cost.Startup = c.Cost.Startup
		}
		total += c.Cost.Total
		rows += c.Rows
		disabled += c.DisabledNodes
	}
	p.Rows = rows
	p.Cost.Total = total
	if len(children) > 1 { // a single one stands alone, see create_append_path
		p.Cost.Total += cp.cpuTupleCost * appendCPUCostMultiplier * rows
	}
	p.DisabledNodes = disabled
	if joinrel != nil {
		joinrel.joinNarrow.applyTo(p)
	}
	return p
}

// reorderToLayout makes a child join emit want's column order. Each child
// join elects its own inner and outer, and a join emits outer++inner, so two
// children can emit the same columns in different orders; an Append needs
// one row shape. PG builds every child join's target list in the parent's
// order (build_child_join_rel / adjust_appendrel_attrs); goopg projects a
// child whose layout differs. A layout that is not a permutation of want
// cannot happen for one relset (same relids, same needed columns); it is
// returned unchanged.
func reorderToLayout(n Node, have, want outputLayout, fill map[int]Expr, fillSchema map[int]SchemaColumn) Node {
	if len(have) == len(want) && len(fill) == 0 {
		same := true
		for i := range have {
			if have[i] != want[i] {
				same = false
				break
			}
		}
		if same {
			return n
		}
	}
	at := have.bindingIndex()
	out := n.Output()
	targets := make([]Expr, len(want))
	schema := make(Schema, len(want))
	for j, coord := range want {
		if i, ok := at[coord]; ok && i < len(out) {
			col := out[i]
			targets[j] = &ColumnRef{Index: i, Name: col.Name, Type: col.Type, SourceTableIdx: col.SourceTableIdx}
			schema[j] = col
			continue
		}
		e, ok := fill[coord]
		sc, sok := fillSchema[coord]
		if !ok || !sok {
			// Cannot happen for one relset (same relids, same columns):
			// the plan would be malformed, so fail loudly.
			panic("partitionwise join: child join lacks a column of the parent join's layout")
		}
		targets[j] = e
		schema[j] = sc
	}
	return &Project{Child: n, Targets: targets, schema: schema}
}

// appendRelLeaf is a rel's partitioned appendrel and the restriction Filter
// above it, if any.
func appendRelLeaf(rel *RelOptInfo) (*SetOp, *Filter) {
	if rel == nil {
		return nil, nil
	}
	return appendRelLeafNode(rel.baseLeaf)
}

// appendRelLeafNode is appendRelLeaf over a leaf node.
func appendRelLeafNode(n Node) (*SetOp, *Filter) {
	var f *Filter
	if x, ok := n.(*Filter); ok {
		f, n = x, x.Child
	}
	so, _ := n.(*SetOp)
	return so, f
}

// cloneMemberChain copies a member's Project chain (the nodes a pushed
// restriction rewires), sharing the scan below it.
func cloneMemberChain(n Node) Node {
	p, ok := n.(*Project)
	if !ok {
		return n
	}
	cp := *p
	cp.Child = cloneMemberChain(p.Child)
	return &cp
}

// pwFillSchema is the output column for each filled (tableoid) coordinate,
// taken from the parent appendrels' own schemas.
func (p *Path) pwFillSchema() map[int]SchemaColumn {
	out := map[int]SchemaColumn{}
	if p.Rel == nil {
		return out
	}
	members := p.Rel.baseMembers()
	for _, rel := range members {
		so, _ := appendRelLeaf(rel)
		if so == nil && len(members) == 1 && len(p.pwParents) == 1 {
			so = p.pwParents[0] // a partition of which one partition remains
		}
		if so == nil {
			continue
		}
		pout := so.Output()
		for j, c := range pout {
			out[rel.baseOffset+j] = c
		}
	}
	return out
}

// addChildIndexOnlyPaths is addIndexOnlyPaths' per-rel body for a partition
// child rel (M0148-0001c3a10 slice 3).
func (s *searchCtx) addChildIndexOnlyPaths(rel *RelOptInfo, tbl *catalog.Table, colExprs map[string]Expr, relPages int64, relTuples, totalPages float64) {
	bare := scanLeafIsBare(rel.baseLeaf)
	var conjuncts []Expr
	if !bare {
		conjuncts = extractFilterConjuncts(rel.baseLeaf)
		if len(conjuncts) == 0 {
			return
		}
	}
	needed := s.childNeededColumns(rel, tbl)
	if needed == nil {
		return
	}
	for _, idx := range plannerIndexes(s.cat, tbl) {
		if !idx.HasStorage() {
			continue
		}
		var clauses []indexPathClause
		if !bare {
			var ok bool
			clauses, ok = s.indexOnlyLeafClauses(s.cat, rel, tbl, idx, needed, conjuncts)
			if !ok {
				continue
			}
		} else if idx.HasPredicate || !indexUnboundKeysNotNull(tbl, idx, 0) {
			continue
		}
		s.addOneIndexOnlyPath(s.cat, rel, tbl, idx, needed, clauses, colExprs, relPages, relTuples, totalPages)
	}
}

// exprOverAppendRelSource reports whether e is a deterministic expression
// reading only columns of the appendrel at src.
func exprOverAppendRelSource(e Expr, src int16) bool {
	if !orderPreservingExpr(e) {
		return false
	}
	ok, anyCol := true, false
	visitColumnRefNodes(e, func(c *ColumnRef) {
		anyCol = true
		if c.SourceTableIdx != src {
			ok = false
		}
	}, func() { ok = false })
	return ok && anyCol
}
