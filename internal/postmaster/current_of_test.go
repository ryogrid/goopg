package postmaster

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"testing"


	"github.com/lib/pq"
)

// End-to-end: UPDATE/DELETE ... WHERE CURRENT OF updates exactly the cursor's
// current row (not the whole table), and the past-end case raises 24000.
// Mirrors the tidscan regress block (postgres/src/test/regress/sql/tidscan.sql)
// and acceptance criterion 2 of M0134-0074.
func TestCurrentOfUpdateEndToEnd(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()

	dsn := "host=" + addrHost(addr) + " port=" + addrPort(addr) + " user=postgres dbname=postgres sslmode=disable"
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `CREATE TABLE co_test(id integer)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	defer db.ExecContext(ctx, `DROP TABLE IF EXISTS co_test`) //nolint:errcheck
	if _, err := db.ExecContext(ctx, `INSERT INTO co_test VALUES (1), (2), (3)`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	defer conn.ExecContext(ctx, "ROLLBACK") //nolint:errcheck

	if _, err := conn.ExecContext(ctx, "DECLARE c CURSOR FOR SELECT id FROM co_test"); err != nil {
		t.Fatalf("DECLARE: %v", err)
	}
	// Skip to row 2, then row 3.
	for i := 0; i < 2; i++ {
		rows, err := conn.QueryContext(ctx, "FETCH NEXT FROM c")
		if err != nil {
			t.Fatalf("FETCH NEXT %d: %v", i, err)
		}
		rows.Close()
	}

	// UPDATE ... WHERE CURRENT OF c — cursor is on row 2.
	if _, err := conn.ExecContext(ctx, "UPDATE co_test SET id = -id WHERE CURRENT OF c"); err != nil {
		t.Fatalf("UPDATE CURRENT OF (row 2): %v", err)
	}

	// FETCH NEXT → row 3, then UPDATE CURRENT OF → row 3.
	rows, err := conn.QueryContext(ctx, "FETCH NEXT FROM c")
	if err != nil {
		t.Fatalf("FETCH NEXT (row 3): %v", err)
	}
	rows.Close()
	if _, err := conn.ExecContext(ctx, "UPDATE co_test SET id = -id WHERE CURRENT OF c"); err != nil {
		t.Fatalf("UPDATE CURRENT OF (row 3): %v", err)
	}

	// The two CURRENT OF updates must touch exactly rows 2 and 3 — row 1 untouched.
	got := selectInts(t, ctx, conn, "SELECT id FROM co_test")
	sort.Ints(got)
	want := []int{-3, -2, 1}
	if len(got) != len(want) {
		t.Fatalf("SELECT id after CURRENT OF updates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("SELECT id after CURRENT OF updates = %v, want %v", got, want)
		}
	}

	// Move past the last row: FETCH NEXT → nothing (AtEnd=true).
	rows, err = conn.QueryContext(ctx, "FETCH NEXT FROM c")
	if err != nil {
		t.Fatalf("FETCH NEXT (past end): %v", err)
	}
	rows.Close()

	// Past-end CURRENT OF must raise 24000, not update everything.
	if _, err := conn.ExecContext(ctx, "UPDATE co_test SET id = -id WHERE CURRENT OF c"); err == nil {
		t.Fatal("UPDATE CURRENT OF past-end returned nil error, want 24000")
	} else {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) {
			if pqErr.Code != "24000" {
				t.Fatalf("UPDATE CURRENT OF past-end SQLSTATE = %s, want 24000 (msg: %s)", pqErr.Code, pqErr.Message)
			}
			if want := "cursor \"c\" is not positioned on a row"; pqErr.Message != want {
				t.Fatalf("UPDATE CURRENT OF past-end message = %q, want %q", pqErr.Message, want)
			}
		} else {
			t.Fatalf("UPDATE CURRENT OF past-end error = %v, want *pq.Error with 24000", err)
		}
	}
}

// End-to-end mirror of the tidscan.sql CURRENT OF block
// (postgres/src/test/regress/sql/tidscan.sql), which wraps EVERY statement in
// EXPLAIN (ANALYZE ...) — the shape that previously bypassed
// executeOneSimpleStmt's top-level UpdateStmt/DeleteStmt resolution. The
// Update node must report actual rows=1.00 (only the cursor's row), the
// past-end form must raise 24000, and the table must end at 1 / -2 / -3.
func TestCurrentOfUpdateExplainAnalyzeEndToEnd(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()

	dsn := "host=" + addrHost(addr) + " port=" + addrPort(addr) + " user=postgres dbname=postgres sslmode=disable"
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE co_ex(id integer)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	defer db.ExecContext(ctx, `DROP TABLE IF EXISTS co_ex`) //nolint:errcheck
	if _, err := db.ExecContext(ctx, `INSERT INTO co_ex VALUES (1), (2), (3)`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	defer conn.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	if _, err := conn.ExecContext(ctx, "DECLARE c CURSOR FOR SELECT id FROM co_ex"); err != nil {
		t.Fatalf("DECLARE: %v", err)
	}

	// Skip to row 2 (cursor position matches the tidscan.sql block), then
	// UPDATE CURRENT OF under EXPLAIN (ANALYZE ...) — must touch exactly row 2.
	for i := 0; i < 2; i++ {
		rows, err := conn.QueryContext(ctx, "FETCH NEXT FROM c")
		if err != nil {
			t.Fatalf("FETCH NEXT %d: %v", i, err)
		}
		rows.Close()
	}
	plan := explainPlan(t, ctx, conn,
		"EXPLAIN (ANALYZE, COSTS OFF, SUMMARY OFF, TIMING OFF, BUFFERS OFF) UPDATE co_ex SET id = -id WHERE CURRENT OF c RETURNING *")
	if !strings.Contains(plan, "actual rows=1.00") {
		t.Fatalf("EXPLAIN (ANALYZE) UPDATE CURRENT OF (row 2) plan = %q, want Update actual rows=1.00", plan)
	}

	// FETCH to row 3, UPDATE CURRENT OF — must touch exactly row 3.
	rows, err := conn.QueryContext(ctx, "FETCH NEXT FROM c")
	if err != nil {
		t.Fatalf("FETCH NEXT (row 3): %v", err)
	}
	rows.Close()
	plan = explainPlan(t, ctx, conn,
		"EXPLAIN (ANALYZE, COSTS OFF, SUMMARY OFF, TIMING OFF, BUFFERS OFF) UPDATE co_ex SET id = -id WHERE CURRENT OF c RETURNING *")
	if !strings.Contains(plan, "actual rows=1.00") {
		t.Fatalf("EXPLAIN (ANALYZE) UPDATE CURRENT OF (row 3) plan = %q, want Update actual rows=1.00", plan)
	}

	// Rows 2 and 3 negated; row 1 untouched. Mirrors tidscan.sql, which
	// SELECTs before positioning the cursor past the last row.
	got := selectInts(t, ctx, conn, "SELECT id FROM co_ex")
	sort.Ints(got)
	want := []int{-3, -2, 1}
	if len(got) != len(want) {
		t.Fatalf("SELECT id after CURRENT OF updates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("SELECT id after CURRENT OF updates = %v, want %v", got, want)
		}
	}

	// FETCH past the last row → 0 rows → AtEnd=true.
	rows, err = conn.QueryContext(ctx, "FETCH NEXT FROM c")
	if err != nil {
		t.Fatalf("FETCH NEXT (past end): %v", err)
	}
	rows.Close()

	// Past-end EXPLAIN (ANALYZE) UPDATE must raise 24000, not update everything.
	plan = explainPlanErr(t, ctx, conn,
		"EXPLAIN (ANALYZE, COSTS OFF, SUMMARY OFF, TIMING OFF, BUFFERS OFF) UPDATE co_ex SET id = -id WHERE CURRENT OF c RETURNING *")
	if !strings.Contains(plan, "24000") || !strings.Contains(plan, "cursor \"c\" is not positioned on a row") {
		t.Fatalf("EXPLAIN (ANALYZE) UPDATE CURRENT OF past-end error = %q, want 24000 cursor %q", plan, "c")
	}
}

// explainPlan runs an EXPLAIN (ANALYZE ...) statement and returns the plan text.
func explainPlan(t *testing.T, ctx context.Context, conn *sql.Conn, query string) string {
	t.Helper()
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan plan line: %v", err)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	return b.String()
}

// explainPlanErr runs an EXPLAIN (ANALYZE ...) statement expected to ERROR and
// returns the error text (SQLSTATE + message).
func explainPlanErr(t *testing.T, ctx context.Context, conn *sql.Conn, query string) string {
	t.Helper()
	rows, err := conn.QueryContext(ctx, query)
	if err == nil {
		rows.Close()
		t.Fatalf("%s: expected error, got none", query)
	}
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		t.Fatalf("%s: error = %v, want *pq.Error", query, err)
	}
	return string(pqErr.Code) + ": " + pqErr.Message
}

func selectInts(t *testing.T, ctx context.Context, conn *sql.Conn, query string) []int {
	t.Helper()
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	return out
}
