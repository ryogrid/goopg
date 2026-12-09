package optimizer

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// M0148-0001c3a5 (a): generate_orderedappend_paths' partitions_are_ordered
// arm (allpaths.c) for the ORDERED upper rel. A range-partitioned table whose
// partitions are in bound order (no default partition) delivers its
// partition key's order through a PLAIN Append of per-partition ordered
// scans — no Merge Append, no Sort — when the ORDER BY leads with the
// partition key (build_partition_pathkeys) and every partition has an index
// supplying the whole ORDER BY. A descending ORDER BY reverses the partition
// order and scans each index backward.
//
// The appendrel reaches the upper stage as goopg's inheritance SetOp chain
// whose members are Project → SeqScan leaves (planScanRangeVar); this arm
// rebuilds the chain with each member's SeqScan replaced by an Index (Only)
// Scan over the member index, re-sequenced in bound order, and files it on
// the ORDERED rel for create_ordered_paths to weigh against Sort + Append.

// orderedPartitionAppendProducer labels the path in traces.
const orderedPartitionAppendProducer = "ordered.partition-append"

// partitionMember is one appendrel member: its root (the Project chain) and
// the SeqScan leaf the chain ends at.
type partitionMember struct {
	root Node
	scan *SeqScan
}

// addOrderedPartitionAppendPaths files the ordered plain Append over a range
// partitioned appendrel when its partitions deliver sortPathkeys.
func addOrderedPartitionAppendPaths(ordered *RelOptInfo, input Node, sortPathkeys []PathKey, cp costParams, cat catalog.Catalog) {
	if ordered == nil || input == nil || len(sortPathkeys) == 0 || cat == nil {
		return
	}
	// The input is the SetOp itself, or a column-only Project above it.
	var top *Project
	head, ok := input.(*SetOp)
	if !ok {
		pr, isPr := input.(*Project)
		if !isPr {
			return
		}
		h, isSet := pr.Child.(*SetOp)
		if !isSet {
			return
		}
		top, head = pr, h
	}
	if !isInheritanceAppendRel(head) {
		return
	}
	membersRoots := unionAllMembers(head)
	if len(membersRoots) < 2 {
		return
	}
	members := make([]partitionMember, 0, len(membersRoots))
	for _, m := range membersRoots {
		sc := memberSeqScan(m)
		if sc == nil || sc.Table == nil {
			return
		}
		members = append(members, partitionMember{root: m, scan: sc})
	}
	// The queried (root) table is every leaf's topmost partitioned ancestor.
	// A sub-partitioned member whose partitions are ordered trivially — one
	// leaf — is flattened into the root's ordered Append, as
	// accumulate_append_subpath pulls an ordered child Append's subpaths up
	// (M0148-0001c3a8c). Each leaf is ordered by its top-level partition's
	// bound in the root. A sub-partitioned member with more than one leaf
	// would need its own Merge Append under the Append: not taken.
	leaves := make([]*catalog.Table, len(members))
	for i, m := range members {
		leaves[i] = m.scan.Table
	}
	parent := partitionCommonAncestor(cat, leaves)
	if parent == nil || !strings.EqualFold(parent.PartitionMethod, "RANGE") || len(parent.PartitionKey) == 0 {
		return
	}
	tops := make([]*catalog.Table, len(members))
	perTop := map[uint32]int{}
	for i, m := range members {
		t := topPartitionOf(cat, m.scan.Table, parent.OID)
		if t == nil {
			return
		}
		tops[i] = t
		perTop[t.OID]++
	}
	// A sub-partitioned member with several leaves gets a Merge Append of
	// their ordered scans in its place (slice 2): accumulate_append_subpath
	// keeps a child MergeAppend as one subpath of the ordered Append.

	// ORDER BY keys as expressions over the SetOp's output (through a top
	// Project, adjust_appendrel_attrs' direction).
	headOut := head.Output()
	keys := make([]Expr, len(sortPathkeys))
	for i, pk := range sortPathkeys {
		e := pk.Expr
		if top != nil {
			te, ok := substituteProjectTargets(e, top.Targets)
			if !ok {
				return
			}
			e = te
		}
		if !exprOverSchema(e, len(headOut)) {
			return
		}
		keys[i] = e
	}
	// One direction for every key: ASC NULLS LAST is the partitions' and a
	// default btree index's forward order; DESC NULLS FIRST is backward.
	backward := !sortPathkeys[0].SortAsc
	for _, pk := range sortPathkeys {
		if pk.SortAsc == backward || pk.NullsFirst != backward {
			return
		}
	}

	// Per member: each key over the member's own columns, and an index
	// supplying them in order.
	type memberPlan struct {
		member partitionMember
		idx    *catalog.Index
		top    *catalog.Table
	}
	plans := make([]memberPlan, 0, len(members))
	for mi, m := range members {
		mkeys := make([]Expr, len(keys))
		for i, k := range keys {
			mk, ok := memberKeyExpr(m.root, k)
			if !ok {
				return
			}
			mkeys[i] = mk
		}
		// build_partition_pathkeys: the ORDER BY must lead with the partition
		// key (a prefix either way round).
		for i := 0; i < len(mkeys) && i < len(parent.PartitionKey); i++ {
			var pe *parser.Expr
			if i < len(parent.PartitionKeyExprs) && parent.PartitionKeyExprs[i] != nil {
				pe = &parent.PartitionKeyExprs[i]
			}
			if !keyMatchesTableColumn(cat, m.scan.Table, mkeys[i], parent.PartitionKey[i], pe) {
				return
			}
		}
		idx := orderedMemberIndex(cat, m.scan.Table, mkeys)
		if idx == nil {
			return
		}
		plans = append(plans, memberPlan{member: m, idx: idx, top: tops[mi]})
	}

	// partitions_are_ordered: RANGE with no default partition; the
	// top-level partitions in lower-bound order. A sub-partitioned member's
	// leaves stay together, in PartitionDesc order, under its Merge Append.
	var groups [][]int
	groupOf := map[uint32]int{}
	for i, mp := range plans {
		gi, seen := groupOf[mp.top.OID]
		if !seen {
			gi = len(groups)
			groupOf[mp.top.OID] = gi
			groups = append(groups, nil)
		}
		groups[gi] = append(groups[gi], i)
	}
	bounds := make([][]int64, len(groups))
	for gi, g := range groups {
		b, ok := rangeLowerBound(plans[g[0]].top, len(parent.PartitionKey))
		if !ok {
			return
		}
		bounds[gi] = b
	}
	order := make([]int, len(groups))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return compareBoundTuples(bounds[order[a]], bounds[order[b]]) < 0 })
	if backward {
		for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
			order[i], order[j] = order[j], order[i]
		}
	}

	// Build each member's ordered scan and cost the Append.
	totalPages := 0.0
	for _, mp := range plans {
		totalPages += float64(baseRelPages(mp.member.scan.Table, minmaxRelTuples(cat, mp.member.scan.Table)))
	}
	mergeKeys := make([]SortKey, len(keys))
	for i, k := range keys {
		mergeKeys[i] = SortKey{Expr: k, Desc: !sortPathkeys[i].SortAsc, NullsFirst: sortPathkeys[i].NullsFirst}
	}
	newRoots := make([]Node, 0, len(groups))
	var startup, total, rows float64
	for _, gi := range order {
		var gStartup, gTotal, gRows float64
		var gRoots []Node
		for _, pi := range groups[gi] {
			mp := plans[pi]
			scan := orderedMemberScan(cat, cp, mp.member.scan, mp.idx, backward, totalPages)
			pc, _ := scan.(PlanCostCarrier).PlanCostInfo()
			gStartup += pc.StartupCost
			gTotal += pc.TotalCost
			gRows += pc.PlanRows
			gRoots = append(gRoots, replaceMemberLeaf(mp.member.root, scan))
		}
		if len(gRoots) == 1 {
			startup += gStartup
			total += gTotal
			rows += gRows
			newRoots = append(newRoots, gRoots[0])
			continue
		}
		// The sub-partitioned member's Merge Append (create_merge_append_path,
		// cost_merge_append): a left-deep chain of merge links over its
		// leaves, in PartitionDesc order.
		var merge Node = gRoots[0]
		for _, r := range gRoots[1:] {
			merge = &SetOp{pos: head.pos, Left: merge, Right: r, Op: parser.SetOpUnion, All: true, MergeKeys: mergeKeys}
		}
		// The merge stands for the intermediate partition's own RTE
		// (its apprelids), so EXPLAIN names it before its leaves.
		if top := merge.(*SetOp); head.subpartRTIDs != nil {
			if rt, ok := head.subpartRTIDs[plans[groups[gi][0]].top.OID]; ok {
				top.RTID = rt
				top.AppendRelName = head.AppendRelName
				top.SubpartitionMerge = true
			}
		}
		mc := mergeAppendCost(cp, len(gRoots), gRows, gStartup, gTotal)
		startup += mc.Startup
		total += mc.Total
		rows += gRows
		newRoots = append(newRoots, merge)
	}
	total += cp.cpuTupleCost * appendCPUCostMultiplier * rows

	chain := rebuildUnionAllChain(head, newRoots)
	var node Node = chain
	if top != nil {
		cpTop := *top
		cpTop.Child = chain
		node = &cpTop
	}
	p := newPrebuiltPath(ordered, node)
	p.Rows = rows
	p.Cost = Cost{Startup: startup, Total: total}
	p.Pathkeys = sortPathkeys
	addPath(ordered, p, orderedPartitionAppendProducer)
}

// memberSeqScan is the SeqScan an appendrel member's Project chain ends at,
// or nil (a member with a Filter or any other node is not taken).
func memberSeqScan(n Node) *SeqScan {
	for depth := 0; depth < 8 && n != nil; depth++ {
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *SeqScan:
			return x
		default:
			return nil
		}
	}
	return nil
}

// exprOverSchema reports whether every column e references lies within an
// n-column input and e reaches no outer scope or subplan.
func exprOverSchema(e Expr, n int) bool {
	bad := false
	if !walkExprRefs(e, scopeVeto, exprVisitor{Visit: func(x Expr) bool {
		switch r := x.(type) {
		case *OuterColumnRef:
			bad = true
		case *ColumnRef:
			if r.Index < 0 || r.Index >= n {
				bad = true
			}
		}
		return true
	}}) {
		return false
	}
	return !bad
}

// memberKeyExpr rewrites e, over a member's output, into an expression over
// the SeqScan the member's Project chain ends at; false when it cannot.
func memberKeyExpr(n Node, e Expr) (Expr, bool) {
	for depth := 0; depth < 8 && n != nil; depth++ {
		switch x := n.(type) {
		case *Project:
			te, ok := substituteProjectTargets(e, x.Targets)
			if !ok {
				return nil, false
			}
			e, n = te, x.Child
		case *SeqScan:
			if !exprOverSchema(e, len(x.Output())) {
				return nil, false
			}
			return e, true
		default:
			return nil, false
		}
	}
	return nil, false
}

// keyMatchesTableColumn reports whether key (over tbl's columns) is the
// plain column name, or — when expr is non-nil — that expression resolved
// against tbl.
func keyMatchesTableColumn(cat catalog.Catalog, tbl *catalog.Table, key Expr, name string, expr *parser.Expr) bool {
	if expr == nil || *expr == nil {
		if name == "" {
			return false
		}
		cr, ok := key.(*ColumnRef)
		if !ok {
			return false
		}
		for i, c := range tbl.Columns {
			if strings.EqualFold(c.Name, name) {
				return cr.Index == i
			}
		}
		return false
	}
	rc := singleBindingContext(tbl, "", DefaultPlannerSettings())
	rc.cat = cat
	resolved, err := resolveExpr(*expr, rc)
	if err != nil || resolved == nil {
		return false
	}
	return exprEqual(key, resolved)
}

// replaceMemberLeaf copies a member's Project chain over a new leaf.
func replaceMemberLeaf(n Node, leaf Node) Node {
	if pr, ok := n.(*Project); ok {
		cp := *pr
		cp.Child = replaceMemberLeaf(pr.Child, leaf)
		return &cp
	}
	return leaf
}

// rebuildUnionAllChain is head's left-deep UNION ALL chain over members in
// the given order: each link a copy of the original link at that depth (so
// the appendrel's RTID / name stay on the top), costs cleared.
func rebuildUnionAllChain(head *SetOp, members []Node) *SetOp {
	var links []*SetOp
	for x := head; x != nil; {
		links = append(links, x)
		l, ok := x.Left.(*SetOp)
		if !ok || !unionAllAppendLink(l) {
			break
		}
		x = l
	}
	// links[0] is the top; links[len-1] joins the first two members.
	var chain Node = members[0]
	for i := 1; i < len(members); i++ {
		// The top link (links[0], which carries the appendrel's RTID and
		// name) always tops the rebuilt chain, also when it has fewer
		// members than the original (a sub-partitioned member's leaves
		// merged into one, M0148-0001c3a8c).
		src := links[len(members)-1-i]
		cp := *src
		cp.PlanCost = PlanCost{}
		cp.InitPlanCharge = InitPlanCharge{}
		cp.Left, cp.Right = chain, members[i]
		chain = &cp
	}
	return chain.(*SetOp)
}

// partitionParentOf is the partitioned parent of a partition child.
func partitionParentOf(cat catalog.Catalog, child *catalog.Table) *catalog.Table {
	if child == nil || child.PartitionParentOID == 0 {
		return nil
	}
	type byOID interface {
		LookupTableByOID(oid uint32, dbOid ...uint32) (*catalog.Table, bool)
	}
	lk, ok := cat.(byOID)
	for depth := 0; !ok && depth < 4; depth++ {
		w, isW := cat.(interface{ Unwrap() catalog.Catalog })
		if !isW {
			break
		}
		cat = w.Unwrap()
		lk, ok = cat.(byOID)
	}
	if !ok {
		return nil
	}
	t, ok := lk.LookupTableByOID(child.PartitionParentOID)
	if !ok {
		return nil
	}
	return t
}

// partitionCommonAncestor is the lowest partitioned table every leaf is a
// partition (or sub-partition) of: the appendrel's own table, whatever its
// level in a deeper hierarchy. nil when there is none.
func partitionCommonAncestor(cat catalog.Catalog, leaves []*catalog.Table) *catalog.Table {
	if len(leaves) == 0 {
		return nil
	}
	for cand := partitionParentOf(cat, leaves[0]); cand != nil; cand = partitionParentOf(cat, cand) {
		all := true
		for _, l := range leaves[1:] {
			if topPartitionOf(cat, l, cand.OID) == nil {
				all = false
				break
			}
		}
		if all {
			return cand
		}
	}
	return nil
}

// topPartitionOf is leaf's ancestor (or leaf itself) that is a direct
// partition of rootOID; nil when leaf is not under it.
func topPartitionOf(cat catalog.Catalog, leaf *catalog.Table, rootOID uint32) *catalog.Table {
	for t := leaf; t != nil; {
		if t.PartitionParentOID == rootOID {
			return t
		}
		if t.PartitionParentOID == 0 {
			return nil
		}
		t = partitionParentOf(cat, t)
	}
	return nil
}

// orderedMemberIndex is a plain ascending btree index on tbl whose leading
// columns (or expression columns) are keys, in order; nil when there is none.
func orderedMemberIndex(cat catalog.Catalog, tbl *catalog.Table, keys []Expr) *catalog.Index {
	for _, ix := range plannerIndexes(cat, tbl) {
		if !ix.HasStorage() || ix.HasPredicate || !isBTreeIndex(ix) || ix.DeclaredHash || len(ix.Columns) < len(keys) {
			continue
		}
		ok := true
		for i, k := range keys {
			var ce *parser.Expr
			if ix.Columns[i] == "" {
				if i >= len(ix.ColExprs) || ix.ColExprs[i] == nil {
					ok = false
					break
				}
				ce = ix.ColExprs[i]
			}
			if !keyMatchesTableColumn(cat, tbl, k, ix.Columns[i], ce) ||
				(i < len(ix.ColDescending) && ix.ColDescending[i]) || (i < len(ix.ColNullsFirst) && ix.ColNullsFirst[i]) {
				ok = false
				break
			}
		}
		if ok && indexUnboundKeysNotNull(tbl, ix, 0) {
			return ix
		}
	}
	return nil
}

// rangeLowerBound is a range partition's lower bound tuple over the first n
// key columns, integer-valued; MINVALUE sorts first. false for a default or
// list partition, or a non-integer bound.
func rangeLowerBound(tbl *catalog.Table, n int) ([]int64, bool) {
	// A sub-partitioned partition carries its own bound beside its
	// children's (ownPartitionBound, M0148-0001c3a8c).
	b, ok := ownPartitionBound(tbl)
	if !ok {
		return nil, false
	}
	if b.IsDefault || b.IsHash || len(b.InValues) > 0 || len(b.FromValues) < n {
		return nil, false
	}
	out := make([]int64, n)
	for i := 0; i < n; i++ {
		switch {
		case i < len(b.FromUnbounded) && b.FromUnbounded[i] && !(i < len(b.FromUnboundMax) && b.FromUnboundMax[i]):
			out[i] = math.MinInt64
		case i < len(b.FromUnbounded) && b.FromUnbounded[i]:
			out[i] = math.MaxInt64
		default:
			v, err := strconv.ParseInt(strings.TrimSpace(b.FromValues[i]), 10, 64)
			if err != nil {
				return nil, false
			}
			out[i] = v
		}
	}
	return out, true
}

// compareBoundTuples orders two lower-bound tuples lexicographically.
func compareBoundTuples(a, b []int64) int {
	for i := range a {
		switch {
		case a[i] < b[i]:
			return -1
		case a[i] > b[i]:
			return 1
		}
	}
	return 0
}

// orderedMemberScan is a member's full ordered scan over idx: an Index Only
// Scan when idx covers every column of the table (the SeqScan's schema, so
// the member's Projects keep their positions), else an Index Scan; costed by
// cost_index over the whole index.
func orderedMemberScan(cat catalog.Catalog, cp costParams, seq *SeqScan, idx *catalog.Index, backward bool, totalPages float64) Node {
	tbl := seq.Table
	relTuples := minmaxRelTuples(cat, tbl)
	relPages := baseRelPages(tbl, relTuples)
	indexPages, indexTuples, treeHeight := estimateIndexGeometry(cat, idx, tbl, relTuples)
	covers := true
	for _, ic := range idx.Columns {
		if ic == "" {
			covers = false // an expression column: the heap supplies the row
		}
	}
	for _, c := range tbl.Columns {
		if !covers {
			break
		}
		found := false
		for _, ic := range idx.Columns {
			if strings.EqualFold(ic, c.Name) {
				found = true
				break
			}
		}
		if !found {
			covers = false
			break
		}
	}
	in := indexScanInputs{
		relPages:        relPages,
		relTuples:       relTuples,
		indexPages:      indexPages,
		indexTuples:     indexTuples,
		treeHeight:      treeHeight,
		selectivity:     1,
		correlation:     indexCorrelationFor(idx, leadingKeyStats(idx, tbl)),
		totalTablePages: totalPages,
		loopCount:       1,
		indexOnly:       covers,
	}
	if covers {
		in.allVisFrac = relAllVisibleFraction(cat, tbl, relPages)
	}
	c := costIndexScan(cp, in)
	rows := math.Max(math.RoundToEven(relTuples), 1)
	if covers {
		ios := &IndexOnlyScan{
			pos:                   seq.pos,
			Table:                 tbl,
			Alias:                 seq.Alias,
			RTID:                  seq.RTID,
			Index:                 idx,
			Covered:               append([]catalog.Column(nil), tbl.Columns...),
			Backward:              backward,
			schema:                seq.schema,
			PrivilegeCheckRole:    seq.PrivilegeCheckRole,
			PrivilegeCheckRoleSet: seq.PrivilegeCheckRoleSet,
		}
		ios.setPlanCost(PlanCost{StartupCost: c.Startup, TotalCost: c.Total, PlanRows: rows, PlanWidth: TupleWidth(ios.Output())})
		return ios
	}
	is := &IndexScan{
		pos:                   seq.pos,
		Table:                 tbl,
		Alias:                 seq.Alias,
		RTID:                  seq.RTID,
		Index:                 idx,
		Backward:              backward,
		schema:                seq.schema,
		PrivilegeCheckRole:    seq.PrivilegeCheckRole,
		PrivilegeCheckRoleSet: seq.PrivilegeCheckRoleSet,
	}
	is.setPlanCost(PlanCost{StartupCost: c.Startup, TotalCost: c.Total, PlanRows: rows, PlanWidth: TupleWidth(is.Output())})
	return is
}

