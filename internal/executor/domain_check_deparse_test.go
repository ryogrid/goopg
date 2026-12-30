package executor

import (
	"strings"
	"testing"
)

// TestDomainCheckDeparseCastsAndParens pins the pg_get_constraintdef text of a
// domain CHECK: each operand parenthesised, OR upper-cased and the untyped
// literals cast to the operand type, as get_rule_expr prints a
// CoerceToDomainValue-bearing predicate. 002_pg_dump compares the dumped
// us_postal_code domain against exactly this text. Expected values are PG
// 18.3's. M0110-0001e3.
func TestDomainCheckDeparseCastsAndParens(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, ddl := range []string{
		`CREATE DOMAIN us_postal_code AS text CHECK (VALUE ~ '^\d{5}$' OR VALUE ~ '^\d{5}-\d{4}$')`,
		`CREATE DOMAIN small_pos AS int CHECK (VALUE > 0 AND VALUE < 100)`,
	} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	for _, c := range []struct{ name, want string }{
		{"us_postal_code_check", `CHECK (((VALUE ~ '^\d{5}$'::text) OR (VALUE ~ '^\d{5}-\d{4}$'::text)))`},
		{"small_pos_check", `CHECK (((VALUE > 0) AND (VALUE < 100)))`},
	} {
		q := "SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = '" + c.name + "'"
		if got := strings.Join(renderRows(runSQL(t, ctx, q)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.name, got, c.want)
		}
	}
}
