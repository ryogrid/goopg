package optimizer

import (
	"context"
	"math"
	"math/bits"

	"github.com/goopg/goopg/internal/executor/hashsize"
	"github.com/goopg/goopg/internal/parser"
)

// Per-node cost functions, reproduced from PostgreSQL's costsize.c in PG's units
// (seq_page_cost = 1.0). See docs/design/cost-model/ chapter 02. Phase C3.1:
// pure functions plus the cost constants. Each is unit-tested against a
// hand-computed oracle value (cost_funcs_test.go).
//
// # Live since M0127-P5.9 (2026-08-06)
//
// The former banner here read "nothing selects on them yet (path generation is
// C3.2, selection is C4), so they cannot change a plan". That is FALSE at HEAD
// and was the most dangerous of the package's surviving inertness claims,
// because this is the file `hashJoinCost` lives in: `GOOPG_PGSHAPED_DP` now
// defaults ON (`pgShapedDPFromEnv` is `v != "0"`), `planSelect` calls the
// search, and `addHashJoinPath` (pathgen.go) prices every hash path the live
// search considers. A change to any function below MOVES PRODUCTION PLANS and
// carries the full planner bar (UNITS + SPOT + DS05), not a unit test alone.
//
// All costs are absolute and in one unit, so a scan, a sort, a join, and a
// Gather are directly comparable — invariant #1 of the design README. "Relative
// is enough for join order" is a trap: the parallelize decision compares a plan's
// total against the absolute parallel_setup_cost, so every term is charged.

// costParams holds PG's cost GUCs. defaultCostParams returns the PG 18 boot
// values (cost.h:24-30), which config/defaults.go also registers; a drift-guard
// test asserts the two agree. Threaded from the session at path-generation time
// (C3.2/C4); until then the defaults are used.
type costParams struct {
	ctx context.Context // of the statement
	// innerUnique is extra->inner_unique of the pair of relations whose join
	// paths are being made (JoinPathExtraData): the inner one has at most one
	// row for a row of the outer one. Each join path keeps it.
	innerUnique       bool
	seqPageCost       float64
	randomPageCost    float64
	cpuTupleCost      float64
	cpuIndexTupleCost float64
	cpuOperatorCost   float64
	parallelSetupCost float64
	parallelTupleCost float64

	// effectiveCacheSize is the `effective_cache_size` GUC in PAGES, which is
	// the unit PG's own variable carries (`effective_cache_size` is declared
	// `int` and set from a GUC with GUC_UNIT_BLOCKS, cost.h:33). It is not a
	// per-tuple or per-page price like the fields above — it is the cache
	// budget the Mackert-Lohman formula pro-rates between the relations of a
	// query (`index_pages_fetched`, costsize.c:906), so it belongs to the same
	// struct only because it is a planner GUC the index cost model reads.
	// M0127-P5.4c-ii-b.
	effectiveCacheSize float64

	// workMem is the in-memory budget one hash build may occupy, in BYTES —
	// the `work_mem` GUC, and the fourth argument `hashJoinCost` hands
	// `hashsize.Choose`. It is a budget rather than a price, so like
	// effectiveCacheSize it belongs to this struct only because a cost
	// function reads it.
	//
	// The default is `hashsize.DefaultMemLimitBytes`, which is the SAME
	// fallback the executor applies when a session has no work_mem set
	// (`hashsize.EffectiveMemLimit`, called from `joinOp.buildGeometry`). The
	// two must agree or the planner prices a geometry the executor will not
	// build — the whole reason the sizing lives in a shared leaf package.
	// The per-session value does not reach the planner yet: cost time has no
	// session in scope (the same gap `ParallelSettings` exists to bridge for
	// the parallel post-pass). Deferral ledger 2026-08-05 M0127-P5.7-a.
	workMem int64
	// hashMemMultiplier is the GUC that workMem contains; 0 if it is 1.
	hashMemMultiplier float64

	// enable* are PG's planner-method GUCs (take2 P2-05, B-17a/B-17d). True
	// means the method is enabled; a disabled method still PRODUCES its path
	// and increments Path.DisabledNodes, as PG 18 does.
	enableHashJoin  bool
	// enableParallelHash: enable_parallel_hash, a generation gate for the
	// `parallel_hash = true` partial hash join (M0146-0002).
	enableParallelHash bool
	enableMergeJoin bool
	enableNestLoop  bool
	// enableSort is `enable_sort` (B-17a): cost_sort's own flag on top of the
	// input's count (costsize.c:2144). The Sort producer is sortPathFor.
	enableSort   bool
	// enableIncrementalSort is `enable_incremental_sort`: create_ordered_paths
	// gives a partially presorted input an Incremental Sort only when on
	// (planner.c). M0146-0005bp.
	enableIncrementalSort bool
	enableMemoize bool
	// enablePartitionwiseJoin is PlannerSettings.EnablePartitionwiseJoin.
	enablePartitionwiseJoin bool
	// enablePartitionwiseAggregate is PlannerSettings.EnablePartitionwiseAggregate.
	enablePartitionwiseAggregate bool
	// keepAppendRelsWhole is PlannerSettings.KeepAppendRelsWhole.
	keepAppendRelsWhole bool
	// enableMaterial is `enable_material`, a GENERATION gate in PG: the
	// matpath is never created when it is off (joinpath.c:1897, :2135 —
	// unlike the counted toggles above, the producer skips, and cost_material
	// counts the disabled node only for paths admitted another way).
	enableMaterial bool
	// enableSeqScan / enableIndexScan / enableBitmapScan are `enable_seqscan`
	// / `enable_indexscan` / `enable_bitmapscan` (B-17d): cost_seqscan's,
	// cost_index's and cost_bitmap_heap_scan's own flags (costsize.c:295, 560,
	// 1023). The scan producers always generate the path and count, exactly
	// as the join producers do since P2-05.
	enableSeqScan    bool
	enableIndexScan  bool
	enableBitmapScan bool
	enableTidScan    bool // create_tidscan_paths' gate
	// enableGatherMerge is `enable_gathermerge` (C-19d): cost_gather_merge's
	// own flag (costsize.c:536, `path->path.disabled_nodes = input_disabled_
	// nodes + (enable_gathermerge ? 0 : 1)`). It is the COUNTING form of
	// `ParallelSettings.DisableGatherMerge`, whose comment asked for exactly
	// this conversion once P5-04 landed real GatherMerge paths. `cost_gather`
	// has no flag upstream, so there is no enableGather beside it.
	enableGatherMerge bool
	enableHashAgg     bool
	// enableParallelAppend is enable_parallel_append.
	enableParallelAppend bool
	geqo            bool
	geqoThreshold   int
	geqoEffort      int
	geqoPoolSize    int
	geqoGenerations int
	geqoBias        float64
	geqoSeed        float64

	// maxParallelWorkersPerGather / minParallelTableScanBlocks /
	// minParallelIndexScanBlocks / parallelLeaderParticipation are the
	// parallel GUCs the path model reads (C-19a/b/c; see PlannerSettings for
	// the unit and zero-value rules). `compute_parallel_worker` reads the
	// first three (the index threshold from C-19c's partial index paths),
	// `get_parallel_divisor` the last.
	maxParallelWorkersPerGather int
	minParallelTableScanBlocks  int64
	minParallelIndexScanBlocks  int64
	parallelLeaderParticipation bool

	// otherMemberRel marks the costParams of a search whose one relation is
	// a UNION ALL appendrel member pulled up into the parent query
	// (RELOPT_OTHER_MEMBER_REL, pull_up_simple_union_all): compute_parallel_worker
	// applies its size cutoffs to RELOPT_BASEREL only, because a small member
	// "may well pay off" combined with its siblings (M0146-0132).
	otherMemberRel bool
}

func defaultCostParams() costParams {
	return costParams{
		seqPageCost:       1.0,
		randomPageCost:    4.0,
		cpuTupleCost:      0.01,
		cpuIndexTupleCost: 0.005,
		cpuOperatorCost:   0.0025,
		parallelSetupCost: 1000.0,
		parallelTupleCost: 0.1,
		// PG 18's boot value is "4GB" (guc_tables.c), which in 8 kB blocks is
		// 524288. config/defaults.go registers the string form; the unit
		// conversion is pinned by TestEffectiveCacheSizeMatchesConfigDefault.
		effectiveCacheSize: 4 * 1024 * 1024 * 1024 / blockSizeBytes,
		// take2 P2-03: the budget is work_mem * hash_mem_multiplier
		// (get_hash_memory_limit), expressed through the SAME helper the
		// executor's buildGeometry calls. Writing the bare default here again
		// is what let the two drift apart in the first place.
		workMem:         hashsize.HashMemLimit(hashsize.DefaultMemLimitBytes, hashsize.DefaultHashMemMultiplier),
		hashMemMultiplier: hashsize.DefaultHashMemMultiplier,
		enableHashJoin:  true,
		enableParallelHash: true,
		enableMergeJoin: true,
		enableNestLoop:  true,
		enableSort:      true,
		enableIncrementalSort: true,
		enableSeqScan:   true,
		enableIndexScan: true,
		enableBitmapScan: true,
		enableTidScan:    true,
		enableGatherMerge: true,
		enableHashAgg:     true,

		enableParallelAppend: true,
		enableMemoize:   true,
		enableMaterial:  true,
		geqo:            GeqoEnabled(),
		geqoThreshold:   GeqoThreshold(),
		geqoEffort:      5,
		geqoBias:        2.0,
		// The registered boot values (internal/utils/misc/defaults.go):
		// max_parallel_workers_per_gather = 4 is a deliberate goopg default
		// (PG 18.3 ships 2 — workers here are goroutines, not scarce slots);
		// min_parallel_table_scan_size = 8MB = 1024 blocks,
		// min_parallel_index_scan_size = 512kB = 64 blocks and
		// parallel_leader_participation = on are PG's own.
		maxParallelWorkersPerGather: 4,
		minParallelTableScanBlocks:  8 * 1024 * 1024 / blockSizeBytes,
		minParallelIndexScanBlocks:  512 * 1024 / blockSizeBytes,
		parallelLeaderParticipation: true,
	}
}

// getParallelDivisor reproduces get_parallel_divisor (costsize.c:6474): the
// worker count plus the leader's fractional contribution when
// parallel_leader_participation is on and positive. Yields d(1)=1.7, d(2)=2.4,
// d(3)=3.1, d(w>=4)=w.
func getParallelDivisor(workers int, leaderParticipates bool) float64 {
	d := float64(workers)
	if leaderParticipates {
		leader := 1.0 - 0.3*float64(workers)
		if leader > 0 {
			d += leader
		}
	}
	if d < 1 {
		d = 1
	}
	return d
}

// costSeqscan reproduces cost_seqscan (costsize.c:295): sequential page reads
// plus per-tuple CPU. numQualOps is the number of operator evaluations per tuple
// from the scan's restriction qual. The parallel arm is costParallelSeqscan.
func costSeqscan(cp costParams, relPages int64, relTuples float64, numQualOps float64) Cost {
	run := cp.seqPageCost*float64(relPages) +
		(cp.cpuTupleCost+cp.cpuOperatorCost*numQualOps)*relTuples
	return Cost{Startup: 0, Total: run}
}

// costParallelSeqscan is cost_seqscan's `parallel_workers > 0` arm
// (costsize.c:335-353), the price of ONE worker's share of a partial seq scan.
// It returns the cost and the per-worker row count.
//
// Only the CPU run cost is divided by `get_parallel_divisor`; the disk run
// cost is charged in full to every worker — upstream's comment: "It may be
// possible to amortize some of the I/O cost, but probably not very much,
// because most operating systems already do aggressive prefetching. For now,
// we assume that the disk run cost can't be amortized at all." The row count
// is clamp_row_est(rows / divisor), "the number of tuples processed per
// worker". C-19b (take3 08 §8): this is what makes a partial scan a REAL path
// with a real cost rather than the post-pass's size rule.
func costParallelSeqscan(cp costParams, relPages int64, relTuples, rows, numQualOps float64, workers int) (Cost, float64) {
	d := getParallelDivisor(workers, cp.parallelLeaderParticipation)
	disk := cp.seqPageCost * float64(relPages)
	cpu := (cp.cpuTupleCost + cp.cpuOperatorCost*numQualOps) * relTuples / d
	return Cost{Startup: 0, Total: disk + cpu}, clampRowEst(rows / d)
}

// qualEvalCost is `cost_qual_eval`'s contribution to a join (costsize.c:4700):
// the per-tuple operator cost of a qual list, times the number of tuples the
// operator actually evaluates it on. PG folds this into `cpu_per_tuple` inside
// each final_cost_* function; goopg adds it at the path-generation site
// (pathgen.go) so the same term serves hash, nested loop and — from P5.4c —
// merge without three signature changes.
//
// numQuals counts CONJUNCTS, not operator nodes: one restrictInfo is one
// charge. That matches how `numHashClauses` is already counted by
// hashJoinCost, so the two terms of a hash path's cost use one currency; the
// refinement to a real operator walk belongs with the estimate-audit tooling
// (leftdeep-joins 09 §5), not here.
//
// The tuple count is the CALLER's choice and it is the whole point of the
// function: a nested loop evaluates its quals on the full cross product, a
// hash join only on the tuples that survived the key match. Charging both on
// the join's OUTPUT rows would make a cartesian nested loop look free.
func qualEvalCost(cp costParams, numQuals int, tuples float64) float64 {
	if numQuals <= 0 || !(tuples > 0) {
		return 0
	}
	return cp.cpuOperatorCost * float64(numQuals) * tuples
}

// costSortRun reproduces `cost_tuplesort` (costsize.c:2144, called by
// `cost_sort`): what it costs to sort `inputRows` rows of `ncols` columns.
// Comparison work is charged as STARTUP — the sort must complete before the
// first row emerges — and a per-row emit at run. The caller adds the input
// path's cost.
//
// M0127-P5.9-k added the EXTERNAL-MERGE arm, which the milestone had skipped
// with the note "TPC-H sorts are small dimension outputs". That note was
// falsified by the thing this whole phase builds: a merge join sorts a JOIN
// INPUT, and TPC-H Q12's is 5 997 241 lineitem rows. Skipping the arm was not a
// neutral simplification, because the omission is ASYMMETRIC — the hash rival
// in the very same `addPath` comparison IS charged its spill in full
// (`hashJoinCost`'s `NBatch > 1` term, P5.7-a). A sort that will certainly
// write ~4.7 GB of runs was priced as if it fit in memory while the hash join
// that writes the same data was charged 1.3 M cost units for it, which is
// exactly the "two independently calibrated models competing inside one
// addPath comparison" that design ch. 04 §1 forbids. Measured consequence: the
// PG-shaped search chose Merge Join over a full ordered index scan of `orders`
// for five TPC-H queries where the flag-OFF planner hash-joins, at 2-4x the
// runtime (09 §3.7).
//
// C-13b (P4-04 cost arm) added the third branch: `limitTuples` is
// `cost_tuplesort`'s `limit_tuples` (costsize.c:1898) — the absolute
// count+offset bound the ORDERED upper rel carries, or <= 0 for "no useful
// LIMIT". With a useful bound the middle branch prices the bounded heap-sort
// (`N log2 K` comparisons); without one `output == tuples` and the branch's
// guard is false whenever the disk branch did not fire, which is exactly the
// two-branch shape this function had before. The merge-join side always
// passes -1 (no LIMIT context above an input sort).
//
// `ncols` sizes one row through `hashsize.EntryBytes` — the SAME byte model
// `spillPages` uses for the hash rival's batch files, so the two spill charges
// this function was added to reconcile are denominated in one currency. Zero
// means "column count unknown" and suppresses the disk arm, matching
// `hashJoinCost`'s reading of a zero `innerCols` as "assume no spill": an
// unknown width must not invent an I/O charge. The bounded arm is likewise
// unreachable at ncols == 0 (output_bytes is unknowable there): a bound sort
// of unknown width keeps the quicksort price, never a heap price derived
// from a guessed width.
//
// `avgVarBytes` is the row's variable-width payload, the second argument of
// that same `EntryBytes` — the one `hashJoinCost` has passed as the real
// `innerAvgVarBytes` since M0128-P3.1 while this function passed a literal 0
// (`docs/design/planner-spill-cost-calibration/DESIGN.md` §3.3, Cut 1). A
// sort of text-heavy rows was sized as if every column were fixed-width,
// which under-charges the spill in the direction §3.2 already errs. Callers
// hand in the rel's `AvgVarBytes`; zero stays a legitimate value ("no
// ANALYZE, or every column fixed-width") and changes nothing.
func costSortRun(cp costParams, inputRows float64, ncols int, avgVarBytes float64, limitTuples float64) Cost {
	return costSortRunWithWidth(cp, inputRows, ncols, avgVarBytes, limitTuples, 0, "direct")
}

// costSortRunWithWidth is costSortRun with the path-target width that PG's
// relation_byte_size consumes. Width is planner-only: Goopg's EntryBytes stays
// the executor currency, and the costing fallback when width is not valid.
func costSortRunWithWidth(cp costParams, inputRows float64, ncols int, avgVarBytes float64, limitTuples float64, width int, caller string) Cost {
	rawInputRows := inputRows
	// "We want to be sure the cost of a sort is never estimated as zero, even
	// if passed-in tuple count is zero. Besides, mustn't do log(0)..."
	// (costsize.c) — PG clamps rather than returning zero, and a zero here
	// would make a sort of a collapsed estimate free, which is the failure mode
	// P5.9-j closed on the nested-loop side.
	tuples := inputRows
	if tuples < 2.0 {
		tuples = 2.0
	}
	comparisonCost := 2.0 * cp.cpuOperatorCost
	// `output_tuples` (costsize.c:1918): the bound, when useful.
	output := tuples
	if limitTuples > 0 && limitTuples < tuples {
		output = limitTuples
	}
	startup := comparisonCost * tuples * math.Log2(tuples)

	currency := "goopg"
	goopgInputBytes, goopgOutputBytes := 0.0, 0.0
	pgInputBytes, pgOutputBytes := 0.0, 0.0
	goopgBranch, pgBranch := "unknown-width", "unknown-width"
	if cp.workMem > 0 {
		goopgValid := ncols > 0
		if goopgValid {
			goopgInputBytes = tuples * hashsize.EntryBytes(ncols, avgVarBytes)
			goopgOutputBytes = output * hashsize.EntryBytes(ncols, avgVarBytes)
		}
		// cost_tuplesort computes input_bytes before clamping tuples to two,
		// then either reuses that exact input volume or computes a bounded
		// output volume after the clamp. Both currencies are computed so the
		// trace can expose them; the PG one is elected whenever its width is
		// valid (the goopg one is the fallback for an unknown width).
		pgValid := false
		if input, ok := pgRelationByteSize(rawInputRows, width); ok {
			pgInputBytes = input
			pgOutputBytes = input
			if limitTuples > 0 && limitTuples < tuples {
				pgOutputBytes, pgValid = pgRelationByteSize(output, width)
			} else {
				pgValid = true
			}
		}
		goopgBranch = sortByteBranch(cp, tuples, output, goopgInputBytes, goopgOutputBytes, goopgValid)
		pgBranch = sortByteBranch(cp, tuples, output, pgInputBytes, pgOutputBytes, pgValid)
		inputBytes, branch := goopgInputBytes, goopgBranch
		if pgValid {
			inputBytes, branch = pgInputBytes, pgBranch
			currency = "pg"
		}
		switch branch {
		case "disk":
			// Disk-based sort of all the tuples (costsize.c:1936): the
			// page/run math still sizes the INPUT — every tuple is
			// written and re-read — while the branch itself is chosen on
			// the OUTPUT size, so a bounded sort that fits in memory
			// never spills. Without a bound output == tuples and this
			// is the old condition exactly.
			npages := math.Ceil(inputBytes / blockSizeBytes)
			nruns := inputBytes / float64(cp.sortMem())
			mergeorder := tuplesortMergeOrder(cp.sortMem())
			logRuns := 1.0
			if nruns > mergeorder {
				logRuns = math.Ceil(math.Log(nruns) / math.Log(mergeorder))
			}
			npageaccesses := 2.0 * npages * logRuns
			// "Assume 3/4ths of accesses are sequential, 1/4th are not."
			startup += npageaccesses * (cp.seqPageCost*0.75 + cp.randomPageCost*0.25)
		case "bounded":
			// Bounded heap-sort keeping just K tuples in memory
			// (costsize.c:1960): N log2 K comparisons with the slightly
			// higher constant PG tweaks for curve continuity at the
			// crossover (tuples == 2*output prices identically to the
			// quicksort arm below). Without a bound output == tuples
			// and neither disjunct can fire past the disk branch, so
			// the merge side's number is unchanged.
			startup = comparisonCost * tuples * math.Log2(2.0*output)
		}
	}
	tracePGSortRelationBytes(caller, rawInputRows, tuples, output, limitTuples, width,
		goopgInputBytes, goopgOutputBytes, pgInputBytes, pgOutputBytes, goopgBranch, pgBranch, currency)

	// "a small amount (arbitrarily set equal to operator cost) per extracted
	// tuple" — NOT cpu_tuple_cost, because a Sort does no qual-checking or
	// projection.
	return Cost{Startup: startup, Total: startup + cp.cpuOperatorCost*tuples}
}

// sortMem is work_mem itself, the memory of a sort or a tuplestore: only hash tables
// get hash_mem_multiplier times as much.
func (cp costParams) sortMem() int64 {
	if cp.hashMemMultiplier > 1 {
		return int64(float64(cp.workMem) / cp.hashMemMultiplier)
	}
	return cp.workMem
}

func sortByteBranch(cp costParams, tuples, output, inputBytes, outputBytes float64, valid bool) string {
	if !valid || cp.workMem <= 0 {
		return "unknown-width"
	}
	sortMemBytes := float64(cp.sortMem())
	if outputBytes > sortMemBytes {
		return "disk"
	}
	if tuples > 2*output || inputBytes > sortMemBytes {
		return "bounded"
	}
	return "memory"
}

// costIncrementalSort is `cost_incremental_sort` (costsize.c:2000-2126): the
// cost of sorting input that already arrives ordered by a leading prefix of
// the requested pathkeys, one group per distinct value of that prefix. It
// estimates the cost of fully sorting a single average-sized group with
// `costSortRunWithWidth` (the same `cost_tuplesort` this package already
// uses for a from-scratch Sort — `sortPathForBounded`'s producer), then
// blends that per-group price across `inputGroups` groups plus two small
// per-tuple/per-group bookkeeping terms PG itself charges for detecting
// group boundaries and resetting the tuplesort between groups.
//
// `inputGroups` is `estimate_num_groups`'s result over the presorted-key
// prefix (`costsize.c:2078`) — this composition takes it as a caller-
// supplied number rather than computing it internally, the same split
// `costSortRunWithWidth` already uses for `ncols`/`avgVarBytes`/`width`
// (caller-computed, not re-derived here). That keeps this function callable
// with synthetic numbers in a unit test today; the still-unbuilt wiring step
// (Finding 3, table row 3 of the S7 design doc) is what will call goopg's
// `estimateNumGroups` over the presorted key list and pass the result in —
// this function itself has zero production callers, same groundwork posture
// as `pathkeysCountContainedIn`.
//
// `comparisonCost` is always 0 at PG's own call site (`costsize.c:3701`,
// the merge-join outer-sort case, the only real caller `cost_incremental_sort`
// has upstream): `cost_tuplesort` adds its own `2*cpu_operator_cost` to a
// *local copy* of the parameter, so the 0 that reaches this function's
// per-tuple overhead term is not a simplification, it is what upstream
// actually does. `costSortRunWithWidth` already encodes that same "always
// 0, always +2*cpu_operator_cost internally" convention, so this function
// follows it rather than exposing a comparisonCost parameter nothing would
// ever set to nonzero.
func costIncrementalSort(cp costParams, inputCost Cost, inputTuples float64, inputGroups float64, ncols int, avgVarBytes float64, limitTuples float64, width int) Cost {
	if inputTuples < 2.0 {
		inputTuples = 2.0
	}
	// Defensive clamp only: PG's own `input_groups` source
	// (`estimate_num_groups`) already guarantees `1 <= input_groups <=
	// input_tuples`; this composition re-asserts that invariant on its
	// caller-supplied number rather than trusting it, since a bad group
	// count would divide by (near) zero below.
	if inputGroups < 1.0 {
		inputGroups = 1.0
	}
	if inputGroups > inputTuples {
		inputGroups = inputTuples
	}

	inputRunCost := inputCost.Total - inputCost.Startup
	groupTuples := inputTuples / inputGroups
	groupInputRunCost := inputRunCost / inputGroups

	group := costSortRunWithWidth(cp, groupTuples, ncols, avgVarBytes, limitTuples, width, "incremental-sort-group")
	groupStartupCost := group.Startup
	groupRunCost := group.Total - group.Startup

	// "Startup cost of incremental sort is the startup cost of its first
	// group plus the cost of its input."
	startup := groupStartupCost + inputCost.Startup + groupInputRunCost

	// "After we started producing tuples from the first group, the cost of
	// producing all the tuples is given by the cost to finish processing
	// this group, plus the total cost to process the remaining groups, plus
	// the remaining cost of input."
	run := groupRunCost + (groupRunCost+groupStartupCost)*(inputGroups-1) + groupInputRunCost*(inputGroups-1)

	// "Incremental sort adds some overhead by itself. Firstly, it has to
	// detect the sort groups. This is roughly equal to one extra copy and
	// comparison per tuple." (comparisonCost folded in as 0 — see doc above.)
	run += cp.cpuTupleCost * inputTuples

	// "Additionally, we charge double cpu_tuple_cost for each input group to
	// account for the tuplesort_reset that's performed after each group."
	run += 2.0 * cp.cpuTupleCost * inputGroups

	return Cost{Startup: startup, Total: startup + run}
}

// costAgg is `cost_agg` (costsize.c:2682) for SORTED and HASHED — C-15's
// replacement for the three aggregate rules' outcome-guessing. (The PLAIN
// candidate is priced by the HASHED arm at 0 group columns and 1 group,
// which is term-for-term PG's PLAIN arm: no grouping comparisons, trans
// per input tuple, final once, emit once. No third enum value exists, by
// the same zero-value discipline that keeps ungrouped nodes hashed today.)
// Inputs mirror upstream's: per-aggregate trans/final costs, group-column
// count, group count, and the input's cost/rows. inWidth is the spill arm's
// `input_width` — the aggregate input's pathtarget width (see the tail).
//
// AggClauseCosts (F3): goopg's catalog HAS procost but the planner never
// reads it, so trans charges cpu_operator_cost per aggregate per input row
// and final charges cpu_operator_cost per output group, with zero startup
// terms — the legacy display number's shape with upstream's trans/final,
// per-input/per-group structure, which is what lets real procost plug in
// later. SORTED and HASHED therefore share exactly the same total CPU cost
// and differ only in startup (streams vs blocking), so sorted-wins-iff-
// input-ordered falls out without a special case (costsize.c:2720-2732).
//
// A spill arm DOES exist at the function tail (added by R3). `aggregateOp`
// still aggregates in memory with no spill path; the arm's purpose is not to
// predict goopg I/O but to express "this hash table does not fit", which the
// tail comment explains. inWidth decides whether the arm fires and sizes
// both its hash entry and its spilled pages, as `input_width` does in PG
// (M0141-S2a-fix2r-a; see the tail comment).
// costAggSortedRollup is cost_agg's AGG_SORTED arm as create_groupingsets_path
// (pathnode.c) charges it for a grouping-sets rollup (M0146-0009o). Unlike
// costAgg it never turns an aggregate-free grouping into cost_group's Group
// path: PG plans GROUP BY ROLLUP / GROUPING SETS through
// create_groupingsets_path whether or not there are aggregates, so every
// group pays its cpu_tuple_cost emit.
func costAggSortedRollup(cp costParams, inputRows, inputStartup, inputTotal float64, numGroupCols int, numGroups float64, ac aggCosts) Cost {
	tuples := inputRows
	if tuples < 0 {
		tuples = 0
	}
	groups := numGroups
	if groups < 1 {
		groups = 1
	}
	total := inputTotal + ac.transPerTuple*tuples + cp.cpuOperatorCost*float64(numGroupCols)*tuples +
		ac.finalPerGroup*groups + cp.cpuTupleCost*groups
	return Cost{Startup: inputStartup, Total: total}
}

func costAgg(cp costParams, strategy AggStrategy, inputRows, inputStartup, inputTotal float64, numGroupCols int, numGroups float64, nAggs int, inWidth int) Cost {
	return costAggClause(cp, strategy, inputRows, inputStartup, inputTotal, numGroupCols, numGroups, nAggs, inWidth,
		legacyAggCosts(cp, nAggs))
}

// costAggNode is costAggClause for one of the arms of agg. A GROUP BY of
// constants only (GroupedNoKeys) goes through the arms of the plain aggregate,
// but PostgreSQL has AGG_SORTED with no columns there, or a Group without
// aggregates: the group starts with its first row. Serial, partial and finalize
// arms have to agree, or one of them wins by its startup cost alone.
func costAggNode(cp costParams, agg *Aggregate, strategy AggStrategy, inputRows, inputStartup, inputTotal float64, numGroupCols int, numGroups float64, inWidth int, ac aggCosts) Cost {
	if agg.GroupedNoKeys && numGroupCols == 0 {
		if len(agg.Aggs) == 0 && !agg.DroppedAggs {
			return Cost{Startup: inputStartup, Total: inputTotal}
		}
		strategy = AggStrategySorted
	}
	return costAggClause(cp, strategy, inputRows, inputStartup, inputTotal, numGroupCols, numGroups, len(agg.Aggs), inWidth, ac)
}

// costAggClause is cost_agg (costsize.c) over the AggClauseCosts that
// get_agg_clause_costs computed for the node's split mode (aggClauseCosts,
// M0146-0221). costAgg prices every aggregate at one cpu_operator_cost per
// input tuple and per group, whatever the split, which is the call sites'
// pre-port behaviour.
func costAggClause(cp costParams, strategy AggStrategy, inputRows, inputStartup, inputTotal float64, numGroupCols int, numGroups float64, nAggs int, inWidth int, ac aggCosts) Cost {
	tuples := inputRows
	if tuples < 0 {
		tuples = 0
	}
	groups := numGroups
	if groups < 1 {
		groups = 1
	}
	transPerTuple := ac.transPerTuple
	finalPerGroup := ac.finalPerGroup
	groupCmpPerTuple := cp.cpuOperatorCost * float64(numGroupCols)

	if strategy == AggStrategySorted && nAggs == 0 && numGroupCols > 0 {
		// M0146-0023: GROUP BY without aggregates is PG's Group path,
		// priced by cost_group (costsize.c): the input plus one
		// comparison per grouping column per input tuple — no per-group
		// emit charge, unlike cost_agg's AGG_SORTED arm below.
		return Cost{Startup: inputStartup,
			Total: inputTotal + groupCmpPerTuple*tuples}
	}
	if strategy == AggStrategySorted {
		// Streams: startup is the input's; total adds trans + grouping
		// comparisons per input tuple, final + emit per group.
		startup := inputStartup
		total := inputTotal + transPerTuple*tuples + groupCmpPerTuple*tuples +
			finalPerGroup*groups + cp.cpuTupleCost*groups
		return Cost{Startup: startup, Total: total}
	}

	// SORTED and HASHED block on the input the same way: startup is the
	// input's total, plus trans per input tuple. (PLAIN reaches here only
	// via the HASHED arm at 0 group columns / 1 group — see above.)
	startup := inputTotal + transPerTuple*tuples
	if strategy == AggStrategyHashed {
		// Hash computation per input tuple.
		startup += groupCmpPerTuple * tuples
	}
	total := startup + finalPerGroup*groups + cp.cpuTupleCost*groups
	if numGroupCols == 0 {
		startup += finalPerGroup // AGG_PLAIN has its one row done then
	}

	// SPILL ARM (R3, plan-parity-fix-take2) — `cost_agg`'s AGG_HASHED tail
	// (costsize.c:2783-2840). This arm used to be absent, and the comment
	// that stood here explained why: goopg's `aggregateOp` aggregates in
	// memory with no spill path, so the pages charged here are I/O that
	// never happens.
	//
	// Reinstated because the charge's PURPOSE is not to predict goopg's
	// I/O — it is to express "this hash table does not fit". That fact is
	// true of goopg too, and more so: goopg cannot spill in response to
	// it. Without the arm a 100-million-group hash table priced exactly
	// like a ten-group one while the sorted rival always paid a full Sort,
	// so hash won every large grouping by construction. Measured over
	// TPC-DS SF0.5: goopg emitted `GroupAggregate` 1x / `HashAggregate`
	// 133x where PG 18.3 emits 100x / 29x, with the sorted candidate
	// present on both sides. The arm steers those to `GroupAggregate`,
	// whose input Sort goopg CAN spill — it removes an OOM exposure
	// rather than adding one.
	//
	// The prior objection also recorded a timing move (Q13 5.67 s ->
	// 8.71 s). Under this workstream's rule a plan that matches PG is not
	// a regression however slow, and the parity half of that objection was
	// measured against references later shown to be invalid (a stale
	// serial PG fixture; a 128x work_mem gap) — see
	// docs/design/not_ralph/plan_parity_fix_take2/r3-hashagg-spill/DESIGN.md §2.
	//
	// Note the arm is INERT below the memory threshold: `hashAggSetLimits`
	// returns early when the groups fit, which collapses nbatches to 1 and
	// depth to 0, so a grouping that fits prices bit-identically to before.
	// Byte currency of this arm (M0141-S2a-fix2r-a): PG hands one and the
	// same `input_width` — the input path's pathtarget width — to
	// `hash_agg_entry_size` and to the `relation_byte_size` pages term
	// (costsize.c:2801-2802, :2824). inWidth is that width: the
	// `get_typavgwidth` sum over the columns the aggregate reads
	// (`aggInputPGWidth`), so the arm fires exactly when PG's hash table
	// outgrows hash_mem.
	//
	// History: M0141-S2a-fix2r priced both terms in
	// `hashsize.EntryBytes(ncols, avgVar)` (48*ncols + 24 + avgVar), goopg's
	// executor-row footprint, reasoning that the SORTED rival is priced in
	// that currency too. But PG prices the rival in `input_width` as well,
	// and the executor footprint is about 5x PG's width: TPC-DS Q4's
	// `year_total` store arm (2.6M groups) priced a 3 GB hash table, spilled,
	// and lost to a parallel sort where PG's 213-byte rows fit in 1 GB and
	// hash. The fix2r guard widening (a fixed-width input prices a real
	// footprint) stands: any known width fires the arm.
	//
	// The arm never changes which rows a plan returns, only its cost.
	if strategy == AggStrategyHashed && inWidth > 0 {
		width := float64(inWidth)
		entry := ac.hashEntrySize(nAggs, width)
		memLimit, ngroupsLimit, numPartitions := hashAggSetLimits(cp, entry, groups)
		nbatches := math.Max(groups*entry/memLimit, groups/ngroupsLimit)
		nbatches = math.Max(math.Ceil(nbatches), 1)
		if numPartitions < 2 {
			numPartitions = 2
		}
		depth := math.Ceil(math.Log(nbatches) / math.Log(float64(numPartitions)))
		if depth > 0 {
			// `relation_byte_size(input_tuples, input_width) / BLCKSZ`.
			bytes, _ := pgRelationByteSize(tuples, inWidth)
			pages := bytes / float64(blockSizeBytes)
			// "HashAgg has somewhat worse IO behavior than Sort on typical
			// hardware/OS combinations" — PG's explicit generic penalty.
			written := pages * depth * 2.0
			read := pages * depth * 2.0
			// Writes accrue to startup AND total; reads only to total.
			spillCPU := depth * tuples * 2.0 * cp.cpuTupleCost
			startup += written*cp.randomPageCost + spillCPU
			total += written*cp.randomPageCost + read*cp.seqPageCost + spillCPU
		}
	}

	return Cost{Startup: startup, Total: total}
}

// hashAggEntrySize is `hash_agg_entry_size` (nodeAgg.c:1701): the bytes one
// group occupies in the aggregate's hash table — `TupleHashEntrySize()`
// (sizeof(TupleHashEntryData), 16 bytes: executor.h:165, execnodes.h:842),
// the MAXALIGNed minimal tuple, and one AggStatePerGroupData per transition.
// (Before M0141-S2a-fix2r-a the TupleHashEntrySize term was omitted.)
//
// transitionSpace is allocated outside of the tuple, by an AllocSet, which rounds
// up to a power of two.
func hashAggEntrySize(numTrans int, tupleWidth float64, transitionSpace int) float64 {
	const (
		tupleHashEntrySize       = 16 // sizeof(TupleHashEntryData)
		sizeofMinimalTupleHeader = 16 // MAXALIGN(SizeofMinimalTupleHeader)
		perGroupDataSize         = 16 // sizeof(AggStatePerGroupData)
		maxAlign                 = 8
	)
	tupleSize := float64(sizeofMinimalTupleHeader) + tupleWidth
	// MAXALIGN(tupleSize)
	tupleChunk := math.Ceil(tupleSize/maxAlign) * maxAlign
	chunk := 0
	if transitionSpace > 0 {
		chunk = 8 + 1<<bits.Len(uint(transitionSpace-1)) // CHUNKHDRSZ, pg_nextpower2_size_t
	}
	return tupleHashEntrySize + tupleChunk + float64(numTrans*perGroupDataSize) + float64(chunk)
}

// hashEntrySize is hashAggEntrySize for the aggregates that ac is the cost of.
func (ac aggCosts) hashEntrySize(nAggs int, tupleWidth float64) float64 {
	if ac.transStates >= 0 {
		nAggs = ac.transStates
	}
	return hashAggEntrySize(nAggs, tupleWidth, ac.transitionSpace)
}

// hashAggSetLimits is `hash_agg_set_limits` (nodeAgg.c:1809). `cp.workMem` is
// already `get_hash_memory_limit()` — work_mem times hash_mem_multiplier, in
// bytes — so it is used directly.
//
// The early return is load-bearing for R3: when the groups fit, the caller's
// nbatches collapses to 1 and its depth to 0, so the spill arm charges exactly
// nothing and no in-memory grouping can change plan.
func hashAggSetLimits(cp costParams, entrySize, inputGroups float64) (memLimit, ngroupsLimit float64, numPartitions int) {
	hashMemLimit := float64(cp.workMem)
	if hashMemLimit <= 0 || entrySize <= 0 {
		// No budget to reason about: behave as if everything fits, which is
		// the pre-R3 price.
		return math.MaxFloat64, math.MaxFloat64, 0
	}
	if inputGroups*entrySize <= hashMemLimit {
		return hashMemLimit, hashMemLimit / entrySize, 0
	}
	npartitions := hashAggChooseNumPartitions(hashMemLimit, inputGroups, entrySize)
	// HASHAGG_READ_BUFFER_SIZE + HASHAGG_WRITE_BUFFER_SIZE * npartitions,
	// both BLCKSZ.
	partitionMem := float64(blockSizeBytes) + float64(blockSizeBytes)*float64(npartitions)
	// "Don't set the limit below 3/4 of hash_mem."
	if hashMemLimit > 4*partitionMem {
		memLimit = hashMemLimit - partitionMem
	} else {
		memLimit = hashMemLimit * 0.75
	}
	if memLimit > entrySize {
		ngroupsLimit = memLimit / entrySize
	} else {
		ngroupsLimit = 1
	}
	return memLimit, ngroupsLimit, npartitions
}

// hashAggChooseNumPartitions is `hash_choose_num_partitions` (nodeAgg.c:412):
// enough partitions that each is likely to fit, capped so the open partition
// files cannot themselves eat more than a quarter of hash_mem, then rounded UP
// to a power of two (PG derives the count from ceil(log2()) bits).
func hashAggChooseNumPartitions(hashMemLimit, inputGroups, entrySize float64) int {
	const (
		partitionFactor = 1.50 // HASHAGG_PARTITION_FACTOR
		minPartitions   = 4    // HASHAGG_MIN_PARTITIONS
		maxPartitions   = 1024 // HASHAGG_MAX_PARTITIONS
	)
	partitionLimit := (hashMemLimit*0.25 - float64(blockSizeBytes)) / float64(blockSizeBytes)
	memWanted := partitionFactor * inputGroups * entrySize
	dpartitions := 1 + memWanted/hashMemLimit
	if dpartitions > partitionLimit {
		dpartitions = partitionLimit
	}
	if dpartitions < minPartitions {
		dpartitions = minPartitions
	}
	if dpartitions > maxPartitions {
		dpartitions = maxPartitions
	}
	// my_log2 is ceil(log2(n)); the count is then 1 << bits.
	bits := int(math.Ceil(math.Log2(dpartitions)))
	if bits < 0 {
		bits = 0
	}
	return 1 << bits
}

// tuplesortMergeOrder is `tuplesort_merge_order` (tuplesort.c): how many input
// tapes one merge pass can afford out of `allowedMem`, which is what turns a
// run count into a PASS count.
//
// The constants are upstream's, and they are the reason a 512 MB budget almost
// never multi-passes: MAXORDER caps the fan-in at 500 runs per pass, and
// goopg's default budget already buys that cap outright.
func tuplesortMergeOrder(allowedMem int64) float64 {
	const (
		tapeBufferOverhead = blockSizeBytes      // TAPE_BUFFER_OVERHEAD
		mergeBufferSize    = blockSizeBytes * 32 // MERGE_BUFFER_SIZE
		minOrder           = 6.0                 // MINORDER
		maxOrder           = 500.0               // MAXORDER
	)
	mOrder := float64(allowedMem) / float64(2*tapeBufferOverhead+mergeBufferSize)
	if mOrder < minOrder {
		mOrder = minOrder
	}
	if mOrder > maxOrder {
		mOrder = maxOrder
	}
	return mOrder
}

// hashJoinInputs is everything hashJoinCost needs that is not a GUC — the
// argument set of `initial_cost_hashjoin`, named for the upstream fields it
// stands in for. It is a struct rather than eight positional parameters because
// three of them are counts (`numHashClauses`, `outerCols`, `innerCols`) that no
// compiler check would keep in order.
type hashJoinInputs struct {
	// outer / inner are the two input paths' costs; outerRows / innerRows are
	// those paths' OWN row counts (`outer_path->rows` / `inner_path->rows`,
	// costsize.c:4170-4171), which for a parameterised inner is the per-probe
	// count and not the rel's total. See Path.Rows.
	outer, inner         Cost
	outerRows, innerRows float64

	// outputRows is the join's result cardinality (PG's `hashjointuples`).
	outputRows float64

	// numHashClauses is `list_length(hashclauses)`: one cpu_operator_cost per
	// clause is charged per input row on both sides.
	numHashClauses int

	// hashQualCost is final_cost_hashjoin's `hash_qual_cost.per_tuple`:
	// cost_qual_eval over the hash clauses (hashClausesPerTuple), which the
	// bucket walk pays per comparison. A key that is an expression
	// (`(a - 53) = b`) costs its operators too (M0146-0116). Zero falls back
	// to one cpu_operator_cost per clause.
	hashQualCost float64

	// qualPerTuple is final_cost_hashjoin's `qp_qual_cost.per_tuple`: the
	// join's non-hash quals (joinQualPerTuple, correlated SubPlans priced per
	// call). PG charges it with cpu_tuple_cost on hashjointuples — the
	// matched outer rows of an inner-unique / semi / anti join, the hash
	// clauses' approx_tuple_count otherwise — not on the join's output rows
	// (M0146-0012a slice C: TPC-H Q17's correlated Join Filter pays 10 calls
	// in PG, not one per output row).
	qualPerTuple float64

	// outerCols / innerCols are the COLUMN COUNTS of the two sides' rows.
	//
	// PG passes `pathtarget->width` in bytes here, because a PG hash entry is a
	// packed MinimalTuple whose size follows the byte width. goopg's is a
	// `[]Datum` of 48-byte structs, so its size follows the COLUMN COUNT — and
	// the executor's own call (`joinOp.buildGeometry`) passes exactly
	// `len(schema)`. Passing anything else here (a byte width, say) would size
	// the same build differently on the two sides of the sibling-path rule and
	// reintroduce the divergence `internal/hashsize` exists to prevent: a cost
	// model that believes a build fits and an executor that spills.
	//
	// Zero means "unknown", and prices the join as never spilling — the
	// pre-P5.7 behaviour. `relNCols` is the production source and never
	// returns zero for a rel the search built.
	outerCols, innerCols int

	// outerAvgVarBytes / innerAvgVarBytes are the average total variable-width
	// payload per row of each side — the `avgVarBytes` parameter of
	// innerBuckets give `innerbucketsize`, the share of the inner relation in
	// one bucket. None means "no usable statistic" and suppresses the
	// bucket-walk term entirely. take2 P2-11.
	innerBuckets hashKeyBuckets

	// final carries the fail-closed INNER-only evidence that selects the
	// inner-unique branch of final_cost_hashjoin. Its zero value preserves the
	// existing non-unique bucket-walk result exactly.
	final hashJoinFinalCostInput

	// outerWidth / innerWidth are emitted PG-style byte widths. R91 feeds the
	// inner one to planner-private virtual buckets. R108's default-off
	// experiment additionally uses both only for PG's planner page-size spill
	// price; neither field can affect Goopg executor map sizing.
	outerWidth, innerWidth int

	// `hashsize.Choose`. Populated from RelOptInfo.AvgVarBytes; zero when no
	// ANALYZE stats exist (correct for fixed-width relations). M0128-P3.1.
	outerAvgVarBytes, innerAvgVarBytes float64

	// parallelHash is initial_cost_hashjoin's `parallel_hash` (costsize.c:4165):
	// innerRows is then the PER-PARTICIPANT count of a partial inner, and only
	// the table geometry uses the total (inner_path_rows_total = rows ×
	// get_parallel_divisor, :4209-4210) under the combined budget
	// (ExecChooseHashTableSize's try_combined_hash_mem: hash_mem ×
	// (parallel_workers + 1), nodeHash.c:699-707). Every CPU term keeps the
	// per-participant rows, as PG's does. M0146-0002.
	parallelHash    bool
	innerRowsTotal  float64
	parallelWorkers int
}

// hashGeometryInputs returns the inner row count and memory budget the hash
// table geometry is solved for: the path's own rows and hash_mem, or — for a
// Parallel Hash — the total rows and the combined budget of every participant.
func (in hashJoinInputs) hashGeometryInputs(cp costParams) (float64, int64) {
	if !in.parallelHash {
		return in.innerRows, cp.workMem
	}
	return in.innerRowsTotal, cp.workMem * int64(in.parallelWorkers+1)
}

// hashJoinCost reproduces initial_cost_hashjoin + final_cost_hashjoin
// (costsize.c:4160/:4275) at milestone fidelity: build the inner side (charged
// as startup — the hash table must be complete before probing) and probe the
// outer, plus the batch I/O of the spill the executor will actually perform.
//
// M0127-P5.7-a: the spill term. `hashsize.Choose` is the SAME function
// `joinOp.buildGeometry` calls, so `NBatch > 1` here means the executor will
// really write batch files, and PG's charge for them applies verbatim
// (costsize.c:4239-4248): the inner is written once (startup — it happens
// during the build) and then the inner is read back and the outer is written
// and read, all at seq_page_cost.
//
// It REPLACES an unconditional `seq_page_cost * innerRows/100` charge added by
// M0126-0013 as a stand-in deterrent against building on huge intermediates.
// That term cited costsize.c:4166 for a page charge PG does not make there:
// upstream charges pages only under `numbatches > 1`, and charges them for the
// SPILL, not for the resident table. Its stand-in was also monotone in
// innerRows, so it penalised a 6 M-row build that fits work_mem exactly as much
// as one that does not — which is the distinction that decides the plan.
// leftdeep-joins 04 §4, 06 §5.
func hashJoinCost(cp costParams, in hashJoinInputs) Cost {
	geoRows, geoMem := in.hashGeometryInputs(cp)
	geometry, geometryOK := pgHashGeometry(geoRows, in.innerWidth, geoMem)
	virtualBuckets := math.Inf(1)
	if geometryOK && geometry.virtualBuckets > 0 {
		virtualBuckets = float64(geometry.virtualBuckets)
	}
	innerBucketSize, innerMcvFreq := in.innerBuckets.fraction(virtualBuckets), in.innerBuckets.mcvFreq()
	if in.final.uniquePathInner && geometryOK {
		innerBucketSize, innerMcvFreq = 1/virtualBuckets, 0
	}
	// Build: read + hash every inner row, all before the first probe.
	build := (cp.cpuOperatorCost*float64(in.numHashClauses)+cp.cpuTupleCost)*in.innerRows + in.inner.Total

	startup := in.outer.Startup + build
	// Probe: hash each outer key and walk its bucket; emit each match.
	run := (in.outer.Total - in.outer.Startup) +
		cp.cpuOperatorCost*float64(in.numHashClauses)*in.outerRows

	hashQual := in.hashQualCost
	if hashQual == 0 {
		hashQual = cp.cpuOperatorCost * float64(in.numHashClauses)
	}

	// The geometry the executor will pick for this build. Skew buckets and the
	// parallel combined budget are absent on both sides alike (06 §6).
	// take2 P2-11: the bucket walk. PG charges
	//
	//	run_cost += hash_qual_cost.per_tuple * outer_matched_rows *
	//	            clamp_row_est(inner_path_rows * innerbucketsize) * 0.5
	//
	// (final_cost_hashjoin) — the comparisons a probe performs walking its
	// bucket. Without it a hash join on a low-ndistinct key is priced exactly
	// like one on a unique key, which is the degeneracy Q78 hit.
	//
	// innerBuckets == nil means "no usable statistic"; the term is then
	// SKIPPED rather than guessed, so a stats-less plan costs exactly as it did
	// before this change.
	if in.final.innerUnique || in.final.earlyExit {
		// PG's rint() uses round-to-even. The factor was derived once in total
		// relation coordinates; outerRows is this serial or partial candidate's
		// path coordinate.
		outerMatched := math.RoundToEven(in.outerRows * in.final.outerMatchFrac)
		if innerBucketSize > 0 {
			innerScanFrac := 2.0 / (math.Max(1.0, in.final.matchCount) + 1.0)
			bucketTuples := clampRowEst(in.innerRows * innerBucketSize * innerScanFrac)
			run += hashQual * outerMatched * bucketTuples * 0.5
		}
		// PG's hashjointuples in this branch is outer_matched_rows, not the
		// join's result cardinality (M0146-0005e); for ANTI it is the
		// unmatched rows.
		cpuPerTuple := cp.cpuTupleCost + in.qualPerTuple
		if in.final.anti {
			run += cpuPerTuple * (in.outerRows - outerMatched)
		} else {
			run += cpuPerTuple * outerMatched
		}

		// R91: final_cost_hashjoin prices unmatched inner-unique probes against
		// PG's packed-tuple virtual buckets, not Goopg's map capacity. The
		// bucket walk pays hash_qual_cost.per_tuple (hashQual).
		if geometryOK {
			unmatched := in.outerRows - outerMatched
			if unmatched > 0 {
				bucketTuples := clampRowEst(in.innerRows / float64(geometry.virtualBuckets))
				run += hashQual * unmatched * bucketTuples * 0.05
			}
		}
	} else {
		if innerBucketSize > 0 {
			bucketTuples := clampRowEst(in.innerRows * innerBucketSize)
			run += hashQual * in.outerRows * bucketTuples * 0.5
		}
		// PG's hashjointuples here is approx_tuple_count over the hash
		// clauses and the two paths' own rows (M0146-0005e).
		tuples := in.outputRows
		if in.final.hashClauseSel > 0 {
			tuples = clampRowEst(in.final.hashClauseSel * in.outerRows * in.innerRows)
		}
		run += (cp.cpuTupleCost + in.qualPerTuple) * tuples
	}

	// The rows of the most common value are all in one batch. If they do not fit
	// into the memory, hash only if there is no other way.
	if in.innerWidth > 0 && relationByteSize(clampRowEst(in.innerRows*innerMcvFreq), in.innerWidth) > float64(cp.workMem) {
		startup += disableCost
	}

	batchStartup, batchRun := hashJoinBatchCost(cp, in)
	startup += batchStartup
	run += batchRun
	return Cost{Startup: startup, Total: startup + run}
}

// disableCost is disable_cost of costsize.c.
const disableCost = 1e10

// hashJoinInitialCost is initial_cost_hashjoin (costsize.c): the build, the
// probe's hashing and the batch I/O — everything hashJoinCost charges before
// final_cost_hashjoin's bucket walk and per-tuple CPU. It is the lower bound
// the join-path prechecks compare (add_partial_path_precheck, M0146-0231).
func hashJoinInitialCost(cp costParams, in hashJoinInputs) Cost {
	startup := in.outer.Startup + in.inner.Total +
		(cp.cpuOperatorCost*float64(in.numHashClauses)+cp.cpuTupleCost)*in.innerRows
	run := (in.outer.Total - in.outer.Startup) +
		cp.cpuOperatorCost*float64(in.numHashClauses)*in.outerRows
	batchStartup, batchRun := hashJoinBatchCost(cp, in)
	startup += batchStartup
	run += batchRun
	return Cost{Startup: startup, Total: startup + run}
}

// hashJoinBatchCost is initial_cost_hashjoin's batch I/O: nothing for a
// single-batch build, else the inner written once at startup and both sides'
// pages over the run.
func hashJoinBatchCost(cp costParams, in hashJoinInputs) (startup, run float64) {
	// R108 (promoted by M0147-0021). PG decides hash-table batches using packed
	// HashJoinTuple geometry (ExecChooseHashTableSize), then prices its batch
	// I/O through the distinct heap-tuple page_size formula
	// (initial_cost_hashjoin). It must not become an executor claim: map
	// capacity and actual spills remain hashsize.Choose, which also prices the
	// batches when a PG width is unknown.
	if geometry := pgHashTupleSpillGeometryFor(in, cp); geometry.usePG {
		if geometry.hash.numBatches > 1 {
			startup = cp.seqPageCost * geometry.innerPages
			run = cp.seqPageCost * (geometry.innerPages + 2*geometry.outerPages)
		}
		return startup, run
	}

	// M0128-P3.1: avgVarBytes from column stats replaces the hardcoded zero.
	sizing := hashsize.Choose(in.innerRows, in.innerCols, in.innerAvgVarBytes, cp.workMem)
	if sizing.NBatch > 1 {
		innerPages := spillPages(in.innerRows, in.innerCols, in.innerAvgVarBytes)
		outerPages := spillPages(in.outerRows, in.outerCols, in.outerAvgVarBytes)
		startup = cp.seqPageCost * innerPages
		run = cp.seqPageCost * (innerPages + 2*outerPages)
	}
	return startup, run
}

// mergeJoinInitialCost is initial_cost_mergejoin's workspace->total_cost
// (costsize.c): mergeJoinWorkspace's startup and runs, with the inner's
// scanned window as "the minimum possible inner input cost" — the lower bound
// before final_cost_mergejoin's rescan, materialisation and per-tuple CPU.
func mergeJoinInitialCost(outer, inner Cost, outerRows, innerRows float64, sel mergeScanSel) Cost {
	w := mergeJoinWorkspace(outer, inner, outerRows, innerRows, sel)
	return Cost{Startup: w.startup, Total: w.startup + w.run + w.innerRun}
}

// spillPages is `page_size` (costsize.c:6464) in goopg's width model: how many
// BLCKSZ pages `rows` rows of `ncols` columns occupy when written to a batch
// file. `relation_byte_size`'s MinimalTuple math is replaced by
// `hashsize.EntryBytes`, the one place goopg's per-row footprint is defined, so
// the pages this charge prices and the bytes the geometry above solved for come
// from the same model.
//
// The batch FILE encoding is narrower than the in-memory footprint
// (`spillWriter.WriteRow` frames datums with uvarint lengths rather than
// storing 48-byte structs), so this over-states the I/O of a wide build. That
// is deliberate for now and it is the safe direction — it deters spilling — but
// it is a real approximation and is recorded as such (deferral ledger
// 2026-08-05 M0127-P5.7-a).
func spillPages(rows float64, ncols int, avgVarBytes float64) float64 {
	if !(rows > 0) {
		return 0
	}
	return math.Ceil(rows * hashsize.EntryBytes(ncols, avgVarBytes) / blockSizeBytes)
}

// nestloopCost reproduces final_cost_nestloop (costsize.c:3349): for each outer
// row, pay the inner path's per-rescan cost. innerRescanTotal is the cost of one
// inner scan (one parameterised index probe for an NLI). Cheap for a selective
// outer side.
//
// M0127-P5.9-j — the per-tuple CPU charge rides `ntuples`, the number of pairs
// the loop PROCESSES, not the number it emits. PG is explicit about the
// distinction at the assignment ("Compute number of tuples processed (not
// number emitted!)", costsize.c) and then charges the combined
// `cpu_per_tuple = cpu_tuple_cost + restrict_qual_cost.per_tuple` on it:
//
//	ntuples = outer_path_rows * inner_path_rows;
//	cpu_per_tuple = cpu_tuple_cost + restrict_qual_cost.per_tuple;
//	run_cost += cpu_per_tuple * ntuples;
//
// goopg splits that sum across two sites — the qual half is the caller's
// `qualEvalCost(cp, len(quals), outerRows*innerRows)` — and the
// `cpu_tuple_cost` half was landing on the join's OUTPUT rows instead. That is
// the one direction the error cannot be tolerated in: a nested loop is chosen
// precisely when its output is small, so charging the tuple cost on the output
// makes a cartesian loop over a collapsed estimate look free. Q47's
// `{v1,v1_lag} ⋈ v1_lead` (three CTE self-scans, four stats-less equalities ⇒
// the outer sizes to 1 row) priced NL at 968.53 against a hash at 968.55 and
// won by 0.02, then rescanned 7 193 rows per outer row at runtime: 8 m 40 s
// against 11–13 s. Charged on `ntuples` the same NL is 1040.45 and the hash
// wins. The hash and merge siblings are NOT affected — PG charges those on
// `hashjointuples` / `mergejointuples`, which really are output counts.
//
// innerRows is the INNER PATH's own row count (`inner_path->rows`), so for a
// parameterised NLI inner it is the per-probe count (`ppi_rows`), not the
// relation's total — the same number the caller's `qualEvalCost` uses.
func nestloopCost(cp costParams, outer, inner Cost, outerRows, innerRows, innerRescanStartup, innerRescanTotal float64) Cost {
	startup := outer.Startup + inner.Startup
	// PG's clamp sits at the top of final_cost_nestloop and so reaches only
	// the tuple count, not the rescan term `initial_cost_nestloop` already
	// accumulated: a zero path row count would otherwise zero the whole
	// per-tuple charge.
	ntuples := math.Max(outerRows, 1) * math.Max(innerRows, 1)
	// take2 P2-07, cost_nestloop (costsize.c:3304-3327), plus the
	// rescan-STARTUP term initial_cost_nestloop charges beside it
	// (costsize.c:3299-3302):
	//
	//     inner_run_cost        = inner.total - inner.startup
	//     inner_rescan_run_cost = rescan.total - rescan.startup
	//     run_cost += inner_run_cost
	//     if outer_path_rows > 1:
	//         run_cost += (outer_path_rows - 1) * inner_rescan_start_cost
	//         run_cost += (outer_path_rows - 1) * inner_rescan_run_cost
	//
	// The inner is scanned ONCE and rescanned outerRows-1 times, and both are
	// RUN costs: the inner's startup is paid once, at the join's startup, and
	// was previously being charged again on every outer row. The rescan
	// STARTUP (index descent, repaid per rescan) is the separate term below:
	// folding it into innerRescanRun would subtract the descent from a
	// descent-free run quantity (R69 slice (a) first cut did exactly that —
	// caught by the optimizer suite before any gate ran).
	innerRun := inner.Total - inner.Startup
	innerRescanRun := innerRescanTotal - innerRescanStartup
	run := (outer.Total - outer.Startup) + innerRun + cp.cpuTupleCost*ntuples
	if outerRows > 1 {
		run += (outerRows - 1) * innerRescanStartup
		run += (outerRows - 1) * innerRescanRun
	}
	return Cost{Startup: startup, Total: startup + run}
}

// mergeInner describes the inner input of a merge join to mergeJoinCost:
// what final_cost_mergejoin (costsize.c:3837) reads off the MergePath beyond
// the two input costs.
type mergeInner struct {
	// qualOps is cost_qual_eval over the merge clauses, in units of
	// cpu_operator_cost per comparison.
	qualOps float64
	// sorted: the merge sorts the inner explicitly (innersortkeys != NIL).
	sorted bool
	// markRestore is ExecSupportsMarkRestore on the inner path.
	markRestore bool
	// skipMarkRestore: a SEMI/ANTI (or unique-inner) merge whose every join
	// clause is a merge clause never rewinds the inner (costsize.c:3895).
	skipMarkRestore bool
	// bytes is relation_byte_size of the inner path.
	bytes float64
}

// mergeJoinCost is final_cost_mergejoin (costsize.c:3837) over two
// already-costed inputs; a cost_sort on an unsorted input is the caller's
// (it is part of `inner`/`outer` here, as initial_cost_mergejoin folds it
// in). It returns the cost and PG's materialize_inner election.
//
//   - mergejoinscansel (take2 P2-12): the merge stops once one side passes
//     the other's maximum key, so only that fraction of each input's run
//     cost and rows is paid. 1 means "no information" and charges the full
//     pass; the scaling can only reduce cost, so an unknown must not.
//   - Rescans: every inner tuple matched more than once is re-fetched,
//     `rescannedtuples = mergejointuples - inner_path_rows`, scaling the
//     inner's run cost by `rescanratio`.
//   - materialize_inner: a Material node above the inner costs
//     cpu_operator_cost per (re)fetched tuple instead of re-running the
//     inner. PG elects it when that is cheaper, when a presorted inner
//     cannot mark/restore, or when an explicitly sorted inner exceeds
//     work_mem.
//   - The merge clauses cost their operators on every tuple read from
//     either side (cost_qual_eval, not one comparison per row), and each
//     merged tuple pays cpu_tuple_cost; the caller adds the residual quals.
func mergeJoinCost(cp costParams, outer, inner Cost, outerRows, innerRows, outputRows float64, sel mergeScanSel, mi mergeInner) (Cost, bool) {
	w := mergeJoinWorkspace(outer, inner, outerRows, innerRows, sel)
	startup, run, innerRun := w.startup, w.run, w.innerRun
	innerPathRows := w.innerPathRows

	rescanned := 0.0
	if !mi.skipMarkRestore {
		rescanned = math.Max(outputRows-innerPathRows, 0)
	}
	rescanRatio := 1.0 + rescanned/w.innerRows
	bare := innerRun * rescanRatio
	mat := innerRun + cp.cpuOperatorCost*w.innerRows*rescanRatio
	materialize := false
	switch {
	case mi.skipMarkRestore:
	case cp.enableMaterial && mat < bare:
		materialize = true
	case !mi.sorted && !mi.markRestore:
		materialize = true
	case cp.enableMaterial && mi.sorted && mi.bytes > float64(cp.sortMem()):
		materialize = true
	}
	if materialize {
		run += mat
	} else {
		run += bare
	}
	// final_cost_mergejoin: the merge quals are evaluated on every tuple
	// compared — the skipped prefixes at startup, the scanned windows over
	// the run.
	startup += cp.cpuOperatorCost * mi.qualOps * (w.outerSkip + w.innerSkip*rescanRatio)
	run += cp.cpuOperatorCost * mi.qualOps * ((w.outerRows - w.outerSkip) + (w.innerRows-w.innerSkip)*rescanRatio)
	run += cp.cpuTupleCost * outputRows
	return Cost{Startup: startup, Total: startup + run}, materialize
}

// mergeJoinWS is initial_cost_mergejoin's JoinCostWorkspace for goopg's
// already-sorted inputs.
type mergeJoinWS struct {
	startup, run, innerRun                     float64
	outerPathRows, innerPathRows               float64
	outerRows, innerRows, outerSkip, innerSkip float64
}

// mergeJoinWorkspace is initial_cost_mergejoin (costsize.c) over inputs that
// already carry any explicit sort (M0146-0214 adds the start selectivities):
// the scan fractions become row counts — skip rows rounded with rint, scanned
// rows clamped — and are re-derived from them ("readjust scan selectivities
// to account for above rounding"); then each input pays its startup plus the
// skipped prefix of its run at the join's startup, and the scanned window of
// its run after. The inner's window is kept apart (innerRun) for the
// rescan and materialisation decision.
func mergeJoinWorkspace(outer, inner Cost, outerPathRows, innerPathRows float64, sel mergeScanSel) mergeJoinWS {
	clampSel := func(v, def float64) float64 {
		if v < 0 || v > 1 || math.IsNaN(v) {
			return def
		}
		return v
	}
	outerStart, innerStart := clampSel(sel.outerStart, 0), clampSel(sel.innerStart, 0)
	outerEnd, innerEnd := clampSel(sel.outerEnd, 1), clampSel(sel.innerEnd, 1)
	if outerEnd <= 0 {
		outerEnd = 1
	}
	if innerEnd <= 0 {
		innerEnd = 1
	}
	// "Protect some assumptions below that rowcounts aren't zero."
	if outerPathRows <= 0 {
		outerPathRows = 1
	}
	if innerPathRows <= 0 {
		innerPathRows = 1
	}

	w := mergeJoinWS{outerPathRows: outerPathRows, innerPathRows: innerPathRows}
	w.outerSkip = math.RoundToEven(outerPathRows * outerStart)
	w.innerSkip = math.RoundToEven(innerPathRows * innerStart)
	w.outerRows = clampRowEst(outerPathRows * outerEnd)
	w.innerRows = clampRowEst(innerPathRows * innerEnd)
	outerStart, innerStart = w.outerSkip/outerPathRows, w.innerSkip/innerPathRows
	outerEnd, innerEnd = w.outerRows/outerPathRows, w.innerRows/innerPathRows

	outerRun := outer.Total - outer.Startup
	innerRunAll := inner.Total - inner.Startup
	w.startup = outer.Startup + outerRun*outerStart + inner.Startup + innerRunAll*innerStart
	w.run = outerRun * (outerEnd - outerStart)
	w.innerRun = innerRunAll * (innerEnd - innerStart)
	return w
}

// mergeInnerFor assembles mergeInner for a merge candidate whose (possibly
// sorted) inner path is ip; sorted says the merge added the Sort, and
// innerUnique is the pair's extra->inner_unique.
func mergeInnerFor(ip *Path, sorted bool, jt parser.JoinType, innerUnique bool, mergeClauses, residual []*restrictInfo) mergeInner {
	return mergeInner{
		qualOps:         mergeClauseOps(mergeClauses),
		sorted:          sorted,
		markRestore:     execSupportsMarkRestore(ip),
		skipMarkRestore: (jt == parser.JoinSemi || jt == parser.JoinAnti || innerUnique) && len(residual) == 0,
		bytes:           relationByteSize(ip.Rows, pathWidth(ip)),
	}
}

// mergeClauseOps is cost_qual_eval's per-tuple operator count over a merge
// clause list.
func mergeClauseOps(clauses []*restrictInfo) float64 {
	var ops float64
	for _, c := range clauses {
		if c == nil || c.clause == nil {
			ops++
			continue
		}
		_, p := qualEvalOps(c.clause)
		ops += p
	}
	return ops
}

// execSupportsMarkRestore is ExecSupportsMarkRestore (execAmi.c) on a path:
// btree index scans, Material and Sort can rewind to a mark; nothing else
// goopg plans can.
func execSupportsMarkRestore(p *Path) bool {
	if p == nil {
		return false
	}
	switch p.Kind {
	case PathIndexScan, PathMaterial, PathSort:
		return true
	case PathPrebuilt:
		switch leafBaseScan(p.node).(type) {
		case *IndexScan, *IndexOnlyScan:
			return true
		}
	}
	return false
}

// mergeMaterialInner is the Material create_mergejoin_plan puts above an
// inner PG's final_cost_mergejoin elected to materialize: the inner's own
// cost plus cpu_operator_cost per tuple, "assum[ing] the materialize will
// not spill to disk" (createplan.c:4663-4669).
func mergeMaterialInner(sub *Path, cp costParams) *Path {
	return &Path{
		Kind:          PathMaterial,
		Rel:           sub.Rel,
		Rows:          sub.Rows,
		Pathkeys:      sub.Pathkeys,
		NCols:         sub.NCols,
		AvgVarBytes:   sub.AvgVarBytes,
		OutputWidth:   sub.OutputWidth,
		Cost:          Cost{Startup: sub.Cost.Startup, Total: sub.Cost.Total + cp.cpuOperatorCost*sub.Rows},
		ParallelSafe:  sub.ParallelSafe,
		RequiredOuter: sub.RequiredOuter,
		Children:      []*Path{sub},
		DisabledNodes: sub.DisabledNodes,

		mergeJoinMaterial: true,
	}
}

// gatherCost reproduces cost_gather (costsize.c:446): a flat parallel_setup_cost
// at startup plus parallel_tuple_cost per row emerging from the Gather. `sub` is
// the (already divisor-divided) partial subpath's cost, and outputRows is the
// rows emerging (partial rows * divisor, compute_gather_rows costsize.c:6625).
// The honest parallelize comparison (design ch. 08): this competes in add_path
// against the serial path, and only wins because `sub` already has the bulk of
// the plan's cost divided by the divisor.
func gatherCost(cp costParams, sub Cost, outputRows float64) Cost {
	startup := sub.Startup + cp.parallelSetupCost
	total := sub.Total + cp.parallelSetupCost + cp.parallelTupleCost*outputRows
	return Cost{Startup: startup, Total: total}
}

// gatherMergeCost reproduces cost_gather_merge (costsize.c:485): a Gather that
// MERGES its workers' already-ordered streams instead of interleaving them, so
// it pays for a k-way heap on top of everything cost_gather pays for.
//
// `sub` is the partial subpath's cost (upstream's input_startup_cost /
// input_total_cost, which create_gather_merge_path reads off the subpath),
// `workers` is `path->num_workers` — the SUBPATH's parallel_workers — and
// `outputRows` is compute_gather_rows(subpath), the same figure gatherCost
// takes.
//
// The five terms, in upstream's order (:510-533):
//
//	N               = num_workers + 1   // "add one … to account for the leader"
//	comparison_cost = 2.0 * cpu_operator_cost
//	startup        += comparison_cost * N * log2(N)   // heap creation
//	run            += rows * comparison_cost * log2(N) // per-tuple maintenance
//	run            += cpu_operator_cost * rows        // "like cost_merge_append"
//	startup        += parallel_setup_cost
//	run            += parallel_tuple_cost * rows * 1.05
//
// The 1.05 is upstream's, and so is its reason: "Since Gather Merge, unlike
// Gather, requires us to block until a tuple is available from every worker,
// we bump the IPC cost up a little bit as compared with Gather. For lack of a
// better idea, charge an extra 5%."
//
// `workers` must be > 0 (upstream asserts it): a zero-worker Gather Merge is
// the single_copy shape, which C-19d's producer refuses rather than builds
// (docs/design/planner-c19d-gather-paths/DESIGN.md §4.3). The clamp here is
// belt-and-braces so an N of 1 cannot make log2(N) zero and price the merge
// free.
func gatherMergeCost(cp costParams, sub Cost, workers int, outputRows float64) Cost {
	if workers < 1 {
		workers = 1
	}
	n := float64(workers) + 1
	logN := math.Log2(n)
	comparisonCost := 2.0 * cp.cpuOperatorCost

	startup := comparisonCost*n*logN + cp.parallelSetupCost
	run := outputRows*comparisonCost*logN +
		cp.cpuOperatorCost*outputRows +
		cp.parallelTupleCost*outputRows*gatherMergeIPCFactor

	return Cost{
		Startup: startup + sub.Startup,
		Total:   startup + run + sub.Total,
	}
}

// gatherMergeIPCFactor is cost_gather_merge's extra 5% on the IPC term
// (costsize.c:533). Named rather than written inline so a test can express the
// relationship "a Gather Merge's tuple transfer costs more than a Gather's"
// through the constant instead of pinning 1.05.
const gatherMergeIPCFactor = 1.05

// computeGatherRows reproduces compute_gather_rows (costsize.c:6625): a partial
// path's `rows` is the PER-WORKER count (cost_seqscan's parallel arm divides by
// get_parallel_divisor), so the Gather above it multiplies the same divisor
// back to recover the relation's own row count.
//
// It reads the divisor from the SUBPATH's worker count, never from the rel or
// the GUC, because that is the count the subpath was priced with — pricing a
// Gather with a divisor the child did not use is how a row estimate silently
// stops matching the cost beside it.
func computeGatherRows(sub *Path, cp costParams) float64 {
	if sub == nil {
		return 0
	}
	return clampRowEst(sub.Rows * getParallelDivisor(sub.ParallelWorkers, cp.parallelLeaderParticipation))
}

// indexProbeCost is the cost of one equality probe of a selective/unique index
// returning ~1 row: an index page and a heap page, both random, plus per-tuple
// CPU. This is the per-outer-row rescan cost a nested-loop-index join pays
// (nestloopCost's innerRescanTotal). It is what makes NL-index cheap for a
// selective outer side and ruinous for a large one — the Q9 lesson (ch. 07 §4.5).
func indexProbeCost(cp costParams) float64 {
	return 2*cp.randomPageCost + cp.cpuIndexTupleCost + cp.cpuTupleCost + cp.cpuOperatorCost
}

// indexProbeCostMultiplier — RETIRED at M0146-0159 (owner decision 2026-10-12,
// Option A of the M0146-0068 corpus A/B). It scaled every random-page term of
// a parameterised index probe by 2 (calibrated 2026-09-05, C-20d) because
// goopg's probes ran ~2x PG's. PG prices them with random_page_cost alone
// (costsize.c cost_index: index_pages_fetched * random_page_cost, and
// genericcostestimate's numIndexPages * spc_random_page_cost), and the corpus
// A/B measured the x2 electing non-PG shapes: match +10 at TPC-DS SF0.25, +1
// at SF1, +2 at TPC-H with flat runtime totals. The executor-side probe cost
// the multiplier hid is owned by M0146-0088; the parallelism loss it exposes
// (Q54) by M0146-0049e. GOOPG_INDEX_PROBE_MULT is read by nothing
// (flagProvenanceRetired).

// `multiHashJoinCost` costed goopg's N-way MultiHashJoin under the
// comparability invariant (design ch. 06 §4.1) — build every dimension hash
// table as startup, then one probe pass over the driving table — in the same
// PG units as the equivalent hash cascade, so add_path could rank the two.
// M0127-P6.2 deleted it with the node and its only caller
// (`generateMultiHashJoinPath`). `hashJoinCost` prices the cascade that
// remains.

// aggCost reproduces the AGG_HASHED arm of cost_agg (costsize.c:2751): per input
// tuple, a transition call plus a hash of each group column; per output group, a
// finalize plus a tuple emit. numAggs transition calls are charged per input row.
// The hash aggregate builds fully before emitting, so the input work is startup.
func aggCost(cp costParams, child Cost, inputRows, numGroups float64, numAggs, numGroupCols int) Cost {
	perInput := cp.cpuOperatorCost*float64(numAggs) + cp.cpuOperatorCost*float64(numGroupCols)
	startup := child.Total + perInput*inputRows
	perGroup := cp.cpuOperatorCost*float64(numAggs) + cp.cpuTupleCost
	total := startup + perGroup*numGroups
	return Cost{Startup: startup, Total: total}
}
