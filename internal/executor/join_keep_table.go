package executor

import "github.com/goopg/goopg/internal/optimizer"

// keepHashTables tells the hash joins under op, the operator of a SubPlan or the right
// side of a LATERAL join, whether the next Close is one of a rescan. A join then keeps
// its hash table where ExecReScanHashJoin does: it is a single batch, and the build
// side reads no parameter, so that the next run would build the same one.
func keepHashTables(op Operator, keep bool) {
	for {
		switch o := op.(type) {
		case *instrumentedOp:
			op = o.inner
		case *projectOp:
			op = o.child
		case *filterOp:
			op = o.child
		case *aggregateOp:
			op = o.child
		case *limitOp:
			op = o.child
		case *sortOp:
			op = o.child
		case *distinctOp:
			op = o.child
		case *asyncAppendOp:
			for _, m := range o.members {
				keepHashTables(m.op, keep)
			}
			return
		case *setOp:
			keepHashTables(o.left, keep)
			op = o.right
		case *joinOp:
			o.keepTable = keep
			keepHashTables(o.left, keep)
			op = o.right
		default:
			return
		}
	}
}

// keepsTable reports whether this Close leaves the hash table as it is.
func (o *joinOp) keepsTable() bool {
	if !o.keepTable || !o.tableBuilt || o.batches != nil && o.batches.nbatch > 1 {
		return false
	}
	if o.stableBuild == 0 {
		pairs := o.plan.HashKeys
		if len(pairs) == 0 {
			pairs = []optimizer.JoinKeyPair{{Left: o.plan.LeftKey, Right: o.plan.RightKey}}
		}
		// PostgreSQL's Hash node has the keys, so that a parameter in them counts, too.
		build, keys := o.plan.Right, make([]optimizer.Expr, len(pairs))
		if o.hashBuildIsLeft() {
			build = o.plan.Left
		}
		for i, k := range pairs {
			if keys[i] = k.Right; o.hashBuildIsLeft() {
				keys[i] = k.Left
			}
		}
		hashed := &optimizer.Project{Child: build, Targets: keys}
		o.stableBuild = -1
		if repeatsForRescan(build) && !optimizer.PlanHasOuterRef(hashed) && !optimizer.PlanReadsParams(hashed) {
			o.stableBuild = 1
		}
	}
	return o.stableBuild > 0
}

// repeatsForRescan reports a plan of nodes that depend on nothing but their
// parameters: no worktable of a recursive query, no row locks.
func repeatsForRescan(n optimizer.Node) bool {
	switch n.(type) {
	case *optimizer.SeqScan, *optimizer.IndexScan, *optimizer.IndexOnlyScan, *optimizer.BitmapHeapScan,
		*optimizer.ForeignScan, *optimizer.Values:
		return true
	case *optimizer.Filter, *optimizer.Project, *optimizer.Aggregate, *optimizer.Sort, *optimizer.Limit,
		*optimizer.Distinct, *optimizer.Join, *optimizer.SetOp:
	default:
		return false
	}
	for _, c := range optimizer.PlanChildren(n) {
		if !repeatsForRescan(c) {
			return false
		}
	}
	return true
}

// closeProbe is Close for a join that keeps its table.
func (o *joinOp) closeProbe() error {
	o.lazyProbe, o.firstProbe, o.lazyProbeSrc = nil, nil, nil
	o.lazyMatches, o.lazyMatchIdx, o.lazyActive = nil, 0, false
	o.probeEOF = false
	if o.hashBuildIsLeft() {
		return o.right.Close()
	}
	return o.left.Close()
}
