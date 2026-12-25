package executor

import "github.com/goopg/goopg/internal/optimizer"

// dividedInput returns the input of op whose rows the participants of a Gather
// divide between them, or nil when op is a scan, a UNION ALL (which divides
// both inputs) or an operator that must not see a part of its input only.
//
// It is the one walk below a Gather: the scan that is divided, the bitmap that
// is built for it, the hash tables that are built once and the build sides of
// Parallel Hash joins are all found on this path. It agrees with the planner's
// drivingScan; where it did not, each participant read all of the scan and the
// Gather returned every row several times.
//
// Below a nested loop only the outer (left) side is divided. The inner side
// belongs to each participant, whatever scans it has.
func dividedInput(op Operator) Operator {
	switch x := op.(type) {
	case *instrumentedOp:
		return x.inner
	case *filterOp:
		return x.child
	case *projectOp:
		return x.child
	case *materializeOp:
		return x.child
	case *sortOp:
		return x.child
	case *incrementalSortOp:
		return x.child
	case *aggregateOp:
		// The partial half of a split aggregate.
		return x.child
	case *distinctOnOp:
		// The leader's Unique removes what two participants both return.
		if x.plan != nil && x.plan.PartialUnique {
			return x.child
		}
	case *nestedLoopIndexJoinOp:
		if optimizer.NestedLoopIndexJoinIsPartialCapable(x.plan) {
			return x.outer
		}
	case *joinOp:
		if x.plan == nil {
			return nil
		}
		switch x.plan.Algo {
		case optimizer.JoinAlgoNestedLoop:
			if ordinaryInnerNestedLoopPartial(x.plan) || lateralProbeJoinPartial(x.plan, x.right) {
				return x.left
			}
		case optimizer.JoinAlgoMerge:
			// Never probeSideIsLeft: a merge join has no BuildLeft.
			if optimizer.MergeJoinIsPartialCapable(x.plan) {
				return x.left
			}
		case optimizer.JoinAlgoHash:
			if !optimizer.HashJoinIsPartialCapable(x.plan) {
				return nil
			}
			if probeSideIsLeft(x.plan) {
				return x.left
			}
			return x.right
		}
	}
	return nil
}

// dividedScan follows dividedInput to its end.
func dividedScan(op Operator) Operator {
	for {
		in := dividedInput(op)
		if in == nil {
			return op
		}
		op = in
	}
}

// attachParallelScan gives the shared block allocator to the sequential scan
// that is divided below op. False: there is none, op has another kind of scan.
func attachParallelScan(op Operator, st *parallelScanState) bool {
	x, ok := dividedScan(op).(*seqScanOp)
	if !ok || st == nil {
		return false
	}
	x.pscan = st
	return true
}

// attachParallelBitmapScan is attachParallelScan for a bitmap heap scan: the
// participants take disjoint pages of the bitmap the leader has built (S5.6).
func attachParallelBitmapScan(op Operator, st *parallelBitmapState) bool {
	x, ok := dividedScan(op).(*bitmapHeapScanOp)
	if !ok || st == nil {
		return false
	}
	x.pbm = st
	return true
}

// attachParallelIndexScan is attachParallelScan for an index or index-only
// scan: each participant processes the leaf pages it claims.
func attachParallelIndexScan(op Operator, st *parallelIndexScanState) bool {
	if st == nil {
		return false
	}
	switch x := dividedScan(op).(type) {
	case *indexOnlyScanOp:
		x.pidx = st
		return true
	case *indexScanOp:
		x.pidx = st
		return true
	}
	return false
}

// unwrapToSetOp returns the UNION ALL that is divided below op.
func unwrapToSetOp(op Operator) (*setOp, bool) {
	so, ok := dividedScan(op).(*setOp)
	return so, ok
}

// collectBitmapScans appends the bitmap scans that are divided below op.
func collectBitmapScans(op Operator, dst *[]*bitmapHeapScanOp) {
	switch x := dividedScan(op).(type) {
	case *bitmapHeapScanOp:
		*dst = append(*dst, x)
	case *setOp:
		collectBitmapScans(x.left, dst)
		collectBitmapScans(x.right, dst)
	}
}

// collectShareableJoins appends the hash joins on the divided path below op:
// their hash tables are built once, before the participants start. A hash join
// on the build side of another is a part of that build. A Parallel Hash join is
// built by the participants.
func collectShareableJoins(op Operator, out *[]*joinOp) {
	for op != nil {
		if so, ok := op.(*setOp); ok {
			collectShareableJoins(so.left, out)
			collectShareableJoins(so.right, out)
			return
		}
		if j, ok := op.(*joinOp); ok && j.plan != nil && j.plan.Algo == optimizer.JoinAlgoHash && !j.plan.Lateral && !j.plan.ParallelHash {
			*out = append(*out, j)
		}
		op = dividedInput(op)
	}
}

// attachParallelHashBuildSides gives the build side of every Parallel Hash join
// on the divided path below op its own claims (hashBuildBranch). It reports
// false if one of them has no scan to divide.
func (cs *parallelClaimSet) attachParallelHashBuildSides(op Operator) bool {
	for ; op != nil; op = dividedInput(op) {
		j, ok := op.(*joinOp)
		if !ok || j.plan == nil || j.plan.Algo != optimizer.JoinAlgoHash || !j.plan.ParallelHash {
			continue
		}
		build := j.left
		if probeSideIsLeft(j.plan) {
			build = j.right
		}
		if !cs.hashBuildBranch(j.plan).attachAll(build) {
			return false
		}
	}
	return true
}
