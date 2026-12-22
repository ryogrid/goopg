package catalog

import (
	"strconv"
	"testing"
)

// TestCatalogRelFileNodeMap pins M0095-0004n2e1: REINDEX of a non-mapped
// system index (pg_constraint_oid_index, 2667) gives it a new relfilenode in
// one database's catalog only. The map is keyed by catalog heap database —
// the postgres database's files (base/5, mirrored from base/1) share the
// default namespace's entry, the shared catalogs (0) have their own — and
// pg_class renders the new relfilenode for that database alone.
func TestCatalogRelFileNodeMap(t *testing.T) {
	c := NewInMemory()
	const idx, other = uint32(2667), uint32(16500)
	if got := c.CatalogRelFileNode(DefaultDBOid, idx); got != idx {
		t.Fatalf("fresh relfilenode %d, want the OID %d", got, idx)
	}
	undo := c.SetCatalogRelFileNode(PostgresDBOid, idx, 16900)
	if got := c.CatalogRelFileNode(DefaultDBOid, idx); got != 16900 {
		t.Fatalf("postgres (5) and default (1) must share the entry: got %d", got)
	}
	if got := c.CatalogRelFileNode(other, idx); got != idx {
		t.Fatalf("another database's catalog moved too: %d", got)
	}
	if got := c.CatalogRelFileNode(0, idx); got != idx {
		t.Fatalf("the shared catalogs' key moved too: %d", got)
	}
	relfilenode := func(db uint32) string {
		for _, r := range c.PGClassRowsForDBOid(db) {
			if r[0] == strconv.Itoa(int(idx)) {
				return r[7]
			}
		}
		t.Fatalf("no pg_class row for %d in db %d", idx, db)
		return ""
	}
	if got := relfilenode(DefaultDBOid); got != "16900" {
		t.Fatalf("pg_class.relfilenode in the default database = %s, want 16900", got)
	}
	if got := relfilenode(other); got != "2667" {
		t.Fatalf("pg_class.relfilenode in another database = %s, want 2667", got)
	}
	undo()
	if got := c.CatalogRelFileNode(DefaultDBOid, idx); got != idx {
		t.Fatalf("undo left %d", got)
	}
	// Setting the OID back clears the entry.
	c.SetCatalogRelFileNode(DefaultDBOid, idx, 17000)
	c.SetCatalogRelFileNode(DefaultDBOid, idx, idx)
	if len(c.catalogFileNodes[DefaultDBOid]) != 0 {
		t.Fatalf("relfilenode == oid must clear the entry")
	}
}
