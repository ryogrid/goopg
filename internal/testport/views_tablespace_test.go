package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ViewsTablespace pins M0150-0156: pg_indexes.tablespace and
// pg_tables.tablespace name the relation's reltablespace (NULL for the
// default), and pg_tables has PG's columns hasindexes, hasrules, hastriggers
// and rowsecurity and lists only tables and partitioned tables. Expected
// values are PostgreSQL 18.3's.
func TestPort_ViewsTablespace(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "viewstablespace")
	n.Start()

	n.SafePSQL("postgres", `set allow_in_place_tablespaces = on;
create tablespace ts56 location '';
create table t56(a int, b int, constraint pk56 primary key (a) using index tablespace ts56, constraint u56 unique (b));
create index i56 on t56 (b) tablespace ts56;
create index j56 on t56 (a, b);
create table t56b(a int) tablespace ts56;
create view v56 as select 1; create sequence s56; create table p56(a int) partition by range(a);
create table tr56(a int); create function tf56() returns trigger language plpgsql as $$begin return new; end$$;
create trigger trg after insert on tr56 for each row execute function tf56();
alter table tr56 enable row level security; create rule ru56 as on update to tr56 do also notify x;
alter index j56 set tablespace ts56`)
	for _, tc := range []struct{ sql, want string }{
		{"select string_agg(indexname || '=' || coalesce(tablespace, '-'), ',' order by indexname) from pg_indexes where tablename = 't56'",
			"i56=ts56,j56=ts56,pk56=ts56,u56=-"},
		{"select string_agg(concat_ws(':', tablename, coalesce(tablespace, '-'), hasindexes, hasrules, hastriggers, rowsecurity), ',' order by tablename) from pg_tables where schemaname = 'public'",
			"p56:-:f:f:f:f,t56:-:t:f:f:f,t56b:ts56:f:f:f:f,tr56:-:f:t:t:t"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
}
