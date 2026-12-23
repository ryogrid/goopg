package optimizer

import "github.com/goopg/goopg/internal/catalog"

// PlanRelation is a stored relation a plan reads or changes.
type PlanRelation struct {
	Table *catalog.Table
	// Write says it is the target of an INSERT, UPDATE, DELETE, MERGE or
	// COPY FROM.
	Write bool
}

// PlanRelations lists the relations under root, sublinks included: what
// AcquireExecutorLocks (plancache.c) finds in a plan's range table.
func PlanRelations(root Node) []PlanRelation {
	var out []PlanRelation
	add := func(t *catalog.Table, write bool) {
		if t == nil || t.OID < catalog.FirstUserOID || t.Virtual {
			return
		}
		for _, r := range out {
			if r.Table == t && r.Write == write {
				return
			}
		}
		out = append(out, PlanRelation{Table: t, Write: write})
	}
	forEachPlanNodeDeep(root, func(n Node) {
		switch x := n.(type) {
		case *SeqScan:
			add(x.Table, false)
		case *IndexScan:
			add(x.Table, false)
		case *IndexOnlyScan:
			add(x.Table, false)
		case *BitmapHeapScan:
			add(x.Table, false)
		case *BitmapIndexScan:
			add(x.Table, false)
		case *ForeignScan:
			for _, r := range x.BaseRels() {
				add(r.Table, false)
			}
		case *Insert:
			add(x.Table, true)
		case *Update:
			add(x.Table, true)
		case *Delete:
			add(x.Table, true)
		case *Merge:
			add(x.Target, true)
		case *Copy:
			add(x.Table, x.Direction == CopyFrom)
		}
	})
	return out
}
