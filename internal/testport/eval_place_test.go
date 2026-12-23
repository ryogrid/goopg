package testport

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_LimitBounds covers recompute_limits (nodeLimit.c): bounds are
// evaluated before the subplan runs, a negative one is an error, and LIMIT 0
// runs nothing, though the privileges are still checked. The results are
// PostgreSQL 18.3's.
func TestPort_LimitBounds(t *testing.T) {
	c := newCluster(t, "limitbounds")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, conn := scConn(t, c, ctx)
	defer db.Close()
	defer conn.Close()

	run := func(q string) string {
		rows, err := conn.QueryContext(ctx, q)
		if err != nil {
			return "ERROR: " + strings.TrimPrefix(err.Error(), "pq: ")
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
		if err := rows.Err(); err != nil {
			return "ERROR: " + strings.TrimPrefix(err.Error(), "pq: ")
		}
		return fmt.Sprint(out)
	}
	for _, q := range []string{
		"CREATE TABLE lb (a int)",
		"INSERT INTO lb SELECT generate_series(1, 200)",
		"CREATE SEQUENCE lbs",
		"CREATE ROLE lbr",
	} {
		if got := run(q); got != "[]" {
			t.Fatalf("%s: %s", q, got)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"SELECT a FROM lb LIMIT (SELECT -1)", "ERROR: LIMIT must not be negative"},
		{"SELECT a FROM lb ORDER BY a OFFSET (SELECT -1)", "ERROR: OFFSET must not be negative"},
		{"SELECT a FROM lb ORDER BY a LIMIT (SELECT 2) OFFSET (SELECT 3)", "[4 5]"},
		{"SELECT a FROM lb ORDER BY a DESC LIMIT NULL OFFSET 198", "[2 1]"},
		{"SELECT a FROM (SELECT a FROM lb UNION ALL SELECT a FROM lb) q ORDER BY a DESC LIMIT 3", "[200 200 199]"},
		// The bound of a sort that runs again changes.
		{"SELECT array(SELECT a FROM lb i ORDER BY a DESC LIMIT o.a)::text FROM lb o WHERE a < 4", "[{200} {200,199} {200,199,198}]"},
		{"SELECT nextval('lbs') FROM (SELECT a FROM lb ORDER BY 1/(a - 1) LIMIT 0) q", "[]"},
		{"SELECT nextval('lbs') FROM lb ORDER BY 1 LIMIT 0", "[]"},
		{"SELECT nextval('lbs')", "[1]"},
		{"SET ROLE lbr", "[]"},
		{"SELECT a FROM lb LIMIT 0", "ERROR: permission denied for table lb"},
		{"SELECT a FROM lb ORDER BY a LIMIT 0", "ERROR: permission denied for table lb"},
		{"RESET ROLE", "[]"},
	} {
		if got := run(tc.sql); !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s\n got %s\nwant %s", tc.sql, got, tc.want)
		}
	}
}
