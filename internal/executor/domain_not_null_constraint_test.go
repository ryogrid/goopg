package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestDomainNotNullConstraint pins M0110-0001e: PG 17+ records a domain's
// NOT NULL as a pg_constraint row (contype 'n', domainAddNotNullConstraint)
// named by `CONSTRAINT name NOT NULL` — which goopg's grammar rejected — or
// generated as `<domain>_not_null`. ALTER DOMAIN SET / DROP NOT NULL add and
// remove it, DROP CONSTRAINT and RENAME CONSTRAINT act on it, and COMMENT ON
// CONSTRAINT … ON DOMAIN finds it (002_pg_dump comments on `nn`).
func TestDomainNotNullConstraint(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	im := ctx.Catalog.(*catalog.InMemory)
	mustDDL := func(sql string) {
		t.Helper()
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	dom := func(name string) *catalog.Domain {
		t.Helper()
		d, ok := im.LookupDomain(name, ctx.CurrentDatabaseOid)
		if !ok {
			t.Fatalf("domain %s not found", name)
		}
		return d
	}
	mustDDL(`CREATE DOMAIN dnn AS text DEFAULT '10014' CONSTRAINT nn NOT NULL CHECK (VALUE <> '')`)
	if d := dom("dnn"); !d.NotNull || d.NotNullName != "nn" || d.NotNullOID == 0 {
		t.Fatalf("named NOT NULL: %+v", *d)
	}
	mustDDL(`COMMENT ON CONSTRAINT nn ON DOMAIN dnn IS 'not null'`)
	mustDDL(`CREATE DOMAIN dplain AS int NOT NULL`)
	if d := dom("dplain"); d.NotNullName != "dplain_not_null" || d.NotNullOID == 0 {
		t.Fatalf("generated name: got %q (oid %d)", d.NotNullName, d.NotNullOID)
	}
	mustDDL(`ALTER DOMAIN dplain RENAME CONSTRAINT dplain_not_null TO pnn`)
	if d := dom("dplain"); d.NotNullName != "pnn" {
		t.Fatalf("RENAME CONSTRAINT: got %q", d.NotNullName)
	}
	mustDDL(`ALTER DOMAIN dplain DROP CONSTRAINT pnn`)
	if d := dom("dplain"); d.NotNull || d.NotNullOID != 0 {
		t.Fatalf("DROP CONSTRAINT of the not-null: %+v", *d)
	}
	mustDDL(`CREATE DOMAIN dlater AS int`)
	mustDDL(`ALTER DOMAIN dlater SET NOT NULL`)
	if d := dom("dlater"); d.NotNullName != "dlater_not_null" || d.NotNullOID == 0 {
		t.Fatalf("SET NOT NULL: %+v", *d)
	}
	mustDDL(`ALTER DOMAIN dlater DROP NOT NULL`)
	if d := dom("dlater"); d.NotNull || d.NotNullOID != 0 || d.NotNullName != "" {
		t.Fatalf("DROP NOT NULL: %+v", *d)
	}
	// DefineDomain's NULL-ness clause checks (typecmds.c CONSTR_NOTNULL /
	// CONSTR_NULL), positioned at the offending clause.
	for _, c := range []struct{ sql, code string }{
		{`CREATE DOMAIN dbad1 AS int CONSTRAINT nn1 NOT NULL CONSTRAINT nn2 NOT NULL`, "42P17"},
		{`CREATE DOMAIN dbad2 AS int NOT NULL NULL`, "42601"},
		{`CREATE DOMAIN dbad3 AS int NULL NOT NULL`, "42601"},
	} {
		err := runDDL(t, ctx, c.sql)
		if ee, ok := err.(*ExecError); !ok || ee.Code != c.code || ee.Pos == 0 {
			t.Fatalf("%s: got %v, want %s with a position", c.sql, err, c.code)
		}
	}
}
