package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RelationIsUpdatable pins M0150-0148: pg_relation_is_updatable and
// pg_column_is_updatable exist (they raised 42883) and answer as PostgreSQL
// 18.3's relation_is_updatable does — tables and partitioned tables every
// event, simple views by their updatable columns, an INSTEAD OF trigger only
// with include_triggers, an aggregate / UNION view nothing, a system view
// PG's own answer. Expected values are PG 18.3's.
func TestPort_RelationIsUpdatable(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "relationisupdatable")
	n.Start()

	n.SafePSQL("postgres", `create table t48(a int, b int generated always as (a*2) stored, c int);
create view v2 as select a, a+1 as x, c from t48;
create view v3 as select count(*) from t48;
create view v4 as select a from t48 union select a from t48;
create view v6 as select * from v2;
create function tf() returns trigger language plpgsql as $$begin return new; end$$;
create view v7 as select count(*) c from t48;
create trigger tr instead of insert on v7 for each row execute function tf();
create table p48(a int) partition by range (a);
create materialized view m48 as select 1 a;
create sequence s48`)
	for _, tc := range []struct{ sql, want string }{
		{"select string_agg(c || '=' || pg_relation_is_updatable(c::regclass, false) || '/' || pg_relation_is_updatable(c::regclass, true), ' ' order by c) from unnest(array['t48','v2','v3','v4','v6','v7','p48','m48','s48','pg_class','pg_tables','pg_settings','pg_group']) c",
			"m48=0/0 p48=28/28 pg_class=28/28 pg_group=28/28 pg_settings=4/4 pg_tables=0/0 s48=0/0 t48=28/28 v2=28/28 v3=0/0 v4=0/0 v6=28/28 v7=0/8"},
		{"select string_agg(pg_column_is_updatable('v2', n::int2, false)::text, ',' order by n) from generate_series(1,3) n", "true,false,true"},
		{"select pg_column_is_updatable('t48', 2::int2, false), pg_column_is_updatable('v3', 1::int2, true), pg_column_is_updatable('t48', 0::int2, false)", "t|f|f"},
		{"select pg_relation_is_updatable(99999999, false), pg_relation_is_updatable('t48', null) is null", "0|t"},
		{"select table_name || ':' || is_updatable || is_insertable_into || is_trigger_insertable_into from information_schema.views where table_schema = 'public' and table_name in ('v2','v7') order by 1", "v2:YESYESNO\nv7:NONOYES"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
}
