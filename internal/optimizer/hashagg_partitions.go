package optimizer



// HashAggPlannedPartitions is hash_planned_partitions of ExecInitAgg: the files that a
// hashed aggregation expects to need for hashMem bytes, 0 if its groups fit.
func HashAggPlannedPartitions(n Node, hashMem int64) int {
	cp := DefaultPlannerSettings().costParams()
	cp.workMem = hashMem
	var groups, entry float64
	switch x := n.(type) {
	case *Aggregate:
		split := aggSplitSimple
		switch x.Mode {
		case AggModePartial:
			split = aggSplitInitialSerial
		case AggModeFinal:
			split = aggSplitFinalDeserial
		}
		entry = aggClauseCosts(cp, x, split).hashEntrySize(len(x.Aggs), float64(aggInputPGWidth(x.Child, x)))
		if len(x.HashedRollups) > 0 {
			perSet, ok := groupingSetGroupCounts(x, EstimateRows(x.Child))
			if !ok {
				return 0
			}
			for _, r := range x.HashedRollups {
				groups += rollupGroupCount(perSet, r)
			}
		} else {
			groups = float64(EstimateRows(x))
		}
	case *Distinct:
		groups, entry = float64(EstimateRows(x)), hashAggEntrySize(0, float64(nodeTupleWidth(x.Child)), 0)
	case *DistinctOn:
		groups, entry = float64(EstimateRows(x)), hashAggEntrySize(0, float64(nodeTupleWidth(x.Child)), 0)
	}
	_, _, partitions := hashAggSetLimits(cp, entry, groups)
	return partitions
}
