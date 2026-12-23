package initdb

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// statementError runs a statement in a transaction of its own and returns its
// error.
func statementError(t *testing.T, rt *Runtime, sql string) error {
	t.Helper()
	stmts, err := parser.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := optimizer.Plan(stmts[0], rt.Catalog)
	if err != nil {
		return err
	}
	op, err := executor.Build(plan)
	if err != nil {
		return err
	}
	tx, err := rt.TxnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	done := false
	defer func() {
		if !done {
			_ = rt.TxnMgr.Rollback(tx)
		}
	}()
	ctx := executor.NewContext()
	ctx.Pool, ctx.Catalog, ctx.TxnMgr, ctx.Tx = rt.Pool, rt.Catalog, rt.TxnMgr, tx
	if ctx.Snap, err = rt.TxnMgr.SnapshotFor(tx); err != nil {
		t.Fatal(err)
	}
	if err := op.Open(ctx); err != nil {
		return err
	}
	_, err = op.Next()
	op.Close()
	if err != nil && !errors.Is(err, executor.EOF) {
		return err
	}
	done = true
	return rt.TxnMgr.Commit(tx)
}

// An index row with the collation earlier versions wrote for a serial column
// stays marked until REINDEX, also when something else rewrites the row.
func TestSerialIndexRowOfEarlierVersion(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := Init(Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	open := func() *Runtime {
		t.Helper()
		rt, err := Open(OpenOptions{DataDir: dir, PoolSlots: 256})
		if err != nil {
			t.Fatal(err)
		}
		return rt
	}
	index := func(rt *Runtime, name string) *catalog.Index {
		t.Helper()
		idx, ok := rt.Catalog.LookupIndex(parser.ObjectName{Name: name})
		if !ok {
			t.Fatalf("no index %s", name)
		}
		return idx
	}
	rt := open()
	runDDL(t, rt, "CREATE TABLE s (id serial, x int4)")
	runDDL(t, rt, "CREATE UNIQUE INDEX s_old ON s (id)")
	runDDL(t, rt, "CREATE UNIQUE INDEX s_new ON s (id)")
	index(rt, "s_old").OutdatedRow = true
	runDDL(t, rt, "ALTER TABLE s REPLICA IDENTITY USING INDEX s_old") // writes its row
	rt.Close()

	rt = open()
	if idx := index(rt, "s_old"); !idx.OutdatedRow || idx.Order.Wrong() || idx.Invalid {
		t.Errorf("s_old after a restart: outdated %t, misordered %t, invalid %t; want only outdated", idx.OutdatedRow, idx.Order.Wrong(), idx.Invalid)
	}
	if idx := index(rt, "s_new"); idx.OutdatedRow || idx.Order.Wrong() || idx.Invalid {
		t.Errorf("s_new after a restart is marked")
	}
	// Nothing opens an index in the wrong order, and the verdict is not
	// written down: the next start looks again.
	wrong := catalog.NewIndexOrder(func() bool { return false })
	index(rt, "s_old").Order = wrong
	runDDL(t, rt, "ALTER TABLE s REPLICA IDENTITY DEFAULT")
	if err := statementError(t, rt, "INSERT INTO s VALUES (1, 1)"); err == nil || !strings.Contains(err.Error(), "is not in order") {
		t.Errorf("INSERT with an index in the wrong order: %v", err)
	}
	rt.Close()

	rt = open()
	if idx := index(rt, "s_old"); !idx.OutdatedRow || idx.Order.Wrong() || idx.Invalid {
		t.Errorf("s_old after the second restart: outdated %t, misordered %t, invalid %t; want only outdated", idx.OutdatedRow, idx.Order.Wrong(), idx.Invalid)
	}
	index(rt, "s_old").Order = wrong
	for _, sql := range []string{"REINDEX INDEX s_old", "INSERT INTO s VALUES (1, 1)"} {
		if err := statementError(t, rt, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	rt.Close()

	rt = open()
	if idx := index(rt, "s_old"); idx.OutdatedRow || idx.Order.Wrong() || idx.Invalid {
		t.Error("s_old is still marked after REINDEX")
	}
	rt.Close()
}
