package executor

import (
	"strings"
	"testing"
)

// TestTidScanCost compares cost_tidscan with what PostgreSQL 18.3 printed for the
// same conditions.
func TestTidScanCost(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE TABLE tt (a int, b text)")
	runSQL(t, ctx, "INSERT INTO tt SELECT g, 'x'||g FROM generate_series(1,20000) g")
	for _, tc := range []struct{ cond, want string }{
		{"ctid = '(1,1)'", "(cost=0.00..4.01 rows=1 "},
		{"ctid = '(1,1)' AND a > 3", "(cost=0.00..4.02 rows=1 "},
		{"ctid IN ('(1,1)', '(0,2)')", "(cost=0.00..8.02 rows=2 "},
		{"ctid = '(1,1)' OR ctid = '(0,2)'", "(cost=0.01..8.03 rows=2 "},
		{"(ctid = '(1,1)' OR ctid = '(0,2)') AND a = 1", "(cost=0.01..8.03 rows=1 "},
		{"ctid = ANY ('{\"(1,1)\",\"(0,2)\",\"(0,2)\"}')", "(cost=0.00..12.03 rows=3 "},
	} {
		top := runExplainRows(t, ctx, "EXPLAIN SELECT * FROM tt WHERE "+tc.cond)[0]
		if !strings.HasPrefix(top, "Tid Scan on tt  "+tc.want) {
			t.Errorf("%s: %q, PostgreSQL has %q", tc.cond, top, tc.want)
		}
	}
}
