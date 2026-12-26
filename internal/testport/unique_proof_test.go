package testport

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_UniqueProof covers what the planner may conclude from a unique
// index (relation_has_unique_index_for, get_relation_info): nothing from a
// deferrable constraint, which holds duplicates until COMMIT, nothing from
// the indexes of an inheritance parent, and nothing from a partial index. A wrong proof lost or repeated rows in joins,
// by the Memoize node, the removal of a left join, or a semijoin planned as
// an inner join. The counts are PostgreSQL 18.3's.
func TestPort_UniqueProof(t *testing.T) {
	c := newCluster(t, "uniqueproof")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	db, conn := scConn(t, c, ctx)
	defer db.Close()
	defer conn.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		"CREATE TABLE ou (id int, k int)",
		"INSERT INTO ou SELECT i, 1 + i%5 FROM generate_series(1,200) i",
		"CREATE TABLE du (k int, v int, UNIQUE (k) DEFERRABLE INITIALLY DEFERRED)",
		"INSERT INTO du SELECT i, i FROM generate_series(1,2000) i",
		"CREATE TABLE ip (k int PRIMARY KEY)",
		"CREATE TABLE ic () INHERITS (ip)",
		"INSERT INTO ip SELECT generate_series(1,2000)",
		"INSERT INTO ic SELECT generate_series(1,2000)",
		"CREATE TABLE pt (k int PRIMARY KEY, v int) PARTITION BY RANGE (k)",
		"CREATE TABLE pt1 PARTITION OF pt FOR VALUES FROM (0) TO (1000)",
		"CREATE TABLE pt2 PARTITION OF pt FOR VALUES FROM (1000) TO (3000)",
		"INSERT INTO pt SELECT i, i FROM generate_series(1,2000) i",
		"CREATE TABLE pa (k int, live bool)",
		"CREATE UNIQUE INDEX ON pa (k) WHERE live",
		"INSERT INTO pa SELECT i, true FROM generate_series(1,2000) i",
		"INSERT INTO pa VALUES (1, false)",
		"ANALYZE ou", "ANALYZE du", "ANALYZE ip", "ANALYZE ic", "ANALYZE pt", "ANALYZE pa",
		"SET max_parallel_workers_per_gather = 0",
		"BEGIN",
		"INSERT INTO du VALUES (1, -1)",
	} {
		exec(q)
	}

	queries := []struct {
		sql  string
		want int
	}{
		{"SELECT count(*) FROM ou JOIN du USING (k)", 240},
		{"SELECT count(*) FROM ou LEFT JOIN du ON ou.k = du.k", 240},
		{"SELECT count(*) FROM ou WHERE k IN (SELECT k FROM du)", 200},
		{"SELECT count(*) FROM ou WHERE EXISTS (SELECT 1 FROM du WHERE du.k = ou.k AND du.v <> 0)", 200},
		{"SELECT count(*) FROM ou LEFT JOIN ip ON ou.k = ip.k", 400},
		{"SELECT count(*) FROM ou LEFT JOIN ONLY ip ON ou.k = ip.k", 200},
		{"SELECT count(*) FROM ou JOIN ip USING (k)", 400},
		{"SELECT count(*) FROM ou WHERE k IN (SELECT k FROM ip)", 200},
		{"SELECT count(*) FROM ou WHERE k IN (SELECT k FROM ONLY ip)", 200},
		{"SELECT count(*) FROM ou LEFT JOIN pt ON ou.k = pt.k", 200},
		{"SELECT count(*) FROM ou JOIN pt USING (k)", 200},
		{"SELECT count(*) FROM ou LEFT JOIN pa ON ou.k = pa.k", 240},
		{"SELECT count(*) FROM ou JOIN pa USING (k)", 240},
	}
	methods := []struct {
		name string
		off  []string
	}{
		{"default", nil},
		{"no memoize", []string{"enable_memoize"}},
		{"nestloop", []string{"enable_hashjoin", "enable_mergejoin"}},
		{"nestloop, no memoize", []string{"enable_hashjoin", "enable_mergejoin", "enable_memoize"}},
		{"hashjoin", []string{"enable_nestloop", "enable_mergejoin"}},
		{"mergejoin", []string{"enable_nestloop", "enable_hashjoin"}},
	}
	for _, m := range methods {
		for _, g := range m.off {
			exec("SET " + g + " = off")
		}
		for _, q := range queries {
			var got int
			if err := conn.QueryRowContext(ctx, q.sql).Scan(&got); err != nil {
				t.Fatalf("%s: %s: %v", m.name, q.sql, err)
			}
			if got != q.want {
				t.Errorf("%s: %s = %d, want %d", m.name, q.sql, got, q.want)
			}
		}
		for _, g := range m.off {
			exec("RESET " + g)
		}
	}
	exec("ROLLBACK")
}
