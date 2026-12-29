package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestSubstringSimilarEscape pins the SQL:2003 SUBSTRING(str SIMILAR pattern
// ESCAPE escape) form end to end,
// against postgres/src/test/regress/expected/strings.out ("T581 regular
// expression substring"). M0134-0070.
func TestSubstringSimilarEscape(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()

	cases := []struct {
		sql      string
		wantNull bool
		want     string
	}{
		{sql: `select substring('abcdefg' similar 'a#"(b_d)#"%' escape '#')`, want: "bcd"},
		{sql: `select substring('abcdefg' similar '#"(b_d)#"%' escape '#')`, wantNull: true},
		{sql: `select substring('abcdefg' similar '%' escape NULL)`, wantNull: true},
		{sql: `select substring(NULL similar '%' escape '#')`, wantNull: true},
		{sql: `select substring('abcdefg' similar NULL escape '#')`, wantNull: true},
		{sql: `select substring('abcdefg' similar 'a#"%#"g' escape '#')`, want: "bcdef"},
		{sql: `select substring('abcdefg' similar 'a|b#"%#"g' escape '#')`, want: "bcdef"},
		{sql: `select substring('abcdefg' similar 'a#"%#"x|g' escape '#')`, want: "bcdef"},
		{sql: `select substring('abcdefg' similar 'a#"%|ab#"g' escape '#')`, want: "bcdef"},
		{sql: `select substring('abcdefg' similar 'a#"%g' escape '#')`, want: "bcdefg"},
		{sql: `select substring('abcdefg' similar 'a%g' escape '#')`, want: "abcdefg"},
		// The middle part takes as much as it can.
		{sql: `select substring('abcdefg' similar 'a*#"%#"g*' escape '#')`, want: "abcdefg"},
	}
	for _, tc := range cases {
		t.Run(tc.sql, func(t *testing.T) {
			advanceStmtCounter(ctx)
			stmts, err := parser.Parse(tc.sql)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.sql, err)
			}
			plan, err := optimizer.Plan(stmts[0], ctx.Catalog)
			if err != nil {
				t.Fatalf("Plan(%q): %v", tc.sql, err)
			}
			op, err := Build(plan)
			if err != nil {
				t.Fatalf("Build(%q): %v", tc.sql, err)
			}
			if err := op.Open(ctx); err != nil {
				t.Fatalf("Open(%q): %v", tc.sql, err)
			}
			rows, err := drainScan(op)
			_ = op.Close()
			if err != nil {
				t.Fatalf("exec(%q): %v", tc.sql, err)
			}
			if len(rows) != 1 || len(rows[0]) != 1 {
				t.Fatalf("%q: want 1x1 result, got %d rows", tc.sql, len(rows))
			}
			d := rows[0][0]
			if tc.wantNull {
				if !d.IsNull() {
					t.Errorf("%q: got %q, want NULL", tc.sql, d.StringValue())
				}
				return
			}
			if d.IsNull() {
				t.Fatalf("%q: got NULL, want %q", tc.sql, tc.want)
			}
			if got := d.StringValue(); got != tc.want {
				t.Errorf("%q: got %q, want %q (PG 18.3)", tc.sql, got, tc.want)
			}
		})
	}
}
