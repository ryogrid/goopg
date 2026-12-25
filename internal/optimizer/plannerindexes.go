package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// plannerIndexes is the index list the planner may use for tbl: PG's
// get_relation_info builds rel->indexlist from the valid indexes only
// (`if (!index->indisvalid) continue`), and infer_arbiter_indexes skips an
// invalid index the same way. An index a failed CREATE INDEX CONCURRENTLY
// left behind holds no entries for the rows that existed then, so a scan of
// it would return wrong results. M0148-0001c3a8a.
//
// An index whose build left out versions of rows is not for a transaction that
// can see them (indcheckxmin).
func plannerIndexes(cat catalog.Catalog, tbl *catalog.Table) []*catalog.Index {
	all := cat.IndexesOnTable(tbl)
	for i, idx := range all {
		if idx != nil && !plannerIndex(cat, idx) {
			out := make([]*catalog.Index, 0, len(all)-1)
			out = append(out, all[:i]...)
			for _, rest := range all[i+1:] {
				if rest == nil || plannerIndex(cat, rest) {
					out = append(out, rest)
				}
			}
			return out
		}
	}
	return all
}

func plannerIndex(cat catalog.Catalog, idx *catalog.Index) bool {
	if idx.Invalid || idx.Order.Wrong() {
		return false
	}
	if idx.CheckXmin == 0 {
		return true
	}
	im := inMemoryCat(cat)
	return im != nil && !im.IndexHeldBack(idx, transactionXmin(cat))
}

// transactionXmin is TransactionXmin, or 0 if the catalog has no transaction.
func transactionXmin(cat catalog.Catalog) storage.TransactionID {
	for cat != nil {
		if sp, ok := cat.(*catalog.SearchPathCatalog); ok && sp.TransactionXmin != nil {
			return sp.TransactionXmin()
		}
		u, ok := cat.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			break
		}
		cat = u.Unwrap()
	}
	return 0
}
