package optimizer

import (
	"math"
	"strconv"
	"testing"

	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/executor/hashsize"
)

// Phase C3.1 — per-node cost functions, checked against hand-computed oracle
// values. Pure functions; no plan changes.

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestGetParallelDivisor(t *testing.T) {
	cases := []struct {
		workers int
		leader  bool
		want    float64
	}{
		{1, true, 1.7}, {2, true, 2.4}, {3, true, 3.1}, {4, true, 4.0},
		{5, true, 5.0}, // leader contribution 1-1.5 < 0, so just workers
		{2, false, 2.0},
	}
	for _, c := range cases {
		if got := getParallelDivisor(c.workers, c.leader); !approx(got, c.want) {
			t.Errorf("getParallelDivisor(%d, leader=%v) = %v, want %v", c.workers, c.leader, got, c.want)
		}
	}
}

func TestCostSeqscan_HandComputed(t *testing.T) {
	cp := defaultCostParams()
	// 1000 pages, 100000 tuples, 1 qual op:
	// run = 1.0*1000 + (0.01 + 0.0025*1)*100000 = 1000 + 0.0125*100000 = 1000 + 1250 = 2250
	got := costSeqscan(cp, 1000, 100000, 1)
	if !approx(got.Total, 2250) || got.Startup != 0 {
		t.Fatalf("costSeqscan = %+v, want {0, 2250}", got)
	}
}

func TestCostSortRun_StartupHeavy(t *testing.T) {
	cp := defaultCostParams()
	// `cost_tuplesort` clamps `tuples` to 2 rather than returning zero
	// ("mustn't do log(0)"), so a degenerate input still costs something.
	if tiny := costSortRun(cp, 1, 0, 0, -1); !(tiny.Total > 0) {
		t.Fatalf("a 1-row sort must be clamped to PG's 2-tuple floor, got %+v", tiny)
	}
	c := costSortRun(cp, 1000, 0, 0, -1)
	// startup = 2*0.0025 * 1000 * log2(1000)
	wantStartup := 2 * 0.0025 * 1000 * math.Log2(1000)
	if !approx(c.Startup, wantStartup) {
		t.Fatalf("costSortRun startup = %v, want %v", c.Startup, wantStartup)
	}
	if c.Total <= c.Startup {
		t.Fatalf("sort total must exceed startup by the per-row emit")
	}
}

func TestGatherCost_AddsSetupAndTransfer(t *testing.T) {
	cp := defaultCostParams()
	sub := Cost{Startup: 10, Total: 100}
	g := gatherCost(cp, sub, 5000)
	// startup += 1000; total += 1000 + 0.1*5000 = 1000 + 500
	if !approx(g.Startup, 1010) {
		t.Fatalf("gather startup = %v, want 1010", g.Startup)
	}
	if !approx(g.Total, 100+1000+500) {
		t.Fatalf("gather total = %v, want 1600", g.Total)
	}
}

func TestHashJoinCost_BuildIsStartup(t *testing.T) {
	cp := defaultCostParams()
	outer := Cost{Startup: 0, Total: 500}
	inner := Cost{Startup: 0, Total: 50}
	c := hashJoinCost(cp, hashJoinInputs{
		outer: outer, inner: inner,
		outerRows: 10000, innerRows: 1000,
		outputRows:     8000,
		numHashClauses: 1,
		outerCols:      4, innerCols: 4,
		outerAvgVarBytes: 0, innerAvgVarBytes: 0,
	})
	// A 1000-row, 4-column build is 216 kB against the 512 MB default budget,
	// so NBatch is 1 and no spill I/O is charged (M0127-P5.7-a; before it, an
	// unconditional seqPageCost*(1000/100) = 10 was added here).
	// build = (0.0025+0.01)*1000 + 50 = 12.5 + 50 = 62.5
	if !approx(c.Startup, 62.5) {
		t.Fatalf("hashjoin startup = %v, want 62.5 (build is startup, no spill at this size)", c.Startup)
	}
	if c.Total <= c.Startup {
		t.Fatalf("hashjoin total must exceed the build-only startup")
	}
}

// TestHashJoinCost_SpillTermFiresExactlyWhenTheExecutorSpills is the
// sibling-path assertion for M0127-P5.7-a. The batch I/O charge is only honest
// if it appears for precisely the builds `joinOp.buildGeometry` will batch —
// so the test does not hard-code a size threshold, it asks `hashsize.Choose`
// (the executor's own function, with the executor's own arguments) and
// requires the cost to move iff it answered NBatch > 1.
func TestHashJoinCost_SpillTermFiresExactlyWhenTheExecutorSpills(t *testing.T) {
	cp := defaultCostParams()
	const ncols = 8
	var fit, spilled int
	// 8 columns is 8*48+24 = 408 bytes per entry, so the 512 MB default budget
	// holds roughly 1.3 M rows. Straddle it by three orders of magnitude.
	for _, rows := range []float64{1e3, 1e5, 1e6, 2e6, 1e7, 6e7} {
		in := hashJoinInputs{
			outer: Cost{Total: 500}, inner: Cost{Total: 50},
			outerRows: rows * 3, innerRows: rows,
			outputRows:     rows,
			numHashClauses: 1,
			outerCols:      ncols, innerCols: ncols,
			outerAvgVarBytes: 0, innerAvgVarBytes: 0,
		}
		got := hashJoinCost(cp, in)

		// The CPU half, hand-computed — the whole cost when nothing spills.
		// (A "no-spill baseline" cannot be obtained by zeroing the column
		// counts: a zero-column build still allocates a bucket array, and at
		// ten million rows that array alone overflows the budget.)
		wantStartup := (cp.cpuOperatorCost*1+cp.cpuTupleCost)*in.innerRows + in.inner.Total
		wantRun := in.outer.Total + cp.cpuOperatorCost*in.outerRows + cp.cpuTupleCost*in.outputRows

		if hashsize.Choose(rows, ncols, 0, cp.workMem).NBatch > 1 {
			// PG's charge verbatim (costsize.c:4239-4248): the inner is
			// written during the build (startup), then read back while the
			// outer is written and read (run).
			innerPages := spillPages(in.innerRows, ncols, 0)
			outerPages := spillPages(in.outerRows, ncols, 0)
			wantStartup += cp.seqPageCost * innerPages
			wantRun += cp.seqPageCost * (innerPages + 2*outerPages)
			spilled++
		} else {
			fit++
		}

		if !approx(got.Startup, wantStartup) {
			t.Fatalf("rows=%g: startup = %v, want %v", rows, got.Startup, wantStartup)
		}
		if !approx(got.Total, wantStartup+wantRun) {
			t.Fatalf("rows=%g: total = %v, want %v", rows, got.Total, wantStartup+wantRun)
		}
	}
	// The sweep is only a test of the BRANCH if it visits both sides of it.
	if fit == 0 || spilled == 0 {
		t.Fatalf("sweep degenerated: %d sizes fit, %d spilled — it must straddle the budget", fit, spilled)
	}
}

// TestHashJoinCost_SpillDependsOnFitNotOnSize pins the distinction the deleted
// M0126-0013 stand-in could not draw. That term was `seq_page_cost *
// innerRows/100` unconditionally, so it charged in proportion to the build's
// size whether or not the build fit. The real term charges nothing up to the
// budget and a large amount past it, which is what makes it decide a plan.
func TestHashJoinCost_SpillDependsOnFitNotOnSize(t *testing.T) {
	cp := defaultCostParams()
	mk := func(rows float64, ncols int) Cost {
		return hashJoinCost(cp, hashJoinInputs{
			outerRows: rows, innerRows: rows, outputRows: rows,
			numHashClauses: 1,
			outerCols:      ncols, innerCols: ncols,
			outerAvgVarBytes: 0, innerAvgVarBytes: 0,
		})
	}
	// Same row count, different widths: narrow fits, wide does not.
	narrow := mk(2e6, 1)
	wide := mk(2e6, 40)
	if !(wide.Total > narrow.Total*2) {
		t.Fatalf("a build that spills (%v) must cost far more than the same row count that fits (%v)",
			wide.Total, narrow.Total)
	}
	if hashsize.Choose(2e6, 1, 0, cp.workMem).NBatch != 1 {
		t.Fatal("premise broken: the narrow build was expected to fit work_mem")
	}
	if hashsize.Choose(2e6, 40, 0, cp.workMem).NBatch <= 1 {
		t.Fatal("premise broken: the wide build was expected to spill")
	}
}

func TestPGHashTupleSpillCostUsesSeparateGeometryAndPageWidths(t *testing.T) {
	cp := defaultCostParams()
	cp.workMem = 64 << 10
	in := hashJoinInputs{
		outerRows: 110, innerRows: 650, outputRows: 110,
		numHashClauses: 1,
		// Forty Goopg Datums make the executor geometry spill, while the
		// PG width-48 packed geometry is a one-batch fit at this memory.
		outerCols: 40, innerCols: 40,
		outerWidth: 48, innerWidth: 48,
	}
	if got := hashsize.Choose(in.innerRows, in.innerCols, 0, cp.workMem).NBatch; got <= 1 {
		t.Fatalf("fixture must spill in Goopg map geometry, NBatch=%d", got)
	}
	if got, ok := pgHashGeometry(in.innerRows, in.innerWidth, cp.workMem); !ok || got.numBatches != 1 {
		t.Fatalf("fixture must fit PG packed geometry, got=%+v ok=%v", got, ok)
	}
	// The map-geometry price is reachable only through the unknown-width
	// fallback since M0147-0021 promoted the PG currency; map pricing reads
	// column counts, not widths, so zeroing a width yields exactly that price.
	mapIn := in
	mapIn.innerWidth = 0
	mapCost := hashJoinCost(cp, mapIn)
	pgCost := hashJoinCost(cp, in)
	if pgCost.Total >= mapCost.Total || pgCost.Startup >= mapCost.Startup {
		t.Fatalf("PG-fit geometry must suppress map spill: pg=%+v map=%+v", pgCost, mapCost)
	}

	// Now make PG spill and vary only the outer emitted width across a
	// MAXALIGN boundary. Its two outer read/write passes must add two pages.
	in.innerWidth = 100
	in.outerWidth = 48
	narrow := hashJoinCost(cp, in)
	in.outerWidth = 49
	wide := hashJoinCost(cp, in)
	if got, ok := pgHashGeometry(in.innerRows, in.innerWidth, cp.workMem); !ok || got.numBatches <= 1 {
		t.Fatalf("fixture must spill in PG geometry, got=%+v ok=%v", got, ok)
	}
	if got := wide.Total - narrow.Total; !approx(got, 2*cp.seqPageCost) {
		t.Fatalf("outer width must affect exactly its two PG I/O passes: delta=%v want=%v", got, 2*cp.seqPageCost)
	}

	// An unknown PG width fails closed to the map price: the batch I/O is
	// exactly what hashsize.Choose + spillPages charge.
	in.outerWidth = 0
	if g := pgHashTupleSpillGeometryFor(in, cp); g.usePG {
		t.Fatalf("unknown outer width must not use the PG currency: %+v", g)
	}
	sizing := hashsize.Choose(in.innerRows, in.innerCols, in.innerAvgVarBytes, cp.workMem)
	wantStartup, wantRun := 0.0, 0.0
	if sizing.NBatch > 1 {
		innerPages := spillPages(in.innerRows, in.innerCols, in.innerAvgVarBytes)
		outerPages := spillPages(in.outerRows, in.outerCols, in.outerAvgVarBytes)
		wantStartup = cp.seqPageCost * innerPages
		wantRun = cp.seqPageCost * (innerPages + 2*outerPages)
	}
	if gotStartup, gotRun := hashJoinBatchCost(cp, in); gotStartup != wantStartup || gotRun != wantRun {
		t.Fatalf("invalid PG geometry must price map batches: got=(%v,%v) want=(%v,%v)", gotStartup, gotRun, wantStartup, wantRun)
	}
}

// TestCostParamsWorkMemMatchesExecutorFallback is the other half of the
// sibling-path rule: the budget the planner solves the geometry for must be
// the one the executor falls back to when a session sets no work_mem. If these
// two drift, every hash join is priced for a table size the executor will not
// build.
func TestCostParamsWorkMemMatchesExecutorFallback(t *testing.T) {
	// take2 P2-03: the executor's fallback budget is now
	// HashMemLimit(work_mem, hash_mem_multiplier), not EffectiveMemLimit
	// alone — buildGeometry calls the same helper. The sibling-path invariant
	// this test guards is unchanged; only the expression both sides use moved.
	if got, want := defaultCostParams().workMem,
		hashsize.HashMemLimit(0, hashsize.DefaultHashMemMultiplier); got != want {
		t.Fatalf("planner work_mem = %d, executor fallback = %d", got, want)
	}
}

func TestAggCost_Hashed(t *testing.T) {
	cp := defaultCostParams()
	child := Cost{Startup: 0, Total: 100}
	// perInput = 0.0025*2 + 0.0025*1 = 0.0075; startup = 100 + 0.0075*1000 = 107.5
	c := aggCost(cp, child, 1000, 10, 2, 1)
	if !approx(c.Startup, 107.5) {
		t.Fatalf("agg startup = %v, want 107.5", c.Startup)
	}
	// perGroup = 0.0025*2 + 0.01 = 0.015; total = 107.5 + 0.015*10 = 107.65
	if !approx(c.Total, 107.65) {
		t.Fatalf("agg total = %v, want 107.65", c.Total)
	}
}

func TestIndexProbeCost(t *testing.T) {
	cp := defaultCostParams()
	// PG's constants with no goopg calibration: two random pages plus the
	// per-tuple CPU (the x2 multiplier was retired at M0146-0159).
	want := 2*4.0 + 0.005 + 0.01 + 0.0025
	if !approx(indexProbeCost(cp), want) {
		t.Fatalf("indexProbeCost = %v, want %v", indexProbeCost(cp), want)
	}
}

// TestCostParamsMatchConfigDefaults is the drift guard: the PG constants baked
// into defaultCostParams must equal the boot values config/defaults.go registers,
// so the cost model and SHOW cannot silently diverge (memory: GUC defaults must
// match PG).
func TestCostParamsMatchConfigDefaults(t *testing.T) {
	reg := misc.BuildDefaultRegistry()
	cp := defaultCostParams()
	cases := []struct {
		name string
		val  float64
	}{
		{"seq_page_cost", cp.seqPageCost},
		{"random_page_cost", cp.randomPageCost},
		{"cpu_tuple_cost", cp.cpuTupleCost},
		{"cpu_index_tuple_cost", cp.cpuIndexTupleCost},
		{"cpu_operator_cost", cp.cpuOperatorCost},
		{"parallel_setup_cost", cp.parallelSetupCost},
		{"parallel_tuple_cost", cp.parallelTupleCost},
	}
	for _, c := range cases {
		v, ok := reg.Get(c.name)
		if !ok {
			t.Errorf("GUC %q not registered", c.name)
			continue
		}
		boot, err := strconv.ParseFloat(v.BootVal, 64)
		if err != nil {
			t.Errorf("GUC %q BootVal %q not a float: %v", c.name, v.BootVal, err)
			continue
		}
		if !approx(boot, c.val) {
			t.Errorf("GUC %q: costParams has %v but config BootVal is %v — drift", c.name, c.val, boot)
		}
	}
}

// dpEntryOfWidth and the two TestCostJoinCandidate* pins lived here until
// M0127-P6.3 deleted costJoinCandidate with the old subset-bitmask DP it priced
// (08 §4). The property they guarded — the DP's hash cost is exactly
// hashJoinCost, with spill priced by the real batch geometry — is now pinned
// at the cost-function level by the hashsize.Choose tests above.

// TestHashJoinBucketWalkIsCharged pins take2 P2-11's bucket term.
//
// PG charges the comparisons a probe performs walking its bucket
// (final_cost_hashjoin): `hash_qual_cost.per_tuple * outer_rows *
// clamp_row_est(inner_rows * innerbucketsize) * 0.5`. Without it, a hash join
// keyed on a LOW-ndistinct column — long buckets, many comparisons per probe —
// is priced exactly like one on a unique key. That is the degeneracy
// reselectDegenerateHashKeys was written to work around.
func TestHashJoinBucketWalkIsCharged(t *testing.T) {
	cp := defaultCostParams()
	mk := func(bucket float64) Cost {
		return hashJoinCost(cp, hashJoinInputs{
			outerRows: 100000, innerRows: 100000, outputRows: 100000,
			numHashClauses: 1, outerCols: 4, innerCols: 4,
			innerBuckets: fixedBucket(bucket),
		})
	}

	// No statistic: the term is skipped, so the cost is exactly what it was
	// before this change. That is the property that keeps a stats-less plan
	// from moving on a guess.
	none := mk(0)
	// A unique key: one inner row per bucket.
	unique := mk(1.0 / 100000)
	// A key with 10 distinct values: 10,000 rows per bucket.
	skewed := mk(1.0 / 10)

	if unique.Total <= none.Total {
		t.Errorf("a resolved bucket size must add a charge: unique=%v none=%v",
			unique.Total, none.Total)
	}
	if !(skewed.Total > unique.Total) {
		t.Fatalf("a 10-distinct-value key must cost far more to probe than a "+
			"unique one: skewed=%v unique=%v", skewed.Total, unique.Total)
	}
	// The gap is the bucket walk itself: outerRows * bucketTuples * 0.5 extra
	// comparisons, at one cpu_operator_cost each per hash clause.
	wantGap := cp.cpuOperatorCost * 1 * 100000 *
		(clampRowEst(100000*(1.0/10)) - clampRowEst(100000*(1.0/100000))) * 0.5
	if got := skewed.Total - unique.Total; math.Abs(got-wantGap) > 1e-6 {
		t.Errorf("bucket-walk delta = %v, want %v", got, wantGap)
	}
}

// TestCostAggHashSpillInertBelowThreshold (R3, plan-parity-fix-take2) pins the
// load-bearing property of the spill arm: `hash_agg_set_limits` returns early
// when the groups fit in hash memory, which collapses nbatches to 1 and depth
// to 0, so a grouping that fits prices EXACTLY as it did before the arm
// existed. If this ever fails, the arm has started moving plans that have no
// memory problem — the opposite of its purpose.
func TestCostAggHashSpillInertBelowThreshold(t *testing.T) {
	cp := defaultCostParams()
	// 1000 groups of ~100 bytes is ~100KB against a multi-MB work_mem.
	fits := costAgg(cp, AggStrategyHashed, 1e6, 0, 1000, 2, 1000, 1, 100)
	// The same call with no input width must agree: with no width there is
	// nothing to size an entry with, and the arm declines (the
	// `addDistinctPaths` opt-out).
	blind := costAgg(cp, AggStrategyHashed, 1e6, 0, 1000, 2, 1000, 1, 0)
	if !approxCost(fits.Total, blind.Total) || !approxCost(fits.Startup, blind.Startup) {
		t.Fatalf("in-memory grouping was charged for spill: %+v vs unpriced %+v", fits, blind)
	}
}

// TestCostAggHashSpillChargedAboveThreshold pins that the arm does fire, that
// it moves BOTH axes, and that it obeys PG's asymmetry — writes accrue to
// startup and total, reads to total only — so the total must rise strictly
// more than the startup (costsize.c:2836-2839).
func TestCostAggHashSpillChargedAboveThreshold(t *testing.T) {
	cp := defaultCostParams()
	// 200M groups x ~120B/entry vastly exceeds any work_mem: guaranteed spill.
	spilled := costAgg(cp, AggStrategyHashed, 4e8, 0, 1e6, 2, 2e8, 1, 100)
	blind := costAgg(cp, AggStrategyHashed, 4e8, 0, 1e6, 2, 2e8, 1, 0)
	if spilled.Total <= blind.Total {
		t.Fatalf("spilling grouping not charged: %v <= %v", spilled.Total, blind.Total)
	}
	if spilled.Startup <= blind.Startup {
		t.Fatalf("spill writes must accrue to startup too: %v <= %v",
			spilled.Startup, blind.Startup)
	}
	dTotal := spilled.Total - blind.Total
	dStartup := spilled.Startup - blind.Startup
	if dTotal <= dStartup {
		t.Fatalf("reads accrue to total only, so total must move more: "+
			"dTotal=%v dStartup=%v", dTotal, dStartup)
	}
	// The sorted rival must now be able to win a large grouping. Same input,
	// but the sorted arm pays a Sort in its inputTotal — give it a generous
	// one and it should still beat the spilling hash.
	sorted := costAgg(cp, AggStrategySorted, 4e8, 0, 5e6, 2, 2e8, 1, 100)
	if sorted.Total >= spilled.Total {
		t.Fatalf("sorted still cannot win a spilling grouping: sorted=%v hashed=%v",
			sorted.Total, spilled.Total)
	}
}

// TestHashAggEntrySizeAndLimits pins the two transcribed helpers against PG's
// formulas (nodeAgg.c:1701 hash_agg_entry_size, :1809 hash_agg_set_limits,
// :412 hash_choose_num_partitions) on worked values.
func TestHashAggEntrySizeAndLimits(t *testing.T) {
	// TupleHashEntrySize 16 + MAXALIGN(16 + 100) = 120, plus 2 trans * 16
	// = 32 -> 168.
	if got := hashAggEntrySize(2, 100, 0); got != 168 {
		t.Fatalf("hashAggEntrySize(2,100, 0) = %v, want 168", got)
	}
	// MAXALIGN(16 + 101) = 120 as well (117 rounds to 120) -> 136.
	if got := hashAggEntrySize(0, 101, 0); got != 136 {
		t.Fatalf("hashAggEntrySize(0,101, 0) = %v, want 136", got)
	}
	cp := defaultCostParams()
	// Fits: early return hands back the whole budget and no partitions.
	mem, ng, np := hashAggSetLimits(cp, 100, 10)
	if mem != float64(cp.workMem) || np != 0 || ng != float64(cp.workMem)/100 {
		t.Fatalf("fitting case: mem=%v ngroups=%v parts=%v", mem, ng, np)
	}
	// Spills: partitions are a power of two, at least HASHAGG_MIN_PARTITIONS,
	// and the limit is reduced but never below 3/4 of the budget.
	mem, ng, np = hashAggSetLimits(cp, 100, 1e9)
	if np < 4 || np&(np-1) != 0 {
		t.Fatalf("partitions must be a power of two >= 4, got %v", np)
	}
	if mem < float64(cp.workMem)*0.75 || mem > float64(cp.workMem) {
		t.Fatalf("mem limit %v outside [0.75*budget, budget] (%v)", mem, cp.workMem)
	}
	if ng < 1 {
		t.Fatalf("ngroups limit must be at least 1, got %v", ng)
	}
}

// TestCostAggSortedWithoutAggregatesIsCostGroup pins M0146-0023: a sorted
// grouping with no aggregate is priced by PG's cost_group — the input plus
// cpu_operator_cost per grouping column per input tuple, with no per-group
// cpu_tuple_cost that cost_agg's AGG_SORTED arm charges.
func TestCostAggSortedWithoutAggregatesIsCostGroup(t *testing.T) {
	cp := defaultCostParams()
	got := costAgg(cp, AggStrategySorted, 1000, 5, 100, 2, 10, 0, 0)
	want := Cost{Startup: 5, Total: 100 + cp.cpuOperatorCost*2*1000}
	if got != want {
		t.Errorf("no aggregates: got %+v want %+v", got, want)
	}
	withAgg := costAgg(cp, AggStrategySorted, 1000, 5, 100, 2, 10, 1, 0)
	if withAgg.Total <= got.Total {
		t.Errorf("an aggregating sorted path must cost more: %+v vs %+v", withAgg, got)
	}
}
