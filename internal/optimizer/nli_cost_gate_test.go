package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// D6.3a — the stats-aware NLI semi/anti cost gate and the SubPlan cost
// helper. The table below is the stage's acceptance contract:
//
//   - a Q4-shaped selective outer over a huge indexed inner MUST accept
//     NLI-semi (rejecting it is the 71×-regression class: the hash semi
//     scans and hashes all 6M inner rows);
//   - a Q17/Q20-shaped huge outer MUST keep hash;
//   - semi/anti WITHOUT stats must keep hash (a stats-blind index-probe
//     loop over an unknown inner is exactly how Q4-class regressions
//     happen);
//   - INNER keeps the historical optimistic heuristic bit-for-bit.

// gateFixture builds outer/inner tables with an index on the inner join
// column and the given stats.
func gateFixture(t *testing.T, outerRows, innerRows, innerKeyND int64) (Node, *SeqScan, *catalog.Index) {
	t.Helper()
	c := catalog.NewInMemory()
	outerTbl, err := c.CreateTable(parser.ObjectName{Name: "outer_g"}, []catalog.Column{
		{Name: "o_key", Type: catalog.Type{Name: "int4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	innerTbl, err := c.CreateTable(parser.ObjectName{Name: "inner_g"}, []catalog.Column{
		{Name: "i_key", Type: catalog.Type{Name: "int4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	idx, err := c.CreateIndex(parser.ObjectName{Name: "inner_g_key_idx"}, innerTbl,
		[]string{"i_key"}, false, "btree", false)
	if err != nil {
		t.Fatal(err)
	}
	if outerRows > 0 {
		outerTbl.Stats = &catalog.TableStats{RowCount: outerRows,
			Columns: []catalog.ColumnStats{{NDistinct: outerRows}}}
	}
	if innerRows > 0 {
		innerTbl.Stats = &catalog.TableStats{RowCount: innerRows,
			Columns: []catalog.ColumnStats{{NDistinct: innerKeyND}}}
	}
	outer := &SeqScan{Table: outerTbl, schema: Schema{{Name: "o_key"}}}
	inner := &SeqScan{Table: innerTbl, schema: Schema{{Name: "i_key"}}}
	return outer, inner, idx
}

func TestEstimateSubplanCostPerCall(t *testing.T) {
	outer, inner, idx := gateFixture(t, 1000, 6000000, 1500000)
	_ = outer
	// SeqScan-rooted: full table rows.
	if got := estimateSubplanCostPerCall(inner); got != 6000000 {
		t.Fatalf("seqscan cost = %d, want 6000000", got)
	}
	// Index-probe chain: matchSet (6M/1.5M = 4), through wrappers.
	probe := &IndexScan{Table: inner.Table, Index: idx, schema: inner.schema}
	var n Node = probe
	n = &Filter{Child: n, Predicate: &BooleanConst{Value: true}}
	n = &Aggregate{Child: n}
	if got := estimateSubplanCostPerCall(n); got != 4 {
		t.Fatalf("index-probe chain cost = %d, want 4", got)
	}
	// Unknown stats → 0 (unknown), never "free".
	noStatsOuter, noStatsInner, _ := gateFixture(t, 0, 0, 0)
	_ = noStatsOuter
	if got := estimateSubplanCostPerCall(noStatsInner); got != 0 {
		t.Fatalf("no-stats cost = %d, want 0 (unknown)", got)
	}
}
