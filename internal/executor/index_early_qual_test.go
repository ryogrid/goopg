package executor

import (
	"strings"
	"testing"
)

// An index scan that judges the condition of the Filter above it must return the rows
// that the Filter alone returns, for NULLs, values out of line, errors in rows that the
// condition does not reach, and columns on both sides of those that it reads.
func TestIndexScanEarlyQual(t *testing.T) {
	ctx := deformW8Fixture(t)
	runSQL(t, ctx, "CREATE TABLE eq (a int, n numeric, b int, big text, d date, z int, tail text)")
	runSQL(t, ctx, `INSERT INTO eq SELECT x, x / 7.0, nullif(x % 5, 3),
		CASE WHEN x % 11 = 0 THEN (SELECT string_agg(md5((x * 1000 + g)::text), '') FROM generate_series(1, 120) g) ELSE 's' || x % 4 END,
		CASE WHEN x % 13 > 0 THEN DATE '2020-01-01' + x % 40 END, x % 3, 't' || x FROM generate_series(1, 6000) x`)
	runSQL(t, ctx, "CREATE INDEX eq_a ON eq (a)")
	runSQL(t, ctx, "ANALYZE eq")
	early := 0
	for _, cond := range []string{
		"b = 2", "b IS NULL", "d > DATE '2020-01-20'", "d < '2020-01-20' AND b <> 1", "big = 's1'", "big > 's' OR b = 1",
		"n < 20", "tail = 't50'", "z <> 0 AND 10 / nullif(z, 0) > 5", "b IN (1, 4)", "a % 2 = 0 AND z = 1",
	} {
		for _, list := range []string{"a, n, b, length(big), d, z, tail", "a", "tail, n", "count(*), sum(z)"} {
			q := "SELECT " + list + " FROM eq WHERE a BETWEEN 20 AND 60 AND " + cond
			plan, err := testPlanDeform(t, ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(q, "SELECT a,") && countEarlyQuals(mustBuildDeform(t, plan)) > 0 {
				early++
			}
			got := sortedRowValues(t, ctx, q)
			scanPrefilterForceLate.Store(true)
			want := sortedRowValues(t, ctx, q)
			scanPrefilterForceLate.Store(false)
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("%s: %d rows, the Filter alone gives %d", q, len(got), len(want))
			}
			if len(want) == 0 {
				t.Errorf("%s: no rows", q)
			}
		}
	}
	if early < 8 {
		t.Errorf("only %d conditions are judged by the scan", early)
	}
}

func countEarlyQuals(op Operator) int {
	switch o := op.(type) {
	case *filterOp:
		if o.early != nil {
			return 1
		}
		return countEarlyQuals(o.child)
	case *projectOp:
		return countEarlyQuals(o.child)
	}
	return 0
}
