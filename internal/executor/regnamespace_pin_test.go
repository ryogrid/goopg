package executor

import (
	"strings"
	"testing"
)

// TestRegnamespaceInputOutput pins regnamespacein / regnamespaceout
// (regproc.c): a schema name resolves to its OID, an OID prints as the
// schema's quoted name, a dangling OID prints as the number, a qualified name
// is 42602 and a missing schema 3F000. The values are read through ::text,
// which runs regnamespaceout (the test fixture skips the wire output step). M0149-0001i found regnamespace
// unresolved text; owner work fixed it. Expected values are PG 18.3's.
func TestRegnamespaceInputOutput(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, c := range []struct{ q, want string }{
		{`SELECT 'public'::regnamespace::oid, 99::regnamespace::text, 'pg_catalog'::regnamespace::text, 2200::regnamespace::text`, "2200|pg_toast|pg_catalog|public"},
		{`SELECT 123456::regnamespace::text`, "123456"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.q)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.q, got, c.want)
		}
	}
	for _, c := range []struct{ q, code string }{
		{`SELECT 'nosuch'::regnamespace`, "3F000"},
		{`SELECT 'a.b'::regnamespace`, "42602"},
	} {
		err := runDDL(t, ctx, c.q)
		if err == nil || !strings.Contains(err.Error(), c.code) {
			t.Errorf("%s: got %v, want SQLSTATE %s", c.q, err, c.code)
		}
	}
	if err := runDDL(t, ctx, `CREATE TABLE rn (n regnamespace)`); err != nil {
		t.Fatal(err)
	}
	if err := runDDL(t, ctx, `INSERT INTO rn VALUES ('public'), ('pg_catalog'), (99)`); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(renderRows(runSQL(t, ctx, `SELECT n::text, n::oid AS o FROM rn ORDER BY o`)), ";"), "pg_catalog|11;pg_toast|99;public|2200"; got != want {
		t.Errorf("regnamespace column: got %q, want PG's %q", got, want)
	}
}
