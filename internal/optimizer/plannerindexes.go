package optimizer

import "github.com/goopg/goopg/internal/catalog"

// plannerIndexes is the index list the planner may use for tbl: PG's
// get_relation_info builds rel->indexlist from the valid indexes only
// (`if (!index->indisvalid) continue`), and infer_arbiter_indexes skips an
// invalid index the same way. An index a failed CREATE INDEX CONCURRENTLY
// left behind holds no entries for the rows that existed then, so a scan of
// it would return wrong results. M0148-0001c3a8a.
func plannerIndexes(cat catalog.Catalog, tbl *catalog.Table) []*catalog.Index {
	all := cat.IndexesOnTable(tbl)
	for i, idx := range all {
		if idx != nil && (idx.Invalid || idx.Order.Wrong()) {
			out := make([]*catalog.Index, 0, len(all)-1)
			out = append(out, all[:i]...)
			for _, rest := range all[i+1:] {
				if rest == nil || !rest.Invalid && !rest.Order.Wrong() {
					out = append(out, rest)
				}
			}
			return out
		}
	}
	return all
}
