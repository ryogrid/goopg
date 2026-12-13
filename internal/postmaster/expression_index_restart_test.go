package postmaster

// Expression indexes across a restart (M0148-0001c3a8).
//
// loadUserIndexesFromHeap rebuilt each index's key list from pg_index.indkey
// and skipped every attnum 0 — the marker PG uses for "the next entry of
// indexprs". An index of expressions only (`lower(k)`) was therefore dropped
// at the next restart, and a mixed one (`a, abs(b), c`) came back as `(a, c)`.
// These tests pin the fix over the wire and a real data-directory round trip,
// together with the expression keys' tuple format (the
// expression_index_tuple_keys capability a fresh initdb carries): the stored
// entries, NULL results included, are read back by a full ordered scan.

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/initdb"

	"github.com/lib/pq"
)

func TestExpressionIndexSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir}); err != nil {
		t.Fatalf("initdb.Init: %v", err)
	}
	ctx := context.Background()

	s1 := startDBIDRestartServer(t, dir)
	db := s1.open(t, "postgres")
	for _, stmt := range []string{
		"CREATE TABLE u (k text)",
		"CREATE UNIQUE INDEX u_lower ON u (lower(k))",
		"INSERT INTO u VALUES ('Ab')",
		"CREATE TABLE t (a int, b int, c int)",
		// Every fifth b is NULL, so abs(b) is NULL there: those entries must
		// be stored like PG's, not skipped.
		"INSERT INTO t SELECT g % 7, CASE WHEN g % 5 = 0 THEN NULL ELSE g - 50 END, g FROM generate_series(1, 100) g",
		"CREATE INDEX t_a_abs_c ON t (a, abs(b), c)",
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			db.Close()
			s1.close(t)
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	db.Close()
	s1.close(t)

	s2 := startDBIDRestartServer(t, dir)
	defer s2.close(t)
	db = s2.open(t, "postgres")
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()

	for name, want := range map[string]string{
		"u_lower":   "CREATE UNIQUE INDEX u_lower ON public.u USING btree (lower(k))",
		"t_a_abs_c": "CREATE INDEX t_a_abs_c ON public.t USING btree (a, abs(b), c)",
	} {
		var def string
		if err := conn.QueryRowContext(ctx, "SELECT pg_get_indexdef('"+name+"'::regclass)").Scan(&def); err != nil {
			t.Fatalf("%s after restart: %v", name, err)
		}
		if def != want {
			t.Fatalf("%s after restart = %q, want %q", name, def, want)
		}
	}

	// The unique expression index still enforces, with PG's DETAIL
	// (BuildIndexValueDescription renders the expression and its value).
	_, err = conn.ExecContext(ctx, "INSERT INTO u VALUES ('AB')")
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "23505" {
		t.Fatalf("duplicate lower(k) after restart: err = %v, want 23505", err)
	}
	if want := "Key (lower(k))=(ab) already exists."; pqErr.Detail != want {
		t.Fatalf("DETAIL = %q, want %q", pqErr.Detail, want)
	}

	// Rows inserted after the restart join the reloaded index.
	if _, err := conn.ExecContext(ctx, "INSERT INTO t VALUES (3, NULL, 1000), (3, -2, 1001)"); err != nil {
		t.Fatalf("insert after restart: %v", err)
	}

	const ordered = "SELECT count(*), md5(string_agg(a || ',' || coalesce(abs(b)::text, 'N') || ',' || c, ';')) " +
		"FROM (SELECT * FROM t ORDER BY a, abs(b), c) s"
	scan := func(setting string) (int, string, string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, "RESET ALL"); err != nil {
			t.Fatalf("RESET ALL: %v", err)
		}
		if _, err := conn.ExecContext(ctx, "SET "+setting+" = off"); err != nil {
			t.Fatalf("SET %s: %v", setting, err)
		}
		var n int
		var sum string
		if err := conn.QueryRowContext(ctx, ordered).Scan(&n, &sum); err != nil {
			t.Fatalf("ordered scan (%s off): %v", setting, err)
		}
		return n, sum, exprIndexExplain(t, ctx, conn, "SELECT * FROM t ORDER BY a, abs(b), c")
	}
	nIdx, sumIdx, planIdx := scan("enable_seqscan")
	nSeq, sumSeq, _ := scan("enable_indexscan")
	if !containsAll(planIdx, "Index Scan using t_a_abs_c") {
		t.Fatalf("enable_seqscan=off did not scan t_a_abs_c:\n%s", planIdx)
	}
	if nIdx != 102 || nSeq != 102 || sumIdx != sumSeq {
		t.Fatalf("index scan returned %d rows (%s), seq scan %d rows (%s)", nIdx, sumIdx, nSeq, sumSeq)
	}
}

func exprIndexExplain(t *testing.T, ctx context.Context, conn *sql.Conn, q string) string {
	t.Helper()
	rows, err := conn.QueryContext(ctx, "EXPLAIN (COSTS OFF) "+q)
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	defer rows.Close()
	var out string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out += line + "\n"
	}
	return out
}
