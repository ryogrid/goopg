package optimizer

// tagViewOwnerScans marks every base-table scan reachable inside a view's
// inlined plan tree with the checking role the executor should use for its
// SELECT-privilege check: the view owner, mirroring PostgreSQL's default
// (non-security_invoker) view semantics, where a view's underlying-table
// reads run as the view owner rather than the querying session. Without
// this, `GRANT SELECT ON view TO role` alone (no matching grant on the
// base table) is wrongly denied — the executor's scan-level SELECT check
// (M0097-0040) otherwise only ever sees the querying role. M0122-0008.
//
// Only scans whose PrivilegeCheckRoleSet is still false get tagged. A
// nested view (view-of-view) tags its own immediate underlying scans with
// ITS OWN owner during its own recursive Plan() call, which — via the
// depth-first Plan() recursion tagViewOwnerScans's caller relies on —
// completes before the outer view's frame regains control and calls
// tagViewOwnerScans again; leaving already-tagged scans alone preserves
// each nesting level's own owner instead of collapsing them all to the
// outermost view's.
func tagViewOwnerScans(n Node, owner uint32) {
	tagScanTree(n, owner)
	// A sublink of the view's body reads its tables as the owner too.
	walkPlanExprsDeep(n, 0, func(e Expr, _ int) {
		for _, body := range ExprSubplans(e) {
			tagScanTree(body, owner)
		}
	})
}

// tagScanTree tags the scans of one plan tree, without its sublinks.
func tagScanTree(n Node, owner uint32) {
	if n == nil {
		return
	}
	switch p := n.(type) {
	case *SeqScan:
		if !p.PrivilegeCheckRoleSet {
			p.PrivilegeCheckRole, p.PrivilegeCheckRoleSet = owner, true
		}
	case *IndexScan:
		if !p.PrivilegeCheckRoleSet {
			p.PrivilegeCheckRole, p.PrivilegeCheckRoleSet = owner, true
		}
	case *IndexOnlyScan:
		if !p.PrivilegeCheckRoleSet {
			p.PrivilegeCheckRole, p.PrivilegeCheckRoleSet = owner, true
		}
	case *BitmapHeapScan:
		if !p.PrivilegeCheckRoleSet {
			p.PrivilegeCheckRole, p.PrivilegeCheckRoleSet = owner, true
		}
	case *TidScan:
		if !p.PrivilegeCheckRoleSet {
			p.PrivilegeCheckRole, p.PrivilegeCheckRoleSet = owner, true
		}
	case *ForeignScan:
		// newForeignLeaf set it, the wrapper having to know while planning.
	}
	for _, c := range PlanChildren(n) {
		tagScanTree(c, owner)
	}
}
