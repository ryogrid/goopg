package optimizer

// The DISTINCT upper rel — planner-refactor take3 C-16 (P4-07).
//
// `create_distinct_paths` (planner.c:4816) is the fourth Phase-4 upper
// producer after C-15's GROUP_AGG: for the finished DISTINCT input it
// offers hashed and unique-over-sorted `PathDistinct` candidates on the
// `(DISTINCT, NULL)` upper rel, prices each, and lets `add_path` select.
// There is no distinct rule to retire — SELECT DISTINCT planned as a bare
// `&Distinct{}` wrapper (M0097-0005), and `distinctOp` hash-dedups either
// shape — so this cut only ADDS a choice where none existed.
//
// Design: docs/design/planner-p4-distinct-paths/DESIGN.md. The shape is
// option (b) as C-12/C-15: the finished child is wrapped in a
// `PathPrebuilt` seed over the DISTINCT rel (input rows/cost), candidates
// stack above it, `setCheapest` runs, and `createPlanNode` on the winner
// emits the node through the new `PathDistinct` arm (`createDistinctPlan`,
// createplansimple.go).
//
// Two slices share this file: C-16a (hashed vs unique choice) and
// C-16b (unique-over-sorted via `DistinctOn` reuse — `distinctOnOp`
// already streams adjacent dedup, and both node kinds already render
// `"Unique"`, so ~0 executor LOC). C-16b is NOT a second producer: it is
// the second candidate below plus the arm mapping.

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// distinctProducer strings for the DPPATH trace (pathtrace.go). With
// `Relids = 0` the lines read `producer=upper.distinct.* relids=-`, the
// same convention C-12/C-15 established.
const (
	distinctHashedProducer = "upper.distinct.hashed"
	distinctUniqueProducer = "upper.distinct.unique"
	// distinctPartialUniqueProducer is the `Unique -> Gather Merge ->
	// Unique -> Sort -> <partial>` candidate's trace label — the partial
	// DISTINCT arm of `create_partial_distinct_paths` (planner.c:4852),
	// M0146-0027 slice 2.
	distinctPartialUniqueProducer = "upper.distinct.partial.unique"
)

// createDistinctPaths is `create_distinct_paths` for the one DISTINCT
// goopg plans above the seam: the finished `distinctNode` (spec built at
// the wrapper site). It returns the winning node — `*Distinct`, or
// `*DistinctOn` with all-output-columns keys when the unique candidate
// wins — or a `PlanError` when no candidate exists (PG's "could not
// implement DISTINCT"; unreachable — hashed is always offered — defensive
// as C-15).
//
// DISTINCT ON never reaches here: both wrapper sites gate on
// `len(s.DistinctOn) == 0` (defense-in-depth; both parsers leave
// `Distinct=false` for DISTINCT ON today).
func createDistinctPaths(u *upperRels, distinctNode *Distinct, cat catalog.Catalog, ps PlannerSettings, tupleFraction float64) (Node, error) {
	if distinctNode == nil {
		return nil, &PlanError{Code: "XX000", Message: "createDistinctPaths: nil distinct node"}
	}
	if u == nil {
		u = newUpperRels()
		u.cat = cat
	}
	cp := ps.costParams()
	distinctRel := fetchUpperRel(u, UpperDistinct, 0, tupleFraction)
	sizeDistinctRelFromNode(distinctRel, distinctNode)

	child := distinctNode.Child
	inputRows := float64(EstimateRows(child))
	if inputRows < 0 {
		inputRows = 0
	}
	seed := newPrebuiltPath(distinctRel, child)
	seed.Rows = inputRows
	// create_distinct_paths reads cheapest_input_path (planner.c:4816) at its
	// own cost. goopg's Project wrapper is not a node there: PG applies the
	// target to the scan/join paths themselves, pushed below a Gather when
	// it is parallel-safe (apply_scanjoin_target_to_paths, dummypp). So the
	// seed reads the stamped search node through the Projects, as
	// limitInputPath does for create_limit_path. The legacy display
	// estimate, which charges the Project per row, is only the fallback for
	// an input the search did not build (M0146-0210: TPC-DS Q54's 0.04 tipped
	// the DISTINCT onto the partial arm).
	if pc := upperInputPathCost(child); pc.PlanRows > 0 || pc.TotalCost > 0 {
		seed.Cost = Cost{Startup: pc.StartupCost, Total: pc.TotalCost}
	}

	addDistinctPaths(distinctRel, seed, distinctNode, child, cp, ps)
	addPresortedDistinctPaths(distinctRel, inputRows, distinctNode, cp)
	// M0146-0005bf: create_partial_distinct_paths dedups
	// `input_rel->cheapest_partial_path` (planner.c:4897-4930), priced at
	// that path's own per-worker cost — the aggregate split's M0146-0005ap
	// route. Only when the search built none does the arm fall back to the
	// committed serial child seeded by parallelSeedCost.
	partialChild, partial := child, (*Path)(nil)
	if c2, pp := searchedCheapestPartialInput(child, cp); c2 != nil {
		partialChild, partial = c2, pp
	}
	addPartialDistinctPaths(u, distinctRel, seed, distinctNode, partialChild, cp, ps, partial)
	setCheapest(distinctRel)

	best := getCheapestFractionalPath(distinctRel, tupleFraction)
	if best == nil {
		return nil, &PlanError{Pos: distinctNode.Pos(), Code: "0A000",
			Message: "could not implement DISTINCT"}
	}
	node, _ := createPlanNode(best)
	if node == nil {
		return nil, &PlanError{Pos: distinctNode.Pos(), Code: "XX000",
			Message: "createDistinctPaths: PathDistinct built no node"}
	}
	// The arm builds a FRESH node (spec copy for Distinct, DistinctOn for
	// Unique) — unlike C-15 there is no aliasing to preserve, because the
	// spec was just built at the wrapper site and nothing else references
	// it. Call sites adopt the return value.
	switch node.(type) {
	case *Distinct, *DistinctOn:
		return node, nil
	}
	return nil, &PlanError{Pos: distinctNode.Pos(), Code: "XX000",
		Message: "createDistinctPaths: PathDistinct built no distinct node"}
}

// sizeDistinctRelFromNode sizes the DISTINCT rel: Rows from P1-25's
// `estimateDistinctRows` (grouping over every output column — F3, clamped
// ≥ 1); Width/NCols/AvgVarBytes describe the output (the §4.3 duty; no
// spill arm exists for distinct).
func sizeDistinctRelFromNode(rel *RelOptInfo, distinctNode *Distinct) {
	if rel == nil || distinctNode == nil {
		return
	}
	cols := distinctNode.Output()
	rows := estimateDistinctRows(cols, distinctNode.Child)
	if rows < 1 {
		rows = 1
	}
	rel.Rows = float64(rows)
	rel.Width = nodeTupleWidth(distinctNode)
	rel.NCols = len(cols)
	rel.AvgVarBytes = nodeAvgVarBytes(cols)
}

// distinctOutputSatisfiesOrder reports whether a DISTINCT node's output
// already delivers a required ORDER BY, making the M0097-0046 outer Sort
// redundant (R84). Sound iff ALL of the following hold:
//
//   - out is *Distinct (type-gate, fail-closed): its executor,
//     distinctOp, hash-dedups then ALWAYS re-sorts ascending,
//     NULLs last, over all columns — input order is destroyed,
//     so the delivered order is exactly (c0 ASC NL, c1 ASC NL,
//     …). *DistinctOn streams input order instead (different
//     operator, different argument — out of scope here).
//   - every required key is ASC with nulls-last (read from the
//     effective SortKey entries — sortByNullsFirst already
//     applied — never the raw parser flags).
//   - the required keys are a positional prefix of the output:
//     key i is a ColumnRef with Index == i, for positions
//     0..n-1 in order. A full-row lexicographic ASC/NL order
//     satisfies exactly its prefixes — ORDER BY (c1) alone is
//     NOT satisfied by a (c0,c1) ordering.
//
// Anything else keeps the Sort. In particular DESC, explicit
// NULLS FIRST, non-ColumnRef keys, and non-prefix keys all
// decline — root-0036/DESC behavior is preserved by
// construction.
func distinctOutputSatisfiesOrder(out Node, outerKeys []SortKey) bool {
	if _, ok := out.(*Distinct); !ok {
		return false
	}
	if len(outerKeys) == 0 {
		return false
	}
	for i, k := range outerKeys {
		if k.Desc || k.NullsFirst {
			return false
		}
		cr, ok := k.Expr.(*ColumnRef)
		if !ok || cr.Index != i {
			return false
		}
	}
	return true
}

// distinctAllColKeys is one ascending SortKey per output column — the input
// order a streaming dedup consumes (and the Sort the producer stacks when
// the input does not deliver it).
func distinctAllColKeys(child Node) []SortKey {
	cols := child.Output()
	keys := make([]SortKey, 0, len(cols))
	for i, c := range cols {
		keys = append(keys, SortKey{
			Expr:       &ColumnRef{Index: i, Name: c.Name, Type: c.Type},
			Desc:       false,
			NullsFirst: false,
		})
	}
	return keys
}

// Keys is the distinct clause without the columns that add nothing to it
// (root->processed_distinctClause).
func (n *Distinct) Keys() []SortKey {
	if len(n.SortKeys) > 0 && len(n.SortKeys)+n.Redundant == len(n.Output()) {
		return n.SortKeys
	}
	return distinctAllColKeys(n)
}

// redundantDistinctColumns says which of the outputs of a SELECT DISTINCT are equal
// in all rows that agree in the ones before them in keys (pathkey_is_redundant):
// constants, and columns that a condition sets equal to a constant or to another
// output.
func redundantDistinctColumns(s *parser.SelectStmt, targets []Expr, keys []SortKey, ctx *resolveContext) map[int]bool {
	exprs, cols := make([]Expr, 0, len(keys)), make([]int, 0, len(keys))
	out := map[int]bool{}
	for _, k := range keys {
		c, ok := k.Expr.(*ColumnRef)
		if !ok || c.Index >= len(targets) {
			return nil
		}
		if len(s.Targets) == len(targets) && parserPseudoConstant(s.Targets[c.Index].Expr) {
			out[c.Index] = true
			continue
		}
		exprs, cols = append(exprs, targets[c.Index]), append(cols, c.Index)
	}
	keep, _ := redundantConstGroupKeys(exprs, s, ctx)
	for i, k := range keep {
		if !k {
			out[cols[i]] = true
		}
	}
	if len(out) == len(keys) {
		return nil
	}
	return out
}

// distinctClauseKeys is transformDistinctClause's distinct-clause order
// (parse_clause.c) for SELECT DISTINCT with an ORDER BY: each ORDER BY item
// first, keeping its direction and NULLS placement, then every output
// column the ORDER BY did not name, ascending, in output order. PG requires
// every SELECT DISTINCT sort key to be an output column (42P10 otherwise),
// so an ORDER BY key that is not a plain output-column reference returns
// nil — the caller keeps the all-columns-ascending default.
func distinctClauseKeys(orderKeys []SortKey, cols Schema) []SortKey {
	if len(orderKeys) == 0 {
		return nil
	}
	seen := make([]bool, len(cols))
	keys := make([]SortKey, 0, len(cols))
	for _, k := range orderKeys {
		cr, ok := k.Expr.(*ColumnRef)
		if !ok || cr.Index < 0 || cr.Index >= len(cols) {
			return nil
		}
		if seen[cr.Index] {
			continue
		}
		seen[cr.Index] = true
		c := cols[cr.Index]
		keys = append(keys, SortKey{Expr: &ColumnRef{Index: cr.Index, Name: c.Name, Type: c.Type}, Desc: k.Desc, NullsFirst: k.NullsFirst})
	}
	for i, c := range cols {
		if !seen[i] {
			keys = append(keys, SortKey{Expr: &ColumnRef{Index: i, Name: c.Name, Type: c.Type}})
		}
	}
	return keys
}

// distinctAllKeyCols is every output position — the `DistinctOn.KeyCols`
// for the unique candidate (full-row dedup).
func distinctAllKeyCols(child Node) []int {
	n := len(child.Output())
	cols := make([]int, 0, n)
	for i := 0; i < n; i++ {
		cols = append(cols, i)
	}
	return cols
}

// uniquePathCost is create_upper_unique_path's price (pathnode.c): a Unique
// adds nothing before its first row, so its startup is its input's, and it
// compares `numCols` columns of every input row, adding
// `cpu_operator_cost × rows × numCols` to the total. No cpu_tuple_cost is
// charged for its output (M0146-0005bi). TPC-DS Q87's leader Unique in PG
// 18.3: 19738.09 + 0.0025 × 3260 × 3 = 19762.54.
func uniquePathCost(inputStartup, inputTotal, inputRows float64, numCols int, cp costParams) Cost {
	return Cost{Startup: inputStartup, Total: inputTotal + cp.cpuOperatorCost*inputRows*float64(numCols)}
}

// addDistinctPaths is the per-input body of `create_final_distinct_paths`
// for goopg's one input: hashed always, unique-over-sorted always (over
// the producer-stacked Sort — input order guaranteed by construction).
// Single candidate per shape by construction.
//
// Insertion order is hashed first. PG's create_final_distinct_paths adds the
// sorted (Unique) paths first, but in PG both survive add_path (the Unique
// has pathkeys) and the choice is made after the ORDER BY stage has costed
// its Sort. goopg elects ONE winner here, before ORDER BY, where addPath
// keeps the first of two fuzzily-tied candidates — so PG's order alone elects
// Unique on `SELECT DISTINCT a, b … ORDER BY a, b LIMIT 100`, where PG
// elects HashAggregate + Sort. PG's order belongs with carrying both
// candidates to the ordered rel (ledgered, M0141-S2b-4d).
func addDistinctPaths(distinctRel *RelOptInfo, seed *Path, distinctNode *Distinct, child Node, cp costParams, ps PlannerSettings) {
	hashed, unique := distinctCandidates(distinctRel, seed, distinctNode, child, cp, ps)
	addPath(distinctRel, hashed, distinctHashedProducer)
	addPath(distinctRel, unique, distinctUniqueProducer)
}

// addPresortedDistinctPaths adds a Unique over each path of the input that comes
// in the order of the DISTINCT keys, or in a part of it (make_ordered_path). The
// keys are not reordered to fit a path (enable_distinct_reordering).
func addPresortedDistinctPaths(rel *RelOptInfo, inputRows float64, distinctNode *Distinct, cp costParams) {
	child := distinctNode.Child
	keys := distinctNode.Keys()
	want := pathkeysForSortKeys(keys)
	for _, in := range presortedInputs(rel, child, want, inputRows, cp) {
		addPath(rel, &Path{
			Kind: PathDistinct, Distinct: distinctNode, Unique: true,
			Rel: rel, Rows: rel.Rows, DisabledNodes: in.DisabledNodes,
			Cost:     uniquePathCost(in.Cost.Startup, in.Cost.Total, inputRows, len(keys), cp),
			Pathkeys: want, Children: []*Path{in},
		}, distinctUniqueProducer)
	}
}

// presortedInputs has the paths of the search below child that come in the order
// want of child's output, and those that come in a part of it below an
// Incremental Sort (make_ordered_path).
func presortedInputs(rel *RelOptInfo, child Node, want []PathKey, inputRows float64, cp costParams) []*Path {
	input := searchedJoinInputRelOf(child)
	if input == nil || len(want) == 0 {
		return nil
	}
	// The keys of the paths are in the columns of the search.
	below, root := slices.Clone(want), child
	for {
		proj, ok := root.(*Project)
		if !ok || proj.isFromJoinSearch() {
			break
		}
		for i := range below {
			e, ok := substituteProjectTargets(below[i].Expr, proj.Targets)
			if !ok {
				return nil
			}
			below[i].Expr = e
		}
		root = proj.Child
	}
	var out []*Path
	have := validatedSearchCandidateKeys(input.Pathlist, root.Output())
	for i, p := range input.Pathlist {
		if p == nil || p.RequiredOuter != 0 {
			continue
		}
		contained, common := input.usefulKeys.countContainedIn(have[i], below)
		if !contained && (common == 0 || !cp.enableIncrementalSort) {
			continue
		}
		n := searchedCandidateInput(child, p)
		if n == nil {
			continue
		}
		in := newPrebuiltPath(rel, n)
		in.ParallelSafe = rel.ParallelSafeForPath() && p.ParallelSafe
		in.Rows, in.Cost = inputRows, p.Cost
		in.DisabledNodes, in.disabledBelow = p.DisabledNodes, true
		if contained {
			in.Pathkeys = want
		} else {
			in.Pathkeys = want[:common]
			in = incrementalSortPathOver(rel, in, child, want, common, cp, -1)
		}
		out = append(out, in)
	}
	return out
}

// addUnionDistinctPaths is the same pair for a UNION (distinct), in
// generate_union_paths' order: the hashed aggregate first, then Sort ->
// Unique (prepunion.c, `if (can_hash)` precedes `if (can_sort)`).
func addUnionDistinctPaths(rel *RelOptInfo, seed *Path, distinctNode *Distinct, child Node, cp costParams, ps PlannerSettings) {
	hashed, unique := distinctCandidates(rel, seed, distinctNode, child, cp, ps)
	addPath(rel, hashed, distinctHashedProducer)
	addPath(rel, unique, distinctUniqueProducer)
}

// distinctCandidates builds the hashed and unique-over-sorted PathDistinct
// candidates shared by addDistinctPaths and addUnionDistinctPaths.
func distinctCandidates(distinctRel *RelOptInfo, seed *Path, distinctNode *Distinct, child Node, cp costParams, ps PlannerSettings) (hashed, unique *Path) {
	inputRows := seed.Rows
	numDistinct := distinctRel.Rows

	// HASHED: the executor hash-dedups the seed as-is (today's behavior).
	// `enable_hashagg = off` marks it DisabledNodes (B-17a preference,
	// never skip) instead of deleting it.
	hashed = &Path{
		Kind: PathDistinct, Distinct: distinctNode,
		Rel: distinctRel, Rows: numDistinct,
		DisabledNodes: disabledNodesFor(!ps.EnableHashAgg, seed),
		Cost: distinctTarget(child).over(cp, costAgg(cp, AggStrategyHashed, inputRows, seed.Cost.Startup, seed.Cost.Total,
			len(distinctNode.Keys()), numDistinct, 0, 0), numDistinct),
		Children: []*Path{seed},
	}

	// UNIQUE over the producer-stacked Sort (streaming adjacent dedup).
	// This is the ONLY Sort-driven candidate: a "sorted Distinct" (hash
	// dedup over the same Sort) would price and order identically to it
	// and be rejected as a duplicate by add_path — offering both would be
	// noise, not choice. PG likewise builds Unique, not sorted-Agg, for
	// the sorted DISTINCT shape.
	//
	// With no output columns there is nothing to sort by: a zero-column UNION
	// (SQL allows `SELECT FROM … UNION SELECT FROM …`; SELECT DISTINCT never
	// reaches here without targets) takes the Unique straight over its input,
	// as generate_union_paths does (`if (groupList != NIL) path =
	// create_sort_path(...)`, prepunion.c) — M0141-S2b-4a.
	sortInput := seed
	keys := distinctNode.Keys()
	if len(keys) > 0 {
		sortInput = sortPathForBounded(seed, pathkeysForSortKeys(keys), cp, -1)
	}
	uniqueCost := uniquePathCost(sortInput.Cost.Startup, sortInput.Cost.Total, inputRows, len(keys), cp)
	unique = &Path{
		Kind: PathDistinct, Distinct: distinctNode, Unique: true,
		Rel: distinctRel, Rows: numDistinct,
		DisabledNodes: sortInput.DisabledNodes,
		Cost:          uniqueCost,
		Pathkeys:      sortInput.Pathkeys, Children: []*Path{sortInput},
	}
	return hashed, unique
}

// addPartialDistinctPaths is `create_partial_distinct_paths`
// (planner.c:4852) at its sorted arm — the arm every observed TPC-DS
// witness elects (Q38/Q87:
// `Unique -> Gather Merge -> Unique -> Sort -> <partial subtree>`).
//
// It is the M0146-0025 partial-Group arm's DISTINCT sibling, built on the
// same node-level model partialaggupper.go's header states: the partial
// input is the SERIAL subtree run once per worker (a Gather unwraps to
// its own child), not a separate partial path — PG's
// `input_rel->partial_pathlist` iteration has no goopg counterpart
// because the searched rel's partial list is where the gather-path
// arm already files the same subtree's candidates, and the prebuilt
// node carries no coordinate boundary to cross. Same guards as the
// aggregate arm, same `PartialUnique`≙`PartialGroup` marker discipline:
// the per-worker dedup is only correct because the leader-side Unique
// re-dedups the merge, so the driving-scan walks gate the descent on
// the mark rather than on the node kind.
//
// Both of upstream's arms are filed: the sorted partial Unique and the
// partial HASHED dedup (planner.c:4989, M0146-0005bf). Upstream's LIMIT-1
// partial path for an empty distinct pathkey list is not: the empty-keys
// case is left serial — a refusal, not an approximation.
func addPartialDistinctPaths(u *upperRels, distinctRel *RelOptInfo, seed *Path, distinctNode *Distinct, child Node, cp costParams, ps PlannerSettings, partial *Path) {
	if ps.MaxParallelWorkersPerGather <= 0 {
		traceUpperGate("distinct-upper", "refused", "gate=statement")
		return
	}
	if distinctRel == nil || seed == nil || distinctNode == nil || child == nil {
		traceUpperGate("distinct-upper", "refused", "gate=nil-arg")
		return
	}
	// The ordering the per-worker Sort imposes — the dedup's full-column
	// key (distinct-clause order when the statement carries one), the same
	// derivation `distinctCandidates` makes for the serial Unique. A
	// zero-column output is upstream's LIMIT-1 arm — declined here rather
	// than modelled.
	keys := distinctNode.Keys()
	if len(keys) == 0 {
		traceUpperGate("distinct-upper", "refused", "gate=keys")
		return
	}
	// Drop the leader-side Sort the serial Unique candidate's input
	// carries: it exists to feed exactly the dedup this arm relocates,
	// and the worker-side Sort below imposes the same ordering per
	// partition. Stripping it is also what lets the Gather splice see the
	// boundary underneath (`Sort{Gather{X}}` -> `Gather{X}` -> `X`).
	if s, ok := child.(*Sort); ok && s.Child != nil {
		child = s.Child
	}
	// Statement-level gate, mirroring addPartialAggSplitPath verbatim: a
	// nested planning scope may only reuse a parallel boundary the input
	// already carries (it may not introduce a NEW Gather under a
	// parallel-aware parent), and a correlated input is never split.
	if !ps.ParallelStatementOK {
		if _, ok := gatherToUnwrapForPartialAgg(child); !ok || planHasOuterRef(child) {
			traceUpperGate("distinct-upper", "refused", "gate=statement")
			return
		}
	}
	// Unwrap a search-placed Gather — direct, or under the pass-through
	// wrappers gatherToUnwrapForPartialAgg peels (schema-preserving all).
	if g, ok := gatherToUnwrapForPartialAgg(child); ok {
		child = g
	}
	// The subtree must be worker-executable, Gather-free, and have a
	// driving scan — the identical triple the aggregate arm asserts, with
	// the identical second route when the only refusal is a Gather on the
	// driving spine (spliceGatherOnPartialSpine; TPC-DS Q38's input is
	// exactly `Sort{Gather{NL…}}` before the strip above).
	unsafe, gathered, noScan := subtreeHasUnsafeNode(child) || subtreeHasParallelRestrictedQual(child), subtreeHasGather(child), drivingScan(child) == nil
	if unsafe || gathered || noScan {
		if ps.ParallelStatementOK {
			if gc, ok := spliceGatherOnPartialSpine(child); ok &&
				!subtreeHasUnsafeNode(gc) && !subtreeHasParallelRestrictedQual(gc) && !subtreeHasGather(gc) && drivingScan(gc) != nil {
				child = gc
				unsafe, gathered, noScan = false, false, false
			}
		}
	}
	if unsafe || gathered || noScan {
		traceUpperGate("distinct-upper", "refused", "gate=subtree subtree="+subtreeRefusalKind(unsafe, gathered, noScan))
		return
	}
	workers := upperSplitWorkers(u, child, cp, ps)
	if partial != nil && partial.ParallelWorkers > 0 {
		workers = partial.ParallelWorkers
	}
	if workers <= 0 {
		traceUpperGate("distinct-upper", "refused", "gate=workers")
		return
	}
	d := getParallelDivisor(workers, ps.ParallelLeaderParticipation)
	if d <= 1 {
		traceUpperGate("distinct-upper", "refused", "gate=divisor "+upperSplitDetail(workers, d))
		return
	}
	inputRows := seed.Rows
	if inputRows < 1 {
		inputRows = 1
	}
	perWorkerRows := inputRows / d
	if partial != nil && partial.Rows > 0 {
		perWorkerRows = partial.Rows
	}
	// Upstream's numDistinctRows (planner.c:4897-4900): estimate_num_groups
	// over the cheapest_partial_path's row count — the per-worker scale.
	// Same ColumnRef-over-output-schema exprs estimateDistinctRows builds.
	cols := child.Output()
	exprs := make([]Expr, 0, len(cols))
	for i, c := range cols {
		exprs = append(exprs, &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
	}
	partialGroups := float64(estimateNumGroups(exprs, child, int64(perWorkerRows)))
	if perWorkerRows >= 1 && partialGroups > perWorkerRows {
		partialGroups = perWorkerRows
	}
	if partialGroups < 1 {
		partialGroups = 1
	}
	finalRows := distinctRel.Rows
	if finalRows < 1 {
		finalRows = 1
	}

	partialRel := fetchUpperRel(u, UpperPartialDistinct, 0, 0)
	partialRel.Rows = partialGroups
	partialRel.Width, partialRel.NCols, partialRel.AvgVarBytes = distinctRel.Width, distinctRel.NCols, distinctRel.AvgVarBytes
	// `partial_distinct_rel->consider_parallel =
	// input_rel->consider_parallel` (planner.c:4880); a rel reaches here
	// only with the subtree guard's green light.
	partialRel.ConsiderParallel = true

	pseed := newPrebuiltPath(partialRel, child)
	pseed.Rows = perWorkerRows
	pseed.Cost = parallelSeedCost(seed.Cost, d)
	if partial != nil {
		pseed.Cost = partial.Cost
	}
	pseed.ParallelSafe = true
	pseed.ParallelWorkers = workers

	mergeKeys := pathkeysForSortKeys(keys)
	// `make_ordered_path` (planner.c:4926): the worker's own sort, priced
	// on the per-worker row count — sortPathForBounded already prices the
	// path's own rows, so the worker-side saving is charged exactly.
	workerSort := sortPathForBounded(pseed, mergeKeys, cp, -1)
	// `sortPathForBounded` prices ParallelSafe but never plans workers —
	// gatherChildPlan panics on a 0-worker subpath, the R56 rule the
	// partial-Group arm records verbatim.
	workerSort.ParallelWorkers = workers

	// The PARTIAL UNIQUE — `create_upper_unique_path` on the
	// partial_distinct_rel (planner.c:4973): each worker adjacent-dedups
	// its own sorted partition. The spec clone carries PartialUnique, the
	// flag every driving/attach walk gates the descent on; the clone's
	// other fields are the statement's own (pos/schema are the only ones
	// createDistinctPlan reads for the Unique shape).
	partialSpec := *distinctNode
	partialSpec.PartialUnique = true
	partialPath := &Path{
		Kind: PathDistinct, Unique: true, Distinct: &partialSpec,
		Rel: partialRel, Rows: partialGroups,
		Cost:            uniquePathCost(workerSort.Cost.Startup, workerSort.Cost.Total, perWorkerRows, len(mergeKeys), cp),
		DisabledNodes:   workerSort.DisabledNodes,
		ParallelSafe:    true,
		ParallelWorkers: workers,
		Pathkeys:        append([]PathKey(nil), mergeKeys...),
		Children:        []*Path{workerSort},
	}
	addPath(partialRel, partialPath, distinctPartialUniqueProducer)

	// BOUNDARY — `cost_gather_merge` over the partial unique's rows: what
	// crosses is each worker's DEDUPLICATED output (partialGroups × d),
	// the whole economic argument of the shape. Upstream files it through
	// generate_useful_gather_paths on the partial rel (planner.c:5017);
	// this arm builds the same node directly, the partial-Group arm's
	// construction verbatim.
	// compute_gather_rows (costsize.c:6625): clamp_row_est of the
	// per-worker rows times the divisor, as every create_gather_merge_path
	// caller passes it (the partial-aggregate twin, M0146-0009n). Unclamped,
	// TPC-DS Q54's 1 × 1.7 priced the merge 0.04 under PG's (M0146-0210).
	crossed := clampRowEst(partialGroups * d)
	// The split arms' final Unique is built by create_final_distinct_paths
	// over the PARTIAL distinct rel (planner.c, create_partial_distinct_paths),
	// whose cheapest input is this Gather Merge. Its numDistinctRows is
	// therefore estimate_num_groups over the CROSSING rows, and
	// estimate_num_groups never returns more groups than input rows. When
	// the merge carries fewer rows than the DISTINCT's own estimate, the split
	// arms report fewer rows than the unsplit one: TPC-DS Q38/Q87's web_sales
	// leg, 890 against 891. add_path then keeps the split arm among fuzzily
	// equal costs, because its row count is lower (M0146-0217).
	splitFinalRows := float64(estimateNumGroups(exprs, child, int64(crossed)))
	if splitFinalRows > crossed {
		splitFinalRows = crossed
	}
	if splitFinalRows < 1 {
		splitFinalRows = 1
	}
	gmCost := gatherMergeCost(cp, partialPath.Cost, workers, crossed)
	gmPath := &Path{
		Kind: PathGatherMerge, Rel: distinctRel, Rows: crossed, Cost: gmCost,
		Pathkeys:      append([]PathKey(nil), mergeKeys...),
		ParallelSafe:  false,
		DisabledNodes: partialPath.DisabledNodes + disabledNodesFor(!cp.enableGatherMerge),
		Children:      []*Path{partialPath},
	}

	// FINAL UNIQUE — the leader-side `create_upper_unique_path` of
	// `create_final_distinct_paths` over the gathered rel (planner.c:5167):
	// re-dedups cross-worker duplicates the merge brings adjacent.
	finalPath := &Path{
		Kind: PathDistinct, Unique: true, Distinct: distinctNode,
		Rel: distinctRel, Rows: splitFinalRows,
		DisabledNodes: gmPath.DisabledNodes,
		Cost:          uniquePathCost(gmCost.Startup, gmCost.Total, crossed, len(mergeKeys), cp),
		Pathkeys:      gmPath.Pathkeys,
		Children:      []*Path{gmPath},
	}
	addPath(distinctRel, finalPath, distinctPartialUniqueProducer)

	// The HASHED arm (planner.c:4983-5003, M0146-0005bf): each worker
	// hash-dedups its partition with a partial HashAggregate, sorts the
	// survivors, and the leader re-dedups the merged stream —
	// `Unique -> Gather Merge -> Sort -> HashAggregate`. The partial node
	// is a group-only hashed Aggregate over every output column (a dedup
	// needs no transition state) carrying the PartialGroup marker the
	// parallel walks already descend through (M0146-0025). Once
	// the partial input is priced at its real per-worker cost, this is the
	// arm that makes a parallel DISTINCT pay: the sorted arm sorts every
	// input row per worker, this one only the distinct ones.
	groupExprs := make([]Expr, len(cols))
	for i, c := range cols {
		groupExprs[i] = &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	hashSpec := &Aggregate{pos: distinctNode.pos, GroupExprs: groupExprs,
		schema: append(Schema(nil), cols...), PartialGroup: true}
	hashPartial := &Path{
		Kind: PathAgg, AggStrategy: AggStrategyHashed, Agg: hashSpec,
		Rel: partialRel, Rows: partialGroups,
		DisabledNodes: disabledNodesFor(!ps.EnableHashAgg, pseed),
		Cost: distinctTarget(distinctNode.Child).over(cp, costAgg(cp, AggStrategyHashed, perWorkerRows, pseed.Cost.Startup, pseed.Cost.Total,
			len(cols), partialGroups, 0, 0), partialGroups),
		ParallelSafe:    true,
		ParallelWorkers: workers,
		Children:        []*Path{pseed},
	}
	addPath(partialRel, hashPartial, distinctPartialUniqueProducer)
	hashSort := sortPathForBounded(hashPartial, mergeKeys, cp, -1)
	hashSort.ParallelWorkers = workers
	hgmCost := gatherMergeCost(cp, hashSort.Cost, workers, crossed)
	hgmPath := &Path{
		Kind: PathGatherMerge, Rel: distinctRel, Rows: crossed, Cost: hgmCost,
		Pathkeys:      append([]PathKey(nil), mergeKeys...),
		ParallelSafe:  false,
		DisabledNodes: hashSort.DisabledNodes + disabledNodesFor(!cp.enableGatherMerge),
		Children:      []*Path{hashSort},
	}
	addPath(distinctRel, &Path{
		Kind: PathDistinct, Unique: true, Distinct: distinctNode,
		Rel: distinctRel, Rows: splitFinalRows,
		DisabledNodes: hgmPath.DisabledNodes,
		Cost:          uniquePathCost(hgmCost.Startup, hgmCost.Total, crossed, len(mergeKeys), cp),
		Pathkeys:      hgmPath.Pathkeys,
		Children:      []*Path{hgmPath},
	}, distinctPartialUniqueProducer)

	// The UNSPLIT arm (M0146-0005bh): create_final_distinct_paths over the
	// input rel's Gather Merge of its sorted cheapest partial path
	// (generate_useful_gather_paths files it on input_rel; planner.c's
	// sorted DISTINCT arm consumes it) — `Unique -> Gather Merge -> Sort
	// -> <partial>`, no per-worker dedup. When the per-worker groups are
	// barely fewer than the per-worker rows the worker Unique only adds
	// its comparisons, and PG keeps this shape (TPC-DS Q38/Q87's
	// store_sales branch); the add_path contest against the split arms
	// decides.
	sortedCrossed := clampRowEst(perWorkerRows * d)
	sgmCost := gatherMergeCost(cp, workerSort.Cost, workers, sortedCrossed)
	sgmPath := &Path{
		Kind: PathGatherMerge, Rel: distinctRel, Rows: sortedCrossed, Cost: sgmCost,
		Pathkeys:      append([]PathKey(nil), mergeKeys...),
		ParallelSafe:  false,
		DisabledNodes: workerSort.DisabledNodes + disabledNodesFor(!cp.enableGatherMerge),
		Children:      []*Path{workerSort},
	}
	addPath(distinctRel, &Path{
		Kind: PathDistinct, Unique: true, Distinct: distinctNode,
		Rel: distinctRel, Rows: finalRows,
		DisabledNodes: sgmPath.DisabledNodes,
		Cost:          uniquePathCost(sgmCost.Startup, sgmCost.Total, sortedCrossed, len(mergeKeys), cp),
		Pathkeys:      sgmPath.Pathkeys,
		Children:      []*Path{sgmPath},
	}, distinctPartialUniqueProducer)
}
