package optimizer

import (
	"math"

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
