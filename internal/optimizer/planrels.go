package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// PlanRelation is a stored relation a plan reads or changes.
type PlanRelation struct {
	Table *catalog.Table
	// Write says it is the target of an INSERT, UPDATE, DELETE, MERGE or
	// COPY FROM.
	Write bool
	// RowLock says that FOR UPDATE and the like lock its rows.
	RowLock bool
	// Modify is the Update, Delete or Merge that also changes the members of
	// Table, which the plan does not list.
	Modify Node
	// Root is the partitioned table that the plan reads Table, a partition, for.
	Root uint32
	// Indexes are those that the plan scans.
	Indexes []uint32
}

// PlanRelations lists the relations under root, sublinks included: what
// AcquireExecutorLocks (plancache.c) finds in a plan's range table.
func PlanRelations(root Node) []PlanRelation {
	var out []PlanRelation
	rowLocked := map[*catalog.Table]bool{}
	read := func(t *catalog.Table, root uint32) {
		if t == nil || root == 0 {
			return
		}
		for i := range out {
			if out[i].Table == t && !out[i].Write {
				out[i].Root = root
			}
		}
	}
	add := func(t *catalog.Table, write bool, modify Node) {
		if t == nil || t.OID < catalog.FirstUserOID || t.Virtual {
			return
		}
		for _, r := range out {
			if r.Table == t && r.Write == write && r.Modify == modify {
				return
			}
		}
		out = append(out, PlanRelation{Table: t, Write: write, Modify: modify})
	}
	index := func(t *catalog.Table, idx *catalog.Index) {
		if idx == nil {
			return
		}
		for i := range out {
			if out[i].Table == t && !out[i].Write && !slices.Contains(out[i].Indexes, idx.OID) {
				out[i].Indexes = append(out[i].Indexes, idx.OID)
			}
		}
	}
	forEachPlanNodeDeep(root, func(n Node) {
		switch x := n.(type) {
		case *SeqScan:
			add(x.Table, false, nil)
			read(x.Table, x.LockParentOID)
		case *IndexScan:
			add(x.Table, false, nil)
			read(x.Table, x.LockParentOID)
			index(x.Table, x.Index)
		case *IndexOnlyScan:
			add(x.Table, false, nil)
			read(x.Table, x.LockParentOID)
			index(x.Table, x.Index)
		case *BitmapHeapScan:
			add(x.Table, false, nil)
			read(x.Table, x.LockParentOID)
		case *TidScan:
			add(x.Table, false, nil)
			read(x.Table, x.LockParentOID)
		case *BitmapIndexScan:
			add(x.Table, false, nil)
			index(x.Table, x.Index)
		case *ForeignScan:
			for _, r := range x.BaseRels() {
				add(r.Table, false, nil)
			}
		case *Insert:
			add(x.Table, true, nil)
		case *Update:
			add(x.Table, true, x)
		case *Delete:
			add(x.Table, true, x)
		case *LockRows:
			for _, lk := range x.Locks {
				add(lk.Table, false, nil)
				rowLocked[lk.Table] = true
				for _, leaf := range lk.Leaves {
					add(leaf, false, nil)
					rowLocked[leaf] = true
				}
			}
		case *Merge:
			add(x.Target, true, x)
		case *Copy:
			add(x.Table, x.Direction == CopyFrom, nil)
		}
	})
	for i := range out {
		out[i].RowLock = !out[i].Write && rowLocked[out[i].Table]
	}
	return out
}

// PartitionedRows has the partitioned table for the RTIDs of the scans of its
// partitions and of the Append over them.
func PartitionedRows(root Node) map[int32]uint32 {
	out := map[int32]uint32{}
	parent := func(n Node) uint32 {
		switch x := n.(type) {
		case *SeqScan:
			return x.LockParentOID
		case *IndexScan:
			return x.LockParentOID
		case *IndexOnlyScan:
			return x.LockParentOID
		case *BitmapHeapScan:
			return x.LockParentOID
		case *TidScan:
			return x.LockParentOID
		case *ForeignScan:
			return x.LockParentOID
		}
		return 0
	}
	forEachPlanNodeDeep(root, func(n Node) {
		if s, ok := n.(*SetOp); ok && isMemberAppend(s) {
			for _, p := range appendParents(s) {
				if p.RTID != 0 && p.partitionsTable() {
					out[p.RTID] = p.partitioned.root.OID
				}
			}
		} else if oid := parent(n); oid != 0 {
			out[leafRTID(n)] = oid
		}
	})
	return out
}
