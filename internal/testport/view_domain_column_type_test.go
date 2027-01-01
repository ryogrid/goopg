package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ViewDomainColumnType: a view column over a domain or
// domain-array column keeps the domain — RowDescription (\gdesc),
// pg_typeof and pg_attribute show wd2[] / wdom / vdom[] as PG 18.3 does,
// an element of a varchar(3)-domain array keeps the (3), and all of it
// survives a restart. M0150-0132 found the base type; owner work fixed it.
func TestPort_ViewDomainColumnType(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "viewdomaincol")
	n.Start()

	n.SafePSQL("postgres", `create domain wd2 as int check (value > 0);
create domain wdom as int;
create domain vdom as varchar(3);
create table wt(c wd2[], d wdom, y vdom[], z varchar(5)[]);
insert into wt values ('{1}', 2, '{ab}', '{abcd}');
create view wv as select c, d, y, z from wt;
create view wv2 as select c as cc, d + 0 as e, y[1] as y1 from wt`)
	checks := []struct{ sql, want string }{
		{`select * from wv \gdesc`, "c|wd2[]\nd|integer\ny|vdom[]\nz|character varying(5)[]"},
		{"select pg_typeof(c), pg_typeof(d), pg_typeof(y), pg_typeof(y[1]) from wv", "wd2[]|wdom|vdom[]|vdom"},
		{`select * from wv2 \gdesc`, "cc|wd2[]\ne|integer\ny1|character varying(3)"},
		{`select y[1], z[1] from wv \gdesc`, "y|character varying(3)\nz|character varying(5)"},
		{"select string_agg(format_type(atttypid, atttypmod), ',' order by attnum) from pg_attribute where attrelid = 'wv'::regclass and attnum > 0",
			"wd2[],wdom,vdom[],character varying(5)[]"},
		{"select string_agg(format_type(atttypid, atttypmod), ',' order by attnum) from pg_attribute where attrelid = 'wv2'::regclass and attnum > 0",
			"wd2[],integer,vdom"},
	}
	run := func(when string) {
		for _, tc := range checks {
			if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
				t.Errorf("%s: %s:\ngot  %q\nwant %q", when, tc.sql, got, tc.want)
			}
		}
	}
	run("before restart")
	n.Restart()
	run("after restart")
}
