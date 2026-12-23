package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/partition"
)

// Partition scheme of an appendrel (M0148-0001c3a9 slice 2).
//
// PG's RelOptInfo for a partitioned table carries part_scheme (strategy,
// key count, key types / opfamilies / collations), boundinfo, nparts,
// part_rels and partexprs (set_baserel_partition_key_exprs,
// optimizer/util/plancat.c set_relation_partition_info). Partitionwise join
// (try_partitionwise_join, joinrels.c) reads them to decide whether two
// rels can be joined partition by partition:
//
//   - build_joinrel_partition_info requires both sides to share one
//     PartitionScheme (find_partition_scheme interns schemes by strategy,
//     partnatts, partopfamily, partopcintype, partcollation), and
//     have_partkey_equi_join to find an equi-join clause on every key
//     column (match_expr_to_partition_keys);
//   - try_partitionwise_join then requires the two rels' bounds to be equal
//     (partition_bounds_equal) — or mergeable, partition_bounds_merge.
//
// goopg's appendrel reaches the join search as a pre-built UNION ALL chain.
// partScheme is the same information, stamped on that chain's top SetOp when
// a partitioned table is expanded, so the search can ask PG's questions.
// Scope today: a one-level partitioned table (every leaf is a direct
// partition) keyed by plain columns. Sub-partitioned and expression-keyed
// tables carry no scheme (PG compares sub-partition schemes recursively and
// matches key expressions; ledgered).
type partScheme struct {
	parent *catalog.Table
	desc   *partition.Desc
	// parts are the partitions in PartitionDesc order, one per appendrel
	// member in member order.
	parts []*catalog.Table
	// all are the partitions before pruning (nparts, where parts is live_parts).
	all []*catalog.Table
	// keyPos are the partition key columns' positions in the appendrel's
	// output (the parent's columns, then tableoid); -1 for an expression key.
	keyPos []int
	// exprKey marks a scheme with an expression partition key
	// (`partition by range (a, abs(b), c)`). Such a scheme only carries the
	// partitions for set_append_rel_pathlist's child rels (the ordered
	// Merge Append over their expression indexes, M0148-0001c3a8): the
	// partitionwise-join match and partitions_are_ordered, which read key
	// columns, decline it. PG matches key expressions there; ledgered.
	exprKey bool
}

// newPartScheme builds the scheme for parent expanded into leaves (already in
// PartitionDesc order), of all of its partitions, or nil when the table is outside today's scope.
func newPartScheme(desc *partition.Desc, parent *catalog.Table, leaves, all []*catalog.Table) *partScheme {
	if parent == nil || !partitionsSound(desc) || len(parent.PartitionKey) == 0 || len(all) < 2 {
		return nil
	}
	exprKey := false
	for i := range parent.PartitionKey {
		if i < len(parent.PartitionKeyExprs) && parent.PartitionKeyExprs[i] != nil {
			exprKey = true
		}
	}
	for _, l := range all {
		if l.PartitionParentOID != parent.OID {
			return nil
		}
	}
	keyPos := make([]int, len(parent.PartitionKey))
	for i, k := range parent.PartitionKey {
		keyPos[i] = -1
		if i < len(parent.PartitionKeyExprs) && parent.PartitionKeyExprs[i] != nil {
			continue
		}
		for j, c := range parent.Columns {
			if strings.EqualFold(c.Name, k) {
				keyPos[i] = j
				break
			}
		}
		if keyPos[i] < 0 {
			return nil
		}
	}
	return &partScheme{parent: parent, desc: desc, parts: leaves, all: all, keyPos: keyPos, exprKey: exprKey}
}

// keyType is the i-th partition key column's type.
func (ps *partScheme) keyType(i int) catalog.Type {
	return ps.parent.Columns[ps.keyPos[i]].Type
}

// samePartitionScheme is find_partition_scheme's identity test: the same
// strategy, key count, and per key the same type, operator class and
// collation.
func samePartitionScheme(a, b *partScheme) bool {
	if a == nil || b == nil || a.exprKey || b.exprKey {
		return false
	}
	pa, pb := a.parent, b.parent
	if !strings.EqualFold(pa.PartitionMethod, pb.PartitionMethod) || len(a.keyPos) != len(b.keyPos) {
		return false
	}
	for i := range a.keyPos {
		ta, tb := a.keyType(i), b.keyType(i)
		if !strings.EqualFold(ta.Name, tb.Name) || ta.IsArray != tb.IsArray {
			return false
		}
		if !strings.EqualFold(sliceAt(pa.PartitionKeyOpClasses, i), sliceAt(pb.PartitionKeyOpClasses, i)) ||
			!strings.EqualFold(sliceAt(pa.PartitionKeyCollations, i), sliceAt(pb.PartitionKeyCollations, i)) {
			return false
		}
	}
	return true
}

func sliceAt(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return ""
}

// partitionBoundsEqual is partition_bounds_equal (partbounds.c) for two rels
// of one scheme: the same number of partitions and, partition by partition
// in PartitionDesc order, the same bound — so partition i of one side can
// only hold rows that join with partition i of the other.
func partitionBoundsEqual(a, b *partScheme) bool {
	if !samePartitionScheme(a, b) || len(a.all) != len(b.all) {
		return false
	}
	same, err := partition.SameBounds(nil, a.desc, a.all, b.desc, b.all)
	return same && err == nil
}

// livePairs are the places in a.parts and b.parts of the partitions that
// pruning left on both sides; an inner join with a pruned one has no rows.
func livePairs(a, b *partScheme) [][2]int {
	place := func(ps *partScheme, part *catalog.Table) int {
		return slices.IndexFunc(ps.parts, func(p *catalog.Table) bool { return p.OID == part.OID })
	}
	var pairs [][2]int
	for i := range a.all {
		if x, y := place(a, a.all[i]), place(b, b.all[i]); x >= 0 && y >= 0 {
			pairs = append(pairs, [2]int{x, y})
		}
	}
	return pairs
}

// partkeyEquiJoined is have_partkey_equi_join (joinrels.c): every partition
// key column of the outer appendrel is equated, by a mergeable equi-join
// clause, with the same-numbered key column of the inner one. The appendrels'
// output columns are named after their parents' columns and tagged with the
// FROM item they came from, so a key operand is a plain ColumnRef of that
// source and name. A clause equating key i with key j ≠ i does not count,
// as upstream's match_expr_to_partition_keys pairs key positions.
func partkeyEquiJoined(outer, inner *partScheme, outerSrc, innerSrc int16, clauses []*restrictInfo) bool {
	if outer == nil || inner == nil || outer.exprKey || inner.exprKey || len(outer.keyPos) != len(inner.keyPos) {
		return false
	}
	isKey := func(ps *partScheme, src int16, e Expr) int {
		cr, ok := e.(*ColumnRef)
		if !ok || cr.SourceTableIdx != src {
			return -1
		}
		for i, pos := range ps.keyPos {
			if strings.EqualFold(cr.Name, ps.parent.Columns[pos].Name) {
				return i
			}
		}
		return -1
	}
	matched := make([]bool, len(outer.keyPos))
	for _, ri := range clauses {
		if ri == nil || !ri.isEquijoin {
			continue
		}
		for _, sides := range [2][2]Expr{{ri.leftKey, ri.rightKey}, {ri.rightKey, ri.leftKey}} {
			o, in := isKey(outer, outerSrc, sides[0]), isKey(inner, innerSrc, sides[1])
			if o >= 0 && o == in {
				matched[o] = true
			}
		}
	}
	for _, m := range matched {
		if !m {
			return false
		}
	}
	return true
}

// relPartScheme is the partition scheme of a search rel whose leaf is a
// partitioned table's appendrel, or nil.
func relPartScheme(rel *RelOptInfo) *partScheme {
	if rel == nil {
		return nil
	}
	if so, _ := appendRelLeaf(rel); so != nil {
		return so.partScheme
	}
	return nil
}
