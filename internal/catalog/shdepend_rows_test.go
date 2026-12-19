package catalog

import (
	"reflect"
	"strconv"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// TestPGShdependRows pins the derived pg_shdepend rows (M0095-0004m3, the
// rows scripts/t/020_createdb.pl test 28 reads after CREATE DATABASE … TEMPLATE):
// a relation owned by a non-pinned role gives an 'o' row, each non-PUBLIC
// policy role an 'r' row, a pinned owner (the bootstrap superuser) or the
// PUBLIC policy role nothing, and every database's objects carry that
// database's oid as dbid.
func TestPGShdependRows(t *testing.T) {
	c := NewInMemory()
	c.RegisterRole("role_foobar")
	role, ok := c.RoleOID("role_foobar")
	if !ok {
		t.Fatal("role_foobar not registered")
	}
	add := func(db uint32, tbl *Table) {
		c.mu.Lock()
		c.getOrCreateNS(db).tables["public."+tbl.Name] = tbl
		c.mu.Unlock()
	}
	for _, db := range []uint32{16385, 16391} {
		add(db, &Table{Schema: "public", Name: "tab_foobar", OID: 16387, Owner: "role_foobar",
			Policies: []PolicyInfo{{Name: "pol_foobar", OID: 16390, Roles: []uint32{role}}}})
		add(db, &Table{Schema: "public", Name: "tab_super", OID: 16400, Owner: "postgres",
			Policies: []PolicyInfo{{Name: "pol_public", OID: 16401, Roles: []uint32{0}}}})
		add(db, &Table{Schema: "public", Name: "tab_default", OID: 16402})
	}
	r := strconv.FormatUint(uint64(role), 10)
	want := [][]string{
		{"16385", "1259", "16387", "0", "1260", r, "o"},
		{"16385", "3256", "16390", "0", "1260", r, "r"},
		{"16391", "1259", "16387", "0", "1260", r, "o"},
		{"16391", "3256", "16390", "0", "1260", r, "r"},
	}
	if got := c.PGShdependRows(); !reflect.DeepEqual(got, want) {
		t.Fatalf("PGShdependRows() =\n%v\nwant\n%v", got, want)
	}
	view, found := c.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_shdepend"})
	if !found || view.VirtualRows == nil {
		t.Fatal("pg_shdepend view missing")
	}
	if got := view.VirtualRows(); !reflect.DeepEqual(got, want) {
		t.Fatalf("pg_shdepend VirtualRows() = %v, want %v", got, want)
	}
}
