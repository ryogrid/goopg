package executor

import (
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestShellResultTypeGoesToItsSchema: a C/internal function whose result type
// is not defined yet makes the shell in the schema the name is qualified with
// (compute_return_type → QualifiedNameGetCreationNamespace → TypeShellMake),
// and its notices print the name as written (TypeNameToString). Before the
// fix `RETURNS dump_test.int42` made public.int42, so 002_pg_dump's
// `int42_out(dump_test.int42)` failed 42704. M0110-0001g.
func TestShellResultTypeGoesToItsSchema(t *testing.T) {
	ctx, _, cleanup := newStorageFixture(t)
	defer cleanup()
	var notices []string
	ctx.SendNotice = func(severity, code, msg, detail, hint, where string) {
		notices = append(notices, msg)
	}
	for _, sql := range []string{
		"CREATE SCHEMA dump_test",
		"CREATE FUNCTION dump_test.int42_in(cstring) RETURNS dump_test.int42 AS 'int4in' LANGUAGE internal STRICT IMMUTABLE",
		"CREATE FUNCTION dump_test.int42_in2(cstring) RETURNS dump_test.int42 AS 'int4in' LANGUAGE internal STRICT IMMUTABLE",
		"CREATE FUNCTION dump_test.int42_out(dump_test.int42) RETURNS cstring AS 'int4out' LANGUAGE internal STRICT IMMUTABLE",
		"CREATE TYPE dump_test.int42 (internallength = 4, input = dump_test.int42_in, output = dump_test.int42_out, alignment = int4, passedbyvalue)",
	} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	im := ctx.Catalog.(*catalog.InMemory)
	ct := im.LookupCompositeType("int42", ctx.CurrentDatabaseOid)
	if ct == nil || ct.Base == nil || !ct.Base.Defined {
		t.Fatalf("int42 = %+v, want a defined base type", ct)
	}
	if ns := im.SchemaNameForOID(ct.NamespaceOID); ns != "dump_test" {
		t.Errorf("int42 namespace = %q, want dump_test", ns)
	}
	for _, want := range []string{
		`type "dump_test.int42" is not yet defined`,
		"return type dump_test.int42 is only a shell",
		"argument type dump_test.int42 is only a shell",
	} {
		if !slices.Contains(notices, want) {
			t.Errorf("notices = %q, missing %q", notices, want)
		}
	}
}
