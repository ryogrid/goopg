package executor

import "github.com/goopg/goopg/internal/optimizer"

// storageLine is what EXPLAIN ANALYZE prints about the tuplestore of n, as
// show_material_info, show_windowagg_info, show_ctescan_info and
// show_recursive_union_info do.
func storageLine(n optimizer.Node, reg *subPlanReg) string {
	if reg == nil || reg.storage == nil {
		return ""
	}
	var st storageStat
	if key := cteStorageKey(n); key != "" {
		// The executor of PostgreSQL makes this store when it starts.
		if s := reg.cteStorage[key]; s != nil {
			st = *s
		}
		st.add(0, false)
		return st.line()
	}
	both := reg.storage[n]
	if both != nil {
		st = both[0]
	}
	if _, ok := n.(*optimizer.RecursiveUnion); ok {
		var second storageStat
		if both != nil {
			second = both[1]
		}
		st.add(0, false)
		second.add(0, false)
		if second.used > st.used {
			st.disk = second.disk
		}
		st.used += second.used
	}
	if st.used == 0 {
		return ""
	}
	return st.line()
}

// cteStorageKey is the key of a scan of a WITH query in Context.CTEStorage.
func cteStorageKey(n optimizer.Node) string {
	switch n := n.(type) {
	case *optimizer.CTEScan:
		if _, self := n.Child.(*optimizer.WorkTableScan); !self && !n.Inlined() {
			return n.DeclKey()
		}
	case *optimizer.MaterializedCTEScan:
		return dmlCTEKey(n.Name)
	}
	return ""
}
