package testport

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_BitmapScanChecksSelect: a bitmap heap scan needs the SELECT
// privilege as every other scan does, in each place where a query can hold one,
// and inside a view it is the owner's privilege that counts.
func TestPort_BitmapScanChecksSelect(t *testing.T) {
	c := newCluster(t, "scanpriv")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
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
		"CREATE ROLE sp_nob", "CREATE ROLE sp_own",
		"CREATE TABLE sec (id int PRIMARY KEY, k int, s text)",
		"INSERT INTO sec SELECT i, i % 100, 'secret' || i FROM generate_series(1, 5000) i",
		"CREATE INDEX sec_k ON sec (k)",
		"CREATE TABLE mine (id int, v text)", "INSERT INTO mine VALUES (5, 'a')",
		"GRANT ALL ON mine TO sp_nob", "GRANT SELECT ON mine TO sp_own",
		"CREATE TABLE owned AS SELECT * FROM sec", "CREATE INDEX owned_k ON owned (k)", "ALTER TABLE owned OWNER TO sp_own",
		"CREATE VIEW vok AS SELECT * FROM owned WHERE k = 5", "ALTER VIEW vok OWNER TO sp_own",
		"CREATE VIEW vsub AS SELECT v, (SELECT max(s) FROM owned WHERE k = 5) FROM mine", "ALTER VIEW vsub OWNER TO sp_own",
		"CREATE VIEW vbad AS SELECT * FROM sec WHERE k = 5", "ALTER VIEW vbad OWNER TO sp_own",
		"GRANT SELECT ON vok, vsub, vbad TO sp_nob",
		"ANALYZE",
		"SET enable_seqscan = off", "SET enable_indexscan = off", "SET enable_indexonlyscan = off",
	} {
		exec(q)
	}
	plan := func(q string) string {
		rows, err := conn.QueryContext(ctx, "EXPLAIN "+q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var l string
			if err := rows.Scan(&l); err != nil {
				t.Fatal(err)
			}
			out = append(out, l)
		}
		return strings.Join(out, "\n")
	}
	for _, q := range []string{"SELECT s FROM sec WHERE k = 5", "SELECT * FROM vok", "SELECT * FROM vsub"} {
		if p := plan(q); !strings.Contains(p, "Bitmap Heap Scan") {
			t.Fatalf("%s is no bitmap scan, so this test shows nothing:\n%s", q, p)
		}
	}

	exec("SET ROLE sp_nob")
	for _, q := range []string{
		"SELECT s FROM sec WHERE k = 5",
		"SELECT s FROM sec WHERE k = 5 OR k = 6",
		"SELECT s FROM sec WHERE k = 5 LIMIT 0",
		"SELECT v FROM mine WHERE EXISTS (SELECT 1 FROM sec WHERE k = 7)",
		"SELECT v, (SELECT max(s) FROM sec WHERE k = mine.id) FROM mine",
		"SELECT s FROM mine JOIN sec ON sec.k = mine.id",
		"WITH c AS MATERIALIZED (SELECT s FROM sec WHERE k = 5) SELECT * FROM c",
		"SELECT s FROM sec WHERE k = 5 UNION ALL SELECT v FROM mine",
		"INSERT INTO mine SELECT id, s FROM sec WHERE k = 5 RETURNING v",
		"UPDATE mine SET v = (SELECT max(s) FROM sec WHERE k = 7) RETURNING v",
		"SELECT * FROM vbad",
	} {
		rows, err := conn.QueryContext(ctx, q)
		if err == nil {
			n := 0
			for rows.Next() {
				n++
			}
			err = rows.Err()
			rows.Close()
			if err == nil {
				t.Errorf("%s: %d rows without the privilege", q, n)
				continue
			}
		}
		if !strings.Contains(err.Error(), "permission denied for table sec") {
			t.Errorf("%s: %v", q, err)
		}
	}
	for q, want := range map[string]int{"SELECT count(*) FROM vok": 50, "SELECT count(*) FROM vsub": 1} {
		var n int
		if err := conn.QueryRowContext(ctx, q).Scan(&n); err != nil || n != want {
			t.Errorf("%s: %s, want %d", q, fmt.Sprint(n, err), want)
		}
	}
}
