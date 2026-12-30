package executor

import (
	"strings"
	"testing"
)

// TestRangeBehaviourMatchesPG pins the range behaviour M0149-0001h1a86 listed
// as missing; owner work has since made every item match PG 18.3 (expected
// values are PG's):
//   - range_eq compares bounds with the subtype: numrange(1.50, 2) = numrange(1.5, 2);
//   - ORDER BY over a range column sorts by range_cmp, not by the text;
//   - isempty, lower_inc, upper_inf, lower_inf, range_merge exist;
//   - operators over a user-defined range type and its multirange resolve.
func TestRangeBehaviourMatchesPG(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	if err := runDDL(t, ctx, `CREATE TYPE fr AS RANGE (subtype = float8)`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ q, want string }{
		{`SELECT numrange(1.50, 2) = numrange(1.5, 2)`, "t"},
		{`SELECT r FROM (VALUES (int4range(1,20)), (int4range(1,3)), (int4range(0,1))) v(r) ORDER BY r`, "[0,1);[1,3);[1,20)"},
		{`SELECT isempty(int4range(1,1)), lower_inc(int4range(1,3)), upper_inf(int4range(1,NULL)), lower_inf(int4range(NULL,3))`, "t|t|t|t"},
		{`SELECT range_merge(int4range(1,3), int4range(5,7))`, "[1,7)"},
		{`SELECT fr(1,2) && fr(1.5,3), fr(1,2) @> 1.5::float8, fr(1,2) + fr(2,3), fr(1,5) * fr(2,3), fr(1,5) - fr(3,7)`, "t|t|[1,3)|[2,3)|[1,3)"},
		{`SELECT fr(1,2) < fr(1,3), fr(1,2) << fr(3,4), fr(1,2) -|- fr(2,3)`, "t|t|t"},
		{`SELECT r FROM (VALUES (fr(1,20)), (fr(1,3)), (fr(0,1))) v(r) ORDER BY r`, "[0,1);[1,3);[1,20)"},
		{`SELECT fr_multirange(fr(1,2)) + fr_multirange(fr(3,4)), fr_multirange(fr(1,5)) - fr_multirange(fr(2,3)), fr_multirange(fr(1,2), fr(3,4)) @> fr(3.1,3.2)`, "{[1,2),[3,4)}|{[1,2),[3,5)}|t"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.q)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.q, got, c.want)
		}
	}
}
