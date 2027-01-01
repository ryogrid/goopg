package executor

import (
	"strings"
	"testing"
)

// TestSystemColumnsOnEveryTable pins PG's system columns xmin, xmax, cmin,
// cmax, ctid and tableoid on an ordinary table. M0149-0016d found xmin
// rejected with `column xmin does not exist`; owner work fixed it. Expected
// values follow PG 18.3: a live row of a committed insert has xmax 0, equal
// cmin and cmax (the inserting command id; the fixture's statement number, so
// only its form is checked), ctid (0,n) and tableoid the table's OID.
func TestSystemColumnsOnEveryTable(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, ddl := range []string{`CREATE TABLE sc (x text)`, `INSERT INTO sc VALUES ('a'), ('b')`} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	q := `SELECT xmin::text <> '0', xmax::text, cmin::text ~ '^[0-9]+$' AND cmin = cmax, ctid::text, tableoid = 'sc'::regclass::oid, x FROM sc ORDER BY x`
	if got, want := strings.Join(renderRows(runSQL(t, ctx, q)), ";"), "t|0|t|(0,1)|t|a;t|0|t|(0,2)|t|b"; got != want {
		t.Errorf("got %q, want PG's %q", got, want)
	}
}
