package executor

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestWindowFrameIncrementalMatchesRecompute pins M0122-0012 slice 62:
// evalAggregates keeps a frame aggregate's running state while the
// frame head stays put (PG's eval_windowaggregates) instead of re-aggregating
// every row's frame from its start. Every query here must return exactly
// what the from-scratch path (frameAggIncremental off) returns, for sum /
// count / avg / min / max over int, numeric (small and beyond 64 bits) and
// float8 values with NULLs and a FILTER, in frames whose head is fixed
// (UNBOUNDED PRECEDING, ROWS and GROUPS, tails at CURRENT ROW / k FOLLOWING /
// UNBOUNDED FOLLOWING), whose head slides (restarts), with an EXCLUDE clause
// (always restarts), and over RANGE frames. The aggregates with an inverse transition
// function keep their state when the head slides.
func TestWindowFrameIncrementalMatchesRecompute(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	if err := runDDL(t, ctx, "CREATE TABLE wf (grp int, ord int, i int, n numeric, f float8, b int8, s numeric, v interval, t bool)"); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(62))
	var vals []string
	for g := 0; g < 4; g++ {
		for o := 0; o < 25; o++ {
			iv, nv, fv := fmt.Sprint(rng.Intn(9)-4), fmt.Sprintf("%d.%02d", rng.Intn(50)-25, rng.Intn(100)), fmt.Sprintf("%g", rng.Float64()*10-5)
			if rng.Intn(6) == 0 {
				iv = "NULL"
			}
			if rng.Intn(6) == 0 {
				nv = "NULL"
			}
			if rng.Intn(9) == 0 {
				nv = "123456789012345678901234567890.5"
			}
			if rng.Intn(6) == 0 {
				fv = "NULL"
			}
			pick := func(of ...string) string { return of[rng.Intn(len(of))] }
			bv := pick("9223372036854775807", "-9223372036854775808", "3", "-1", "NULL")
			sv := pick("'NaN'", "'Infinity'", "'-Infinity'", "1.5", "2", "-0.125", "7.50", "NULL")
			vv := pick("'1 mon 3 days'", "'-04:05:06'", "'infinity'", "'2 years'", "'-7 days'", "NULL")
			vals = append(vals, fmt.Sprintf("(%d, %d, %s, %s, %s, %s, %s, %s, %s)", g, o/2, iv, nv, fv, bv, sv, vv, pick("true", "true", "false", "NULL")))
		}
	}
	if err := runDDL(t, ctx, "INSERT INTO wf VALUES "+strings.Join(vals, ", ")); err != nil {
		t.Fatal(err)
	}
	frames := []string{
		"ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW",
		"ROWS BETWEEN UNBOUNDED PRECEDING AND 2 FOLLOWING",
		"ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING",
		"ROWS BETWEEN 2 PRECEDING AND CURRENT ROW",
		"ROWS BETWEEN 1 FOLLOWING AND 3 FOLLOWING",
		"GROUPS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW",
		"GROUPS BETWEEN UNBOUNDED PRECEDING AND 1 FOLLOWING",
		"RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW",
		"RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING",
		"ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW EXCLUDE CURRENT ROW",
		"RANGE BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING",
		"GROUPS BETWEEN 1 PRECEDING AND CURRENT ROW EXCLUDE TIES",
	}
	aggs := []string{"sum(i)", "sum(n)", "sum(f)", "count(*)", "count(n)", "avg(i)", "avg(n)", "min(f)", "max(n)",
		"sum(n) FILTER (WHERE i > 0)", "array_agg(i)", "string_agg(n::text, ',')", "jsonb_agg(i)",
		"sum(b)", "avg(b)", "stddev(b)", "var_pop(i)", "variance(n)", "stddev_pop(n)", "sum(s)", "avg(s)", "var_samp(s)",
		"sum(v)", "avg(v)", "bool_and(t)", "bool_or(t)", "every(t) FILTER (WHERE i > 0)", "sum(i + 1)"}
	for _, fr := range frames {
		var cols []string
		for _, a := range aggs {
			cols = append(cols, fmt.Sprintf("%s OVER (PARTITION BY grp ORDER BY ord %s)", a, fr))
		}
		q := "SELECT grp, ord, " + strings.Join(cols, ", ") + " FROM wf ORDER BY grp, ord, i, n, f"
		for _, ctx.WorkMem = range []int64{600, 0} { // on disk, in memory
			frameAggIncremental = false
			want := runQuery(t, ctx, q)
			frameAggIncremental = true
			got := runQuery(t, ctx, q)
			if len(got) != len(want) || len(got) != 100 {
				t.Fatalf("%s: %d rows incremental, %d recomputed", fr, len(got), len(want))
			}
			for r := range want {
				for c := range want[r] {
					if g, w := got[r][c].Format(), want[r][c].Format(); g != w {
						t.Fatalf("%s row %d col %d: incremental %s, recomputed %s", fr, r, c, g, w)
					}
				}
			}
		}
	}
}
