package executor

import (
	"strings"
	"testing"
)

// TestWholeRowPgTypeofIsTheRelationRowtype: a whole-row reference to a table
// or a view is a Var of the relation's rowtype (pg_class.reltype), so
// pg_typeof reports the relation's type, as it does for `rel.*` and for a
// grouped whole-row reference; a row constructor and a derived table's row
// stay `record`. goopg reported text for all of them. Each want is
// PG 18.3's answer. M0149-0001h1a36.
func TestWholeRowPgTypeofIsTheRelationRowtype(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE TABLE wr1 (a int, b text)")
	runSQL(t, ctx, "INSERT INTO wr1 VALUES (1, 'x')")
	runSQL(t, ctx, "CREATE VIEW wrv AS SELECT * FROM wr1")
	for _, c := range []struct{ query, want string }{
		{"SELECT pg_typeof(wr1)::text, pg_typeof(wr1.*)::text FROM wr1", "wr1|wr1"},
		{"SELECT pg_typeof(v)::text FROM wrv v", "wrv"},
		{"SELECT pg_typeof(x)::text, count(*) FROM wr1 x GROUP BY x", "wr1|1"},
		{"SELECT pg_typeof(ROW(1, 2))::text", "record"},
		{"SELECT pg_typeof(d)::text FROM (SELECT 1 AS z) d", "record"},
		{"SELECT pg_typeof(wr1)::oid = 'wr1'::regtype::oid FROM wr1", "t"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.query)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.query, got, c.want)
		}
	}
}
