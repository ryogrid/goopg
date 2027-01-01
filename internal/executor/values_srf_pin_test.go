package executor

import (
	"strings"
	"testing"
)

// TestValuesRejectsSetReturningFunctions pins PG's refusal of a set-returning
// function in a VALUES list (transformValuesClause: "set-returning functions
// are not allowed in VALUES"). M0149-0095 found goopg returning one row
// instead; owner work fixed it. The same function in a select list still
// expands, as in PG.
func TestValuesRejectsSetReturningFunctions(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, q := range []string{
		`VALUES (generate_series(1, 3))`,
		`SELECT * FROM (VALUES (generate_series(1, 3))) v`,
	} {
		err := runDDL(t, ctx, q)
		if err == nil || !strings.Contains(err.Error(), "set-returning functions are not allowed in VALUES") {
			t.Errorf("%s: got %v, want PG's 0A000 set-returning functions are not allowed in VALUES", q, err)
		}
	}
	if got := strings.Join(renderRows(runSQL(t, ctx, `SELECT generate_series(1, 3)`)), ";"); got != "1;2;3" {
		t.Errorf("SELECT generate_series(1, 3): got %q, want 1;2;3", got)
	}
}
