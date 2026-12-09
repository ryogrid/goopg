package postmaster

// Expression-index maintenance (M0148-0001c3a8b).
//
//   - A key expression that raises aborts the INSERT / UPDATE / COPY, as
//     FormIndexDatum's ereport does in PG; goopg used to leave the row out of
//     the index silently.
//   - An UPDATE that changes a column an index expression reads is not HOT
//     (RelationGetIndexAttrBitmap pulls the expression's columns into the
//     HOT-blocking set); goopg made it HOT and left the old key in the index,
//     so an ordered scan returned the rows in their pre-update order.
//   - textcat(text, text) exists, so create_index's
//     `func_index_heap (textcat(f1, f2))` unique index enforces.

import (
	"context"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/initdb"
)

func TestIndexExpressionMaintenance(t *testing.T) {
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
	exec := func(q, wantErr string) {
		t.Helper()
		_, err := conn.ExecContext(ctx, q)
		switch {
		case wantErr == "" && err != nil:
			t.Fatalf("%s: %v", q, err)
		case wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)):
			t.Fatalf("%s: err = %v, want %q", q, err, wantErr)
		}
	}
	col := func(q string) string {
		t.Helper()
		rows, err := conn.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			out = append(out, v)
		}
		return strings.Join(out, ",")
	}

	exec("CREATE TABLE z (a int, b int)", "")
	exec("CREATE INDEX z_i ON z ((a / b))", "")
	exec("INSERT INTO z VALUES (1, 1)", "")
	exec("INSERT INTO z VALUES (2, 0)", "division by zero")
	exec("UPDATE z SET b = 0", "division by zero")
	if got := col("SELECT a || '/' || b FROM z"); got != "1/1" {
		t.Fatalf("z after the failed statements = %s, want 1/1", got)
	}

	// A non-HOT update refreshes the expression key.
	exec("CREATE TABLE u (k text)", "")
	exec("CREATE INDEX u_lower ON u (lower(k))", "")
	exec("INSERT INTO u VALUES ('b'), ('c')", "")
	exec("UPDATE u SET k = 'A' WHERE k = 'c'", "")
	exec("SET enable_seqscan = off", "")
	if got := col("SELECT k FROM u ORDER BY lower(k)"); got != "A,b" {
		t.Fatalf("ordered scan after UPDATE = %s, want A,b", got)
	}
	exec("RESET enable_seqscan", "")

	exec("CREATE TABLE func_index_heap (f1 text, f2 text)", "")
	exec("CREATE UNIQUE INDEX func_index_index ON func_index_heap (textcat(f1, f2))", "")
	exec("INSERT INTO func_index_heap VALUES ('ABC', 'DEF')", "")
	exec("INSERT INTO func_index_heap VALUES ('ABCD', 'EF')", `duplicate key value violates unique constraint "func_index_index"`)
	exec("INSERT INTO func_index_heap VALUES ('QWERTY')", "")
	if got := col("SELECT textcat('ab', 'cd') || coalesce(textcat(NULL, 'x'), '-')"); got != "abcd-" {
		t.Fatalf("textcat = %s, want abcd-", got)
	}
}
