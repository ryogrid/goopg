package executor

import (
	"strings"
	"testing"
)

// TestFromSetReturningFunctionsTakeLateralArguments pins FROM-clause set-
// returning functions whose argument is a column of an earlier FROM item (an
// implicit LATERAL reference, as PG's transformRangeFunction allows). The
// function runs once per outer row. M0149-0016k found
// `FROM t, regexp_split_to_table(t.x, ',')` failing with "column ref f/0 on
// nil slot" and asked for the other FROM SRF nodes to be checked too; owner
// work fixed them. Expected values are PG 18.3's.
func TestFromSetReturningFunctionsTakeLateralArguments(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, ddl := range []string{`CREATE TABLE lt (id int, x text, n int, a int[])`,
		`INSERT INTO lt VALUES (1, 'a,b', 2, '{10,20}'), (2, 'c', 1, '{30}')`} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	for _, c := range []struct{ q, want string }{
		{`SELECT lt.id, s FROM lt, regexp_split_to_table(lt.x, ',') s ORDER BY 1, 2`, "1|a;1|b;2|c"},
		{`SELECT lt.id, s FROM lt, string_to_table(lt.x, ',') s ORDER BY 1, 2`, "1|a;1|b;2|c"},
		{`SELECT lt.id, u FROM lt, unnest(lt.a) u ORDER BY 1, 2`, "1|10;1|20;2|30"},
		{`SELECT lt.id, g FROM lt, generate_series(1, lt.n) g ORDER BY 1, 2`, "1|1;1|2;2|1"},
		{`SELECT lt.id, m[1] FROM lt, regexp_matches(lt.x, '[a-z]', 'g') m ORDER BY 1, 2`, "1|a;1|b;2|c"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.q)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.q, got, c.want)
		}
	}
}
