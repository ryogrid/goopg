package catalog

import "testing"

// TestSystemRelNamesAndCatalogPgIndexRows pins the seeded system-relation
// lookups regclassin / regclassout fall back to, and the catalog indexes'
// pg_index rows (M0095-0004n2a): scripts/t/090_reindexdb.pl snapshots
// pg_constraint_oid_index and pg_constraint's TOAST index through pg_class
// joined with pg_index, and renders them with ::regclass.
func TestSystemRelNamesAndCatalogPgIndexRows(t *testing.T) {
	for _, c := range []struct {
		oid          uint32
		schema, name string
	}{
		{2667, "pg_catalog", "pg_constraint_oid_index"},
		{2832, "pg_toast", "pg_toast_2606"},
		{2833, "pg_toast", "pg_toast_2606_index"},
		{13456, "information_schema", "sql_features"},
	} {
		s, n, ok := SystemRelNameByOID(c.oid)
		if !ok || s != c.schema || n != c.name {
			t.Errorf("SystemRelNameByOID(%d) = %q.%q %v, want %q.%q", c.oid, s, n, ok, c.schema, c.name)
		}
		if oid, ok := SystemRelOIDByName(c.schema, c.name); !ok || oid != c.oid {
			t.Errorf("SystemRelOIDByName(%q, %q) = %d %v, want %d", c.schema, c.name, oid, ok, c.oid)
		}
	}
	if _, _, ok := SystemRelNameByOID(16384); ok {
		t.Error("SystemRelNameByOID(16384) found a user-range OID")
	}

	c := NewInMemory()
	want := map[string]string{"2667": "2606", "2833": "2832"} // indexrelid → indrelid
	for _, r := range c.PGIndexRowsForDBOid(DefaultDBOid) {
		if len(r) != 22 {
			t.Fatalf("pg_index row has %d columns, want 22: %v", len(r), r)
		}
		if rel, ok := want[r[0]]; ok {
			if r[1] != rel {
				t.Errorf("pg_index %s indrelid = %s, want %s", r[0], r[1], rel)
			}
			delete(want, r[0])
		}
	}
	if len(want) != 0 {
		t.Errorf("pg_index rows missing for %v", want)
	}
}
