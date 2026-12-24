package testport

import (
	"context"
	"database/sql"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// lockedByJoin starts a server with two tables that are large enough for a parallel
// scan, and returns how many rows of the table big a statement locks.
func lockedByJoin(t *testing.T, name string) (locked func(sql string) int) {
	t.Helper()
	c := newCluster(t, name)
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	if err := c.AppendPostgresqlConf("parallel_setup_cost = 0\nparallel_tuple_cost = 0"); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
	db, err := sql.Open("postgres", buildDSN(t, c))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, s := range []string{
		"CREATE TABLE big (a int, c text)",
		"INSERT INTO big SELECT i, repeat('x', 900) FROM generate_series(1, 12000) i",
		"CREATE TABLE big2 (a int, c text)",
		"INSERT INTO big2 SELECT i, repeat('x', 900) FROM generate_series(1, 15000) i",
		"ANALYZE big", "ANALYZE big2",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return func(stmt string) int {
		t.Helper()
		tx, err := db.BeginTx(context.Background(), &sql.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		free := 0
		if err := db.QueryRow("SELECT count(*) FROM (SELECT 1 FROM big FOR UPDATE SKIP LOCKED) q").Scan(&free); err != nil {
			t.Fatal(err)
		}
		return 12000 - free
	}
}

// TestPort_LockRowsAboveSharedHashBuild: several goroutines read the table that is
// hashed. The rows they gave to the join had no ctid if the statement does not read
// the last column, and the statement returned them without a lock.
func TestPort_LockRowsAboveSharedHashBuild(t *testing.T) {
	locked := lockedByJoin(t, "lockhashbuild")
	if n := locked("SELECT b.a, s.c FROM big2 s JOIN big b ON b.a = s.a FOR UPDATE OF b LIMIT 10"); n != 10 {
		t.Errorf("%d rows are locked, want 10", n)
	}
}

// TestPort_LockRowsIsNotParallel: a Gather below LockRows lost the ctid as well.
func TestPort_LockRowsIsNotParallel(t *testing.T) {
	locked := lockedByJoin(t, "lockparallel")
	for _, s := range []string{
		"SELECT b.a FROM big2 s JOIN big b ON b.a = s.a WHERE s.a <= 5 FOR UPDATE OF b",
		"SELECT * FROM (SELECT b.a FROM big2 s JOIN big b ON b.a = s.a WHERE s.a <= 5 FOR UPDATE OF b) q",
	} {
		if n := locked(s); n != 5 {
			t.Errorf("%d rows are locked, want 5: %s", n, s)
		}
	}
}

// TestPort_LockRowsWithSublinkInJoin: the ctid that FOR UPDATE adds to the rows moves
// their columns; the references of a correlated subquery in a join condition did not
// move with them, and the statement returned one row that is wrong.
func TestPort_LockRowsWithSublinkInJoin(t *testing.T) {
	c := newCluster(t, "locksublink")
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
	db, err := sql.Open("postgres", buildDSN(t, c))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("CREATE TABLE t (a int, b int); INSERT INTO t VALUES (1, 2), (2, 3)"); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := db.QueryRow(`SELECT string_agg(q::text, ' ' ORDER BY q::text) FROM (
		SELECT x.b, y.b AS yb FROM t n, t x JOIN t y ON x.b = (SELECT z.b FROM t z WHERE z.b = y.b)
		WHERE n.b = x.b FOR UPDATE OF n) q`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "(2,2) (3,3)"; got != want {
		t.Errorf("rows %s, want %s", got, want)
	}
}
