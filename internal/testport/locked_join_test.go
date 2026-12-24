package testport

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// largeTables starts a server with two tables that are large enough for a parallel scan.
func largeTables(t *testing.T, name string) *sql.DB {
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
	return db
}

// lockedByJoin returns how many rows of the table big a statement locks.
func lockedByJoin(t *testing.T, name string) (locked func(sql string) int) {
	t.Helper()
	db := largeTables(t, name)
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

// TestPort_ChangeByJoinOfLargeTables: the plan of an UPDATE or DELETE is not parallel
// either, and its rows bring their ctid.
func TestPort_ChangeByJoinOfLargeTables(t *testing.T) {
	db := largeTables(t, "changebyjoin")
	for _, c := range []struct {
		sql      string
		parallel bool
	}{
		{"SELECT count(*) FROM big2", true},
		{"SELECT count(*) FROM big2 s JOIN big b USING (a) WHERE s.a <= 5", true},
		{"UPDATE big b SET c = 'y' FROM big2 s WHERE b.a = s.a AND s.a <= 5", false},
		{"UPDATE big SET c = (SELECT max(c) FROM big2) WHERE a < 5", false},
		{"DELETE FROM big b USING big2 s WHERE b.a = s.a AND s.a <= 5", false},
		{"DELETE FROM big WHERE a IN (SELECT a FROM big2 WHERE c = 'z')", false},
		{"MERGE INTO big b USING (SELECT * FROM big2 WHERE a <= 5) s ON b.a = s.a WHEN MATCHED THEN UPDATE SET c = 'y'", false},
		{"INSERT INTO big SELECT s.* FROM big b JOIN big2 s ON b.a = s.a WHERE s.a <= 5", false},
		{"INSERT INTO big VALUES ((SELECT count(*) FROM big2), '')", false},
		{"WITH w AS (INSERT INTO big VALUES (1, '') RETURNING a) SELECT count(*) FROM big2", false},
		{"WITH w AS (SELECT count(*) AS n FROM big2) UPDATE big SET c = 'y' FROM w WHERE a = n", false},
	} {
		rows, err := db.Query("EXPLAIN " + c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		gather := false
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			gather = gather || strings.Contains(line, "Gather")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if gather != c.parallel {
			t.Errorf("the plan is parallel: %v, want %v: %s", gather, c.parallel, c.sql)
		}
	}
	for _, c := range []struct {
		sql  string
		rows int64
	}{
		{"UPDATE big b SET c = 'y' FROM big2 s WHERE b.a = s.a AND s.a <= 5", 5},
		{"DELETE FROM big b USING big2 s WHERE b.a = s.a AND b.a <= 100 AND s.a % 20 = 0", 5},
		{"UPDATE big b SET c = s.c FROM big2 s WHERE b.a = s.a", 11995},
	} {
		r, err := db.Exec(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if n, _ := r.RowsAffected(); n != c.rows {
			t.Errorf("%d rows, want %d: %s", n, c.rows, c.sql)
		}
	}
}
