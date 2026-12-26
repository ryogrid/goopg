package optimizer

import (
	"math"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// inheritedStats is tbl as examine_simple_variable sees a relation with
// rte->inh: with the statistics of the whole tree and without those of its own
// rows, and without the keys and indexes, which say nothing about the tree.
func inheritedStats(tbl *catalog.Table) *catalog.Table {
	if tbl == nil {
		return nil
	}
	v := &catalog.Table{Name: tbl.Name, Schema: tbl.Schema, Columns: tbl.Columns}
	if tbl.Stats != nil && len(tbl.Stats.InhColumns) > 0 {
		v.Stats = &catalog.TableStats{Columns: tbl.Stats.InhColumns, Analyzed: true}
	}
	return v
}

// inheritedColumn is column idx of a partitioned table or an inheritance parent
// that is scanned with its children.
func inheritedColumn(so *SetOp, idx int) (baseColumnRef, bool) {
	if len(so.PartitionwiseParents) > 1 {
		return joinedPartitionsColumn(so, idx)
	}
	if so.partitioned == nil || idx < 0 || idx >= len(so.partitioned.root.Columns) {
		return baseColumnRef{}, false
	}
	tbl := inheritedStats(so.partitioned.root)
	ref := baseColumnRef{scan: so, table: tbl, col: tbl.Columns[idx].Name, rawRows: appendRelTuples(so)}
	if tbl.Stats != nil && idx < len(tbl.Stats.Columns) {
		ref.stats = &tbl.Stats.Columns[idx]
		ref.ndistinct = int64(ref.stats.ResolvedNDistinct(ref.rawRows))
	}
	return ref, true
}

// joinedPartitionsColumn is column idx of a join that is done partition by
// partition: the column of the partitioned table whose partition the first join
// reads there.
func joinedPartitionsColumn(so *SetOp, idx int) (baseColumnRef, bool) {
	first := so.Left
	for {
		link, ok := first.(*SetOp)
		if !ok || !link.All || link.Op != parser.SetOpUnion || link.partitioned != nil {
			break
		}
		first = link.Left
	}
	ref, ok := resolveBaseColumn(idx, first)
	if !ok || ref.table == nil {
		return baseColumnRef{}, false
	}
	for _, parent := range so.PartitionwiseParents {
		if parent.partitioned == nil || !readsTable(parent, ref.table.OID) {
			continue
		}
		at := slices.IndexFunc(parent.partitioned.root.Columns, func(c catalog.Column) bool { return c.Name == ref.col })
		return inheritedColumn(parent, at)
	}
	return baseColumnRef{}, false
}

// readsTable reports that a member of the appendrel n is a scan of the table.
func readsTable(n Node, oid uint32) bool {
	switch x := n.(type) {
	case *SetOp:
		return readsTable(x.Left, oid) || readsTable(x.Right, oid)
	case *Project:
		return readsTable(x.Child, oid)
	case *Filter:
		return readsTable(x.Child, oid)
	}
	scan := leafBaseScan(n)
	switch x := scan.(type) {
	case *SeqScan:
		return x.Table != nil && x.Table.OID == oid
	case *ForeignScan:
		return x.Table != nil && x.Table.OID == oid
	}
	return false
}

// appendRelTuples is rel->tuples of an appendrel, the sum of its members'.
func appendRelTuples(so *SetOp) float64 {
	var total float64
	var walk func(Node)
	walk = func(n Node) {
		if link, ok := n.(*SetOp); ok && link.All && link.Op == parser.SetOpUnion {
			walk(link.Left)
			walk(link.Right)
			return
		}
		total += math.Max(float64(childScanRows(n, nil)), 1)
	}
	walk(so)
	return total
}
