package postmaster

// ProjectSet evaluates every non-SRF target entry once per output row
// (ExecProjectSRF, nodeProjectSet.c), so a volatile entry changes from row to
// row. goopg evaluated it once per input row: `INSERT INTO x VALUES (DEFAULT,
// generate_series(1,3))` on a serial primary key raised 23505 on the second
// row, which aborted recovery/t/018_wal_optimize.pl's TRUNCATE COPY steps.
// M0149-0104.

import (
	"context"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/initdb"
)

func TestProjectSetEvaluatesVolatileEntriesPerOutputRow(t *testing.T) {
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
		t.Fatal(err)
	}
	defer conn.Close()
	for _, q := range []string{
		"CREATE TABLE ins_trunc (id serial PRIMARY KEY, id2 int)",
		"INSERT INTO ins_trunc VALUES (DEFAULT, generate_series(1, 3))",
		"CREATE SEQUENCE s",
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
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
	if got := col("SELECT id || ':' || id2 FROM ins_trunc ORDER BY id"); got != "1:1,2:2,3:3" {
		t.Errorf("serial DEFAULT beside an SRF = %s, want 1:1,2:2,3:3", got)
	}
	if got := col("SELECT n || ':' || g FROM (SELECT nextval('s') AS n, generate_series(1, 3) AS g) x"); got != "1:1,2:2,3:3" {
		t.Errorf("nextval beside an SRF = %s, want 1:1,2:2,3:3", got)
	}
}
