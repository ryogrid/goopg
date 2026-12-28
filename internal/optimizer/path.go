package optimizer

// Path / RelOptInfo / add_path / set_cheapest — the substrate of the PostgreSQL
// cost model, reproduced for goopg. See docs/design/cost-model/, chapters 02 (the
// PG oracle) and 03 (the goopg substrate).
//
// This file is phase C0.1: the pure data types plus add_path/set_cheapest, with
// NO integration into the live planning pipeline. Nothing calls it from
// planSelect yet, so it cannot change a plan; it is validated in isolation by
// path_test.go. Cost functions arrive in C3, path generation in C3/C4,
// create_plan in C0.2.
//
// The one non-obvious fidelity point reproduced here is PG 18's dominance order:
// compare_path_costs_fuzzily (postgres/src/backend/optimizer/util/pathnode.c:185)
// compares disabled_nodes FIRST ("trumps all else", :191), then total cost, then
// startup cost, each within a multiplicative STD_FUZZ_FACTOR (:50) tolerance.
// add_path (:464) folds in pathkeys, parallel_safe, and required-outer relids.

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// stdFuzzFactor is PG's STD_FUZZ_FACTOR (pathnode.c:50): two costs within 1% are
// treated as equal, and the tie is broken on the non-cost dimensions. This is the
// determinism mechanism the integer->float migration needs (design ch. 07 §4).
const stdFuzzFactor = 1.01

// RelSet is a set of base-relation ids, one bit per relation. (It reused the
// uint16 bitmask the bushy DP keyed joinrels on; that DP is deleted as of
// M0127-P6.3 and the width is now the search's own — `maxSearchRels`,
// joinsearch.go.) This bounds a single query's join at 16 base relations.
type RelSet uint32

// Cost is PG's two-number cost, in PG's units (seq_page_cost = 1.0, design ch. 02
// §3). Startup is the cost expended before the first row emerges; Total is the
// cost to return all rows. A cheaper-total path can lose to a cheaper-startup one
// under a LIMIT, which is why both axes are carried (design ch. 07 §1.2).
type Cost struct {
	Startup float64
	Total   float64
}

// PathKind identifies which physical operator a Path represents. createPlan
// (C0.2) switches on it to emit the corresponding executor Node.
type PathKind int

const (
	// PathPrebuilt wraps an already-constructed executor Node. It is the C0
	// bridge: while path generation does not yet exist, the join subtree the
	// integer DP builds is wrapped in a PathPrebuilt so createPlan has something
	// to translate and the Path<->Node round-trip is exercised end-to-end
	// (design ch. 03 §3.1 staging note). Later phases add the real kinds below
	// and PathPrebuilt is retired for join/scan rels.
	PathPrebuilt PathKind = iota
	PathSeqScan
	PathIndexScan
	PathHashJoin
	PathMergeJoin
	PathNestLoop
	PathAgg
	PathSort
	// PathDistinct is C-16's (P4-07) DISTINCT upper-rel candidate — the
	// hashed or unique (DistinctOn-emitted) way to deduplicate one
	// input. Produced only by `addDistinctPaths` (distinctpaths.go) and
	// consumed only by `createDistinctPlan`, because goopg's executor
	// expresses the choice as `*Distinct` vs all-columns `*DistinctOn`.
	PathDistinct
	// PathWindow is C-18's (P4-09) WINDOW upper-rel candidate: window-function
	// evaluation over one input. Produced only by `addWindowPaths`
	// (windowsetoppaths.go) and consumed only by `createWindowPlan`. There is
	// exactly one form — goopg's `windowOp` sorts internally, so no presorted
	// variant exists to distinguish (C-14 is the resume point).
	PathWindow
	// PathSetOp is C-18's (P4-09) SETOP upper-rel candidate: one
	// UNION/INTERSECT/EXCEPT node over TWO inputs. It is the only two-input
	// upper candidate in the tree — `Children` holds left then right, the
	// order `createSetOpPlan` reads them back in. Produced only by
	// `addSetOpPaths` and consumed only by `createSetOpPlan`.
	PathSetOp
	PathGather
	PathGatherMerge
	// PathMemoize is PG's `MemoizePath` (pathnodes.h:2079): a caching wrapper
	// over a PARAMETERISED inner path, so a rescan with a parameter set already
	// seen is served from the cache instead of re-probed. It is produced only by
	// `getMemoizePath` (joinpathsmemoize.go) and consumed only by the NLI arm of
	// `createNestLoopPlan`, because goopg's executor expresses the cache as
	// `NestedLoopIndexJoin.InnerMemo` rather than as a free-standing node —
	// which is why `createPlanNode` has no arm for it (M0127-P5.4b-ii-b-2).
	PathMemoize

	// M0128-P2.4: bitmap scan path kinds. PathBitmapIndexScan is the index-
	// access leaf (MultiExec-style, feeds a TIDBitmap); PathBitmapHeapScan
	// consumes the bitmap with page-at-a-time heap access; PathBitmapAnd /
	// PathBitmapOr combine multiple bitmap sub-trees. Design:
	// docs/design/0128-0001-bitmap-heap-scan.md §3.4.
	PathBitmapIndexScan
	PathBitmapHeapScan
	PathBitmapAnd
	PathBitmapOr
	// PathTidScan reads the rows at given places (tidscan.go).
	PathTidScan

	// PathFinalizeAgg is C-19g's upper-rel-resident partial-aggregation
	// candidate (partialaggupper.go): the whole
	// `Finalize -> Gather -> Partial` shape as ONE path on the GROUP_AGG rel.
	//
	// It is one kind rather than three stacked ones because goopg's executor
	// expresses the split as a linked PAIR — `Aggregate.PartialSource` points
	// at the very `*Aggregate` the Gather runs, and the Partial node publishes
	// group states through that pointer instead of emitting rows — so the
	// three nodes cannot be built independently by three createPlan arms. The
	// path still CARRIES its partial and gather children (they are what the
	// cost is composed from, and what a trace shows); the arm reads the input
	// subtree off the bottom of that chain and hands the shape to
	// `splitAggregate`, the same constructor the post-pass uses.
	PathFinalizeAgg

	// PathUnique is `createUniquePath`'s (M0142-0008c-1) SEMI-join
	// de-duplication candidate — PG's `UniquePath` (pathnodes.h:2229).
	// Produced only by `createUniquePath` (createuniquepath.go) and
	// consumed only by `createUniquePlan`: goopg has no hash-keyed-subset
	// dedup node (`*Distinct` hash-dedups on every output column, never a
	// subset), so unlike `PathDistinct` this kind always emits `*DistinctOn`
	// — the streaming keyed dedup already reused for DISTINCT's own
	// unique-over-sorted candidate — over the Sort child this path stacks.
	PathUnique

	// PathIncrementalSort is M0141-S2b-2c / S7's `addOrderedPaths` third arm
	// (upperordered.go) — PG's `IncrementalSortPath` (pathnodes.h): a Sort
	// over a child whose own ordering already satisfies a PREFIX of the
	// required pathkeys, priced by `costIncrementalSort` (cheaper than a
	// full `PathSort` because only each prefix-group needs a full in-memory
	// sort, not the whole input). Produced only by `addIncrementalSortPaths`
	// (incrementalsortpaths.go). `createPlanNode` HAS an arm for it
	// (`createIncrementalSortPlan`, createplansimple.go, exec-b) and the
	// executor operator exists (`incrementalSortOp`, exec-a). The arm is
	// gated only by PG's `enable_incremental_sort` (its GOOPG_INCREMENTAL_SORT
	// switch was promoted at M0146-0006 and retired at M0147-0043). It was
	// held off until then because the 2026-09-17h corpus measurement (design
	// doc's own update) found the arm inert on the full TPC-DS corpus:
	// `ordered.SearchCandidates`/`SearchCandidateKeys` are populated only
	// inside `createOrderedPaths`, and `electOrderedGrouping` — the GROUP_AGG
	// upper rel's own ORDER BY election loop — calls `addOrderedPaths`
	// directly, bypassing that population, so every GroupAgg-shaped witness
	// structurally cannot reach this arm regardless of `anyTranslated`
	// progress (S2b-5/S2b-6). See
	// docs/design/0100-0149/m0141-s7-readjudicate-and-scope-incremental-sort.md.
	PathIncrementalSort

	// PathMaterial is PG's `MaterialPath` (pathnodes.h): the
	// materializing wrapper create_material_path (pathnode.c:1637)
	// places over a nested loop's cheapest unparameterised inner so the
	// loop rescans a buffered result instead of re-executing the child.
	// It exists as a path because PG makes the election at the PATH level
	// — match_unsorted_outer files it beside the bare inner (joinpath.c:
	// 1890-1901) — not because any executor detail needs it. Rows and
	// Pathkeys pass through unchanged (the buffer preserves ordering);
	// Cost carries cost_material's build overhead, and cost_rescan's
	// Material arm is what makes the election worth filing. Children[0]
	// is the wrapped inner.
	PathMaterial
	// PathParamAppend is PG's AppendPath with a `required_outer`
	// (create_append_path, pathnode.c:1303) over a flattened UNION ALL leaf:
	// Children are the members' parameterised index paths, and paramAppend
	// carries the leaf's UNION ALL the plan rebuilds around them
	// (paramappend.go, M0146-0049).
	PathParamAppend
	// PathPartitionwiseAppend is the AppendPath generate_partitionwise_join_paths
	// (allpaths.c) builds over a partitioned join's child joins: Children are
	// the cheapest path of each partition pair's child join, in PartitionDesc
	// order (partitionwisejoin.go, M0148-0001c3a9).
	PathPartitionwiseAppend
	// PathForeign is a ForeignPath: what a foreign-data wrapper offers for its
	// relation (fdwapi.go).
	PathForeign
	// PathAppendMember is a path of an appendrel's member with the member's
	// columns put in the place of the appendrel's (appendrelmember.go).
	PathAppendMember
)

// Path is one way to produce a relation, with a cost and an ordering. It is kept
// deliberately small — thousands are allocated per join search — with kind-
// specific data in a narrow payload rather than a fat struct (design ch. 03 §1).
type Path struct {
	Kind PathKind

	// paramAppend is a PathParamAppend's member carrier (paramappend.go).
	paramAppend *paramAppendInfo
	// tidQuals are a PathTidScan's conditions.
	tidQuals []Expr
	// pwParents are a PathPartitionwiseAppend's parent appendrels
	// (partitionwisejoin.go).
	pwParents []*SetOp
	// pwFills, per child join, are the parent-layout columns the child's
	// bare scans do not emit (tableoid) and the constant each takes.
	pwFills []map[int]Expr
	// pwNumbers are the numbers of those members of a UNION ALL that keep their
	// query level (SetOp.appendMemberLeft), 0 for the others.
	pwNumbers []int
	// member is a PathAppendMember's translation.
	member *appendMember
	// pwLevel is the appendrel of a partition that is partitioned itself, of
	// which this is the Append of its grouped partitions: it has a name.
	pwLevel *SetOp
	// pwMerge makes a PathPartitionwiseAppend a Merge Append over its
	// children in Pathkeys order (M0148-0001c3a10 slice 5,
	// addMergeAppendRelChildPaths); children that do not deliver the
	// ordering are PathSort paths.
	pwMerge bool
	// mergeKeys are the keys of a pwMerge in the columns of its children, if
	// Pathkeys are in others.
	mergeKeys []PathKey
	// paramSink is set, only while a nested loop lowers a parameterised join
	// inner (createNestLoopParamJoinPlan, M0146-0049d3), on every
	// parameterised path of that inner; createPlanNode records each
	// parameterised index probe it builds there so the loop can bind its
	// keys — PG's create_plan-time curOuterRels.
	paramSink *[]paramProbeNode
	// mergeJoinMaterial marks a PathMaterial that is create_mergejoin_plan's
	// make_material over an elected materialize_inner (mergeMaterialInner),
	// not a MaterialPath: PG plans that inner under the join's own flags, so
	// it gets no CP_SMALL_TLIST (Materialize.mergeJoinInner).
	mergeJoinMaterial bool
	// InnerUnique is JoinPath.inner_unique (costParams.innerUnique).
	InnerUnique bool
	// ParamFilter is a parameterised hash join's ppi clauses that no input
	// enforces — get_joinrel_parampathinfo's equivalence-class clause between
	// the required-outer rel and the probe side (M0146-0135). Applied as a
	// Join Filter once the binding nested loop rebinds the required-outer
	// operand (createNestLoopParamJoinPlan).
	ParamFilter []paramFilterClause

	// Jointype is the join this path PERFORMS — PG's `JoinPath.jointype`
	// (pathnodes.h:2119: "JoinPath is used to represent all types of join
	// nodes", with `JoinType jointype` on the node itself). PG has no
	// PathSemi/PathAnti kind either: NestPath/MergePath/HashPath each carry
	// the jointype, and `add_paths_to_joinrel` (joinpath.c:124) is passed one
	// per call.
	//
	// C-03a (docs/design/planner-c03-jointype-search/DESIGN.md §4): the field
	// lands INERT. `parser.JoinInner` is the zero value
	// (internal/parser/ast.go:727, pinned by TestPathJointypeDefaultsToInner),
	// so every path that does not set it — every scan path, every Sort /
	// Agg / Gather wrapper, every path built by a test fixture — reads as an
	// inner join and behaves exactly as before. Only C-03b makes a producer
	// stamp anything else, and only C-03c lets it reach `Join.Type`.
	//
	// The carrier is the PATH, never the `RelOptInfo`: a relset-keyed
	// singleton (findRel/addRel, first-writer-wins) cannot hold one jointype,
	// because different pairs spanning one relset can match different SJIs and
	// the rel's jointype would become arrival-order dependent. Mixed-jointype
	// pathlists coexist on one rel, exactly as in PG.
	//
	// Must-avoid list (the sibling precedent is Target/NCols below): jointype
	// is a CORRECTNESS attribute decided by legality, not a cost dimension, so
	// it stays out of `comparePathCostsFuzzily`, `comparePaths` and
	// `comparePathCosts` — costs alone decide dominance, and `setCheapest`
	// inherits that rule. Any cross-jointype pruning question belongs to C-04,
	// with the enumeration that produces it.
	Jointype parser.JoinType

	// SJInfo carries the Semi/Anti join's SpecialJoinInfo from the DP search
	// through to the *Join node createNestLoopPlan/createHashJoinPlan build
	// (M0142-0008a-3i-plumbing-c16, design doc §51.1) — without it, the
	// rebuilt Join loses its SJInfo and extractSearchLeaves's SynLefthand/
	// MinLefthand rebuild (joinsearchseam.go) has nothing to write into.
	SJInfo *SpecialJoinInfo

	// AggStrategy is the aggregation this path PERFORMS — PG's
	// `AggPath.aggstrategy`, set per path by `add_paths_to_grouping_rel`
	// (planner.c:7114). Same carrier rule as Jointype above: the PATH, never
	// the `RelOptInfo`, because sorted and hashed candidates coexist on one
	// GROUP_AGG rel and the rel cannot hold one strategy.
	//
	// C-15 (docs/design/planner-p4-grouping-paths/DESIGN.md §3.1): the field
	// lands with its first producer. `AggStrategyHashed` is the zero value
	// (`plan.go:1356`), so every path that does not set it — every non-agg
	// path, every test fixture — reads as hashed and behaves exactly as
	// before. Unordered (non-grouped) aggregates also carry Hashed: today
	// they keep the zero value with the plain "Aggregate" label, and the
	// producer preserves that mapping (no Plain enum value exists).
	//
	// Same must-avoid list as Jointype: strategy is decided by the producer,
	// costs alone decide dominance.
	AggStrategy AggStrategy

	// Agg is the aggregate SPEC a PathAgg performs — the `*Aggregate`
	// `buildAggregateStage` built (GroupExprs, Aggs, GroupingSets, Mode,
	// Passthrough, GroupingMasks, GroupKeyOrder, pos, schema), whose Child
	// the arm replaces with the built input and whose Strategy it sets from
	// AggStrategy. One spec per candidate: the Sort-driven variants share
	// the built spec, the index-driven variant carries the narrowed clone
	// (`buildIndexOrderedScan` remaps to narrowed positions). nil for every
	// other kind; `createAggPlan` panics on a PathAgg without one, the same
	// way `createSortPlan` panics on a Sort without pathkeys.
	Agg *Aggregate

	// Distinct is the DISTINCT spec a PathDistinct performs — the
	// `*Distinct` built at the wrapper site (pos, schema), whose Child the
	// arm replaces with the built input. Shared by both candidates
	// (hashed, unique); unlike AggStrategy's copy problem there is
	// nothing per-variant to carry, because the input-child difference
	// already rides in Children[0]. nil for every other kind.
	Distinct *Distinct

	// Unique switches a PathDistinct's emitted node kind: false emits
	// `*Distinct` (hash dedup), true emits `DistinctOn` with all-output-
	// columns keys (streaming adjacent dedup over the producer-stacked
	// Sort). Set only by the unique arm, read only by `createDistinctPlan`
	// (C-16b). Never pruned on: costs alone decide, exactly as for every
	// other path attribute above.
	Unique bool

	// UniqueKeyCols is a PathUnique's dedup key: positions into
	// Children[0]'s eventual built `Node.Output()` (validated against
	// `SpecialJoinInfo.SemiRhsExprs` by `createUniquePath` at Path-build
	// time — see its doc comment for why this requires Children[0] to be a
	// `PathPrebuilt` today). `createUniquePlan` passes it straight to the
	// emitted `*DistinctOn.KeyCols`. nil for every other kind.
	UniqueKeyCols []int
	// UniqueHashed selects create_unique_path's UNIQUE_PATH_HASH: Children[0]
	// is the unsorted subpath and the lowering emits a hashed *DistinctOn.
	UniqueHashed bool
	// UniqueExprs, when set, are the uniq exprs in problem-space (binding)
	// coordinates — a pulled base-relation RHS (M0146-0005dk). The lowering
	// resolves them through the built child's layout into the DistinctOn's
	// key positions, and UniqueKeyCols is then ignored.
	UniqueExprs []Expr

	// Window is the window SPEC a PathWindow evaluates — the `*WindowAgg`
	// `buildWindowStage` built for one spec group (PartitionBy, OrderBy,
	// Funcs, Frame, pos, schema), whose Child the arm replaces with the
	// built input. nil for every other kind; `createWindowPlan` panics on a
	// PathWindow without one, as `createAggPlan` does for PathAgg. C-18.
	Window *WindowAgg

	// SetOp is the set-operation SPEC a PathSetOp performs — the `*SetOp`
	// the `applySetOp` fold built (Op, All, pos), whose Left/Right the arm
	// replaces with the two built inputs. nil for every other kind. C-18.
	SetOp *SetOp

	// SetOpLeftNonPartial / SetOpRightNonPartial mark which of a
	// PathSetOp's two children is a CLAIMED-WHOLE (non-partial) branch —
	// PG's `pa_nonpartial_subpaths` member (allpaths.c:1588-1627,
	// M0140-0006c-3). The mixed partial Append picks, per branch, the
	// cheaper of the branch's cheapest partial path and its cheapest
	// parallel-safe total path; a branch whose pick is the non-partial one
	// is claimed and run whole by ONE participant rather than split by
	// block. Positional: the flags apply to Children[0] (left) and
	// Children[1] (right) respectively.
	//
	// The zero value (both false) is the status-quo reading — "no branch
	// is claimed-whole" — so the serial SetOp path (addSetOpPaths) and the
	// pure-partial path (both branches partial) need no stamp, and every
	// pre-existing reader keeps its meaning. `createSetOpPlan` copies the
	// pair onto the emitted `*SetOp` node, where the plan-tree walks
	// (stampParallelScan / drivingScan) and the executor's claim wiring
	// (attachAll's *setOp arm) read them. Only the mixed arm's producer
	// sets them.
	SetOpLeftNonPartial  bool
	SetOpRightNonPartial bool

	// PresortedCount is a PathIncrementalSort's presorted-prefix width —
	// `addIncrementalSortPaths`' own `nCommon` (incrementalsortpaths.go),
	// stashed here at Path-build time rather than re-derived at
	// `createPlanNode` time (M0141-S7-exec-b sizing note: stash vs
	// re-derive via `pathkeysCountContainedIn` against the winning
	// candidate's ordering — stashing was chosen because the candidate that
	// wins `setCheapest` is not guaranteed to still expose the SAME
	// `SearchCandidateKeys` entry this path was built against, while the
	// value computed here is exact by construction). `createIncrementalSortPlan`
	// copies it verbatim onto `IncrementalSort.PresortedCount`. Zero for
	// every other kind.
	PresortedCount int
	// WindowInput is what the input of a PathWindow costs with its Sort.
	WindowInput Cost

	Rel *RelOptInfo

	Cost Cost

	// Rows is THIS path's row count, which is the rel's row count for an
	// ordinary path and the per-outer-row count for a parameterised one. It is
	// PG's `path->rows`, and for a parameterised path PG sets it from
	// `param_info->ppi_rows` (`create_index_path`, pathnode.c) — so Rows is
	// goopg's `ppiRows` carrier, not a second field (leftdeep-joins 03 §9
	// rule 3). This is the one structured exception to 04 §2's "rows once per
	// RelOptInfo": `Rel.Rows` stays canonical for the relation as a whole, and
	// each parameterisation carries its own count beside it.
	//
	// Consequence for costing, and the reason §9 says NLI costing is otherwise
	// garbage: a join's cost primitives must read the CHILD PATH's Rows, never
	// `child.Rel.Rows`. An index path parameterised by the outer produces a
	// handful of rows per probe; charging the rel's full post-filter count for
	// it would price an NLI as if it re-scanned the whole inner every time.
	Rows float64

	// Pathkeys is the ordering this path guarantees (design ch. 04). Empty in
	// C0/C1 for every path until sort / ordered-scan / merge paths exist.
	Pathkeys []PathKey

	// ParallelSafe / ParallelWorkers describe parallel eligibility. Workers > 0
	// only for partial paths (design ch. 08 §2).
	ParallelSafe bool
	// hasTarget: the cost has that of the scan/join target.
	hasTarget bool

	// ParallelAware is PG's `path->parallel_aware` ("engage parallel-aware
	// logic?", pathnodes.h) — C-19f. It says this node's OPERATOR behaves
	// differently when several participants run it, as opposed to merely being
	// safe to run inside one of them (`ParallelSafe`) or being a per-worker
	// slice of a relation (`ParallelWorkers`).
	//
	// Set today by `addPartialHashJoinPath` and by nothing else. goopg's
	// meaning of "parallel-aware hash join" is not upstream's: PG sets the flag
	// only for `Parallel Hash` (a partial inner built cooperatively in DSM),
	// while every hash join inside a goopg Gather's partial subtree is treated
	// specially by the executor — `HasShareableHashJoin` selects it,
	// `prebuildSharedHashJoins` runs its build ONCE in the leader, and each
	// participant adopts the published table. See
	// docs/design/planner-c19f-parallel-hashjoin/DESIGN.md §5.
	//
	// It reaches `createPlan` as a fail-closed ASSERTION rather than as a node
	// field: the executor derives its parallel behaviour by walking the BUILT
	// tree, so there is nothing for a flag to carry — what the flag buys is
	// `createHashJoinPlan` refusing to build a node it has just declared
	// parallel-aware when the executor's own `hashJoinIsPartialCapable` would
	// decline to run it that way.
	//
	// Declared between the two `ParallelSafe`/`ParallelWorkers` fields rather
	// than after them so the two bools share one padding word: this struct is
	// allocated thousands of times per join search, and appending the bool
	// after the int would have grown it from 336 to 344 bytes for one bit.
	ParallelAware bool
	// ParallelHash: this PathHashJoin is PG's `parallel_hash = true` variant
	// (try_partial_hashjoin_path, joinpath.c:1290-1297) — Children[1], the
	// build side, is itself a PARTIAL path whose share each participant
	// builds into one shared table. createHashJoinPlan carries it to
	// Join.ParallelHash. M0146-0002.
	ParallelHash bool

	ParallelWorkers int

	// NCols / AvgVarBytes describe what THIS PATH emits, when that is narrower
	// than its relation — PG's `pathtarget` at the granularity goopg needs for
	// executor hash sizing.
	//
	// R121 widened that reading: with cost-input narrowing (narrowcostinputs.go), a base-rel
	// scan path carries the columns the STATEMENT needs, which is not
	// literally what the path emits — goopg's SeqScan does not project, and
	// neither does its Sort. The figures are a COST currency, and the safe
	// direction is what licenses the gap: the keep-sets nest as
	// joinKeepSet ⊆ buildKeepSet ⊆ neededKeepSet, so the planner-narrowed row
	// is always a SUPERSET of the row the executor's own narrowing
	// (narrowoutput.go) will actually build. It can over-charge, never
	// under-size a real hash build. OutputWidth is the separate emitted byte width for
	// planner-only PG packed-tuple geometry. Zero values mean "not narrowed";
	// read them through pathNCols/pathAvgVarBytes/pathWidth, never directly, so
	// the fallback to the rel's figures stays in one place.
	NCols       int
	AvgVarBytes float64
	OutputWidth int

	// Target / TargetKnown is the scan's emitted-column list — take2 P4-01
	// Slice 1 (planner-p4-01-target DESIGN, "Slice 1"): the ordered
	// emitted-column list computed from NeededCols at path-creation time,
	// extending the landed NCols/AvgVarBytes pair toward a column list. SCAN
	// paths only (PathSeqScan/PathIndexScan); unset on every other kind.
	//
	// Stored in EMITTED-SCHEMA order — ascending leaf-output positions, the
	// shape `neededKeepSet` returns — so Slice 2's ascending checks pass
	// without guard loosening. This once read "NEVER applied: no createPlan
	// change, no cost change"; both halves have since expired. Slice 2 wired
	// `buildKeepSet` into narrowBuildInput/narrowMergeInput, so Target DOES
	// reach createPlan, and R121 narrows COST inputs — though through
	// NCols/AvgVarBytes/OutputWidth, not through this field, which still has
	// exactly one production reader (buildKeepSet) and still feeds no cost. TargetKnown false means "unknown": the
	// collector declined (NeededColsKnown false) or the rel carries no leaf
	// schema, and no narrowing may be attempted. It is NOT the same as an
	// empty list.
	//
	// Must-avoid list: comparePaths dims (Target stays out), cost readers
	// (pathNCols/pathAvgVarBytes read NCols/AvgVarBytes only), DPPATH format,
	// EXPLAIN output, any Path equality/golden.
	Target      []int
	TargetKnown bool

	// DisabledNodes reproduces PG 18's path->disabled_nodes (the count of
	// enable_*-disabled nodes below this path). It is assigned by the join
	// producers (P2-05), the Sort producer (B-17a) and the scan producers
	// (B-17d) via disabledNodesFor, and read before any cost by the dominance
	// order, so adding a further enable_* later is a data change at the
	// producer, not a code change to the comparison.
	DisabledNodes int
	// disabledBelow: DisabledNodes counts nodes of the finished plan in node,
	// which are marked already.
	disabledBelow bool

	// RequiredOuter is the set of outer relations a parameterized path depends on
	// (the minimal analogue of PG's ParamPathInfo, design ch. 03 §3.1). Empty for
	// every ordinary path; non-empty only for an NLI inner index path (C3).
	RequiredOuter RelSet

	// HashKeys / Residual are this join path's qual placement (leftdeep-joins
	// 03 §5.4): the equality clauses the operator KEYS on, and the clauses it
	// must evaluate per tuple. Both are nil for a non-join path. They are
	// decided once, here in path generation, rather than by a post-hoc pass —
	// which is what lets the placement be COSTED (a qual deferred to a higher
	// join is a qual evaluated on more tuples) instead of being invisible to
	// the search.
	//
	// Only a keyed operator (hash, and merge since P5.4c-i) fills HashKeys; a
	// plain nested loop keys on nothing and carries every clause in Residual.
	// For a merge join the list is ORDERED: clauses are grouped by the sort key
	// they serve, in the path's own pathkey order (`joinpathsmerge.go`).
	// P5.5's createPlan reads the pair to emit the executor Join's key
	// expressions and its residual predicate.
	HashKeys []*restrictInfo
	Residual []*restrictInfo
	// MergeOrder gives, per HashKeys clause of a merge path, the direction and
	// the place of the NULLs — PG's per-mergeclause sort strategy (MergePath's
	// path_mergeclauses with the outer pathkey's pk_cmptype). Nil is all
	// ascending, nulls last. M0148-0001c3a3 slice 4: an outer ordered DESC (a backward
	// index scan, a DESC index) merges in its own direction.
	MergeOrder []MergeKeyOrder

	// IndexInfo / IndexScanDir are `IndexPath.indexinfo` and
	// `IndexPath.indexscandir` (pathnodes.h:1845/1849), the two facts
	// `create_indexscan_plan` needs to re-emit the scan the search chose. They
	// are set on a `PathIndexScan` and on nothing else: `IndexInfo` is nil and
	// `IndexScanDir` is `NoMovementScanDirection` — the zero value — for every
	// other kind, which is why the flat struct can carry them without a second
	// discriminator. Both are filled through `indexPathOrdering`
	// (pathindexcarrier.go, M0127-P5.5-a) so the direction can never disagree
	// with `Pathkeys`. P5.5's createPlan arm reads them.
	//
	// IndexClauses is `IndexPath.indexclauses` (pathnodes.h:1846): the quals
	// pushed INTO the probe, in INDEX-COLUMN order — the order PG's own list is
	// in (indxpath.c:1042) and the order goopg's executor needs, since
	// `IndexScan.Keys[i]` binds `Index.Columns[i]` positionally. Empty on the
	// unparameterised ordered path, which is pathnodes.h:1817's "an empty list
	// implies a full index scan" rather than an omission. Built only by
	// `indexPathClauses` (pathindexclauses.go, M0127-P5.5-b), which is what
	// makes the ordering structural. P5.5's createPlan arm reads it to build
	// `Keys` and to drop the pushed clauses from the node's filter quals.
	IndexInfo    *catalog.Index
	IndexScanDir ScanDirection
	IndexClauses []indexPathClause

	// IndexSkipPrefix is the count of LEADING index columns left unbound
	// before the run IndexClauses binds — PG18's btree skip-scan
	// (M0146-0005v): clause i of the list probes Columns[IndexSkipPrefix+i]
	// and the executor enumerates the skipped prefix's distinct values. 0
	// means the list is PG's `amoptionalkey` leading prefix as before.
	IndexSkipPrefix int

	// IndexOnly marks this path as PG's T_IndexOnlyScan rather than
	// T_IndexScan (`create_index_path`'s `indexonly` argument). PG carries the
	// distinction on the pathtype of the SAME IndexPath struct rather than in
	// a separate node, and so does this. IndexOnlyCovered is the column list
	// the scan emits, in INDEX-COLUMN order — a subset of the table's columns,
	// which is what makes the node narrower than the leaf it replaces;
	// `baseRelLayout` re-bases it by name (M0134-0187).
	IndexOnly        bool
	IndexOnlyCovered []catalog.Column
	// IndexOnlyImplied: conditions that the index predicate implies and that read
	// columns the scan does not have.
	IndexOnlyImplied map[Expr]bool
	// IndexOnlyUnread says that nothing reads the column of IndexOnlyCovered.
	IndexOnlyUnread bool

	// MemoizeInfo is the `MemoizePath`-only payload (M0127-P5.4b-ii-b-2): the
	// entry-count estimate `cost_memoize_rescan` computed on the way to the
	// rescan cost, and that rescan cost itself. It is nil for every other kind,
	// and a non-nil one is what makes `PathMemoize` self-describing — the two
	// numbers are produced together from one set of statistics, so carrying them
	// as one pointer is what stops an entry estimate from being paired with a
	// cost that was computed from a different ndistinct.
	MemoizeInfo *memoizePathInfo

	// BitmapSelectivity is the estimated fraction of the relation's rows that
	// the bitmap tree (index/and/or) admits from the index side, before heap
	// access and recheck. It is PG's `indexselectivity` on an IndexPath and
	// `bitmapselectivity` on BitmapAnd/BitmapOr. Zero for non-bitmap paths.
	// Set by costBitmapIndexScan for leaves and costBitmapAnd/costBitmapOr
	// for combinators.
	BitmapSelectivity float64

	// IndexPathTotalCost is a Bitmap Index Scan leaf's PG `IndexPath`
	// total_cost: cost_index's whole-scan cost (index and heap side), which
	// build_index_paths gives every index path, bitmap ones included —
	// distinct from Cost, the index-side indextotalcost a bitmap tree is
	// costed from. make_bitmap_paths_for_or_group compares candidate arms by
	// it (M0148-0001c3a2). Zero on every other path.
	IndexPathTotalCost float64

	// BitmapIndexAMTotal is a Bitmap Index Scan leaf's indextotalcost alone
	// (Cost.Total less cost_bitmap_tree_node's 0.1 * cpu_operator_cost *
	// rows): the total its plan node prints (create_bitmap_subplan,
	// M0148-0001c3a4 (g)). Zero on every other path.
	BitmapIndexAMTotal float64

	// PartialPredicate is the resolved planner expression for a partial
	// index's WHERE predicate (PG's indpred). It is nil when the index is not
	// partial and nil when the prover has proven the predicate is implied by
	// the query quals (future — the prover does not yet exist). When non-nil,
	// createBitmapHeapScanPlan appends it to BitmapQual so the executor
	// rechecks it against every heap tuple. Only meaningful on
	// PathBitmapIndexScan leaves (M0129-S5.4).
	PartialPredicate Expr

	Children []*Path

	// OuterRelids/InnerRelids are the two input relsets this join path was
	// built from, in Children order (Children[0]'s rel, Children[1]'s rel).
	// R53 slice 1: DPPATH partition attribution. The `addPathsToJoinrel`
	// partition a path prices is otherwise unrecoverable downstream — the
	// joinrel is the UNION, and Children carry no relsets — so the
	// constructors stamp it here and `tracePath` renders it. Trace-only
	// provenance: no planner code reads these fields, and they are zero on
	// every non-join path. For hash joins Children[1] is the BUILD side
	// (Children[0] the probe), so Inner names the hashed input.
	OuterRelids RelSet
	InnerRelids RelSet

	// node is the executor Node a PathPrebuilt wraps. nil for every other kind.
	node Node

	// FdwPrivate is fdw_private of a PathForeign.
	FdwPrivate any
	// fdwParam has the join clauses that a parameterized PathForeign checks.
	fdwParam *FdwParamInfo
}

// RelOptInfo is a relation — base or join — and its candidate paths. Rows is the
// single source of truth for this relation's cardinality: it is computed once
// (design ch. 05 §1) and every path over the rel reads it; costing never
// re-estimates (design ch. 03 §1.1, invariant #2).
type RelOptInfo struct {
	// pathkeyClass, when set, reports whether two pathkey expressions belong
	// to the same equivalence class of this rel's search — PG's canonical
	// pathkeys (make_canonical_pathkey) make `ORDER BY a.x` and `ORDER BY b.y`
	// one pathkey once `a.x = b.y` merged them: every row carries equal values in all of a
	// class's members, or NULL in all of them. M0146-0185.
	pathkeyClass func(a, b Expr) bool
	// foreign is set for a relation its foreign-data wrapper plans.
	foreign *FdwRelContext
	// memberForeign is the foreign side of the partition that is the input of an
	// aggregate (partitionwiseagg.go).
	memberForeign *foreignPart
	// part is the partitioning, once partKnown is set (partitionOf).
	part      *relPartition
	partKnown bool
	// memberScan is the scan of a member of an appendrel, and memberOf the way
	// from its columns to those of the relation.
	memberScan *RelOptInfo
	memberOf   *appendMember
	// partItem makes part if the relation is a join search of its own.
	partItem func(s *searchCtx, rel *RelOptInfo, i int) *relPartition

	// memberKeys and memberNeeded are for the table of an appendrel's member:
	// the query's path keys by the name of the column, and the columns that the
	// statement reads. Neither can be found by the names of the statement.
	memberKeys   map[string]Expr
	memberNeeded []catalog.Column
	// ecWant is the search's EXPLAIN orientation of its equivalence-class
	// equalities (orientECJoinClauses), recorded on the search's own upper
	// rel so a candidate rebuilt from this rel's paths after the seam
	// (searchedBoundaryRebuild) prints its clauses as the committed tree
	// does (M0146-0042a). nil elsewhere.
	// targetApplied: the paths compute the scan/join target.
	targetApplied bool
	ecWant ecOrientation
	// constJoins are the join clauses that constants replaced, likewise.
	constJoins []constJoin
	Relids RelSet
	Rows   float64
	Width  int

	// NCols is how many COLUMNS a row of this relation carries. It sits beside
	// Width (which is bytes) because goopg has two different width models and
	// they answer two different questions: Width feeds the page math PG feeds
	// with `pathtarget->width`, while NCols feeds `hashsize.Choose`, whose
	// per-row footprint is `48·columns` because a goopg hash entry is a []Datum
	// and not a packed MinimalTuple. Deriving one from the other is not
	// possible and guessing is not safe — see hashJoinInputs.innerCols.
	//
	// Set by the two production constructors (`buildInitialRels` from the
	// leaf's schema, `makeJoinRel` as the sum over the two inputs, which is
	// what the executor's Join concatenates). Zero on a rel built by a test
	// that does not care, which `relNCols` reads as "unknown".
	NCols int

	// NeededCols / NeededColsKnown carry the statement's needed-column set down
	// to createPlan time, where `Path.Rel` is the only route to it:
	// `createPlanNode` is a free function with no searchCtx, threading a
	// parameter through every arm is churn, and a package global is what the
	// P2-A review rejected for reading another session's state. So it travels
	// as DATA on the rel, the way NCols and AvgVarBytes already do.
	//
	// take2 P4-01 rev 10 step 1. Nothing reads these yet — the consumer is the
	// build-side narrowing in `joinInputsFor`, which landed in a later slice
	// (unconditional since M0147-0040). Added first, and separately, so that
	// commit changes one thing.
	//
	// NeededColsKnown false means "no information": the collector declined the
	// statement, and no narrowing may be attempted. It is NOT the same as an
	// empty set.
	NeededCols      map[string]bool
	NeededColsKnown bool

	// OutputCols / OutputColsKnown carry the statement's ABOVE-TREE
	// needed-column set (outputColumnNames, pathindexonlyneed.go): the
	// names read by consumers above the scan/join tree rather than by
	// tree-internal quals. Take2 P4-01 Slice 3 (planner-p4-01-target
	// DESIGN, "Slice 3+"): the union needed above the tree from which
	// per-joinrel keep-sets derive (F1).
	//
	// Like NeededCols it is a statement property travelling by reference,
	// stamped by the search alongside NeededCols — but ONLY on problems
	// eligible for parent-aware narrowing (the statement-top problem with
	// no pinned spine above it; subproblems and spine prefixes keep the
	// zero value, and the derivation declines there by construction).
	// OutputColsKnown false, or a nil map, means "no information": narrow
	// nothing beyond the statement-wide set.
	OutputCols      map[string]bool
	OutputColsKnown bool

	// JoinKeep / JoinKeepKnown is this rel's DERIVED joinrel tlist (F1):
	// the column names the built node for this rel must still emit when
	// consumed as a hash-join build side — the union of the above-tree
	// set, the ancestor join quals and the parent join's own quals,
	// intersected with what this rel supplies. Stamped by the
	// deriveJoinKeeps pre-pass over the CHOSEN tree (narrowoutput.go),
	// never by a parent onto a shared path: rels are per-relset singletons
	// with one position in the chosen tree, while paths are shared across
	// candidate parents via CheapestTotal. JoinKeepKnown false, or a nil
	// map, means "no derivation": fall back to the Slice-2 arms.
	JoinKeep      map[string]bool
	JoinKeepKnown bool

	// AvgVarBytes is the average total variable-width payload per row, in
	// bytes — the sum of the per-column average widths (ColumnStats.AvgWidth)
	// across every column of this relation. It feeds `hashsize.EntryBytes` as
	// the `avgVarBytes` parameter, replacing the hardcoded zero that under-
	// counted text-heavy builds. Set alongside NCols by the same two
	// constructors; absent (zero) on a rel whose columns have never been
	// ANALYZEd, and zero for every fixed-width relation — both are correct.
	// M0128-P3.1.
	AvgVarBytes float64

	// ColVarBytes is the same statistic BEFORE it is summed: column name →
	// that column's ColumnStats.AvgWidth. It exists because AvgVarBytes is
	// the whole relation's payload while a hash join's build side retains
	// only the columns `narrowBuildInput` keeps (narrowoutput.go), so the
	// two disagree by every dropped column's width — on TPC-H Q9's `orders`
	// build, 74 B/row of a 194 B/row modelled entry against 120 B/row
	// measured. `buildAvgVarBytes` (createplanjoin.go) re-sums this over the
	// schema the build actually emits. nil means "no per-column statistics":
	// callers fall back to AvgVarBytes, which OVER-states rather than
	// under-states the entry.
	//
	// Set alongside AvgVarBytes by the same two constructors; a join rel's
	// map is the union of its inputs'. Read it through colVarBytes(): a join
	// rel's union is formed on first read (colVarFrom), not when the search
	// builds the rel.
	ColVarBytes map[string]float64
	// colVarFrom are the inputs a join rel's ColVarBytes unions — the first
	// pair that built it, the inner left nil when the join publishes its
	// outer alone — pending until colVarBytes() first reads it. GEQO builds
	// every joinrel of ~500 tours and nothing reads the union until plan
	// creation or the upper rels: TPC-DS Q64 spent 8.5 % of its planning
	// in the eager map copies (M0122-0012 C16d).
	colVarFrom    [2]*RelOptInfo
	colVarPending bool

	Pathlist        []*Path
	PartialPathlist []*Path

	// SearchCandidates is the SEARCH rel's own Pathlist (`searchedRelOf(input)
	// .Pathlist`), carried onto the ORDERED rel by `createOrderedPaths`
	// (M0141-S2b-2a, upperordered.go) so a later consumer does not need to
	// re-derive `searchedRelOf` itself. It travels as DATA on the rel, the
	// way NeededCols/OutputCols already do (same P2-A rationale: no spare
	// parameter down `createOrderedPaths`/`addOrderedPaths` for one list one
	// future consumer reads).
	//
	// Read by `addOrderedPaths`' `is_sorted` arm (M0146-0027): upstream's
	// `create_ordered_paths` offers every input_rel->pathlist path that
	// already satisfies the ordering (planner.c:5342-5345), which is how an
	// ordering-carrying runner-up — a merge join, a gather.merge.sort —
	// reaches the ordered rel instead of losing to cheapest-total. The
	// S2b-2 scoping recon's "cannot move a plan" finding held only for
	// sort-WRAPPING every candidate (`costSortRun`'s constant charge can
	// never reorder a contest); the already-sorted arm adds no sort and so
	// moves plans exactly where an ordered runner-up exists. nil when
	// `input` is not a searched-tree root, or the search published no
	// Pathlist.
	SearchCandidates []*Path

	// SearchCandidateKeys is SearchCandidates[i].Pathkeys re-earned against
	// this rel's own published schema, one entry per SearchCandidates entry
	// (M0141-S2b-2b, upperorderedinput.go's `validatedSearchCandidateKeys`).
	// Every candidate in a search rel's Pathlist carries its Pathkeys in the
	// SEARCH's inner coordinate space — the same reason `stampSearchPathkeys`
	// re-validates the single WINNING path's claim instead of trusting it
	// (upperorderedinput.go's file header, rule 1) applies identically to
	// every OTHER candidate the search never crowned. This generalizes that
	// same rule from "the one winner" to "every candidate", which S2b-2c's
	// Incremental Sort tournament needs before it can trust any non-seed
	// candidate's ordering claim.
	//
	// Read by `addOrderedPaths`' `is_sorted` arm (M0146-0027) — the
	// containment test for the offer above is run on THESE keys, never on
	// the candidate's own search-space claim. nil when SearchCandidates is
	// nil; an individual entry is nil when that candidate's own Pathkeys
	// validate to nothing (no ordering claim survives, same truncation rule
	// as the winner's).
	SearchCandidateKeys [][]PathKey
	// SearchCandidateClasses is the searched rel's equivalence classes
	// (its usefulKeys), so the ORDERED rel compares SearchCandidateKeys and
	// the seed's ordering with sortPathkeys the way PG's canonical pathkeys
	// do (M0146-0134). nil wherever the candidates are not a searched rel's
	// (electOrderedGrouping's aggregate candidates) or the input numbers its
	// columns anew (searchedClassesOf): syntactic comparison.
	SearchCandidateClasses *pathkeyUsefulness

	// BoundaryFill is the hole-filler closure this rel's boundary publication
	// was stamped with (`createPlanAtSearchRootRange`'s `fill` parameter,
	// built at relfromjoinlist.go's joinlistRel site). It answers whether a
	// binding coordinate the searched path's emission dropped may be PADDED
	// — a typed NULL at a slot the statement provably never reads — and is
	// the same license the committed subtree's publication ran under.
	// `searchedBoundaryRebuild` replays it when offering a non-winning
	// searched path as an upper stage's input (M0146-0027): without it every
	// candidate whose narrowed leaf dropped a below-only column declines the
	// rebuild, while the committed winner — whose own emission ran under the
	// license — would have carried the same hole. nil for a boundary that
	// published with no filler.
	BoundaryFill func(int) (SchemaColumn, bool)

	// LeftBranchRel / RightBranchRel are the search's own RelOptInfo for a
	// SETOP rel's two UNION ALL branches (`searchedRelOf(setOpNode.Left)` /
	// `searchedRelOf(setOpNode.Right)`), carried onto this rel by
	// `createSetOpPaths` (M0140-0006a, windowsetoppaths.go) so a later
	// consumer does not need to re-derive `searchedRelOf` itself — the same
	// rationale as SearchCandidates above, applied to the SetOp's two-input
	// shape instead of the ORDERED rel's single input.
	//
	// Nothing reads this yet, and that is the slice's gate: M0140-0006b's
	// partial-Append producer seeds PartialPathlist from
	// LeftBranchRel/RightBranchRel.PartialPathlist, but until that producer
	// exists these fields are visibility only and cannot move a plan — the
	// SETOP rel still gets exactly the one candidate `addSetOpPaths` always
	// offered. nil when the corresponding branch is not a searched-tree
	// root (e.g. it collapsed to a legacy-built Aggregate/Sort/Values shape
	// the search never reached, or the branch's own statement had too few
	// relations for the search to run at all).
	LeftBranchRel  *RelOptInfo
	RightBranchRel *RelOptInfo

	// ConsiderParallel is PG's `RelOptInfo.consider_parallel`
	// (pathnodes.h:911): whether it is worth generating partial paths for
	// this rel at all — the relation can be read by a worker (not temp, not
	// a virtual catalog), and its restriction quals and outputs are
	// parallel-safe. C-19a (take3 08 §8, `set_rel_consider_parallel`,
	// allpaths.c:589): set per base rel by `setBaseRelConsiderParallel`
	// (considerparallel.go) and propagated to a join rel in `makeJoinRel` as
	// "both inputs and the join's own clauses" (build_join_rel,
	// relnode.c:842).
	//
	// false is the zero value and the safe one: a rel that never went
	// through the step gets no partial paths and marks every path it owns
	// parallel-unsafe, exactly as `build_simple_rel` initialises it
	// (relnode.c:213 "might get changed later").
	ConsiderParallel bool

	CheapestTotal   *Path
	CheapestStartup *Path

	// CheapestUnique is PG's `RelOptInfo.cheapest_unique_path`
	// (pathnodes.h:967): the cached, at-most-once-built result of
	// `createUniquePath` (M0142-0008c-1) — a dedup of this rel's
	// `CheapestTotal` keyed by a SEMI join's correlation columns
	// (`SpecialJoinInfo.SemiRhsExprs`), letting `joinIsLegal`'s
	// `unique_ified` admission arm (M0142-0008c-2, not yet wired) join the
	// unique-ified RHS with any LHS rather than only its syntactic
	// `MinRighthand`. nil until `createUniquePath` succeeds; also nil,
	// permanently, when the rel cannot be unique-ified
	// (`!SemiCanBtree && !SemiCanHash`, or no correlation columns) — PG
	// re-derives that failure every call rather than caching it (a Go
	// sentinel would need a tri-state), which is cheap: the guard clauses
	// short-circuit before any Path is built.
	CheapestUnique *Path

	// ConsiderStartup / ConsiderParamStartup are PG's per-rel
	// `consider_startup` / `consider_param_startup` (pathnodes.h:889-890), and
	// they are the SAME fact `tuple_fraction` is: `build_simple_rel`
	// (relnode.c:211) and `build_join_rel` (:707) set both from
	// `root->tuple_fraction > 0`, so "is a fast-start plan interesting here"
	// is decided once, for the whole query, by whether a LIMIT was asked for.
	//
	// They exist because a startup-cheap path is only worth KEEPING when
	// something will later select on startup. `compare_path_costs_fuzzily`
	// enforces exactly that (pathnode.c:178-183): a path that loses on total
	// cost may not survive on good startup cost alone unless the relevant flag
	// is set. Without the flag goopg kept every such path — harmless for the
	// chosen plan, since selection was by total cost, but it is not PG's
	// pathlist, and P5.7-b's fractional selection is precisely the consumer
	// that makes the difference visible.
	//
	// ConsiderParamStartup is set per base rel by setBaseRelsConsiderStartup.
	ConsiderStartup      bool
	ConsiderParamStartup bool

	// CheapestParameterized is PG's `cheapest_parameterized_paths`
	// (pathnode.c:255): every parameterised path that survived the addPath
	// tournament, with the cheapest UNparameterised path (if any) prepended —
	// PG's callers find that inclusion more convenient, and the NLI arm of
	// P5.4b-ii reads exactly this list. Empty until parameterised paths exist.
	CheapestParameterized []*Path

	// rangeTblEntry is the search's range-table entry for this rel — PG's
	// `RangeTblEntry` reduced to what the search reads (C-20h/P6-07, take3
	// 08 §9; C-20b's recommended shape). It is EMBEDDED by value, so
	// `rel.baseLeaf` and `rel.baseOffset` keep working through Go's field
	// promotion and no consumer moves; what it buys is that the two fields
	// stop being loose members of a 30-field struct and become the named
	// thing they have always been — the entry `Var.varno` would address.
	//
	// The rest of P6-07 — giving `ColumnRef` a `(varno, attno)` address so
	// that a `setrefs` pass, not each producer, computes positions — is NOT
	// landed here and is ledgered (`take3-C-20h-var-migration`). Until it is,
	// `baseOffset` remains the position half of the coordinate map and the
	// boundary assertions in `createplanroot.go` remain the detector for the
	// wrong-answer class that arrangement admits.
	rangeTblEntry
}

// rangeTblEntry is one FROM item as the join search sees it: what a base relid
// MEANS (`baseLeaf`) and where its columns USED TO BE (`baseOffset`). Both
// halves are set together by `buildInitialRels` (joinsearch.go) from the
// statement's `rangeBinding` list, and both are meaningful only on level-1
// rels — a join rel carries the zero value.
type rangeTblEntry struct {
	// baseLeaf is the executor Node the pre-search pipeline handed
	// `buildInitialRels` for this FROM item — the search boundary's half of
	// 03 §10's coordinate map, recording what a base relid MEANS: the relation,
	// the alias, the output schema and the local quals, all already resolved
	// (M0127-P5.5-c). Set only on level-1 rels; nil on every join rel. It is
	// what PG reaches through `RelOptInfo`'s range-table entry and goopg's
	// search-only rel cannot: `createPlan`'s scan arms re-emit from it
	// (createplanindex.go), and the index-path producers gate on it through the
	// same `scanLeafFor` predicate, so a path is never COSTED over a leaf
	// the builder cannot rebuild.
	baseLeaf Node
	// altLeaves are a searched sub-problem leaf's ordered runner-up trees
	// (baseRelInfo.subproblemAlts), filed beside baseLeaf as further prebuilt
	// paths by addCTEScanPathkeys (M0146-0148).
	altLeaves []Node

	// baseOffset is WHERE this base relation's columns sat before the search
	// ran: the index, in the pre-search "binding" coordinate space, of the
	// leaf's first output column (`rangeBinding.offset`, planner.go:354). It is
	// `baseLeaf`'s companion and the other half of 03 §10's coordinate map —
	// `baseLeaf` records what a relid MEANS, `baseOffset` records where it USED
	// TO BE. Set only on level-1 rels, beside `baseLeaf`, and meaningful only
	// when that field is non-nil (0 is a legitimate offset for the first FROM
	// item, so the nil check is the discriminator, not the value).
	//
	// Why the search needs it at all: every `restrictInfo.clause` the search
	// reasons about carries ColumnRefs in exactly this space — `relidsOfExpr`
	// (joinrestrict.go:357) decides a clause's relset by bucketing each
	// ColumnRef.Index against the same `cumOffsets` — while the tree
	// `createPlan` emits is a cost-chosen reordering whose columns sit
	// somewhere else entirely. A join arm that copied a clause across
	// unchanged would key on whatever column happened to land at that index.
	// `outputLayout` (createplanjoin.go) is the per-node translation built
	// from this field.
	baseOffset int

	// usefulKeys is what truncate_useless_pathkeys reads for this joinrel
	// (M0146-0005n): set by makeJoinRel, nil elsewhere (no truncation).
	usefulKeys *pathkeyUsefulness

	// memberRels are the base relations a joinrel is made of — the level-1
	// rels carrying baseLeaf/baseOffset — so a joinrel can resolve a
	// problem-space column to the leaf that produces it (M0146-0005dy:
	// create_unique_path's estimate_num_groups over a multi-relation semijoin
	// RHS). Set by makeJoinRel; nil on base rels.
	memberRels []*RelOptInfo
	// publishedMembers are the base relations whose columns the joinrel's
	// row carries: memberRels less any SEMI/ANTI join's RHS
	// (joinPublishesInner). joinNarrow is the joinrel's build_joinrel_tlist
	// cost triple over them (joinrelNarrowedWidths, M0146-0234).
	publishedMembers []*RelOptInfo
	joinNarrow       narrowedWidths
	// nullsInner are the anti joins of the query with NullsInner.
	nullsInner []*SpecialJoinInfo
}

// noMatch reports whether p is an anti join that was an outer join as written, so
// that it returns the columns of its right side as NULLs (Join.NoMatch).
func (p *Path) noMatch() bool {
	if p.Jointype != parser.JoinAnti && p.Jointype != parser.JoinRightAnti || p.Rel == nil || len(p.Children) != 2 {
		return false
	}
	outer, inner := p.Children[0].Rel, p.Children[1].Rel
	if p.Jointype == parser.JoinRightAnti {
		outer, inner = inner, outer
	}
	return outer != nil && inner != nil && slices.ContainsFunc(p.Rel.nullsInner, func(sj *SpecialJoinInfo) bool {
		return relsSubset(inner.Relids, sj.SynRighthand) && !relsSubset(outer.Relids, sj.SynRighthand)
	})
}

// publishedBaseMembers is the base relations rel's row carries: itself for a
// base relation, publishedMembers for a joinrel.
func (r *RelOptInfo) publishedBaseMembers() []*RelOptInfo {
	if r == nil {
		return nil
	}
	if r.baseLeaf != nil {
		return []*RelOptInfo{r}
	}
	return r.publishedMembers
}

// baseMembers returns the base relations rel is made of: itself for a base
// rel, its memberRels for a joinrel.
func (r *RelOptInfo) baseMembers() []*RelOptInfo {
	if r == nil {
		return nil
	}
	if r.baseLeaf != nil {
		return []*RelOptInfo{r}
	}
	return r.memberRels
}

// newRelOptInfo creates a rel with the given relids and (once-computed) size.
func newRelOptInfo(relids RelSet, rows float64, width int) *RelOptInfo {
	return &RelOptInfo{Relids: relids, Rows: rows, Width: width}
}

// relNCols is the column count the hash-join cost model must feed
// `hashsize.Choose` for this relation (M0127-P5.7-a).
//
// It prefers the field the search set, and falls back to the base leaf's own
// schema — the rel and its leaf cannot disagree about how many columns a scan
// of it produces, and the fallback keeps a rel constructed without the field
// (every test that calls newRelOptInfo directly) priced correctly whenever it
// is a base rel. Zero is returned only when neither is available, and
// hashJoinCost reads that as "assume no spill", which is what it did before
// this function existed.
// relAvgVarBytes is `relNCols`' variable-payload twin at REL granularity: the
// statistic `RelOptInfo.AvgVarBytes` carries, nil-safe for the same callers.
func relAvgVarBytes(r *RelOptInfo) float64 {
	if r == nil {
		return 0
	}
	return r.AvgVarBytes
}

// pathNCols is `relNCols` at PATH granularity — take2 P1-20's sibling in
// P4-01.
//
// A path can produce FEWER COLUMNS than its relation. `pathgen.go` used to read
// the column count from the rel, justified by "a parameterised path returns
// fewer ROWS than its rel but the same columns". That is true of
// parameterisation and false of PROJECTION: an index-only path emits only the
// columns its index covers, so the hash geometry was solved for the relation's
// full width while the executor measured the narrowed node's schema at runtime
// (`len(o.left.Schema())`). Planner and executor disagreed about the size of
// the same hash table.
//
// Zero means "this path does not narrow", and the rel's count is used.
func pathNCols(p *Path) int {
	if p != nil && p.NCols > 0 {
		return p.NCols
	}
	if p == nil {
		return 0
	}
	return relNCols(p.Rel)
}

// pathAvgVarBytes is pathNCols' variable-payload twin, and narrows for the same
// reason: a projected path carries only the payload of the columns it emits.
func pathAvgVarBytes(p *Path) float64 {
	if p == nil {
		return 0
	}
	if p.NCols > 0 {
		return p.AvgVarBytes
	}
	if p.Rel != nil {
		return p.Rel.AvgVarBytes
	}
	return 0
}

// pathWidth is the emitted byte-width analogue of pathNCols. It is deliberately
// separate from the executor's NCols/AvgVarBytes map-footprint model: PG
// final_cost_hashjoin's virtual-bucket geometry uses pathtarget->width, which
// is a packed tuple width. A positive OutputWidth is produced only where a path
// really narrows its emitted schema; otherwise the relation's width is the
// single source of truth.
func pathWidth(p *Path) int {
	if p != nil && p.OutputWidth > 0 {
		return p.OutputWidth
	}
	if p == nil || p.Rel == nil {
		return 0
	}
	return p.Rel.Width
}

func relNCols(r *RelOptInfo) int {
	if r == nil {
		return 0
	}
	if r.NCols > 0 {
		return r.NCols
	}
	if r.baseLeaf != nil {
		return len(r.baseLeaf.Output())
	}
	return 0
}

// newPrebuiltPath wraps an already-built executor Node as a Path over rel. Cost
// is left zero in C0 (selection is still the integer DP, so the cost is not
// consulted); Rows is taken from the rel. This is the C0 bridge (design ch. 03
// §3.1).
func newPrebuiltPath(rel *RelOptInfo, n Node) *Path {
	return &Path{Kind: PathPrebuilt, Rel: rel, Rows: rel.Rows, node: n, ParallelSafe: rel.ParallelSafeForPath()}
}

// pathCostComparison is the result of compare_path_costs_fuzzily.
type pathCostComparison int

const (
	costsEqual     pathCostComparison = iota // within fuzz on both axes
	costsBetter1                             // path1 is fuzzily cheaper
	costsBetter2                             // path2 is fuzzily cheaper
	costsDifferent                           // each is better on one axis
)

// considerPathStartupCost is PG's CONSIDER_PATH_STARTUP_COST macro
// (pathnode.c:187): whether THIS path's startup cost is interesting, read off
// its own parent rel and keyed on whether the path is parameterised. See
// RelOptInfo.ConsiderStartup for what sets it.
//
// A path with no parent rel is not a production shape — every constructor in
// this package sets `Rel` — but the comparator is also driven directly by unit
// tests that build bare paths to exercise one axis. Those get the
// fast-start-interesting answer, so the comparator's trade-off arm stays
// reachable without a rel in hand.
func considerPathStartupCost(p *Path) bool {
	if p.Rel == nil {
		return true
	}
	if p.RequiredOuter != 0 {
		return p.Rel.ConsiderParamStartup
	}
	return p.Rel.ConsiderStartup
}

// comparePathCostsFuzzily reproduces compare_path_costs_fuzzily
// (pathnode.c:185). disabled_nodes trumps all else (:191); then total cost is
// checked before startup (many paths have zero startup); each within `fuzz`.
//
// The two "different" arms carry PG's policy rule (:178-183, M0127-P5.7-b): the
// total-cost LOSER is allowed to be called merely different — rather than
// dominated — only when its own rel says a fast start is interesting. The
// asymmetry is upstream's and it is deliberate: the rule is about which paths
// are worth keeping, so it is the loser's parent that decides, and it does not
// apply when the totals are fuzzily equal (there PG compares startup anyway, in
// the hope of eliminating one path or the other).
func comparePathCostsFuzzily(p1, p2 *Path, fuzz float64) pathCostComparison {
	// Number of disabled nodes, if different, trumps all else (pathnode.c:191).
	if p1.DisabledNodes != p2.DisabledNodes {
		if p1.DisabledNodes < p2.DisabledNodes {
			return costsBetter1
		}
		return costsBetter2
	}

	// Total cost first — more likely to differ (pathnode.c:203).
	if p1.Cost.Total > p2.Cost.Total*fuzz {
		// p1 fuzzily worse on total; if p2 is fuzzily worse on startup they are
		// genuinely different, else p2 dominates.
		if considerPathStartupCost(p1) && p2.Cost.Startup > p1.Cost.Startup*fuzz {
			return costsDifferent
		}
		return costsBetter2
	}
	if p2.Cost.Total > p1.Cost.Total*fuzz {
		if considerPathStartupCost(p2) && p1.Cost.Startup > p2.Cost.Startup*fuzz {
			return costsDifferent
		}
		return costsBetter1
	}
	// Fuzzily equal on total; decide on startup.
	if p1.Cost.Startup > p2.Cost.Startup*fuzz {
		return costsBetter2
	}
	if p2.Cost.Startup > p1.Cost.Startup*fuzz {
		return costsBetter1
	}
	// Fuzzily the same on both costs -> costsEqual (pathnode.c:237). PG
	// deliberately does NOT break this tie on exact cost: at the standard
	// fuzz level the paths are declared equal so the non-cost dimensions
	// (pathkeys, parallel safety, required outer rels) and insertion order
	// decide in add_path, which is the semantics that keeps the first
	// candidate on an all-equal contest and lets a pathkeyed path dominate
	// a keyless one. M0129-S1 once kept an exact-cost fallback here to
	// stop a keyless hash path losing a fuzzy tie to a pathkeyed merge
	// rival in CTE self-joins (TPC-DS Q74); M0141-S2b-12's recon showed the
	// nested-loop pathology was actually removed by the same commit's
	// initialRelRows row-estimate fallback, while this deviation masked
	// PG's tie-break semantics at every serial pathlist — removed by
	// M0141-S2b-13.
	return costsEqual
}

// dimensionCmp is a per-dimension comparison: dimBetter1 means path1 is at least
// as good and better on this axis, dimEqual means indistinguishable, dimBetter2
// the reverse, dimIncomparable means neither dominates on this axis.
type dimensionCmp int

const (
	dimEqual dimensionCmp = iota
	dimBetter1
	dimBetter2
	dimIncomparable
)

// outerDim compares required-outer relid sets: a path requiring FEWER outer
// relations (a subset) is less constrained and therefore better; unrelated sets
// are incomparable. Reproduces the bms_subset logic add_path uses for
// parameterized paths (pathnode.c).
func outerDim(a, b RelSet) dimensionCmp {
	if a == b {
		return dimEqual
	}
	aSubB := a&b == a // a ⊆ b
	bSubA := a&b == b // b ⊆ a
	switch {
	case aSubB:
		return dimBetter1 // a is less constrained
	case bSubA:
		return dimBetter2
	default:
		return dimIncomparable
	}
}

// pathRelation is the overall dominance relationship between two paths across all
// four dimensions (cost, pathkeys, parallel_safe, required-outer).
type pathRel int

const (
	relIncomparable pathRel = iota // each better on some axis -> keep both
	relEqual                       // indistinguishable on every axis
	relADominates                  // a is no worse everywhere and better somewhere
	relBDominates
)

// comparePaths reproduces add_path's pairwise dominance decision
// (pathnode.c:480-618). a is the newcomer, b the incumbent: relADominates is
// PG's remove_old, relBDominates/relEqual are PG's accept_new=false (relEqual
// keeps the keep-first tie named), and relIncomparable keeps both. The
// decision is a conditional table, not a dimension-agnostic fold: at
// COSTS_EQUAL better pathkeys only dominate when outer rels, row count and
// parallel safety also permit, and the all-equal contest is re-decided by
// rows and a much tighter fuzz factor (1.0000000001 — an exact comparison
// produced platform-specific plan variation through cost roundoff).
func comparePaths(a, b *Path) pathRel {
	costcmp := comparePathCostsFuzzily(a, b, stdFuzzFactor)
	if costcmp == costsDifferent {
		// A real startup/total trade-off: PG keeps both without consulting
		// the other dimensions (pathnode.c:502-510).
		return relIncomparable
	}
	// Parameterized paths pretend to have no pathkeys (pathnode.c:475).
	var aKeys, bKeys []PathKey
	if a.RequiredOuter == 0 {
		aKeys = a.Pathkeys
	}
	if b.RequiredOuter == 0 {
		bKeys = b.Pathkeys
	}
	keyscmp := comparePathkeysDimRel(a.Rel, aKeys, bKeys)
	if keyscmp == dimIncomparable {
		// PATHKEYS_DIFFERENT: PG skips the dominance table entirely and
		// keeps both (pathnode.c:512).
		return relIncomparable
	}
	outercmp := outerDim(a.RequiredOuter, b.RequiredOuter)
	switch costcmp {
	case costsBetter1:
		// COSTS_BETTER1: a dominates b iff a's pathkeys are not worse and a
		// is no more parameterized, produces no more rows, and is no less
		// parallel-safe (pathnode.c:586-596).
		if keyscmp != dimBetter2 && outercmp != dimBetter2 && outercmp != dimIncomparable &&
			a.Rows <= b.Rows && (!b.ParallelSafe || a.ParallelSafe) {
			return relADominates
		}
		return relIncomparable
	case costsBetter2:
		// COSTS_BETTER2: the mirror image (pathnode.c:597-608).
		if keyscmp != dimBetter1 && outercmp != dimBetter1 && outercmp != dimIncomparable &&
			a.Rows >= b.Rows && (!a.ParallelSafe || b.ParallelSafe) {
			return relBDominates
		}
		return relIncomparable
	}
	// COSTS_EQUAL (pathnode.c:524-585).
	switch keyscmp {
	case dimBetter1:
		// PATHKEYS_BETTER1: a's keys dominate only when a is no more
		// parameterized, no heavier, and no less parallel-safe.
		if (outercmp == dimEqual || outercmp == dimBetter1) &&
			a.Rows <= b.Rows && (!b.ParallelSafe || a.ParallelSafe) {
			return relADominates
		}
		return relIncomparable
	case dimBetter2:
		// PATHKEYS_BETTER2: mirror image — b's keys dominate under the
		// symmetric conditions.
		if (outercmp == dimEqual || outercmp == dimBetter2) &&
			a.Rows >= b.Rows && (!a.ParallelSafe || b.ParallelSafe) {
			return relBDominates
		}
		return relIncomparable
	}
	// PATHKEYS_EQUAL (pathnode.c:544-575): same keys and fuzzily-equal cost,
	// so keep just one. Outer rels decide first; on equal outers the chain
	// is parallel-safety, then rows, then the tight-fuzz cost comparison —
	// "If things are still tied, arbitrarily keep only the old path."
	switch outercmp {
	case dimEqual:
		switch {
		case a.ParallelSafe && !b.ParallelSafe:
			return relADominates
		case !a.ParallelSafe && b.ParallelSafe:
			return relBDominates
		case a.Rows < b.Rows:
			return relADominates
		case a.Rows > b.Rows:
			return relBDominates
		case comparePathCostsFuzzily(a, b, 1.0000000001) == costsBetter1:
			return relADominates
		default:
			return relEqual
		}
	case dimBetter1:
		if a.Rows <= b.Rows && (!b.ParallelSafe || a.ParallelSafe) {
			return relADominates
		}
		return relIncomparable
	case dimBetter2:
		if a.Rows >= b.Rows && (!a.ParallelSafe || b.ParallelSafe) {
			return relBDominates
		}
		return relIncomparable
	default:
		// Different parameterizations: keep both.
		return relIncomparable
	}
}

// addPath reproduces add_path (pathnode.c:464): keep newPath unless an existing
// path dominates it (or exactly ties it), and drop any existing path newPath
// dominates. On an exact tie the incumbent is kept and newPath rejected, so
// duplicates do not accumulate — matching PG's practical behaviour of keeping the
// first of two indistinguishable paths.
func addPath(rel *RelOptInfo, newPath *Path, producer string) {
	// R122 Slice B: a join path publishes the sum of its children's narrowed
	// widths. Stamped here, in the single funnel every join path passes
	// through, rather than in each of the seven constructors. Its own cost was
	// computed from its children before this call, so this cannot change it —
	// the triple is for the level above. Nil-safe (unlike addPartialPath,
	// addPath has no nil guard of its own).
	narrowJoinWidths(newPath)
	before := len(rel.Pathlist)
	rel.Pathlist = addToPathlist(rel.Pathlist, newPath)
	// A candidate is accepted when it is present in the resulting list. Length
	// alone is not sufficient — an accepted path can evict several incumbents
	// and SHRINK the list — so the tail is checked instead (addToPathlist
	// appends the survivor last).
	tracePath(rel, newPath, producer, false, pathlistVerdict(rel.Pathlist, newPath, before))
}

// pathlistVerdict reports whether newPath survived addToPathlist.
func pathlistVerdict(list []*Path, newPath *Path, _ int) pathVerdict {
	if len(list) > 0 && list[len(list)-1] == newPath {
		return verdictAccepted
	}
	return verdictDominated
}

// addPartialPath is add_partial_path (pathnode.c:798): dominance pruning over
// the partial pathlist, used for parallel candidates (design ch. 08 §2).
//
// C-19c (ledger `take3-C-19ab-review-deferred` item (c)): it does NOT reuse
// addPath's comparator. Upstream's is deliberately narrower — "Because we
// don't consider parameterized paths here, we also don't need to consider the
// row counts as a measure of quality" and "Neither do we need to consider
// startup costs: parallelism is only used for plans that will be run to
// completion" (pathnode.c:770-790). So a partial path is judged on TOTAL cost
// and pathkeys only, plus disabled_nodes. The serial comparator's other three
// axes would each let a path survive here that PG drops: a lower-startup /
// higher-total path is "incomparable" on the cost axis to add_path (when its
// rel considers startup) but simply dearer to add_partial_path; every partial
// path is parallel-safe, so that axis can only ever be a tie; and none is
// parameterised (`required_outer == NULL` at every producer), so the
// required-outer axis is a tie too. The two lists first hold rivals here —
// a rel with a partial seq scan AND a partial index scan — which is why this
// slice lands the comparator.
//
// The list is kept in ascending total-cost order like upstream's (`insert_at`),
// so `PartialPathlist[0]` is the cheapest partial path — what
// generate_useful_gather_paths reads as `linitial(rel->partial_pathlist)`
// (C-19d).
//
// PG asserts `new_path->parallel_safe` and `parent_rel->consider_parallel`.
// Here both are refused rather than asserted: a partial path that is not
// parallel-safe, or offered on a rel that does not consider parallel, is not
// a candidate at all, and refusing fails closed (a path not offered cannot
// be chosen), where a panic inside the planner would fail the statement.
// addPathPrecheck is add_path_precheck (pathnode.c): could a proposed path
// with these costs, pathkeys and parameterization survive add_path on rel?
// false when an existing path of the same parameterization already dominates
// it on pathkeys and on both cost metrics (startup only when the rel considers
// it). PG stops at the first path it cannot be dominated by, relying on the
// pathlist's (disabled_nodes, total_cost) order; skipping those paths instead
// is the same answer on a sorted list and stays correct on any other.
func addPathPrecheck(rel *RelOptInfo, disabledNodes int, startup, total float64, pathkeys []PathKey, requiredOuter RelSet) bool {
	newKeys := pathkeys
	considerStartup := rel.ConsiderStartup
	if requiredOuter != 0 {
		newKeys = nil
		considerStartup = rel.ConsiderParamStartup
	}
	for _, old := range rel.Pathlist {
		if old == nil {
			continue
		}
		if old.DisabledNodes != disabledNodes {
			if disabledNodes < old.DisabledNodes {
				continue
			}
		} else if total <= old.Cost.Total*stdFuzzFactor {
			continue
		}
		if startup > old.Cost.Startup*stdFuzzFactor || !considerStartup {
			var oldKeys []PathKey
			if old.RequiredOuter == 0 {
				oldKeys = old.Pathkeys
			}
			switch comparePathkeysDimRel(rel, newKeys, oldKeys) {
			case dimEqual, dimBetter2:
				if requiredOuter == old.RequiredOuter {
					return false
				}
			}
		}
	}
	return true
}

// addPartialPathPrecheck is add_partial_path_precheck (pathnode.c), which
// try_partial_nestloop_path, try_partial_mergejoin_path and
// try_partial_hashjoin_path (joinpath.c) call with the initial-cost total
// before building a partial join path (M0146-0231). Against the partial list
// it decides outright when a path of comparable pathkeys is clearly worse or
// clearly better; otherwise the path must also survive add_path_precheck
// against the COMPLETE paths, with its total as the startup too: "If it loses
// even before accounting for the cost of the Gather node, we should
// definitely reject it." addPartialPath alone compares only partial paths,
// so without this a partial join whose input is a costly parallel-safe
// alternative was filed where PG rejects it.
func addPartialPathPrecheck(rel *RelOptInfo, disabledNodes int, total float64, pathkeys []PathKey) bool {
	for _, old := range rel.PartialPathlist {
		if old == nil {
			continue
		}
		keyscmp := comparePathkeysDimRel(rel, pathkeys, old.Pathkeys)
		if keyscmp == dimIncomparable {
			continue
		}
		if total > old.Cost.Total*stdFuzzFactor && keyscmp != dimBetter1 {
			return false
		}
		if old.Cost.Total > total*stdFuzzFactor && keyscmp != dimBetter2 {
			return true
		}
	}
	return addPathPrecheck(rel, disabledNodes, total, total, pathkeys, 0)
}

func addPartialPath(rel *RelOptInfo, newPath *Path, producer string) {
	if newPath == nil || !newPath.ParallelSafe || !rel.ConsiderParallel {
		return
	}
	// R122 Slice B — see addPath.
	narrowJoinWidths(newPath)
	rel.PartialPathlist = addToPartialPathlist(rel.PartialPathlist, newPath)
	verdict := verdictDominated
	for _, p := range rel.PartialPathlist {
		if p == newPath {
			verdict = verdictAccepted
			break
		}
	}
	// The partial list is traced too: `parallelism` is one of the nine
	// divergence classes the parity work tracks, so a provenance channel that
	// covered only addPath could not answer whether a partial path was ever
	// offered.
	tracePath(rel, newPath, producer, true, verdict)
}

// addToPartialPathlist is add_partial_path's loop (pathnode.c:820-893). Each
// incumbent whose pathkeys are comparable with the newcomer's (one a prefix of
// the other — PATHKEYS_EQUAL / BETTER1 / BETTER2, i.e. not
// PATHKEYS_DIFFERENT) yields exactly one survivor of the pair:
//
//   - disabled_nodes differ: the lower count wins;
//   - totals differ by more than STD_FUZZ_FACTOR: the cheaper wins unless the
//     dearer has strictly better pathkeys, in which case both stay;
//   - totals fuzzily equal: better pathkeys win; with equal pathkeys the
//     incumbent stays unless the newcomer is cheaper by more than 1e-10
//     (upstream's 1.0000000001, which is what keeps a re-offered identical
//     path from replacing the first).
//
// Incomparable pathkeys leave both. The newcomer is inserted after the last
// incumbent whose total cost it does not undercut, which keeps the list
// sorted by total cost as long as every insertion goes through here.
func addToPartialPathlist(list []*Path, newPath *Path) []*Path {
	acceptNew := true
	insertAt := 0
	survivors := make([]*Path, 0, len(list)+1)
	for i, old := range list {
		removeOld := false
		keys := comparePathkeysDimRel(newPath.Rel, newPath.Pathkeys, old.Pathkeys)
		if keys != dimIncomparable {
			switch {
			case newPath.DisabledNodes != old.DisabledNodes:
				if newPath.DisabledNodes > old.DisabledNodes {
					acceptNew = false
				} else {
					removeOld = true
				}
			case newPath.Cost.Total > old.Cost.Total*stdFuzzFactor:
				// New path costs more; keep it only if pathkeys are better.
				if keys != dimBetter1 {
					acceptNew = false
				}
			case old.Cost.Total > newPath.Cost.Total*stdFuzzFactor:
				// Old path costs more; keep it only if pathkeys are better.
				if keys != dimBetter2 {
					removeOld = true
				}
			case keys == dimBetter1:
				// Costs are about the same, new path has better pathkeys.
				removeOld = true
			case keys == dimBetter2:
				// Costs are about the same, old path has better pathkeys.
				acceptNew = false
			case old.Cost.Total > newPath.Cost.Total*1.0000000001:
				// Pathkeys are the same, and the old path costs more.
				removeOld = true
			default:
				// Pathkeys are the same, and new path isn't materially
				// cheaper.
				acceptNew = false
			}
		}
		if !removeOld {
			survivors = append(survivors, old)
			// New belongs after this old path if it has cost >= old's.
			if newPath.Cost.Total >= old.Cost.Total {
				insertAt = len(survivors)
			}
		}
		if !acceptNew {
			// An incumbent dominates the newcomer: stop scanning, keep the
			// rest untouched (upstream assumes the newcomer cannot dominate
			// any later path either).
			return append(survivors, list[i+1:]...)
		}
	}
	survivors = append(survivors, nil)
	copy(survivors[insertAt+1:], survivors[insertAt:])
	survivors[insertAt] = newPath
	return survivors
}

func addToPathlist(list []*Path, newPath *Path) []*Path {
	// If any existing path dominates or exactly ties the newcomer, reject it and
	// leave the list untouched (a rejected path cannot itself dominate anything,
	// by transitivity of the dominance order).
	for _, old := range list {
		switch comparePaths(newPath, old) {
		case relBDominates, relEqual:
			return list
		}
	}
	// The newcomer survives; drop every incumbent it strictly dominates.
	survivors := list[:0]
	for _, old := range list {
		if comparePaths(newPath, old) != relADominates {
			survivors = append(survivors, old)
		}
	}
	return append(survivors, newPath)
}

// costSelector is PG's CostSelector (pathnodes.h): which axis compare_path_costs
// orders on first.
type costSelector int

const (
	totalCost costSelector = iota
	startupCost
)

// comparePathCosts is compare_path_costs (pathnode.c:69): an EXACT (unfuzzed)
// three-way order, unlike comparePathCostsFuzzily above. disabled_nodes trumps
// all else; then the selected axis; then the other axis as the tie-break.
//
// Both comparators exist in PG and they are not interchangeable: add_path uses
// the fuzzy one so that near-ties are decided on the non-cost dimensions, while
// set_cheapest uses this exact one so that a genuinely equal cost falls through
// to the pathkey tie-break rather than being swallowed by the fuzz band.
func comparePathCosts(p1, p2 *Path, criterion costSelector) int {
	if p1.DisabledNodes != p2.DisabledNodes {
		if p1.DisabledNodes < p2.DisabledNodes {
			return -1
		}
		return +1
	}
	first, second := p1.Cost.Total, p2.Cost.Total
	tieFirst, tieSecond := p1.Cost.Startup, p2.Cost.Startup
	if criterion == startupCost {
		first, second = p1.Cost.Startup, p2.Cost.Startup
		tieFirst, tieSecond = p1.Cost.Total, p2.Cost.Total
	}
	switch {
	case first < second:
		return -1
	case first > second:
		return +1
	case tieFirst < tieSecond:
		return -1
	case tieFirst > tieSecond:
		return +1
	}
	return 0
}

// setCheapest reproduces set_cheapest (pathnode.c:272) INCLUDING its
// parameterisation discipline (leftdeep-joins 03 §9 rule 1), which the previous
// test-only version did not have:
//
//   - CheapestStartup and CheapestTotal are chosen among UNPARAMETERISED paths
//     only. A parameterised path cannot stand in for the rel in general — it
//     only produces rows once some particular outer relation supplies its
//     parameter — so handing one to a join that cannot supply that parameter
//     produces a plan that cannot be built.
//   - CheapestTotal falls back to the best (cheapest of the LEAST
//     parameterised) parameterised path when there is no unparameterised path
//     at all, since the rel must still have a representative. CheapestStartup
//     does NOT: PG leaves it nil in that case.
//   - CheapestParameterized collects every parameterised survivor, with the
//     cheapest unparameterised path prepended (PG's `lcons`, :375).
//
// This ordering is not optional and it is why the discipline lands BEFORE the
// paths: the moment a RequiredOuter path enters a pathlist, a parameterisation-
// blind minimum would let it win CheapestTotal and be handed to a join that
// cannot bind it. The dominance side was already parameterisation-aware
// (addPath's outerDim) — selection was the only gap.
//
// Ties are broken PG's way: on an exactly equal cost the better-sorted path
// wins (:358-369), and failing that the earliest-added one, so plan choice
// stays stable across runs.
//
// An empty pathlist is where PG elogs "could not devise a query plan"
// (:282). goopg's callers check that themselves before calling — level 1 in
// buildInitialRels always adds a path first, and joinSearch rejects an empty
// joinrel pathlist explicitly (joinsearchlevel.go:110-112) — so this leaves
// every field nil and lets addPathsToJoinrel's loud nil-cheapest error be the
// single place the failure is reported.
func setCheapest(rel *RelOptInfo) {
	var cheapestStartup, cheapestTotal, bestParam *Path
	var parameterized []*Path

	for _, path := range rel.Pathlist {
		if path.RequiredOuter != 0 {
			parameterized = append(parameterized, path)
			// Once an unparameterised cheapest-total exists the best
			// parameterised path is no longer needed (pathnode.c:301-305).
			if cheapestTotal != nil {
				continue
			}
			if bestParam == nil {
				bestParam = path
				continue
			}
			// Least parameterised wins; among equal parameterisations, the
			// cheaper total (pathnode.c:312-334, bms_subset_compare).
			switch outerDim(path.RequiredOuter, bestParam.RequiredOuter) {
			case dimEqual:
				if comparePathCosts(path, bestParam, totalCost) < 0 {
					bestParam = path
				}
			case dimBetter1:
				bestParam = path
			default:
				// dimBetter2: the incumbent is less parameterised, keep it.
				// dimIncomparable: neither has the least possible
				// parameterisation for this rel, so PG sits on the old path
				// until something better comes along (:335-343).
			}
			continue
		}

		if cheapestTotal == nil {
			cheapestStartup, cheapestTotal = path, path
			continue
		}
		if cmp := comparePathCosts(cheapestStartup, path, startupCost); cmp > 0 ||
			(cmp == 0 && comparePathkeysDimRel(rel, cheapestStartup.Pathkeys, path.Pathkeys) == dimBetter2) {
			cheapestStartup = path
		}
		if cmp := comparePathCosts(cheapestTotal, path, totalCost); cmp > 0 ||
			(cmp == 0 && comparePathkeysDimRel(rel, cheapestTotal.Pathkeys, path.Pathkeys) == dimBetter2) {
			cheapestTotal = path
		}
	}

	if cheapestTotal != nil {
		// PG prepends, so the list stays "cheapest unparameterised first".
		parameterized = append([]*Path{cheapestTotal}, parameterized...)
	} else {
		cheapestTotal = bestParam
	}

	rel.CheapestStartup = cheapestStartup
	rel.CheapestTotal = cheapestTotal
	rel.CheapestParameterized = parameterized
}

// disabledNodesFor is PG 18's `disabled_nodes` accumulation
// (pathnode.c: a path's count is the sum of its children's plus one if this
// node's method is disabled by an enable_* GUC).
//
// PG deliberately does NOT skip the producer: a disabled method still yields a
// path, so a query whose only legal plan needs that method still plans. The
// dominance order in comparePathCosts prefers fewer disabled nodes before it
// looks at cost, which is what makes the GUC a strong preference rather than a
// prohibition. take2 P2-05.
func disabledNodesFor(disabled bool, children ...*Path) int {
	n := 0
	for _, c := range children {
		if c != nil {
			n += c.DisabledNodes
		}
	}
	if disabled {
		n++
	}
	return n
}
