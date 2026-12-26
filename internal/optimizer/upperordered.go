package optimizer

// The ORDERED upper rel — planner-refactor take3 C-12 (P4-03).
//
// `create_ordered_paths` (planner.c:5308) is the tail of PG's upper pipeline:
// for every path of the input rel it either takes the path as-is when its
// pathkeys already deliver the ORDER BY, or stacks a `create_sort_path` over
// it, and offers each to `add_path` on the `(ORDERED, NULL)` upper rel. goopg
// did the same job as an unconditional Node rewrite — `orderSort = &Sort{…}`
// at the two ORDER BY sites of `planSelectWithSettings` — and that rewrite had
// one consequence the design (docs/design/planner-p4-upper-rels/DESIGN.md
// §0 F1) found: `costSortRun`'s only caller was the merge-join input sort, so
// every top-level ORDER BY Sort in the tree was priced by
// `DeriveLegacyDisplayCost`, the in-memory comparison term alone, and TPC-H
// Q18's `Sort (rows=1565307)` — the largest sort in the suite — contributed
// nothing to any comparison and no spill charge to its own EXPLAIN line.
//
// This file is the producer. It is option (b) of DESIGN §4: the finished
// child Node is wrapped in a `PathPrebuilt` over the ORDERED rel (the C0
// bridge `newPrebuiltPath` exists for exactly this), a `PathSort` is stacked
// on it through the SAME `sortPathFor` the merge side uses, both are offered
// to `addPath`, `setCheapest` runs, and `createPlanNode` on the winner emits
// the `*Sort` — through `createSortPlan`, whose key translation is a no-op
// for an upper rel because the rel has no `baseLeaf` (§4.1: the keys were
// resolved against the child's output schema, which is the coordinate space
// the Sort runs in). Same node, same position, same keys as the rewrite; the
// difference is that the node now carries `cost_sort`'s number, external
// merge arm included, and that the path went through the dominance
// tournament once.
//
// SUPERSEDED 2026-09-07 by C-07's seam half (upperorderedinput.go). What this
// cut deliberately did NOT do (DESIGN §5.5) was give the rel a second
// candidate: nothing above the search root carried `Pathkeys` — the seam
// published a Node and dropped them — so the input path never delivered the
// keys and the `upper.ordered.input` producer never fired. It fires now.
// `inputNodePathkeys` derives the ordering the finished input Node delivers,
// in the Node's own output coordinates, from a `*Sort` at the top of the tree
// or from the pathkeys a searched root carries on its `searchedTree` tag; the
// seam validates that claim against the schema it publishes rather than
// translating it. "Verify both candidates were generated" is a grep on the two
// producer strings under GOOPG_PGSHAPED_DP_TRACE=1.

// Producer strings for the DPPATH trace (pathtrace.go). With `Relids = 0` the
// lines read `producer=upper.ordered.* relids=-`, which is how an upper-rel
// path is told apart from a search path with no format change.
const (
	upperOrderedInputProducer = "upper.ordered.input"
	upperOrderedSortProducer  = "upper.ordered.sort"
	// upperOrderedCandidateProducer labels the `is_sorted` arm of upstream's
	// `foreach(lc, input_rel->pathlist)` (planner.c:5342-5345) — a searched
	// candidate whose validated ordering already satisfies sortPathkeys,
	// offered as-is. M0146-0027.
	upperOrderedCandidateProducer = "upper.ordered.searchcand"
	// upperOrderedMergeAppendProducer labels a UNION ALL input's Merge
	// Append (generate_orderedappend_paths), offered as-is or under an
	// Incremental Sort. M0146-0229.
	upperOrderedMergeAppendProducer = "upper.ordered.mergeappend"
)

// createOrderedPaths is `create_ordered_paths` for the one input goopg has
// above the seam: the finished `input` Node. It returns the Node that delivers
// `keys` — a fresh `*Sort` over `input` at `pos`, or `input` itself if it
// already carried the order (not reachable today, see the file comment).
//
// `tupleFraction` is `root->tuple_fraction` and reaches the rel through
// `fetchUpperRel` (`consider_startup`) and the final `getCheapestFractionalPath`
// selection, exactly where PG reads it; with one path in the list both are
// identity today.
//
// `limitTuples` is `cost_tuplesort`'s `limit_tuples` (C-13b): the absolute
// count+offset bound, or <= 0 for none (the SRF post-sort arm always passes
// -1 — `have_postponed_srfs`, planner.c:1856).
func createOrderedPaths(u *upperRels, input Node, keys []SortKey, pos int, cp costParams, tupleFraction float64, limitTuples float64, narrowKeep []int) Node {
	if input == nil || len(keys) == 0 {
		return input
	}
	if u == nil {
		// A caller with no registry still gets its Sort: dropping the
		// ORDER BY would be a wrong answer with green row counts, and the
		// only thing a throwaway registry loses is the (kind, relids)
		// identity a later upper rel would have shared.
		u = newUpperRels()
	}
	ordered := fetchUpperRel(u, UpperOrdered, 0, tupleFraction)
	// The load-bearing step DESIGN §4.3 names: a fresh rel has NCols == 0,
	// which `costSortRun` reads as "width unknown, charge no I/O".
	sizeUpperRelFromNode(ordered, input)
	// M0141-S2a-fix1-sweep-a: refine NCols/AvgVarBytes to the caller's
	// narrow keep-set, when it derived one (ordered_input_narrow.go). A nil
	// keep leaves the full-width sizing above untouched.
	narrowOrderedRelWidths(ordered, input, narrowKeep)

	// The input path. `newPrebuiltPath` leaves the cost zero (the C0 bridge
	// never needed one); here the cost is the child's own — the search's
	// stamp where the child came out of the search, the legacy display
	// estimate where it did not — because `cost_sort` adds the sort on top
	// of `input_total_cost` and the Sort's EXPLAIN line must be monotone
	// over its child's. The stamp `createPlanNode` re-applies to the child
	// on the way back out is therefore value-identical to what EXPLAIN
	// already printed for it: nothing below the Sort moves.
	seed := newPrebuiltPath(ordered, input)
	// M0146-0211: create_ordered_paths prices input_path at its own cost
	// (upperInputPathCost reads it through goopg's Project wrappers).
	pc := upperInputPathCost(input)
	// The seed's Rows already match: newPrebuiltPath carried rel.Rows (sized
	// from this same input above) into it, and the sort prices sub.Rows —
	// so the two agree by construction, not by coincidence.
	seed.Cost = Cost{Startup: pc.StartupCost, Total: pc.TotalCost}
	// C-07 (P3-06), the seam half: `input_path->pathkeys`. `newPrebuiltPath`
	// leaves this nil — which is why the input arm below could never fire —
	// so it is derived from the finished Node in the Node's OWN output
	// coordinates, the space `keys` were resolved against
	// (upperorderedinput.go states the two rules that keep it sound). nil is
	// the pre-C-07 answer and stacks the Sort exactly as before.
	seed.Pathkeys = inputNodePathkeys(input)

	// M0141-S2b-2a: thread the search's own Pathlist onto the ORDERED rel
	// (RelOptInfo.SearchCandidates) so `addOrderedPaths`' is_sorted arm
	// (M0146-0027) sees the surviving candidates — and a later consumer can
	// too — without re-deriving `searchedRelOf(input)`.
	if sr := searchedRelOf(input); sr != nil {
		ordered.SearchCandidates = sr.Pathlist
		if sr.CheapestTotal != nil {
			// No path of the search has fewer, nor has the one that was chosen.
			seed.DisabledNodes, seed.disabledBelow = sr.CheapestTotal.DisabledNodes, true
		}
		ordered.SearchCandidateClasses = nil
		if returnsSearchedColumns(input) {
			ordered.SearchCandidateClasses = sr.usefulKeys
		}
		// M0141-S2b-2b: re-earn every OTHER candidate's ordering claim
		// against this rel's own published schema, the same rule
		// `stampSearchPathkeys` already applies to the single WINNING path
		// (upperorderedinput.go's file header, rule 1) — generalized from
		// "the one winner" to "every candidate", since a losing candidate's
		// Pathkeys are just as much a claim made in the search's inner
		// coordinate space. `addOrderedPaths` reads them below.
		ordered.SearchCandidateKeys = validatedSearchCandidateKeys(sr.Pathlist, input.Output())
		if pathTraceEnabled {
			nonEmpty := 0
			for _, ks := range ordered.SearchCandidateKeys {
				if len(ks) > 0 {
					nonEmpty++
				}
			}
			traceOrderedCandidatePopulation(true, len(ordered.SearchCandidates), nonEmpty)
		}
	} else if pathTraceEnabled {
		traceOrderedCandidatePopulation(false, 0, 0)
	}

	want := ordered.SearchCandidateClasses.dropRedundant(pathkeysForSortKeys(keys))
	addOrderedPaths(ordered, seed, input, want, cp, limitTuples)
	addOrderedAppendPaths(ordered, input, want, cp, limitTuples)
	addOrderedMemberPaths(ordered, input, want, cp, u.catalog(), tupleFraction, limitTuples)
	addOrderedPartitionAppendPaths(ordered, input, want, cp, u.catalog())
	// M0140-0006b-2: the upper-rel Gather reader. No-op today (no producer
	// files partial paths on the ORDERED rel), wired so a future one does
	// not repeat 0006b's "producer with no reader" trap.
	generateUpperRelGatherPaths(ordered, cp)
	setCheapest(ordered)

	best := getCheapestFractionalPath(ordered, tupleFraction)
	node, _ := createPlanNode(best)
	if srt, ok := node.(*Sort); ok && best.Kind == PathSort {
		// `createSortPlan` positions the node at its child; the rewrite this
		// replaces positioned it at the statement, which is where an error
		// raised through the Sort should point.
		srt.pos = pos
	}
	return node
}

// addOrderedPaths is the per-input body of create_ordered_paths
// (planner.c:5333-5352): a path whose pathkeys already contain the sort
// pathkeys is offered as-is; every other path gets a `create_sort_path` over
// it. One input, so exactly one of the two producers fires per call. Split
// from `createOrderedPaths` so the input arm — unreachable from a Node today —
// is driven by a test with a hand-ordered seed rather than left untested.
//
// statsNode is the finished Node the input's rows come out of, which an
// Incremental Sort's presorted-group estimate reads column statistics from
// (`estimate_num_groups` in cost_incremental_sort). It is the input's own
// node for a prebuilt seed; the grouping and DISTINCT elections offer
// node-less PathAgg / PathDistinct candidates and pass the node their sort
// runs over (M0146-0177). nil skips the Incremental Sort arm.
func addOrderedPaths(ordered *RelOptInfo, input *Path, statsNode Node, sortPathkeys []PathKey, cp costParams, limitTuples float64) {
	if pathTraceEnabled {
		contained, nCommon := pathkeysCountContainedIn(input.Pathkeys, sortPathkeys)
		traceOrderedSeedCandidate(input.Kind, len(input.Pathkeys), contained, nCommon, input.Cost.Total)
		if input.Kind == PathAgg {
			// M0141-S2b-6-resume: the strategy/rows label the generic seed
			// line above does not carry, so a Hashed candidate's pre-stack
			// cost and a Sorted candidate's own (input-sort-inclusive)
			// cost can be told apart on sight.
			traceOrderedGroupingCandidate(input.AggStrategy, input.Rows)
		}
	}
	classes := ordered.SearchCandidateClasses
	if contained, _ := classes.countContainedIn(input.Pathkeys, sortPathkeys); contained {
		addPath(ordered, input, upperOrderedInputProducer)
		return
	}
	// M0146-0005bp: create_ordered_paths sorts the cheapest input with an
	// Incremental Sort when its pathkeys already deliver a leading prefix of
	// the ORDER BY and enable_incremental_sort is on, and with a full Sort
	// otherwise — never both (planner.c: "We'll just do a sort if there are
	// no presorted keys and an incremental sort when there are presorted
	// keys"). TPC-DS Q3's ORDER BY d_year, sum DESC, brand_id over a
	// GroupAggregate grouped by d_year first. The grouping election's
	// candidates are node-less PathAggs; gating this arm on input.node left
	// them with the full Sort only, which TPC-DS Q60 elected where PG builds
	// the Incremental Sort (M0146-0177).
	if _, presorted := classes.countContainedIn(input.Pathkeys, sortPathkeys); presorted > 0 &&
		cp.enableIncrementalSort && statsNode != nil {
		addPath(ordered, incrementalSortPathOver(ordered, input, statsNode, sortPathkeys, presorted, cp, limitTuples),
			upperOrderedIncrementalSortProducer)
	} else {
		sorted := sortPathForBounded(input, sortPathkeys, cp, limitTuples)
		if pathTraceEnabled && input.Kind == PathAgg {
			traceOrderedSortedCandidate(input.AggStrategy, input.Rows, sorted.Cost.Startup, sorted.Cost.Total)
		}
		addPath(ordered, sorted, upperOrderedSortProducer)
	}

	// M0146-0027: the `is_sorted` arm of upstream's `foreach(lc,
	// input_rel->pathlist)` (planner.c:5342-5345) — every OTHER searched
	// candidate whose validated ordering claim already contains
	// sortPathkeys is offered AS-IS, no re-sort. The search crowns only
	// cheapest-total, so without this scan an ordering-carrying runner-up —
	// a nested loop over an ordered outer, a Gather Merge — is invisible to
	// the ordered rel even though PG's loop sees it (TPC-DS Q17's
	// pathkeys-3 `nestloop.index` loses the rel's total-cost contest by
	// 0.04 and is the plan PG elects). The sort-wrapping arms need nothing
	// new: upstream sorts only the cheapest input path (the seed above is
	// its stand-in) and incrementally sorts presorted ones
	// (`addIncrementalSortPaths` below already walks this same candidate
	// list when the IS flag is on).
	// Each offered path is rebuilt through the searched boundary
	// (`searchedCandidateInput` — declines any shape the seam cannot
	// reproduce in this input's published row), the same replay the
	// cheapest-total seed went through; a raw searched path offered here
	// would lower in the search's inner coordinate order, not the row the
	// boundary committed.
	if input != nil && input.node != nil {
		for i, cand := range ordered.SearchCandidates {
			if cand == nil || i >= len(ordered.SearchCandidateKeys) {
				continue
			}
			if contained, _ := classes.countContainedIn(ordered.SearchCandidateKeys[i], sortPathkeys); !contained {
				continue
			}
			cNode := searchedCandidateInput(input.node, cand)
			if cNode == nil {
				continue
			}
			cs := newPrebuiltPath(ordered, cNode)
			cs.Rows = cand.Rows
			cs.Cost = cand.Cost
			cs.DisabledNodes, cs.disabledBelow = cand.DisabledNodes, true
			// The keys PG compares are those of the query: one of the path
			// may name another member of the same equivalence class.
			cs.Pathkeys = append(append([]PathKey(nil), sortPathkeys...), ordered.SearchCandidateKeys[i][len(sortPathkeys):]...)
			addPath(ordered, cs, upperOrderedCandidateProducer)
		}
	}

	// M0141-S2b-2c / S7: the third arm — every OTHER surviving search
	// candidate that already satisfies a genuine partial prefix of
	// sortPathkeys gets an Incremental Sort offer too, not just the seed's
	// full Sort above. Gated off by default; see incrementalsortpaths.go.
	addIncrementalSortPaths(ordered, input, sortPathkeys, cp, limitTuples)
}
