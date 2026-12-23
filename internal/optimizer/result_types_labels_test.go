package optimizer

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestResultTypesAndLabels pins result types and labels that PG 18.3
// reports via RowDescription (psql \gdesc): name-returning builtins, the
// abs / gcd / lcm / div overloads, and FigureColnameInternal's CASE and
// COLLATE arms applied to the parsed expression. Each want is PG's
// "label:type" list. M0149-0001h1a41.
func TestResultTypesAndLabels(t *testing.T) {
	c := catalog.NewInMemory()
	if _, err := c.CreateTable(parser.ObjectName{Name: "rt"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}, Ordinal: 0},
		{Name: "vc", Type: catalog.Type{Name: "varchar", Args: []int64{5}}, Ordinal: 1},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ sql, want string }{
		{"select current_user, session_user, current_schema()", "current_user:name session_user:name current_schema:name"},
		{"select abs(-1), abs(-1::int2), abs(-1::int8), abs(-1.5::float8), abs(1.5::numeric)", "abs:int4 abs:int2 abs:int8 abs:float8 abs:numeric"},
		{"select gcd(4, 6), gcd(4::int8, 6), lcm(4::numeric, 6), div(7, 2)", "gcd:int4 gcd:int8 lcm:numeric div:numeric"},
		{`select case when true then vc end, vc collate "C" from rt`, "case: vc:"},
		{"select case when a > 0 then vc else vc end from rt", "vc:"},
	} {
		stmts, err := parser.Parse(tc.sql)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.sql, err)
		}
		node, err := Plan(stmts[0], c)
		if err != nil {
			t.Fatalf("plan %q: %v", tc.sql, err)
		}
		var got []string
		for _, sc := range node.Output() {
			typ := sc.Type.Name
			if strings.HasSuffix(tc.want, ":") || strings.Contains(tc.want, ": ") {
				typ = "" // label-only cases
			}
			got = append(got, sc.Name+":"+typ)
		}
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%s: got %s, want %s", tc.sql, g, tc.want)
		}
	}
}
