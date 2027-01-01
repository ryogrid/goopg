package executor

import (
	"strings"
	"testing"
)

// TestAggregateIntGroupLaneMatchesBinaryKeys pins the hashed aggregate's
// int64 group lane (slice 24) against binary keys (groupTable): same groups, same
// aggregate values, and the same output ORDER, since the lane must not change
// which row founds a group or when. The key column mixes spellings of one
// value (2, 2.000, 1.0000000000000000000000 next to 1), negatives and zero.
// One query sees a NULL key mid-stream and one a fraction: both demote the
// lane after many int groups exist, and every group must keep its place.
func TestAggregateIntGroupLaneMatchesBinaryKeys(t *testing.T) {
	ctx := deformW8Fixture(t)
	runSQL(t, ctx, "CREATE TABLE ag (k numeric, i int, s text)")
	runSQL(t, ctx, "INSERT INTO ag SELECT (x * 7919) % 300 - 20, x, 's' || (x % 13) FROM generate_series(1, 3000) x")
	runSQL(t, ctx, "INSERT INTO ag VALUES (2.000, 1, 'a'), (1.0000000000000000000000, 2, 'b'), (-3.00, 3, 'c'), (0.0, 4, 'd')")
	runSQL(t, ctx, "CREATE TABLE agn (k numeric, i int)")
	runSQL(t, ctx, "INSERT INTO agn SELECT x % 50, x FROM generate_series(1, 500) x")
	runSQL(t, ctx, "INSERT INTO agn VALUES (NULL, 7), (NULL, 8)")
	runSQL(t, ctx, "INSERT INTO agn SELECT x % 60, x FROM generate_series(1, 300) x")
	runSQL(t, ctx, "CREATE TABLE agf (k numeric, i int)")
	runSQL(t, ctx, "INSERT INTO agf SELECT x % 40, x FROM generate_series(1, 400) x")
	runSQL(t, ctx, "INSERT INTO agf VALUES (2.5, 1), (2.5, 2)")
	runSQL(t, ctx, "INSERT INTO agf SELECT x % 45, x FROM generate_series(1, 200) x")
	runSQL(t, ctx, "CREATE TABLE igt (k numeric, k8 int8, i int)")
	runSQL(t, ctx, `INSERT INTO igt SELECT (x * 7919) % 40000 - 20000, ((x % 30000)::int8 << 40) - 5, x
		FROM generate_series(1, 120000) x`)
	runSQL(t, ctx, "CREATE TABLE igtd (k numeric, i int)")
	runSQL(t, ctx, "INSERT INTO igtd SELECT x % 9000, x FROM generate_series(1, 30000) x")
	runSQL(t, ctx, "INSERT INTO igtd VALUES (NULL, 1), (2.5, 2), (NULL, 3)")
	runSQL(t, ctx, "INSERT INTO igtd SELECT x % 9500, x FROM generate_series(1, 20000) x")
	for _, tb := range []string{"ag", "agn", "agf", "igt", "igtd"} {
		runSQL(t, ctx, "ANALYZE "+tb)
	}
	for _, q := range []string{
		"SELECT k, count(*), sum(i), max(s) FROM ag GROUP BY k",
		"SELECT i % 97, count(*), min(k) FROM ag GROUP BY i % 97",
		"SELECT k, count(*), sum(i) FROM agn GROUP BY k",
		"SELECT k, count(*), sum(i) FROM agf GROUP BY k",
		"SELECT s, count(*) FROM ag GROUP BY s",
		"SELECT k, count(*), sum(i) FROM igt GROUP BY k",
		"SELECT k8, count(*), min(i) FROM igt GROUP BY k8",
		"SELECT k FROM igt GROUP BY k HAVING sum(i) > 200000",
		"SELECT k, count(*), sum(i) FROM igtd GROUP BY k",
	} {
		got := renderRows(runSQL(t, ctx, q))
		aggIntLaneDisabled = true
		want := renderRows(runSQL(t, ctx, q))
		aggIntLaneDisabled = false
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s: int lane output differs from binary keys (rows %d vs %d)\nlane   %v\nbinary %v", q, len(got), len(want), got, want)
		}
		if len(got) == 0 {
			t.Fatalf("%s: no rows", q)
		}
	}
}
