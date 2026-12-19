package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestPgDescribeObject pins objectaddress.c getObjectDescription for the
// classes goopg names: relations (kind word, schema-qualified off the
// search_path), columns, roles, policies and schemas; NULL for a missing
// object. scripts/t/020_createdb.pl describes pg_shdepend rows with it.
// M0095-0004m3a.
func TestPgDescribeObject(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	im := ctx.Catalog.(*catalog.InMemory)
	im.RegisterRole("role_foobar")
	for _, q := range []string{
		"CREATE TABLE tab_foobar (id int)",
		"CREATE POLICY pol_foobar ON tab_foobar FOR ALL TO role_foobar",
		"CREATE VIEW v_foobar AS SELECT 1 AS x",
	} {
		if err := runDDL(t, ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for q, want := range map[string]string{
		"SELECT pg_describe_object('pg_class'::regclass, 'tab_foobar'::regclass, 0)":                             "table tab_foobar",
		"SELECT pg_describe_object('pg_class'::regclass, 'tab_foobar'::regclass, 1)":                             "column id of table tab_foobar",
		"SELECT pg_describe_object('pg_class'::regclass, 'v_foobar'::regclass, 0)":                               "view v_foobar",
		"SELECT pg_describe_object('pg_policy'::regclass, oid, 0) FROM pg_policy WHERE polname = 'pol_foobar'":   "policy pol_foobar on table tab_foobar",
		"SELECT pg_describe_object('pg_authid'::regclass, oid, 0) FROM pg_authid WHERE rolname = 'role_foobar'":  "role role_foobar",
		"SELECT pg_describe_object('pg_namespace'::regclass, oid, 0) FROM pg_namespace WHERE nspname = 'public'": "schema public",
	} {
		rows := runQuery(t, ctx, q)
		if len(rows) != 1 || rows[0][0].Format() != want {
			t.Errorf("%s = %v, want %q", q, rows, want)
		}
	}
	if rows := runQuery(t, ctx, "SELECT pg_describe_object('pg_class'::regclass, 999999, 0) IS NULL"); rows[0][0].Format() != "true" && rows[0][0].Format() != "t" {
		t.Errorf("missing object: %v, want NULL", rows)
	}
}
