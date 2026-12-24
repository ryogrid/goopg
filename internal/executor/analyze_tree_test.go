package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/parser"
)

// Autovacuum analyzes an inheritance parent with its children, as analyze_rel
// does.
func TestAutovacuumAnalyzesTree(t *testing.T) {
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
	w := &AutovacuumWorker{}
	ctx.Tx = transam.Transaction{}
	ctx.Autovacuum = true
	if err := w.analyze(ctx, par); err != nil {
		t.Fatal(err)
	}
	cols := par.Stats.InhColumns
	if par.Stats.RowCount != 100 || len(cols) != 2 {
		t.Fatalf("%d rows, %d columns of the tree", par.Stats.RowCount, len(cols))
	}
	if mcv := cols[1].MCV; len(mcv) != 2 || mcv[0].Value != "kid" || mcv[0].Frequency != 0.75 {
		t.Errorf("most common values of y: %v", mcv)
	}
	// VACUUM works on the table: there is no waiting for it.
	release, _ := vacuum.TryLockRelationForVacuum(ctx.Catalog.RelFileNode(par))
	defer release()
	if err := w.analyze(ctx, par); err != errLockNotAvailable {
		t.Errorf("a busy table: %v", err)
	}
}
