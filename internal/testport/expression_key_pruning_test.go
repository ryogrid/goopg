package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ExpressionKeyPruning: the planner prunes partitions on an
// expression partition key when a qual's operand equals the key expression
// (partprune.c match_clause_to_partition_key), for list and range keys and
// equality and inequality; a qual on the bare column does not match the key
// and prunes nothing, as in PG. M0150-0083 found both partitions scanned.
func TestPort_ExpressionKeyPruning(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "exprkeyprune")
	n.Start()

	for _, q := range []string{
		"CREATE TABLE plt1_e (a int, b int, c text) PARTITION BY LIST (ltrim(c, 'A'))",
		"CREATE TABLE plt1_e_p1 PARTITION OF plt1_e FOR VALUES IN ('0000', '0003', '0004', '0010')",
		"CREATE TABLE plt1_e_p2 PARTITION OF plt1_e FOR VALUES IN ('0001', '0005', '0002', '0009')",
		"CREATE TABLE plt1_e_p3 PARTITION OF plt1_e FOR VALUES IN ('0006', '0007', '0008', '0011')",
		"INSERT INTO plt1_e SELECT i, i, 'A' || to_char(i/50, 'FM0000') FROM generate_series(0, 599, 2) i",
		"CREATE TABLE pr (a int) PARTITION BY RANGE ((a + 1))",
		"CREATE TABLE pr1 PARTITION OF pr FOR VALUES FROM (0) TO (10)",
		"CREATE TABLE pr2 PARTITION OF pr FOR VALUES FROM (10) TO (20)",
	} {
		n.SafePSQL("postgres", q)
	}
	for _, c := range []struct{ q, want string }{
		{"EXPLAIN (COSTS OFF) SELECT a FROM plt1_e WHERE ltrim(c, 'A') = '0002'",
			"Seq Scan on plt1_e_p2 plt1_e\n  Filter: (ltrim(c, 'A'::text) = '0002'::text)"},
		{"EXPLAIN (COSTS OFF) SELECT * FROM pr WHERE a + 1 = 5", "Seq Scan on pr1 pr\n  Filter: ((a + 1) = 5)"},
		{"EXPLAIN (COSTS OFF) SELECT * FROM pr WHERE (a + 1) < 5", "Seq Scan on pr1 pr\n  Filter: ((a + 1) < 5)"},
		{"EXPLAIN (COSTS OFF) SELECT * FROM pr WHERE a = 5",
			"Append\n  ->  Seq Scan on pr1 pr_1\n        Filter: (a = 5)\n  ->  Seq Scan on pr2 pr_2\n        Filter: (a = 5)"},
		{"SELECT count(*) FROM plt1_e WHERE ltrim(c, 'A') = '0002'", "25"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}
