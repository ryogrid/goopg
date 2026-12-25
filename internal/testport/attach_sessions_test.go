package testport

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_AttachPartitionSessions: an ATTACH PARTITION that has not committed is
// seen by its own transaction only, a prepared generic plan of another session
// follows it once it has, and one that is undone or cut off by a crash leaves the
// table alone.
func TestPort_AttachPartitionSessions(t *testing.T) {
	ctx := context.Background()
	c := newCluster(t, "attach_sessions")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	connect := func() *sql.Conn {
		t.Helper()
		db, err := sql.Open("postgres", buildDSN(t, c))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	exec := func(conn *sql.Conn, q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// check compares the first column of the rows, joined by spaces.
	check := func(conn *sql.Conn, q, want string) {
		t.Helper()
		rows, err := conn.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		if g := strings.Join(got, " "); rows.Err() != nil || g != want {
			t.Errorf("%s = %q %v, want %q", q, g, rows.Err(), want)
		}
	}
	const (
		all    = "SELECT tableoid::regclass || ':' || id FROM t ORDER BY id"
		attach = "ALTER TABLE t ATTACH PARTITION t2 FOR VALUES IN (2)"
		ins    = "INSERT INTO t VALUES ($1, 2) RETURNING tableoid::regclass"
	)
	a, b := connect(), connect()
	exec(a, `CREATE TABLE t (id int, k int) PARTITION BY LIST (k); CREATE TABLE t1 PARTITION OF t FOR VALUES IN (1);
		CREATE TABLE td PARTITION OF t DEFAULT; CREATE TABLE t2 (id int, k int);
		INSERT INTO t2 VALUES (20, 2); INSERT INTO t VALUES (1, 1)`)
	exec(b, `SET plan_cache_mode = force_generic_plan; PREPARE p AS `+all+`;
		PREPARE i (int) AS `+ins)
	check(b, "EXECUTE p", "t1:1")

	exec(a, "BEGIN; "+attach)
	check(a, all, "t1:1 t2:20")
	check(a, strings.Replace(ins, "$1", "21", 1), "t2")
	const inCatalog = `SELECT concat_ws(' ', (SELECT count(*) FROM pg_inherits WHERE inhrelid = c.oid), relispartition, relpartbound IS NULL)
		FROM pg_class c WHERE oid = 't2'::regclass`
	check(a, inCatalog, "1 t f")
	check(b, inCatalog, "0 f t")
	exec(a, "ROLLBACK")
	check(a, all, "t1:1")
	check(b, "EXECUTE p", "t1:1")
	check(b, "EXECUTE i (22)", "td")
	exec(b, "DELETE FROM t WHERE k = 2")

	exec(a, "BEGIN; SAVEPOINT s; "+attach+"; INSERT INTO t VALUES (23, 2); ROLLBACK TO s")
	check(a, all, "t1:1")
	check(a, strings.Replace(ins, "$1", "24", 1), "td")
	exec(a, "COMMIT")
	check(b, "EXECUTE p", "t1:1 td:24")
	exec(b, "DELETE FROM t WHERE k = 2")

	exec(a, "BEGIN; SAVEPOINT s; "+attach+"; RELEASE s; SAVEPOINT s; INSERT INTO t VALUES (25, 2); ROLLBACK TO s; COMMIT")
	check(b, "EXECUTE p", "t1:1 t2:20")
	check(b, "EXECUTE i (26)", "t2")
	exec(a, "ALTER TABLE t DETACH PARTITION t2")
	check(b, "EXECUTE p", "t1:1")

	exec(a, "BEGIN; "+attach+"; INSERT INTO t VALUES (27, 2)")
	exec(b, "CHECKPOINT")
	restart := func() {
		t.Helper()
		if err := c.Stop(cluster.ShutdownImmediate); err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		a = connect()
	}
	restart()
	check(a, all, "t1:1")
	check(a, strings.Replace(ins, "$1", "28", 1), "td")
	exec(a, "DELETE FROM t WHERE k = 2; "+attach)
	restart()
	check(a, all, "t1:1 t2:20 t2:26")
}
