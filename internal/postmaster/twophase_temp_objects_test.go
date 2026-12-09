package postmaster

// AI-20261209-094030-008: PREPARE TRANSACTION refuses a transaction that
// operated on temporary objects, as xact.c PrepareTransaction does
// (XACT_FLAGS_ACCESSEDTEMPNAMESPACE → ERRCODE_FEATURE_NOT_SUPPORTED, "cannot
// PREPARE a transaction that has operated on temporary objects"), and the
// error rolls the transaction back. goopg prepared such transactions; one
// that had read a temporary table kept holding it, and regress temp.sql's
// later `drop table twophase_tab` waited forever (the nightly's suite-wedge).

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
)

func TestPrepareTransactionRefusesTemporaryObjects(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()

	colonIdx := strings.LastIndex(addr, ":")
	if colonIdx < 0 {
		t.Fatalf("addr: %s", addr)
	}
	host, port := addr[:colonIdx], addr[colonIdx+1:]
	dsn := "host=" + host + " port=" + port + " user=postgres dbname=postgres sslmode=disable"
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	refused := func(name, body, gid string) {
		t.Helper()
		exec("BEGIN")
		exec(body)
		_, err := c.ExecContext(ctx, "PREPARE TRANSACTION '"+gid+"'")
		pe, ok := err.(*pq.Error)
		if !ok || pe.Code != "0A000" || pe.Message != "cannot PREPARE a transaction that has operated on temporary objects" {
			t.Fatalf("%s: PREPARE TRANSACTION: err = %v, want 0A000 cannot PREPARE ... temporary objects", name, err)
		}
		// The error ended the transaction: a new block starts cleanly and the
		// gid was never used.
		exec("BEGIN")
		exec("ROLLBACK")
		if _, err := c.ExecContext(ctx, "ROLLBACK PREPARED '"+gid+"'"); err == nil {
			t.Fatalf("%s: gid %q was prepared despite the error", name, gid)
		}
	}

	exec("CREATE TEMP TABLE twophase_tab (a int)")
	refused("select", "SELECT a FROM twophase_tab", "g_select")
	refused("insert", "INSERT INTO twophase_tab VALUES (1)", "g_insert")
	refused("lock", "LOCK twophase_tab IN ACCESS EXCLUSIVE MODE", "g_lock")
	refused("create in pg_temp", "CREATE VIEW pg_temp.twophase_view AS SELECT 1", "g_view")
	refused("drop", "DROP TABLE twophase_tab", "g_drop")
	// The refused DROP was rolled back, and nothing prepared holds the table:
	// dropping it now completes (this is where regress temp.sql hung).
	exec("DROP TABLE twophase_tab")

	// A transaction that touched no temporary object still prepares.
	exec("CREATE TABLE twophase_plain (a int)")
	t.Cleanup(func() { db.ExecContext(context.Background(), "DROP TABLE IF EXISTS twophase_plain") })
	exec("BEGIN")
	exec("INSERT INTO twophase_plain VALUES (1)")
	exec("PREPARE TRANSACTION 'g_plain'")
	exec("COMMIT PREPARED 'g_plain'")
}
