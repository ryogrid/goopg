package optimizer

// parallel_agg.go — P9 of docs/design/parallel-query/, chapter 06.
//
// Which aggregates may be split across a parallel boundary. The combine rules
// themselves live in the executor (parallel_agg_combine.go); this is the gate
// that decides whether a split is built at all.

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// normalizeAggName matches how the executor's applyAgg and finishAgg dispatch
// on the name, so the whitelist and the transition function cannot disagree
// about what an aggregate is called.
func normalizeAggName(n string) string { return strings.ToLower(strings.TrimSpace(n)) }

// AggregateIsDecomposable reports whether an aggregate call can be split into
// partial + finalize.
//
// This is a WHITELIST, deliberately. The executor's applyAgg ends in a
// `default:` catch-all that does `st.count++; st.sum += arg.Int` for any
// unrecognised name, so a blacklist would let an aggregate added later split
// through that arm and return garbage. A name absent from this function is
// refused, not guessed at.
func AggregateIsDecomposable(call AggregateCall) bool {
	// Order-dependence and global-state requirements defeat the split
	// regardless of the function.
	if call.Distinct {
		// Each worker's `distinct` map sees only its own share, so dedup
		// would be per-worker rather than global.
		return false
	}
	if len(call.OrderBy) > 0 {
		// An ORDER BY inside the aggregate makes the result depend on input
		// order, which parallel scans do not preserve.
		return false
	}
	if ua := call.UserAgg; ua != nil {
		// A user aggregate splits as PG's can_partial_agg / get_agg_clause_costs
		// allow (planner.c, clauses.c): it must declare a COMBINEFUNC, be
		// PARALLEL SAFE (proparallel; unspecified means unsafe), and — with an
		// internal state type — have a SERIALFUNC to ship the state. The
		// executor combines the partial states by calling the COMBINEFUNC
		// (combineUserAggState, M0148-0001i).
		if ua.CombineFunc == "" || ua.Parallel != "safe" {
			return false
		}
		if strings.EqualFold(ua.SType, "internal") && ua.SerialFunc == "" {
			return false
		}
		return true
	}

	switch normalizeAggName(call.Name) {
	case "count", "sum", "avg", "min", "max",
		"bool_and", "every", "bool_or",
		"bit_and", "bit_or", "bit_xor",
		"any_value",
		"var_pop", "var_samp", "variance", "stddev_pop", "stddev_samp", "stddev",
		"regr_count", "regr_avgx", "regr_avgy", "regr_sxx", "regr_syy", "regr_sxy",
		"covar_pop", "covar_samp", "regr_r2", "regr_slope", "regr_intercept", "corr":
		return true
	case "array_agg":
		// prepagg.c: array_agg_serialize/deserialize use the input type's
		// send/receive, and RECORD is disclaimed (parse_agg.c
		// agg_args_support_sendreceive: record_recv needs the anonymous
		// record's typmod) — so an anonymous-record argument keeps the
		// aggregate whole (aggregates.sql: array_agg over a subquery row).
		if strings.EqualFold(call.InputType.Name, "record") {
			return false
		}
		return true
	case "string_agg":
		// PG 18 gives both a combine function (array_agg_combine,
		// array_agg_array_combine, string_agg_combine) and marks them
		// PARALLEL SAFE, so an unordered, non-DISTINCT call splits; the
		// combined result concatenates the partial states in the order the
		// combine phase receives them, which PG documents as unspecified
		// for an aggregate without ORDER BY (aggregates.sql's v_pagg_test
		// plans Partial HashAggregate over string_agg/array_agg). The
		// ORDER BY and DISTINCT forms were refused above. M0148-0001i.
		return true
	default:
		// Includes the WITHIN GROUP ordered-set aggregates and anything new.
		return false
	}
}

// AggregateIsOrderSensitive reports whether an aggregate's RESULT depends on
// the order its input arrives in.
//
// These are safe to split — they are refused by AggregateIsDecomposable
// already — but they are not safe to run above a plain Gather either, which is
// a separate and less obvious problem. The Gather concatenates worker batches
// in arrival order, so a leader-side string_agg over gathered rows returns its
// elements shuffled, and differently shuffled on every run.
//
// PostgreSQL tolerates exactly this: it marks these aggregates parallel-safe
// and their unordered result is documented as implementation-defined. goopg
// refuses instead, for two reasons. Its stated contract (chapter 09) is that a
// parallel plan returns what the serial plan returns, and a query that gave a
// stable answer before parallelism existed should not start shuffling. Copying
// PG's laxity here would buy nothing — these aggregates are not decomposable,
// so there is no parallel aggregation to gain, only a parallel scan.
//
// An explicit ORDER BY inside the aggregate makes it deterministic again,
// because the aggregate sorts its own input, so that form is not refused.
//
// It has no callers as of M0134-0001 S16. The whole-statement parallel veto
// in subtreeHasUnsafeNode that used to call it was deleted, because PG
// refuses only the aggregate SPLIT, never scan-level parallelism —
// postgres/src/backend/optimizer/util/clauses.c max_parallel_hazard_walker
// has no Aggref order-sensitivity case at all. It is retained for the
// deferred S10b combine-function work (internal/executor/parallel_agg_combine.go):
// once array_agg/string_agg become decomposable, this is exactly what will
// gate splitting an ORDER BY-decorated call.
func AggregateIsOrderSensitive(call AggregateCall) bool {
	if len(call.OrderBy) > 0 {
		return false
	}
	switch normalizeAggName(call.Name) {
	case "array_agg", "string_agg", "json_agg", "jsonb_agg", "xmlagg",
		"json_object_agg", "jsonb_object_agg":
		return true
	}
	return false
}

// aggregateSplitIsSafe reports whether a whole Aggregate node may be split.
//
// Every call must be decomposable — one that is not poisons the entire node,
// since partial and finalize operate on the node's shared group map rather
// than per-call.
func aggregateSplitIsSafe(a *Aggregate) bool {
	if a == nil || a.Mode != AggModeSimple {
		return false
	}
	if a.GroupingSets != nil {
		// A grouping-sets node keeps one hash table per set and the set a
		// group belongs to is carried outside the group key that the partial
		// accumulator merges on, so a split would fold every level's groups
		// together. PostgreSQL likewise refuses to make a grouping-sets Agg
		// parallel-aware (optimizer/plan/planner.c, consider_groupingsets_paths
		// is reached only for the non-partial grouping path). M0125-0048.
		return false
	}
	if len(a.Aggs) == 0 {
		// A group-only node (SELECT DISTINCT lowered to GROUP BY) has nothing
		// to combine, and splitting it would emit each worker's group set as
		// if it were the whole one. Refused: the finalize has no rule that
		// deduplicates groups across workers.
		return false
	}
	for _, call := range a.Aggs {
		if !AggregateIsDecomposable(call) {
			return false
		}
	}
	return true
}

// groupsToRowsRatio estimates rho — per-worker groups times the divisor, over
// input rows — for an aggregate, or reports that it cannot.
//
// The whole model reduces to this one quantity. With the clamp
// Gw = min(ndistinct, R/d), the ratio Gw*d/R collapses to
//
//	rho = min(1, f*d)   where f = ndistinct/R
//
// so neither the group count nor the row count is needed in absolute terms —
// only their ratio, which is exactly what ANALYZE now stores as
// ColumnStats.NDistinctFrac (PG's negative stadistinct). That is what lets the
// gate work on a freshly started server, where TableStats.RowCount is still
// zero because it is never restored (ledger pq-P6).
//
// Multiple group columns multiply, assuming independence, as upstream's
// estimate_num_groups does (selfuncs.c:3664). The product of fractions is
// itself a fraction, so the clamp at 1 is the only bound needed.
func groupsToRowsRatio(a *Aggregate, d float64) (float64, bool) {
	if a == nil || len(a.GroupExprs) == 0 {
		// An ungrouped aggregate reduces everything to one row per worker.
		// Nothing to estimate and nothing that could go wrong.
		return 0, true
	}
	frac := 1.0
	seen := map[int]bool{}
	for _, ge := range a.GroupExprs {
		cr, ok := ge.(*ColumnRef)
		if !ok {
			// Expression group keys need estimate_num_groups' Var
			// decomposition, which this cut does not implement. Refusing to
			// estimate leaves today's behaviour rather than guessing.
			return 0, false
		}
		if seen[cr.Index] {
			continue
		}
		seen[cr.Index] = true
		cs := aggColumnStats(cr.Index, a.Child)
		if cs == nil || cs.NDistinctFrac <= 0 {
			return 0, false
		}
		frac *= cs.NDistinctFrac
	}
	rho := frac * d
	if rho > 1 {
		rho = 1
	}
	return rho, true
}

// aggColumnStats resolves a group key to its column statistics.
//
// It descends ONLY through the row-wise wrappers, and deliberately not through
// a Join: the fraction is relative to the BASE relation's row count, whereas a
// join-fed aggregate reads the join's output. TPC-H Q13 is the worked example —
// c_custkey is unique within customer (f = 1) but accounts for only a tenth of
// the 1.5M-row join output it actually aggregates, so applying the fraction
// there would refuse a split that reduces 10x. Those shapes keep today's
// ungated behaviour until absolute row counts exist (ledger pq-P10).
//
// It also does not descend through a Project, because Project.Targets[i] is an
// arbitrary expression over the child's schema: passing the output ordinal
// through unremapped returns whichever table column happens to sit at that
// position. That is a live bug in columnStatsForChild (selectivity.go:385) and
// this must not inherit it — refusing is a missed optimisation, a wrong
// n_distinct is a wrong decision.
func aggColumnStats(idx int, child Node) *catalog.ColumnStats {
	switch x := child.(type) {
	case *SeqScan:
		if x.Table == nil || x.Table.Stats == nil {
			return nil
		}
		if idx < 0 || idx >= len(x.Table.Stats.Columns) {
			return nil
		}
		return &x.Table.Stats.Columns[idx]
	case *ForeignScan:
		if x, idx = x.RelColumn(idx); x == nil {
			return nil
		}
		if x.Table.Stats == nil || idx < 0 || idx >= len(x.Table.Stats.Columns) {
			return nil
		}
		return &x.Table.Stats.Columns[idx]
	case *Filter:
		return aggColumnStats(idx, x.Child)
	}
	return nil
}
