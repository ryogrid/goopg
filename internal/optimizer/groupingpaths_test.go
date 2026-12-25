package optimizer

// C-15 (P4-06) — the GROUP_AGG upper rel's `cost_agg` port and producer.
// What is pinned: the three arms' exact terms (trans/final/grouping/output),
// the sorted-vs-hashed startup-only difference, the spill accrue directions
// (writes → startup+total, reads → total-only) with the unknown-width
// suppression, the producer's offering (hashed disabled-not-skipped under
// enable_hashagg=off, GUC-on PK-FD stays hash), the single-candidate-per-
// shape invariant, the nil-aggregate error, and the C-10c Sort arm one node
// up. Migrated rule-shape tests live on in their own files, unchanged.

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor/hashsize"
)

// TestCostAggArmsExactTerms pins cost_agg term for term: trans per input
// tuple per agg, grouping comparisons per input tuple per group col, final
// per group, emit per group; sorted streams (startup = input startup),
// hashed blocks (startup = input total).
func TestCostAggArmsExactTerms(t *testing.T) {
	cp := defaultCostParams()
	const (
		rows   = 100000.0
		inStart = 500.0
		inTotal = 1500.0
		ncols   = 2
		groups  = 1000.0
		naggs   = 2
	)
	trans := cp.cpuOperatorCost * naggs * rows
	cmp := cp.cpuOperatorCost * ncols * rows
	fin := cp.cpuOperatorCost * naggs * groups
	emit := cp.cpuTupleCost * groups

	sorted := costAgg(cp, AggStrategySorted, rows, inStart, inTotal, ncols, groups, naggs, 8)
	if !approx(sorted.Startup, inStart) {
		t.Fatalf("sorted startup = %v, want input startup %v (streams)", sorted.Startup, inStart)
	}
	if want := inTotal + trans + cmp + fin + emit; !approx(sorted.Total, want) {
		t.Fatalf("sorted total = %v, want %v", sorted.Total, want)
	}

	hashed := costAgg(cp, AggStrategyHashed, rows, inStart, inTotal, ncols, groups, naggs, 8)
	if want := inTotal + trans + cmp; !approx(hashed.Startup, want) {
		t.Fatalf("hashed startup = %v, want %v (blocking)", hashed.Startup, want)
	}
	if want := hashed.Startup + fin + emit; !approx(hashed.Total, want) {
		t.Fatalf("hashed total = %v, want %v", hashed.Total, want)
	}
}

// TestCostAggSortedHashedShareTotalCpu pins costsize.c:2720-2732: with the
// same terms both arms cost the same total CPU — sorted wins on startup
// alone, i.e. iff the input is already ordered. A test that only asserts
// "sorted startup < hashed startup" would pass with a broken total too.
func TestCostAggSortedHashedShareTotalCpu(t *testing.T) {
	cp := defaultCostParams()
	sorted := costAgg(cp, AggStrategySorted, 50000, 200, 800, 3, 500, 1, 8)
	hashed := costAgg(cp, AggStrategyHashed, 50000, 200, 800, 3, 500, 1, 8)
	if sorted.Total != hashed.Total {
		t.Fatalf("sorted total %v != hashed total %v: the arms must share total CPU exactly (roundoff breaks the startup-only rule)", sorted.Total, hashed.Total)
	}
	if !(sorted.Startup < hashed.Startup) {
		t.Fatalf("sorted startup %v not below hashed %v", sorted.Startup, hashed.Startup)
	}
}

// TestCostAggHashedFixedWidthChargesSpill pins that a known input width
// (M0141-S2a-fix2r's guard widening) prices a spill once the groups overflow
// hash memory. The footprint is PG's `hash_agg_entry_size` on the input's
// PG width (M0141-S2a-fix2r-a), not goopg's executor row size.
// `aggregateOp` still aggregates in memory with no spill path — the charge
// prices "this hash table does not fit", not goopg I/O that happens (see the
// arm's own comment in cost_funcs.go). The sibling
// `TestCostAggHashedUnknownWidthNeverChargesSpill` below pins the opt-out
// that survives for callers with no width.
func TestCostAggHashedFixedWidthChargesSpill(t *testing.T) {
	cp := defaultCostParams()
	const ncols, width = 16, 64
	// Group footprint 4x over budget.
	groups := math.Ceil(4.0 * float64(cp.workMem) / hashAggEntrySize(1, width, 0))
	rows := groups * 10
	got := costAgg(cp, AggStrategyHashed, rows, 100, 500, ncols, groups, 1, width)
	trans := cp.cpuOperatorCost * rows
	cmp := cp.cpuOperatorCost * ncols * rows
	fin := cp.cpuOperatorCost * groups
	emit := cp.cpuTupleCost * groups
	inMemoryStartup := 500 + trans + cmp
	inMemoryTotal := inMemoryStartup + fin + emit
	if !(got.Startup > inMemoryStartup) {
		t.Fatalf("startup = %v, want strictly above in-memory %v (spill charge missing)", got.Startup, inMemoryStartup)
	}
	if !(got.Total > inMemoryTotal) {
		t.Fatalf("total = %v, want strictly above in-memory %v (spill charge missing)", got.Total, inMemoryTotal)
	}
}

// TestCostAggHashedSpillsOnPGWidthNotExecutorWidth pins M0141-S2a-fix2r-a on
// TPC-DS Q4's `year_total` store arm at SF1: 2.6M groups of a 213-byte input
// fit PG's 1 GB hash_mem (512MB work_mem x hash_mem_multiplier 2), so PG
// prices no spill. goopg's executor footprint for the same 12 columns
// (`hashsize.EntryBytes`, ~5x larger) would overflow it; the arm must not
// read that.
func TestCostAggHashedSpillsOnPGWidthNotExecutorWidth(t *testing.T) {
	cp := defaultCostParams()
	cp.workMem = 1 << 30
	const (
		rows   = 2624572.0
		groups = 2624572.0
		ncols  = 8
		width  = 213
	)
	if hashsize.EntryBytes(12, 200)*groups <= float64(cp.workMem) {
		t.Fatalf("fixture: the executor footprint must overflow hash_mem")
	}
	got := costAgg(cp, AggStrategyHashed, rows, 0, 1000, ncols, groups, 1, width)
	blind := costAgg(cp, AggStrategyHashed, rows, 0, 1000, ncols, groups, 1, 0)
	if got != blind {
		t.Fatalf("a hash table that fits in PG's width was charged a spill: %+v vs %+v", got, blind)
	}
}

// TestCostAggHashedUnknownWidthNeverChargesSpill pins the ONE surviving
// opt-out from M0141-S2a-fix2r's guard widening: with no width estimate
// (`addDistinctPaths`'s call shape — DISTINCT has no per-column width wired
// to this call), there is no PG-faithful width to
// substitute, so the arm must decline exactly as before, however far the
// group count overflows memory.
func TestCostAggHashedUnknownWidthNeverChargesSpill(t *testing.T) {
	cp := defaultCostParams()
	const groups = 200_000_000.0 // vastly overflows any work_mem, if the arm looked.
	rows := groups * 10
	got := costAgg(cp, AggStrategyHashed, rows, 100, 500, 1, groups, 1, 0)
	trans := cp.cpuOperatorCost * rows
	cmp := cp.cpuOperatorCost * 1 * rows
	fin := cp.cpuOperatorCost * groups
	emit := cp.cpuTupleCost * groups
	if want := 500 + trans + cmp; !approx(got.Startup, want) {
		t.Fatalf("startup = %v, want in-memory %v (no spill charge)", got.Startup, want)
	}
	if want := got.Startup + fin + emit; !approx(got.Total, want) {
		t.Fatalf("total = %v, want %v", got.Total, want)
	}
}

// groupingTestAgg builds a minimal grouped Aggregate over a priced child
// for direct producer drives: one int4 group col, one bare aggregate.
func groupingTestAgg(child Node) *Aggregate {
	return &Aggregate{
		GroupExprs: []Expr{&ColumnRef{Index: 0, Name: "g", Type: catalog.Type{Name: "int4"}}},
		Aggs:       []AggregateCall{{Name: "sum", Arg: &ColumnRef{Index: 1, Name: "v", Type: catalog.Type{Name: "int4"}}}},
		Child:      child,
		Mode:       AggModeSimple,
		Strategy:   AggStrategyHashed,
	}
}

// groupingTestSeed wraps child in a sized GROUP_AGG input seed the way
// createGroupingPaths does (input rows + legacy cost, not grouped rows).
func groupingTestSeed(t *testing.T, agg *Aggregate) (*RelOptInfo, *Path) {
	t.Helper()
	u := newUpperRels()
	grouped := fetchUpperRel(u, UpperGroupAgg, 0, 0)
	sizeGroupingRelFromAgg(grouped, agg)
	seed := newPrebuiltPath(grouped, agg.Child)
	seed.Rows = float64(EstimateRows(agg.Child))
	seed.Cost = Cost{Total: 100}
	return grouped, seed
}

// TestAddGroupingPathsSingleCandidatePerShape pins the §5 negative: never two
// candidates of a kind, on a plain grouped aggregate with the GUC on. Under
// PG's COSTS_EQUAL semantics (M0141-S2b-13) a fuzzily-tied hashed candidate
// is REJECTED at the grouped rel — the keyful sorted path dominates the
// keyless one (pathnode.c:532-540) — so the surviving set is the single
// sorted candidate, not one of each. The per-kind invariant still holds.
func TestAddGroupingPathsSingleCandidatePerShape(t *testing.T) {
	cp := defaultCostParams()
	agg := groupingTestAgg(upperOrderedInput(1000))
	grouped, seed := groupingTestSeed(t, agg)
	addGroupingPaths(grouped, seed, agg, agg.Child, nil, cp, DefaultPlannerSettings())
	seen := map[AggStrategy]int{}
	for _, p := range grouped.Pathlist {
		if p.Kind != PathAgg {
			t.Fatalf("path kind %d, want PathAgg", p.Kind)
		}
		seen[p.AggStrategy]++
	}
	if seen[AggStrategyHashed] > 1 || seen[AggStrategySorted] > 1 {
		t.Fatalf("duplicate candidate of a kind: %v", seen)
	}
	// The fixture's pair is fuzzily tied: PG's pathkeys dominance rejects
	// the keyless hashed candidate, leaving the sorted one.
	if len(grouped.Pathlist) != 1 || seen[AggStrategySorted] != 1 {
		t.Fatalf("pathlist = %d paths %v; want the lone sorted candidate (PG rejects tied hashed)", len(grouped.Pathlist), seen)
	}
}

// TestCreateGroupingPathsOffersHashedDisabled pins the enable_hashagg=off
// migration: the hashed path is offered with disabled=1 (B-17a preference,
// never skip) and the winner is the sorted Sort+GroupAggregate — the old
// forced shape, now with a real cost_agg price.
func TestCreateGroupingPathsOffersHashedDisabled(t *testing.T) {
	lines := captureTrace(t, func() {
		cat := presortedAggCatalog(t)
		stmt := parseOne(t, "select sum(unique1) from tenk1 group by ten")
		if _, err := PlanWithSettings(stmt, cat, hashAggSettings(false)); err != nil {
			t.Fatal(err)
		}
	})
	var hashed, sorted string
	for _, l := range lines {
		switch {
		case strings.Contains(l, "producer="+groupAggHashedProducer):
			hashed = l
		case strings.Contains(l, "producer="+groupAggSortedProducer):
			sorted = l
		}
	}
	if hashed == "" {
		t.Fatalf("no %s line: the hashed arm was skipped instead of disabled", groupAggHashedProducer)
	}
	if !strings.Contains(hashed, "disabled=1 ") {
		t.Fatalf("hashed line = %q, want disabled=1", hashed)
	}
	if sorted == "" {
		t.Fatalf("no %s line: the sorted winner was never offered", groupAggSortedProducer)
	}
}

// TestCreateGroupingPathsGucOnPkFdStaysHash is the §3.2 gate item: with
// enable_hashagg ON and group keys matching a btree leading prefix, the
// price competition must still pick the hash — the deleted proxy gate may
// not smuggle an uncalibrated index win into GUC-on plans. If this fails,
// the matcher stays GUC-gated and the failure is a B-15 witness.
func TestCreateGroupingPathsGucOnPkFdStaysHash(t *testing.T) {
	cat, _, _ := btgIndexOrderCatalog(t)
	stmt := parseOne(t, "select count(*) from btg group by y, x")
	node, err := PlanWithSettings(stmt, cat, hashAggSettings(true))
	if err != nil {
		t.Fatal(err)
	}
	a := indexOrderAggPlan(t, node)
	if a.Strategy != AggStrategyHashed {
		t.Fatalf("Strategy = %d, want AggStrategyHashed (GUC-on PK-prefix must stay hash)", a.Strategy)
	}
	if _, ok := a.Child.(*Sort); ok {
		t.Fatalf("GUC-on PK-prefix gained a Sort child: the index variant stole a hash plan")
	}
}

// TestIndexOrderedGroupingPricedFromSearchRelJointree pins M0145-0030 fix 2
// on the jointree arm, whose one-rel search prices the base rel's seq path
// at 1.01 and its full ordered index path at 16.14. The index-driven sorted
// variant used to be priced from its rule-era display cost (0.01) and
// out-bid the hash; priced from the search rel's own index path, hashed
// wins, as PG 18.3 elects HashAggregate over Seq Scan on this shape.
func TestIndexOrderedGroupingPricedFromSearchRelJointree(t *testing.T) {
	cat, _, _ := btgIndexOrderCatalog(t)
	stmt := parseOne(t, "select count(*) from btg group by y, x")
	node, err := PlanWithSettings(stmt, cat, hashAggSettings(true))
	if err != nil {
		t.Fatal(err)
	}
	if a := indexOrderAggPlan(t, node); a.Strategy != AggStrategyHashed {
		t.Fatalf("Strategy = %d, want AggStrategyHashed (the index variant must be priced from the search rel's index path)", a.Strategy)
	}
}

// TestGroupingPathsC10cReassert is C-10c's per-item re-assert for C-15
// (DESIGN §7): the Sort the GROUP_AGG rel emits sits below the Aggregate
// exactly where the rules' Sorts sat, so
// pushSingleSideQualsIntoInnerJoinInputs' *Sort arm still descends through
// it. Mirrors the C-12 ORDERED test one node up. Driven with
// enable_hashagg=off so the SORTED candidate actually wins (with the GUC
// on, hashed is strictly cheaper than sorted-plus-Sort and the *Sort arm
// under test would never be exercised — the vacuous-pass trap).
func TestGroupingPathsC10cReassert(t *testing.T) {
	left := srcScan("c", srcCol("id", 1), srcCol("name", 1))
	right := srcScan("o", srcCol("cust", 2), srcCol("amount", 2))
	j := srcJoin(JoinTypeLeft, left, right)
	resid := &Filter{Child: j, Predicate: srcGt(0, "id", 1, 7)}
	agg := &Aggregate{
		GroupExprs: []Expr{&ColumnRef{Index: 1, Name: "name", Type: catalog.Type{Name: "int4"}, SourceTableIdx: 1}},
		Aggs:       []AggregateCall{{Name: "sum", Arg: &ColumnRef{Index: 3, Name: "amount", Type: catalog.Type{Name: "int4"}}}},
		Child:      resid,
		Mode:       AggModeSimple,
		Strategy:   AggStrategyHashed,
	}
	u := newUpperRels()
	// Force the sorted candidate to win (hashed disabled): the Sort arm
	// below is what this test re-asserts.
	got, err := createGroupingPaths(u, agg, nil, nil, hashAggSettings(false), 0)
	if err != nil {
		t.Fatal(err)
	}
	root, ok := got.(*Aggregate)
	if !ok {
		t.Fatalf("producer returned %T, want *Aggregate", got)
	}
	if _, isSort := root.Child.(*Sort); !isSort {
		t.Fatalf("Aggregate.Child is %T, want *Sort (sorted must win GUC-off)", root.Child)
	}
	moved := pushSingleSideQualsIntoInnerJoinInputs(root)
	rj, ok := moved.(*Aggregate)
	if !ok {
		t.Fatalf("pass returned %T, want the *Aggregate root back", moved)
	}
	// The Sort stays (it is the aggregate's input); the residual Filter
	// passes THROUGH it to the Join below.
	srt, ok := rj.Child.(*Sort)
	if !ok {
		t.Fatalf("Aggregate.Child is %T, want the *Sort input", rj.Child)
	}
	nj, ok := srt.Child.(*Join)
	if !ok {
		t.Fatalf("Sort.Child is %T, want the *Join (residual spliced through the Sort arm)", srt.Child)
	}
	if _, placed := nj.Left.(*Filter); !placed {
		t.Errorf("Join.Left is %T, want the placed *Filter on the preserved input", nj.Left)
	}
	if _, planted := nj.Right.(*Filter); planted {
		t.Errorf("a Filter reached the NULLABLE input for a preserved-side qual")
	}
}

// hashedProducerTotal runs createGroupingPaths over agg and returns the
// hashed arm's traced total — the priced input the candidate was costed
// against, read off the provenance channel rather than the plan (the plan
// carries no cost stamp).
func hashedProducerTotal(t *testing.T, agg *Aggregate) float64 {
	t.Helper()
	var total float64
	found := false
	lines := captureTrace(t, func() {
		if _, err := createGroupingPaths(nil, agg, nil, nil, DefaultPlannerSettings(), 0); err != nil {
			t.Fatal(err)
		}
	})
	for _, l := range lines {
		if !strings.Contains(l, "producer="+groupAggHashedProducer) {
			continue
		}
		for _, kv := range strings.Fields(l) {
			if v, ok := strings.CutPrefix(kv, "total="); ok {
				fmt.Sscanf(v, "%f", &total)
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no %s line: the hashed arm was never offered", groupAggHashedProducer)
	}
	return total
}

// TestCreateGroupingPathsSizesSeedFromSearchRel pins the R54 re-land's
// direction (REDESIGN.md rev 2 §1(i)): over a row-preserved searched child
// the seed prices search-rel rows, and over the identical unmarked child it
// prices the legacy estimate — so the searched hashed total is strictly
// greater. Ordering, not exactness: the assertion is the existence-before-
// verdict direction (the fail-closed assignment fires), never a figure that
// would calcify today's cost constants into the test.
func TestCreateGroupingPathsSizesSeedFromSearchRel(t *testing.T) {
	rel := fetchUpperRel(newUpperRels(), UpperGroupAgg, 0, 0)
	rel.Rows = 1834

	scan := &SeqScan{schema: cpjSchema("a", 2)}
	markSearchedTree(scan)
	scan.setSearchRel(rel)
	searched := hashedProducerTotal(t, groupingTestAgg(&Sort{Child: &Project{Child: scan}}))

	legacy := hashedProducerTotal(t, groupingTestAgg(
		&Sort{Child: &Project{Child: &SeqScan{schema: cpjSchema("a", 2)}}}))

	if !(searched > legacy) {
		t.Fatalf("searched hashed total %v not above legacy %v: the seed is not sized from the search rel", searched, legacy)
	}
}

// TestCreateGroupingPathsNilAgg pins the defensive error: nil spec errors,
// never a nil node.
func TestCreateGroupingPathsNilAgg(t *testing.T) {
	if _, err := createGroupingPaths(nil, nil, nil, nil, DefaultPlannerSettings(), 0); err == nil {
		t.Fatalf("nil aggregate: want an error, got nil")
	}
}

// TestCreateGroupingPathsPlainArmDoesNotCountEnableHashAgg is B-17b's
// second pin, and it pins a NON-count.
//
// `cost_agg` (costsize.c:2682) increments `disabled_nodes` for `AGG_HASHED`
// and `AGG_MIXED` only; its `AGG_PLAIN` branch (costsize.c:43-53 of the
// function) never touches the counter. goopg's ungrouped candidate is PRICED
// through the hashed arm at 0 group columns and 1 group — term-for-term PG's
// PLAIN arm — so the strategy constant on that path reads
// `AggStrategyHashed`, and stamping `DisabledNodes` from it would be the
// natural mistake. It would also be a silent one: an ungrouped aggregate has
// exactly one candidate, so a spurious disabled node changes no winner and no
// row count, and would only surface as `Disabled: true` on an EXPLAIN line
// PostgreSQL does not mark.
func TestCreateGroupingPathsPlainArmDoesNotCountEnableHashAgg(t *testing.T) {
	lines := captureTrace(t, func() {
		cat := presortedAggCatalog(t)
		stmt := parseOne(t, "select sum(unique1) from tenk1")
		if _, err := PlanWithSettings(stmt, cat, hashAggSettings(false)); err != nil {
			t.Fatal(err)
		}
	})
	var plain string
	for _, l := range lines {
		if strings.Contains(l, "producer="+groupAggPlainProducer) {
			plain = l
		}
	}
	if plain == "" {
		t.Fatalf("no %s line: the ungrouped candidate was not offered", groupAggPlainProducer)
	}
	if !strings.Contains(plain, "disabled=0 ") {
		t.Fatalf("plain line = %q, want disabled=0: cost_agg counts enable_hashagg for "+
			"AGG_HASHED/AGG_MIXED only, never for AGG_PLAIN", plain)
	}
}

// TestCreateGroupingPathsGroupingSetsCountEnableHashAgg is B-17b's
// AGG_MIXED pin, expressed in the only strategy goopg has for the shape.
//
// PG splits a grouping-sets aggregate into AGG_HASHED (every set hashable) and
// AGG_MIXED (some sets sorted, some hashed), and `cost_agg` counts
// `!enable_hashagg` for BOTH. goopg has no AGG_MIXED: `groupingsets.go` runs
// every set through one hash table per set, so the shape is always the hashed
// arm — which means the MIXED half of B-17b is satisfied by proof rather than
// by a second setter, and this test is what makes that proof falsifiable. If a
// sorted grouping-sets strategy is ever added it will need its own count, and
// this test's comment is where to look.
//
// Note the winner is UNAFFECTED: grouping sets have no sorted candidate at all
// (the executor cannot run them sorted), so the disabled node only propagates
// upward — which is exactly PG's behaviour when the only path is disabled.
func TestCreateGroupingPathsGroupingSetsCountEnableHashAgg(t *testing.T) {
	lines := captureTrace(t, func() {
		cat := presortedAggCatalog(t)
		stmt := parseOne(t, "select ten, sum(unique1) from tenk1 group by grouping sets ((ten), ())")
		if _, err := PlanWithSettings(stmt, cat, hashAggSettings(false)); err != nil {
			t.Fatal(err)
		}
	})
	var hashed string
	for _, l := range lines {
		if strings.Contains(l, "producer="+groupAggHashedProducer) {
			hashed = l
		}
	}
	if hashed == "" {
		t.Fatalf("no %s line for a grouping-sets aggregate: %q", groupAggHashedProducer, lines)
	}
	if !strings.Contains(hashed, "disabled=1 ") {
		t.Fatalf("grouping-sets line = %q, want disabled=1: PG's cost_agg counts "+
			"enable_hashagg for AGG_MIXED as well as AGG_HASHED", hashed)
	}
}

// TestAddGroupingPathsPlainPresortedInputTakesNoSort pins M0146-0142's
// grouping half: add_paths_to_grouping_rel runs make_ordered_path for an
// AGG_PLAIN aggregate with ordered aggregates as it does for AGG_SORTED, so
// an input already ordered on the presorted-aggregate keys feeds the
// Aggregate directly. TPC-DS Q95's count(DISTINCT ws_order_number) over a
// Gather Merge sorted on it carried a second, redundant Sort before this.
func TestAddGroupingPathsPlainPresortedInputTakesNoSort(t *testing.T) {
	k := func() *ColumnRef { return &ColumnRef{Index: 0, Name: "k", Type: catalog.Type{Name: "int4"}} }
	plainDistinct := func(child Node) *Aggregate {
		return &Aggregate{
			Aggs:     []AggregateCall{{Name: "count", Arg: k(), Distinct: true}},
			Child:    child,
			Mode:     AggModeSimple,
			Strategy: AggStrategyHashed,
		}
	}
	inputKind := func(child Node) PathKind {
		agg := plainDistinct(child)
		grouped, seed := groupingTestSeed(t, agg)
		addGroupingPaths(grouped, seed, agg, agg.Child, nil, defaultCostParams(), DefaultPlannerSettings())
		if len(grouped.Pathlist) != 1 || len(grouped.Pathlist[0].Children) != 1 {
			t.Fatalf("pathlist = %d paths, want one plain aggregate over one input", len(grouped.Pathlist))
		}
		return grouped.Pathlist[0].Children[0].Kind
	}
	if got := inputKind(upperOrderedInput(1000)); got != PathSort {
		t.Errorf("unordered input: aggregate input kind = %v, want a Sort (PathSort)", got)
	}
	sorted := &Sort{Child: upperOrderedInput(1000), Keys: []SortKey{{Expr: k()}}}
	if got := inputKind(sorted); got == PathSort {
		t.Errorf("input already sorted on k: aggregate input kind = PathSort, want the input itself")
	}
}
