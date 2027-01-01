package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ViewReturnRule: every view and materialized view has its _RETURN
// rule row in pg_rewrite (DefineQueryRewrite): ev_type '1', is_instead, an
// OID drawn right after the relation's rowtype and kept by a rename, the same
// across a restart, gone with DROP. M0150-0123 found no row. Values are PG
// 18.3's.
func TestPort_ViewReturnRule(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "viewreturnrule")
	n.Start()

	n.SafePSQL("postgres", `create table u (a int, b text);
create view v as select * from u;
create view v2 as select * from u;
create materialized view mv as select 1 as x`)
	const q = `select string_agg(c.relname || ':' || r.rulename || ':' || r.ev_type::text || ':' || r.is_instead::text || ':' || (r.oid::int - c.oid::int)::text, ',' order by c.oid)
		from pg_rewrite r join pg_class c on c.oid = r.ev_class where c.relnamespace = 'public'::regnamespace`
	if got, want := n.SafePSQL("postgres", q), "v:_RETURN:1:true:3,v2:_RETURN:1:true:3,mv:_RETURN:1:true:3"; got != want {
		t.Errorf("rules: %s, want %s", got, want)
	}
	before := n.SafePSQL("postgres", "select oid from pg_rewrite where ev_class = 'v'::regclass")
	n.SafePSQL("postgres", "alter view v rename to vv; drop view v2")
	if got := n.SafePSQL("postgres", "select oid from pg_rewrite where ev_class = 'vv'::regclass"); got != before {
		t.Errorf("rule OID after the rename: %s, want %s", got, before)
	}
	n.Restart()
	if got, want := n.SafePSQL("postgres", q), "vv:_RETURN:1:true:3,mv:_RETURN:1:true:3"; got != want {
		t.Errorf("after a restart: %s, want %s", got, want)
	}
}
