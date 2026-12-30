package executor

import (
	"strings"
	"testing"
)

// TestBtreeIndexOnTimestampAndDateArrays pins btree indexes over timestamp[]
// and date[] columns (array_ops). The build used to fail with `column "x" is
// not a timestamp at runtime`, because the scalar arms of the key encoder were
// reached for an array column. Expected values are PG 18.3's. M0149-0001h1a52.
func TestBtreeIndexOnTimestampAndDateArrays(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, ddl := range []string{
		`CREATE TABLE a (x timestamp[], d date[])`,
		`INSERT INTO a SELECT ARRAY[timestamp '2000-01-01' + g * interval '1 day', timestamp '1999-01-01'], ARRAY[date '2000-01-01' + g] FROM generate_series(0, 9) g`,
		`CREATE INDEX a_x ON a (x)`,
		`CREATE INDEX a_d ON a (d)`,
	} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	for _, c := range []struct{ q, want string }{
		{`SELECT count(*) FROM a WHERE x = ARRAY[timestamp '2000-01-04', timestamp '1999-01-01']`, "1"},
		{`SELECT count(*) FROM a WHERE d < '{2000-01-05}'`, "4"},
		{`SELECT d FROM a ORDER BY d DESC LIMIT 2`, "{2000-01-10};{2000-01-09}"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.q)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.q, got, c.want)
		}
	}
}
