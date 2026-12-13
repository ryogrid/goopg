package postmaster

// Ordered plans over expression indexes (M0148-0001c3a8 slice 3).
//
// PG's query_pathkeys hold expression sort keys and build_index_pathkeys
// matches an expression index column to them, so `ORDER BY a, abs(b), c`
// over an index on (a, abs(b), c) needs no Sort — on a plain table, and on a
// partitioned table with a default partition as a Merge Append of the
// partitions' index scans (regress inherit's mcrparted witness). The rows
// must equal the sorted seq-scan result, NULL abs(b) included.

import (
	"context"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/initdb"
)

func TestExpressionIndexOrderedPlans(t *testing.T) {
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir}); err != nil {
		t.Fatalf("initdb.Init: %v", err)
	}
	ctx := context.Background()
	s := startDBIDRestartServer(t, dir)
	defer s.close(t)
	db := s.open(t, "postgres")
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()

	for _, stmt := range []string{
		"CREATE TABLE t (a int, b int, c int)",
		"INSERT INTO t SELECT g % 7, CASE WHEN g % 5 = 0 THEN NULL ELSE g - 50 END, g FROM generate_series(1, 100) g",
		"CREATE INDEX t_a_abs_c ON t (a, abs(b), c)",
		"CREATE TABLE u (k text)",
		"INSERT INTO u VALUES ('b'), ('A'), (NULL), ('c')",
		"CREATE INDEX u_lower ON u (lower(k))",
		"CREATE TABLE mcrparted (a int, b int, c int) PARTITION BY RANGE (a, abs(b), c)",
		"CREATE TABLE mcrparted0 PARTITION OF mcrparted FOR VALUES FROM (MINVALUE, MINVALUE, MINVALUE) TO (1, 1, 1)",
		"CREATE TABLE mcrparted1 PARTITION OF mcrparted FOR VALUES FROM (1, 1, 1) TO (10, 5, 10)",
		"CREATE TABLE mcrparted2 PARTITION OF mcrparted FOR VALUES FROM (10, 5, 10) TO (MAXVALUE, MAXVALUE, MAXVALUE)",
		"CREATE TABLE mcrparted_def PARTITION OF mcrparted DEFAULT",
		"CREATE INDEX mcrparted_a_abs_c_idx ON mcrparted (a, abs(b), c)",
		"INSERT INTO mcrparted SELECT g % 25, g - 300, g FROM generate_series(1, 600) g",
		"INSERT INTO mcrparted VALUES (3, NULL, 5), (21, NULL, 1)",
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	const sum = "SELECT count(*), md5(string_agg(a || ',' || coalesce(abs(b)::text, 'N') || ',' || c, ';')) FROM (%s) s"
	cases := []struct {
		name, query string
		wantPlan    []string // substrings, in order of appearance
	}{
		{"plain forward", "SELECT * FROM t ORDER BY a, abs(b), c", []string{"Index Scan using t_a_abs_c on t"}},
		{"plain backward", "SELECT * FROM t ORDER BY a DESC, abs(b) DESC, c DESC", []string{"Index Scan Backward using t_a_abs_c on t"}},
		{"merge append", "SELECT * FROM mcrparted ORDER BY a, abs(b), c",
			[]string{"Merge Append", "Sort Key: mcrparted.a, (abs(mcrparted.b)), mcrparted.c", "Index Scan using mcrparted_def_a_abs_c_idx"}},
	}
	for _, tc := range cases {
		if _, err := conn.ExecContext(ctx, "RESET ALL"); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "SET enable_seqscan = off"); err != nil {
			t.Fatal(err)
		}
		plan := exprIndexExplain(t, ctx, conn, tc.query)
		if strings.Contains(plan, "Sort\n") || strings.Contains(plan, "Incremental Sort") {
			t.Errorf("%s: plan sorts:\n%s", tc.name, plan)
		}
		for _, w := range tc.wantPlan {
			if !strings.Contains(plan, w) {
				t.Errorf("%s: plan lacks %q:\n%s", tc.name, w, plan)
			}
		}
		var nIdx, nSeq int
		var hIdx, hSeq string
		q := strings.Replace(sum, "%s", tc.query, 1)
		if err := conn.QueryRowContext(ctx, q).Scan(&nIdx, &hIdx); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, err := conn.ExecContext(ctx, "RESET ALL"); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "SET enable_indexscan = off"); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, q).Scan(&nSeq, &hSeq); err != nil {
			t.Fatalf("%s (seq): %v", tc.name, err)
		}
		if nIdx != nSeq || hIdx != hSeq {
			t.Errorf("%s: index plan %d rows (%s), sorted seq scan %d rows (%s)", tc.name, nIdx, hIdx, nSeq, hSeq)
		}
	}

	// ORDER BY a lone expression is served by the expression index too.
	if _, err := conn.ExecContext(ctx, "RESET ALL"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "SET enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	if plan := exprIndexExplain(t, ctx, conn, "SELECT * FROM u ORDER BY lower(k)"); strings.TrimSpace(plan) != "Index Scan using u_lower on u" {
		t.Errorf("ORDER BY lower(k):\n%s", plan)
	}
	rows, err := conn.QueryContext(ctx, "SELECT coalesce(k, 'N') FROM u ORDER BY lower(k)")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		got = append(got, k)
	}
	rows.Close()
	if strings.Join(got, ",") != "A,b,c,N" {
		t.Errorf("ORDER BY lower(k) = %v, want A,b,c,N", got)
	}
}

// TestOrderedAppendFlattensSingleLeafSubpartition: a sub-partitioned member
// with one partition is ordered trivially, so PG flattens it into the root's
// ordered Append (accumulate_append_subpath), ordering it by the member's own
// bound — regress inherit's `select a, abs(b) from mcrparted …` after
// mcrparted5_def is dropped. M0148-0001c3a8c.
func TestOrderedAppendFlattensSingleLeafSubpartition(t *testing.T) {
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir}); err != nil {
		t.Fatalf("initdb.Init: %v", err)
	}
	ctx := context.Background()
	s := startDBIDRestartServer(t, dir)
	defer s.close(t)
	db := s.open(t, "postgres")
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	for _, stmt := range []string{
		"CREATE TABLE mcr (a int, b int, c int) PARTITION BY RANGE (a, abs(b), c)",
		"CREATE TABLE mcr0 PARTITION OF mcr FOR VALUES FROM (MINVALUE, MINVALUE, MINVALUE) TO (10, 10, 10)",
		"CREATE TABLE mcr1 PARTITION OF mcr FOR VALUES FROM (10, 10, 10) TO (20, 20, 20)",
		"CREATE TABLE mcr5 PARTITION OF mcr FOR VALUES FROM (20, 20, 20) TO (MAXVALUE, MAXVALUE, MAXVALUE) PARTITION BY LIST (a)",
		"CREATE TABLE mcr5a PARTITION OF mcr5 FOR VALUES IN (20)",
		"CREATE INDEX mcr_a_abs_c_idx ON mcr (a, abs(b), c)",
		"INSERT INTO mcr SELECT g % 10, g - 30, g FROM generate_series(1, 60) g",
		"INSERT INTO mcr SELECT 20, 30 + g, g FROM generate_series(1, 20) g",
		"INSERT INTO mcr VALUES (3, NULL, 5)",
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	const sum = "SELECT count(*), md5(string_agg(a || ',' || coalesce(abs(b)::text, 'N') || ',' || c, ';')) FROM (%s) s"
	for _, tc := range []struct{ query, scan string }{
		{"SELECT * FROM mcr ORDER BY a, abs(b), c", "Index Scan using mcr5a_a_abs_c_idx"},
		{"SELECT * FROM mcr ORDER BY a DESC, abs(b) DESC, c DESC", "Index Scan Backward using mcr5a_a_abs_c_idx"},
	} {
		plan := exprIndexExplain(t, ctx, conn, tc.query)
		if !strings.HasPrefix(plan, "Append\n") || strings.Contains(plan, "Sort") || !strings.Contains(plan, tc.scan) {
			t.Errorf("%s: plan\n%s\nwant an Append of index scans including %q", tc.query, plan, tc.scan)
		}
		q := strings.Replace(sum, "%s", tc.query, 1)
		var nIdx, nSeq int
		var hIdx, hSeq string
		if err := conn.QueryRowContext(ctx, q).Scan(&nIdx, &hIdx); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "SET enable_indexscan = off"); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, q).Scan(&nSeq, &hSeq); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "RESET enable_indexscan"); err != nil {
			t.Fatal(err)
		}
		if nIdx != nSeq || hIdx != hSeq {
			t.Errorf("%s: ordered Append %d rows (%s), sorted seq scan %d rows (%s)", tc.query, nIdx, hIdx, nSeq, hSeq)
		}
	}
}

// TestOrderedAppendNestedSubpartitionMergeAppend: a sub-partitioned member
// with several leaves (a default included) becomes a Merge Append of their
// ordered scans inside the root's ordered Append. The merge names the
// intermediate partition's own RTE (mcr_3) while its Sort Key deparses
// through its first subplan (mcr_4) — regress inherit's mcrparted5 /
// mcrparted5_def plan, alias numbering included. M0148-0001c3a8c slice 2.
func TestOrderedAppendNestedSubpartitionMergeAppend(t *testing.T) {
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir}); err != nil {
		t.Fatalf("initdb.Init: %v", err)
	}
	ctx := context.Background()
	s := startDBIDRestartServer(t, dir)
	defer s.close(t)
	db := s.open(t, "postgres")
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	for _, stmt := range []string{
		"CREATE TABLE mcr (a int, b int, c int) PARTITION BY RANGE (a, abs(b), c)",
		"CREATE TABLE mcr0 PARTITION OF mcr FOR VALUES FROM (MINVALUE, MINVALUE, MINVALUE) TO (10, 10, 10)",
		"CREATE TABLE mcr1 PARTITION OF mcr FOR VALUES FROM (10, 10, 10) TO (20, 20, 20)",
		"CREATE TABLE mcr5 PARTITION OF mcr FOR VALUES FROM (20, 20, 20) TO (MAXVALUE, MAXVALUE, MAXVALUE) PARTITION BY LIST (a)",
		"CREATE TABLE mcr5a PARTITION OF mcr5 FOR VALUES IN (20)",
		"CREATE TABLE mcr5_def PARTITION OF mcr5 DEFAULT",
		"CREATE INDEX mcr_a_abs_c_idx ON mcr (a, abs(b), c)",
		"INSERT INTO mcr SELECT g % 10, g - 30, g FROM generate_series(1, 60) g",
		"INSERT INTO mcr SELECT 20 + g % 3, 30 + g, g FROM generate_series(1, 40) g",
		"INSERT INTO mcr VALUES (3, NULL, 5), (21, NULL, 1)",
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	want := strings.Join([]string{
		"Append",
		"  ->  Index Scan using mcr0_a_abs_c_idx on mcr0 mcr_1",
		"  ->  Index Scan using mcr1_a_abs_c_idx on mcr1 mcr_2",
		"  ->  Merge Append",
		"        Sort Key: mcr_4.a, (abs(mcr_4.b)), mcr_4.c",
		"        ->  Index Scan using mcr5a_a_abs_c_idx on mcr5a mcr_4",
		"        ->  Index Scan using mcr5_def_a_abs_c_idx on mcr5_def mcr_5",
	}, "\n") + "\n"
	if got := exprIndexExplain(t, ctx, conn, "SELECT * FROM mcr ORDER BY a, abs(b), c"); got != want {
		t.Errorf("plan:\n%s\nwant\n%s", got, want)
	}
	const sum = "SELECT count(*), md5(string_agg(a || ',' || coalesce(abs(b)::text, 'N') || ',' || c, ';')) FROM (%s) s"
	for _, q := range []string{
		"SELECT * FROM mcr ORDER BY a, abs(b), c",
		"SELECT * FROM mcr ORDER BY a DESC, abs(b) DESC, c DESC",
	} {
		qq := strings.Replace(sum, "%s", q, 1)
		var nIdx, nSeq int
		var hIdx, hSeq string
		if err := conn.QueryRowContext(ctx, qq).Scan(&nIdx, &hIdx); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "SET enable_indexscan = off"); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, qq).Scan(&nSeq, &hSeq); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "RESET enable_indexscan"); err != nil {
			t.Fatal(err)
		}
		if nIdx != nSeq || hIdx != hSeq {
			t.Errorf("%s: ordered plan %d rows (%s), sorted seq scan %d rows (%s)", q, nIdx, hIdx, nSeq, hSeq)
		}
	}
}
