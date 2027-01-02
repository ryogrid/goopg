package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RegtypeUserArrayName: regtypein finds a user type's array by its
// pg_type typname "_name" (typenameTypeId), as it finds "name[]": for a
// domain, enum, composite, range and a table's rowtype, qualified and on
// search_path, and not when the element's schema is off the path.
// M0150-0138; output is PG 18.3's.
func TestPort_RegtypeUserArrayName(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "regtypeuserarray")
	n.Start()

	n.SafePSQL("postgres", `CREATE DOMAIN dn AS numeric(4,1);
create type en as enum ('a');
create type cp as (a int);
create type rg as range (subtype = int4);
create table tb(a int);
create schema s; create domain s.sd as int`)
	for _, tc := range []struct{ sql, want string }{
		{"select '_dn'::regtype, '_en'::regtype, '_cp'::regtype, '_rg'::regtype, '_tb'::regtype", "dn[]|en[]|cp[]|rg[]|tb[]"},
		{"select '_dn'::regtype::oid = 'dn[]'::regtype::oid, '_tb'::regtype::oid = 'tb[]'::regtype::oid", "t|t"},
		{"select 's._sd'::regtype", "s.sd[]"},
		{"set search_path = s, public; select '_sd'::regtype", "sd[]"},
		{"select to_regtype('_dn'), to_regtype('public._en'), to_regtype('_nope') is null", "dn[]|en[]|t"},
		{"select '_int4'::regtype", "integer[]"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}
	for _, sql := range []string{"select '_sd'::regtype", "select '_nosuch'::regtype"} {
		if out, err := n.PSQL("postgres", sql); err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("%s: %q, %v", sql, out, err)
		}
	}
}
