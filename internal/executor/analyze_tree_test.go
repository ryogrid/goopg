package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/parser"
)

// Autovacuum analyzes an inheritance parent with its children, as analyze_rel
// does.
func TestAnalyzeTreeSampled(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, q := range []string{
		"create table par (x int, y text)",
		"create table kid (z int) inherits (par)",
		"insert into par select i, 'par' from generate_series(1, 100) i",
		"insert into kid select i, 'kid', i from generate_series(1, 300) i",
	} {
		runSQL(t, ctx, q)
	}
	if err := ctx.TxnMgr.Commit(ctx.Tx); err != nil {
		t.Fatal(err)
	}
	par, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: "par"})
	if !ok {
		t.Fatal("no table par")
	}
	kid, _ := ctx.Catalog.LookupTable(parser.ObjectName{Name: "kid"})
	if cols, err := AnalyzeTreeSampled(ctx.Pool, ctx.TxnMgr, ctx.Catalog, kid); cols != nil || err != nil {
		t.Errorf("a table without children: %v, %v", cols, err)
	}
	cols, err := AnalyzeTreeSampled(ctx.Pool, ctx.TxnMgr, ctx.Catalog, par)
	if err != nil || len(cols) != 2 {
		t.Fatalf("got %d columns, %v", len(cols), err)
	}
	if mcv := cols[1].MCV; len(mcv) != 2 || mcv[0].Value != "kid" || mcv[0].Frequency != 0.75 {
		t.Errorf("most common values of y: %v", mcv)
	}
	// VACUUM works on a child: there is no waiting for it.
	release, _ := vacuum.TryLockRelationForVacuum(ctx.Catalog.RelFileNode(kid))
	defer release()
	if cols, err := AnalyzeTreeSampled(ctx.Pool, ctx.TxnMgr, ctx.Catalog, par); cols != nil || err != nil {
		t.Errorf("a busy child: %v, %v", cols, err)
	}
}
