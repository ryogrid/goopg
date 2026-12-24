package optimizer

import (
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
	if parent == nil || !partitionsSound(desc) || len(parent.PartitionKey) == 0 || len(all) == 0 {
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
	return ps.desc.Key.Cols[i].Type
}

// samePartitionScheme is find_partition_scheme's identity test: the same
// strategy, key count, and per key the same type, operator class and
// collation.
func samePartitionScheme(a, b *partScheme) bool {
	if a == nil || b == nil {
		return false
	}
	pa, pb := a.parent, b.parent
	if !strings.EqualFold(pa.PartitionMethod, pb.PartitionMethod) || len(a.keyPos) != len(b.keyPos) {
		return false
	}
	for i := range a.keyPos {
		ta, tb := a.keyType(i), b.keyType(i)
		if normalizePushTypeName(ta.Name) != normalizePushTypeName(tb.Name) || ta.IsArray != tb.IsArray {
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
