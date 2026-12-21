package catalog

import "testing"

// TestBootstrapSchemaDDLIsPerDatabase pins M0110-0001a: PostgreSQL copies the
// bootstrap pg_namespace rows (public among them) into every database, so
// DROP SCHEMA public / ALTER SCHEMA public RENAME / OWNER TO in one database
// must leave every other database's public alone. goopg kept the bootstrap
// schemas in one shared set, and a DROP SCHEMA public in any database deleted
// public from all of them (002_pg_dump: "schema with OID 2200 does not
// exist").
func TestBootstrapSchemaDDLIsPerDatabase(t *testing.T) {
	c := NewInMemory()
	const d1, d2, d3 = uint32(16500), uint32(16501), uint32(16502)

	c.UnregisterSchema("public", d1)
	if c.SchemaExists("public", d1) {
		t.Fatalf("public still visible in d1 after DROP SCHEMA public there")
	}
	for _, db := range []uint32{DefaultDBOid, d2} {
		if c.SchemaOID("public", db) != publicSchemaOID {
			t.Fatalf("DROP SCHEMA public in d1 changed public in db %d (oid %d)", db, c.SchemaOID("public", db))
		}
	}
	for _, r := range c.allSchemasLocked(d1) {
		if r.name == "public" {
			t.Fatalf("d1's pg_namespace rows still list public")
		}
	}

	// CREATE SCHEMA public after the DROP is a new schema of d1 only, with a
	// new OID and an ordinary owner.
	c.RegisterSchema("public", d1)
	if oid := c.SchemaOID("public", d1); oid == 0 || oid == publicSchemaOID {
		t.Fatalf("re-created public in d1: oid %d, want a new user OID", oid)
	}
	if got := c.SchemaOwnerOID("public", d1); got != 10 {
		t.Fatalf("re-created public owner %d, want the bootstrap superuser default 10", got)
	}
	if c.SchemaOID("public", d2) != publicSchemaOID || c.SchemaOwnerOID("public", d2) != pgDatabaseOwnerRoleOID {
		t.Fatalf("re-creating public in d1 changed d2's public")
	}

	// ALTER SCHEMA public OWNER TO in d2 only.
	if !c.SetSchemaOwner("public", 16600, d2) {
		t.Fatalf("SetSchemaOwner(public, d2) = false")
	}
	if c.SchemaOwnerOID("public", DefaultDBOid) != pgDatabaseOwnerRoleOID {
		t.Fatalf("ALTER SCHEMA public OWNER in d2 changed the default database's owner")
	}

	// ALTER SCHEMA public RENAME in d3 keeps OID and owner under the new
	// name there, and changes nothing elsewhere.
	if _, err := c.RenameSchema("public", "pub3", d3); err != nil {
		t.Fatalf("RenameSchema: %v", err)
	}
	if c.SchemaExists("public", d3) || c.SchemaOID("pub3", d3) != publicSchemaOID {
		t.Fatalf("d3 after rename: public=%v pub3 oid=%d", c.SchemaExists("public", d3), c.SchemaOID("pub3", d3))
	}
	if c.SchemaOwnerOID("pub3", d3) != pgDatabaseOwnerRoleOID {
		t.Fatalf("renamed public lost its owner: %d", c.SchemaOwnerOID("pub3", d3))
	}
	if c.SchemaOID("public", DefaultDBOid) != publicSchemaOID || c.SchemaExists("pub3", DefaultDBOid) {
		t.Fatalf("rename in d3 leaked into the default database")
	}
	// The shared set is untouched, so the many public fallbacks still name
	// OID 2200.
	if c.BootstrapSchemas()["public"] != publicSchemaOID {
		t.Fatalf("bootstrap set lost public")
	}
}

// TestBootstrapSchemaRecoveryReload pins the restart side of M0110-0001a: the
// reload hides a bootstrap schema whose row is gone from a database's heap,
// and a bootstrap row reloaded under its own name and OID unhides it.
func TestBootstrapSchemaRecoveryReload(t *testing.T) {
	c := NewInMemory()
	const d1 = uint32(16500)
	c.HideBootstrapSchemaDuringRecovery("public", d1)
	if c.SchemaExists("public", d1) || !c.SchemaExists("public", DefaultDBOid) {
		t.Fatalf("HideBootstrapSchemaDuringRecovery must hide public in d1 only")
	}
	c.RegisterSchemaDuringRecovery("public", publicSchemaOID, d1)
	if c.SchemaOID("public", d1) != publicSchemaOID {
		t.Fatalf("reloading public's own row must unhide it")
	}
	// A re-created public (user OID) reloads as d1's own schema and leaves
	// the shared entry alone.
	c.RegisterSchemaDuringRecovery("public", 16700, d1)
	if c.SchemaOID("public", d1) != 16700 || c.SchemaOID("public", DefaultDBOid) != publicSchemaOID {
		t.Fatalf("re-created public reload: d1=%d default=%d", c.SchemaOID("public", d1), c.SchemaOID("public", DefaultDBOid))
	}
}
