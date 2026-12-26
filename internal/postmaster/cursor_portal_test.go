package postmaster

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	_ "github.com/lib/pq"
)

// TestCursorPortalPullsOnFetch: a cursor declared in a transaction block
// keeps its plan open and pulls rows only as FETCH reaches them
// (PortalRunFetch), as PG does. A division by zero at the fifth row
// therefore surfaces at the FETCH that reaches it, not at DECLARE, and the
// rows before it come back. The cursor also keeps its DECLARE-time
// snapshot: an UPDATE between FETCHes does not change what it returns.
// M0149-0031b.
func TestCursorPortalPullsOnFetch(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	dsn := "host=" + addrHost(addr) + " port=" + addrPort(addr) + " user=postgres dbname=postgres sslmode=disable"
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE cur_portal_test(a int); INSERT INTO cur_portal_test SELECT generate_series(1, 8)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	fetch := func(q string) ([]int, error) {
		rows, err := conn.QueryContext(ctx, q)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var got []int
		for rows.Next() {
			var v int
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			got = append(got, v)
		}
		return got, rows.Err()
	}
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "DECLARE c CURSOR FOR SELECT a FROM cur_portal_test ORDER BY a"); err != nil {
		t.Fatalf("DECLARE c: %v", err)
	}
	if got, err := fetch("FETCH 2 FROM c"); err != nil || len(got) != 2 || got[1] != 2 {
		t.Fatalf("FETCH 2 = %v, %v; want [1 2]", got, err)
	}
	if _, err := conn.ExecContext(ctx, "UPDATE cur_portal_test SET a = a + 100"); err != nil {
		t.Fatalf("UPDATE: %v", err)
	}
	if got, err := fetch("FETCH 2 FROM c"); err != nil || len(got) != 2 || got[0] != 3 || got[1] != 4 {
		t.Fatalf("FETCH 2 after UPDATE = %v, %v; want [3 4] (the DECLARE-time snapshot)", got, err)
	}
	if got, err := fetch("FETCH BACKWARD 1 FROM c"); err != nil || len(got) != 1 || got[0] != 3 {
		t.Fatalf("FETCH BACKWARD 1 = %v, %v; want [3]", got, err)
	}
	if _, err := conn.ExecContext(ctx, "DECLARE d CURSOR FOR SELECT 10 / (a - 105) FROM cur_portal_test"); err != nil {
		t.Fatalf("DECLARE d raised the error of a row it never pulled: %v", err)
	}
	if got, err := fetch("FETCH 4 FROM d"); err != nil || len(got) != 4 {
		t.Fatalf("FETCH 4 FROM d = %v, %v; want 4 rows", got, err)
	}
	if _, err := fetch("FETCH 1 FROM d"); err == nil || !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("FETCH of the fifth row: err = %v, want division by zero", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	// Below a Sort all rows are computed for the first one, but not before the
	// first FETCH (ExecSort).
	if _, err := conn.ExecContext(ctx, "BEGIN; DECLARE d CURSOR FOR SELECT 10 / (a - 5) FROM cur_portal_test ORDER BY a"); err != nil {
		t.Fatalf("DECLARE d sorted its rows: %v", err)
	}
	if _, err := fetch("FETCH 1 FROM d"); err == nil || !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("FETCH of the first sorted row: err = %v, want division by zero", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}
