package optimizer

import (
	"context"
	"time"

	"github.com/goopg/goopg/internal/executor/hashsize"
)

// PlannerSettings is the per-statement planner context: the session-settable
// values goopg's cost model reads, PG's PlannerGlobal analogue.
//
// WHY IT EXISTS. `defaultCostParams()` returns hard-wired constants and is the
// only source of cost parameters in the planner, so all nine cost GUCs are
// registered, settable, and reach nothing: `SET random_page_cost = 1.1` changes
// no plan. `cost_funcs.go`'s own `workMem` comment records the gap and its
// hazard — "The two must agree or the planner prices a geometry the executor
// will not build" — and that hazard blocks P0-12, because setting `work_mem` in
// a bench conf today would move the EXECUTOR while the planner kept pricing at
// the old value.
//
// This type is the carrier. Filling it from a session is P2-02, and that item
// is blocked on P2-04: the plan cache is cross-session and keyed without any
// GUC fingerprint.
//
// The precedent is `ParallelSettings` (parallel.go) — a plain value struct built
// from the session by the postmaster and handed to the planner. It is
// deliberately NOT a package-level global: the six `enable_*`/`geqo` bridges in
// internal/goopgmain/main.go are, and a `SET` in one session changes the planner for
// every session. That is the defect P2-02c removes, not a pattern to copy.
//
// design: docs/design/not_ralph/planner_refactor_take2/impl/P2-A-planner-context.md
type PlannerSettings struct {
	ctx context.Context // of the statement, see WithContext

	// TupleFraction is the part of the rows that the statement will read, as the
	// tuple_fraction of standard_planner: 0 for all. Only a cursor has another
	// value, see ForCursor. A subquery in FROM can inherit it (subqueryTupleFraction),
	// other query levels below do not.
	TupleFraction float64
	// subqueryFraction is TupleFraction for the subquery that is all of FROM.
	subqueryFraction float64
	// CursorTupleFraction is the GUC cursor_tuple_fraction.
	CursorTupleFraction float64
	// Verbose is set for EXPLAIN (VERBOSE), which shows more than is executed.
	Verbose bool

	SeqPageCost       float64
	RandomPageCost    float64
	CPUTupleCost      float64
	CPUIndexTupleCost float64
	CPUOperatorCost   float64
	ParallelSetupCost float64
	ParallelTupleCost float64

	// EffectiveCacheSize is in BLOCKS, the unit PG's own variable carries
	// (GUC_UNIT_BLOCKS, cost.h). The GUC is registered `UnitKB` with BootVal
	// "4GB" (internal/utils/misc/defaults.go), so whoever fills this struct
	// must convert — a trap recorded here because the field alone does not say
	// it.
	EffectiveCacheSize float64

	// WorkMem is in BYTES. The GUC is registered `UnitKB` with BootVal
	// "512MB"; same conversion caveat as above.
	WorkMem int64

	// EnableHashJoin / EnableMergeJoin / EnableNestLoop are PG's enable_*
	// planner-method GUCs. take2 P2-05.
	//
	// PG does NOT implement these by skipping a producer — it still generates
	// the path and increments `path->disabled_nodes` (PG 18's replacement for
	// the old disable_cost), so a query whose ONLY legal plan uses a disabled
	// method still gets that plan rather than failing. `Path.DisabledNodes` and
	// the dominance ordering that reads it already existed here; nothing set
	// them, so all three GUCs were accepted, shown in pg_settings, and had no
	// effect whatsoever.
	//
	// Zero value is false, which would mean "disabled". DefaultPlannerSettings
	// sets all three true, and every path that builds a PlannerSettings by hand
	// must start from it rather than from the zero value — the same rule the
	// cost fields already carry.
	EnableHashJoin  bool
	EnableMergeJoin bool
	EnableNestLoop  bool

	// EnableParallelHash is PG's `enable_parallel_hash` (joinpath.c:2437):
	// unlike the method toggles above it IS a generation gate — PG files no
	// `parallel_hash = true` path when it is off. M0146-0002.
	EnableParallelHash bool

	// EnableSort is PG's `enable_sort` (B-17a): cost_sort's own flag on top of
	// the input's disabled_nodes count (costsize.c:2144). The producer
	// (sortPathFor) still builds the Sort path when off, so a query whose
	// only legal plan sorts still plans.
	EnableSort bool

	// EnableIncrementalSort is PG's `enable_incremental_sort` (default on).
	EnableIncrementalSort bool

	// EnableGroupByReordering is PG's `enable_group_by_reordering` (default
	// on): get_useful_group_keys_orderings offers the GROUP BY keys reordered
	// to an input path's pathkeys besides their written order (M0148-0001e).
	EnableGroupByReordering bool

	// EnableMaterial is PG's `enable_material` — a generation gate at the
	// producer (joinpath.c:1897), not a counted flag like the methods above:
	// the matpath is simply never created when it is off.
	EnableMaterial bool

	// EnableSeqScan / EnableIndexScan / EnableBitmapScan are PG's
	// `enable_seqscan` / `enable_indexscan` / `enable_bitmapscan` (B-17d):
	// the scan producers' own flags, counted rather than gating the
	// producer (costsize.c:295, 560, 1023). The generation gates that stay
	// gates — enable_indexonlyscan, enable_memoize, and the vacuous
	// incremental-sort half (no producer exists) — are NOT here.
	EnableSeqScan    bool
	EnableIndexScan  bool
	EnableBitmapScan bool
	// EnableTidScan is PG's `enable_tidscan`, a generation gate
	// (create_tidscan_paths).
	EnableTidScan bool

	// EnableGatherMerge is PG's `enable_gathermerge` (C-19d): cost_gather_
	// merge's own flag (costsize.c:536), counted onto the path's
	// DisabledNodes rather than gating the producer, exactly as the join and
	// scan toggles above are. `enable_gather` does not exist upstream —
	// cost_gather carries no flag — so there is no field beside it.
	//
	// Like the four parallel fields below it is NOT read from the session
	// yet (`plannerSettingsFrom` reads no parallel GUC), so it sits at its
	// default; the post-pass's boolean twin
	// (`ParallelSettings.DisableGatherMerge`) is not wired either. Both
	// channels are P2-02's remainder, and the post-pass half retires with
	// C-19h.
	EnableGatherMerge bool
	// EnableParallelAppend is enable_parallel_append.
	EnableParallelAppend bool

	// TimeZone and DateStyle are the session's GUCs. A date/time literal is
	// read when the statement is planned, as PG reads it at parse time, so
	// they are planner inputs (canonicalizeDateTimeLiterals). "" means the
	// built-in default.
	TimeZone  string
	DateStyle string
	// TimezoneAbbreviations is the timezone_abbreviations GUC: which
	// abbreviation set a literal's zone abbreviation is read from
	// (M0149-0001h1a82). "" means Default.
	TimezoneAbbreviations string
	// IntervalStyle is the one that literals are read in; empty leaves them to the
	// execution.
	IntervalStyle string
	// LiteralClock is the time that now, today, tomorrow and yesterday mean in a
	// literal. Zero leaves them to the execution.
	LiteralClock time.Time
	// Literals is told the type that an untyped literal gets.
	Literals LiteralWatcher

	// EnableHashAgg / EnablePresortedAggregate / Geqo / GeqoThreshold are the
	// remaining P2-02c bridges. Same defect as EnableMemoize below: each
	// reached the planner through a registry.OnChange bridge writing a
	// process-global atomic, so one session's SET steered every session.
	EnableHashAgg            bool
	EnablePresortedAggregate bool
	Geqo                     bool
	GeqoThreshold            int
	// FromCollapseLimit and JoinCollapseLimit bound the parts of the join list.
	FromCollapseLimit, JoinCollapseLimit int

	// The GEQO tuning knobs. take2 P3-10. All five were registered GUCs that
	// reached nothing: geqoSearch ran at a hard-coded effort of 5, generations
	// and pool size at their derived defaults, selection bias at a literal 2.0,
	// and the PRNG at a fixed seed. The comment at that seed said "the planner
	// has no session in scope to read the GUC", which stopped being true at
	// P2-02.
	//
	// Zero is MEANINGFUL for GeqoPoolSize and GeqoGenerations — PG uses it to
	// mean "derive me from effort / pool size" — so those two need no separate
	// unset sentinel.
	GeqoEffort        int
	GeqoPoolSize      int
	GeqoGenerations   int
	GeqoSelectionBias float64
	GeqoSeed          float64

	// EnableMemoize is `enable_memoize`. take2 P2-02c.
	//
	// It used to reach the planner through a registry.OnChange bridge in
	// internal/goopgmain/main.go that wrote a process-global atomic, so `SET
	// enable_memoize = off` in ONE session silently disabled Memoize for every
	// other session on the server. It is a per-statement planner input like any
	// other and now travels with the rest.
	EnableMemoize bool

	// EnablePartitionwiseJoin is `enable_partitionwise_join`: whether the
	// search builds partition-by-partition joins (try_partitionwise_join,
	// M0148-0001c3a9). Off by default, as in PG.
	EnablePartitionwiseJoin bool

	// EnablePartitionwiseAggregate is `enable_partitionwise_aggregate`.
	EnablePartitionwiseAggregate bool

	// EnablePartitionPruning is `enable_partition_pruning`: whether partitions
	// that hold no row a condition is true for are left out.
	EnablePartitionPruning bool

	// ConstraintExclusion is `constraint_exclusion` (relexcluded.go).
	ConstraintExclusion ConstraintExclusion

	// EnableAsyncAppend is `enable_async_append`: whether an Append may run
	// foreign scans asynchronously (asyncappend.go).
	EnableAsyncAppend bool

	// KeepAppendRelsWhole is set by the planner (never by a GUC) for
	// UPDATE / DELETE / MERGE: their EPQ recheck
	// reads a restriction kept above the appendrel's scan chain
	// (planTakesRowMarksOrModifies), so no path may move it into a member —
	// neither a partitionwise join nor a per-member child scan
	// (M0148-0001c3a9 / c3a10).
	KeepAppendRelsWhole bool

	// HashMemMultiplier is `hash_mem_multiplier`. A hash build's budget is
	// `work_mem * hash_mem_multiplier` (get_hash_memory_limit,
	// nodeHash.c:3622), NOT work_mem alone — take2 P2-03. Zero means "use the
	// default", so a zero-valued PlannerSettings still prices hashes sanely.
	HashMemMultiplier float64

	// MaxParallelWorkersPerGather / MinParallelTableScanSize /
	// ParallelLeaderParticipation are the three parallel GUCs the PATH MODEL
	// reads (C-19a/b, take3 08 §8): `compute_parallel_worker` (allpaths.c:4274)
	// sizes a partial seq scan from the first two, and `get_parallel_divisor`
	// (costsize.c:6474) prices it with the third. They are the same facts
	// `ParallelSettings` carries to the post-planning Gather pass
	// (parallel.go), duplicated here because the post-pass runs OUTSIDE the
	// search — the whole defect Phase 5 removes — while a partial path has to
	// be priced INSIDE it. MinParallelTableScanSize and
	// MinParallelIndexScanSize are in BLOCKS (GUC_UNIT_BLOCKS upstream,
	// guc_tables.c:3727); the index threshold is C-19c's, read by
	// `compute_parallel_worker`'s `index_pages` arm for a partial index path.
	//
	// Zero MaxParallelWorkersPerGather means "no parallel paths", which is
	// PG's own reading (`parallelModeOK` requires it > 0, planner.c:339) and
	// the safe zero value for every hand-built PlannerSettings.
	MaxParallelWorkersPerGather int
	MinParallelTableScanSize    int64
	MinParallelIndexScanSize    int64
	ParallelLeaderParticipation bool

	// ParallelStatementOK is the STATEMENT-shape half of
	// `statementIsParallelSafe` (parallel.go), carried into the pre-cache
	// planner so an upper-rel producer can refuse for the same reasons the
	// post-pass refuses at its entry.
	//
	// It is NOT a session input and deliberately NOT part of the plan-cache
	// fingerprint: it is a property of the SQL text, which the cache key
	// already fixes.
	//
	// It travels one way only: the postmaster's `plannerSettingsFrom` sets it
	// on the top-level statement sites, `PlanWithSettings` clears it for any
	// statement that is not a plain SELECT, and `planSelectWithParent` clears
	// it for every nested scope. Every hand-built PlannerSettings —
	// `DefaultPlannerSettings`, and therefore `optimizer.Plan` — leaves it
	// false. Fail-closed by DEFAULT rather than by enumeration, which is the
	// lesson of TPC-H Q15b: a view body is planned by a re-entrant `Plan` call
	// whose result becomes a search LEAF, and a flag derived from the
	// statement's own shape called that body a top-level SELECT.
	//
	// The residual facts that are neither statement shape nor session GUC —
	// the transaction's isolation level above all — cannot be known here at
	// all, and are enforced POST-cache by `StripGather` (parallel.go).
	ParallelStatementOK bool

	// appendrelMember is the M0145-0004 member-scope flag: set on the
	// PlannerSettings handed to a UNION ALL subquery's scope when the
	// subquery passed the is_simple_union_all port on the jointree
	// pipeline (planSubqueryRangeVar). The union scope itself never reads
	// it — a set-operation statement is never isSimpleSingle — but the
	// fold threads the same settings into each member's
	// planSelectWithSettings call, where it lifts the `isSimpleSingle`
	// bypass exactly once: the member is a leaf of an appendrel, so its
	// search must run to produce the searched rel whose PartialPathlist
	// the SETOP rel's partial arms pick from (allpaths.c:1412-1453's
	// per-child choice needs the child's partial_pathlist, which the
	// rule-based single-table chooser never builds). planSelectImpl
	// clears it after the read, bounding the lift to the member scope —
	// the member's own nested subqueries plan exactly as they did.
	// Unexported like the scope it describes: not a session boundary.
	appendrelMember bool
	// appendrelLabel marks the union scope of an appendrel leaf
	// (planSubqueryRangeVar's appendrelSubquery) for the "*SELECT* n"
	// member wrappers (M0146-0093). Unlike appendrelMember it is set on
	// both of planSubqueryRangeVar's arms — a non-first FROM item plans
	// through the lateral-context arm, and is the same appendrel in PG.
	// The fold reads it; planSelectImpl clears it in every member scope.
	appendrelLabel bool
	// memberOf is the subquery that a member of a simple UNION ALL belongs to: what it
	// does not read of the member, the subqueries in the member need not give.
	memberOf *subqueryUse
	// subquery is set for a subquery in FROM, and only for its own level.
	subquery *subqueryUse

	// existsSublinkBody marks the settings handed to the body of an EXISTS
	// (planExistsExpr). PG makes a reference to an outer query a Param without
	// relids, so `col = outer.x` is a base restriction of col's relation
	// (distribute_qual_to_rels). In a body with several relations that reads a WITH
	// query it stays above the search, because planHashedExists leaves that to the
	// later pass of exists_to_any.go, which reads the correlation off the top quals. Read once by
	// planSelectWithSettings and cleared.
	existsSublinkBody bool
}

// ForCursor returns the settings for the query of DECLARE CURSOR: a plan that is fast
// for the first rows (CURSOR_OPT_FAST_PLAN) and has no workers, since a portal can be
// suspended between two FETCH.
func (ps PlannerSettings) ForCursor() PlannerSettings {
	ps.MaxParallelWorkersPerGather = 0
	switch f := ps.CursorTupleFraction; {
	case f >= 1:
		ps.TupleFraction = 0
	case f <= 0:
		ps.TupleFraction = 1e-10
	default:
		ps.TupleFraction = f
	}
	return ps
}

// DefaultPlannerSettings returns the settings a statement plans under when no
// session supplies any.
//
// It is defined AS the values `defaultCostParams()` reads, not as a second copy
// of the constants — two lists of the same numbers is the duplication this
// repository has already been bitten by twice in the flag-label table.
func DefaultPlannerSettings() PlannerSettings {
	cp := defaultCostParams()
	return PlannerSettings{
		TimeZone:  "UTC",      // TimeZone BootVal (internal/utils/misc/defaults.go)
		CursorTupleFraction: 0.1,
		DateStyle: "ISO, MDY", // DateStyle BootVal
		TimezoneAbbreviations: "Default", // timezone_abbreviations BootVal
		EnableHashJoin:  true,
		EnableMergeJoin: true,
		EnableNestLoop:  true,
		EnableParallelHash: true,
		EnableSort:      true,
		EnableIncrementalSort: true,
		EnableGroupByReordering: true,
		EnableSeqScan:    true,
		EnableIndexScan:  true,
		EnableBitmapScan: true,
		EnableTidScan:    true,
		EnableGatherMerge: true,

		EnableParallelAppend: true,
		EnableMemoize:   true,
		EnablePartitionPruning:  true,
		EnableAsyncAppend: true,
		EnableMaterial:  true,

		EnableHashAgg:            HashAggEnabled(),
		EnablePresortedAggregate: PresortedAggEnabled(),
		Geqo:                     GeqoEnabled(),
		GeqoEffort:               5,   // DEFAULT_GEQO_EFFORT
		GeqoPoolSize:             0,   // 0 = derive from effort
		GeqoGenerations:          0,   // 0 = derive from pool size
		GeqoSelectionBias:        2.0, // DEFAULT_GEQO_SELECTION_BIAS
		GeqoSeed:                 0,
		GeqoThreshold:            GeqoThreshold(),
		FromCollapseLimit:        defaultFromCollapseLimit,
		JoinCollapseLimit:        defaultJoinCollapseLimit,
		SeqPageCost:        cp.seqPageCost,
		RandomPageCost:     cp.randomPageCost,
		CPUTupleCost:       cp.cpuTupleCost,
		CPUIndexTupleCost:  cp.cpuIndexTupleCost,
		CPUOperatorCost:    cp.cpuOperatorCost,
		ParallelSetupCost:  cp.parallelSetupCost,
		ParallelTupleCost:  cp.parallelTupleCost,
		EffectiveCacheSize: cp.effectiveCacheSize,
		// The RAW work_mem, not cp.workMem: costParams() applies the
		// multiplier itself, and cp.workMem has already had it applied. Taking
		// it from there would square the multiplier — caught by
		// TestDefaultPlannerSettingsMatchTheHardWiredParams, which is what that
		// round-trip invariant is for.
		WorkMem:           hashsize.DefaultMemLimitBytes,
		HashMemMultiplier: hashsize.DefaultHashMemMultiplier,
		MaxParallelWorkersPerGather: cp.maxParallelWorkersPerGather,
		MinParallelTableScanSize:    cp.minParallelTableScanBlocks,
		MinParallelIndexScanSize:    cp.minParallelIndexScanBlocks,
		ParallelLeaderParticipation: cp.parallelLeaderParticipation,
	}
}

// costParams converts to the planner's internal currency.
//
// The two types stay distinct on purpose: `costParams` is unexported and is
// mutated freely by roughly two hundred test sites (`cp := defaultCostParams();
// cp.workMem = …`), so it cannot become a public boundary; `PlannerSettings` is
// the boundary the postmaster fills.
func (ps PlannerSettings) costParams() costParams {
	return costParams{
		ctx:                ps.ctx,
		seqPageCost:        ps.SeqPageCost,
		randomPageCost:     ps.RandomPageCost,
		cpuTupleCost:       ps.CPUTupleCost,
		cpuIndexTupleCost:  ps.CPUIndexTupleCost,
		cpuOperatorCost:    ps.CPUOperatorCost,
		parallelSetupCost:  ps.ParallelSetupCost,
		parallelTupleCost:  ps.ParallelTupleCost,
		effectiveCacheSize: ps.EffectiveCacheSize,
		// The cost model's hash budget is work_mem * hash_mem_multiplier, the
		// same figure the executor's buildGeometry solves for. Computing it
		// here rather than at each cost site keeps the two on one expression.
		workMem: hashsize.HashMemLimit(ps.WorkMem, ps.HashMemMultiplier),
		hashMemMultiplier: ps.HashMemMultiplier,
		// P2-05: the producers take costParams, not PlannerSettings, so the
		// method toggles ride along with the cost inputs they are weighed
		// against.
		enableHashJoin:  ps.EnableHashJoin,
		enableParallelHash: ps.EnableParallelHash,
		enableMergeJoin: ps.EnableMergeJoin,
		enableNestLoop:  ps.EnableNestLoop,
		enableSort:      ps.EnableSort,
		enableIncrementalSort: ps.EnableIncrementalSort,
		enableSeqScan:    ps.EnableSeqScan,
		enableIndexScan:  ps.EnableIndexScan,
		enableBitmapScan: ps.EnableBitmapScan,
		enableTidScan:    ps.EnableTidScan,
		enableGatherMerge: ps.EnableGatherMerge,
		enableHashAgg:     ps.EnableHashAgg,

		enableParallelAppend: ps.EnableParallelAppend,
		enableMemoize:   ps.EnableMemoize,
		enablePartitionwiseJoin: ps.EnablePartitionwiseJoin && !ps.KeepAppendRelsWhole,
		enablePartitionwiseAggregate: ps.EnablePartitionwiseAggregate && !ps.KeepAppendRelsWhole,
		keepAppendRelsWhole:     ps.KeepAppendRelsWhole,
		enableMaterial:  ps.EnableMaterial,
		geqo:            ps.Geqo,
		geqoThreshold:   ps.GeqoThreshold,
		geqoEffort:      ps.GeqoEffort,
		geqoPoolSize:    ps.GeqoPoolSize,
		geqoGenerations: ps.GeqoGenerations,
		geqoBias:        ps.GeqoSelectionBias,
		geqoSeed:        ps.GeqoSeed,
		maxParallelWorkersPerGather: ps.MaxParallelWorkersPerGather,
		minParallelTableScanBlocks:  ps.MinParallelTableScanSize,
		minParallelIndexScanBlocks:  ps.MinParallelIndexScanSize,
		parallelLeaderParticipation: ps.ParallelLeaderParticipation,
	}
}
