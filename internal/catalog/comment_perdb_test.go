package catalog

import "testing"

// TestCommentsArePerDatabase pins M0110-0001a1: pg_description is a
// per-database catalog. COMMENT ON SCHEMA public in one database (an OID
// every database shares) is not seen from another; dropping an initdb
// description in one database hides it there only; comments on shared
// objects (databases, roles, tablespaces) stay shared.
func TestCommentsArePerDatabase(t *testing.T) {
	c := NewInMemory()
	const d1, d2 = uint32(16500), uint32(16501)
	seed, ok := c.GetComment(2615, 2200, 0, DefaultDBOid)
	if !ok || seed == "" {
		t.Fatalf("initdb description of public missing: %q %v", seed, ok)
	}
	c.SetComment(2615, 2200, 0, "d2 public", d2)
	if v, _ := c.GetComment(2615, 2200, 0, d2); v != "d2 public" {
		t.Fatalf("d2 comment = %q", v)
	}
	if v, _ := c.GetComment(2615, 2200, 0, DefaultDBOid); v != seed {
		t.Fatalf("COMMENT in d2 changed the default database's: %q", v)
	}
	c.SetComment(2615, 2200, 0, "", d1)
	if _, ok := c.GetComment(2615, 2200, 0, d1); ok {
		t.Fatalf("COMMENT ... IS NULL in d1 must hide the initdb description there")
	}
	if v, _ := c.GetComment(2615, 2200, 0, d2); v != "d2 public" {
		t.Fatalf("d1's drop touched d2: %q", v)
	}
	if v, _ := c.GetComment(2615, 2200, 0, DefaultDBOid); v != seed {
		t.Fatalf("d1's drop touched the default database: %q", v)
	}
	count := func(db uint32, desc string) int {
		n := 0
		for _, r := range c.pgDescriptionRows(db) {
			if r[3] == desc {
				n++
			}
		}
		return n
	}
	if count(d2, "d2 public") != 1 || count(d1, "d2 public") != 0 || count(d1, seed) != 0 || count(DefaultDBOid, seed) != 1 {
		t.Fatalf("pg_description rows not per database")
	}
	// Shared class: one row, seen from every database.
	c.SetComment(1262, 16999, 0, "shared", d1)
	if v, _ := c.GetComment(1262, 16999, 0, d2); v != "shared" {
		t.Fatalf("shared comment not seen from another database: %q", v)
	}
}
