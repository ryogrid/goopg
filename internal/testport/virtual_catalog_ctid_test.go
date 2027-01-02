package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_VirtualCatalogCtid pins M0150-0146: the catalogs goopg serves from
// memory (pg_class, pg_namespace, pg_proc, pg_index, pg_database, pg_authid,
// pg_depend, pg_description, …) answer ctid with the TID of the row's tuple
// in the catalog heap, as PostgreSQL does, also through a join, a sublink,
// in another database and after the row is rewritten by DDL. Before, every
// row had a NULL ctid.
func TestPort_VirtualCatalogCtid(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "virtualcatalogctid")
	n.Start()

	for _, c := range []string{"pg_class", "pg_namespace", "pg_proc", "pg_index", "pg_database", "pg_authid",
		"pg_operator", "pg_depend", "pg_description", "pg_opclass", "pg_cast", "pg_am"} {
		got := n.SafePSQL("postgres", "select count(*) filter (where ctid is null) = 0 and count(distinct ctid) = count(*) and count(*) > 0 from "+c)
		if got != "t" {
			t.Errorf("%s: every row has its own non-NULL ctid: got %q", c, got)
		}
	}
	n.SafePSQL("postgres", "create table vc(a int); create database vcdb")
	for _, tc := range []struct{ db, sql, want string }{
		{"postgres", "select count(*) filter (where c.ctid is null), count(distinct c.ctid) = count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace", "0|t"},
		{"postgres", "select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace where n.ctid is null", "0"},
		{"postgres", "select (select p.ctid is not null) from pg_proc p where proname = 'int4pl'", "t"},
		{"postgres", "select count(*) from pg_class where ctid = (select ctid from pg_class where relname = 'vc')", "1"},
		{"vcdb", "select count(*) filter (where ctid is null) from pg_class", "0"},
	} {
		if got := n.SafePSQL(tc.db, tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}
	before := n.SafePSQL("postgres", "select ctid from pg_class where relname = 'vc'")
	n.SafePSQL("postgres", "alter table vc rename to vc2")
	after := n.SafePSQL("postgres", "select ctid from pg_class where relname = 'vc2'")
	if after == "" || after == before {
		t.Errorf("ALTER TABLE RENAME writes a new pg_class row version: ctid %q -> %q", before, after)
	}
	n.Restart()
	if got := n.SafePSQL("postgres", "select ctid from pg_class where relname = 'vc2'"); got != after {
		t.Errorf("after restart: ctid %q, want %q", got, after)
	}
}
