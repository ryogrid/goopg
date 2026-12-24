package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ViewdefSurvivesRestart: pg_get_viewdef prints a view's defining
// query after a server restart exactly as before it. goopg's catalog reload
// stored pg_rewrite.ev_action as the view's captured text, and for a
// canonical rule that is the node tree `({QUERY ...})`, so after a restart
// pg_get_viewdef — and pg_dump of every view — printed the node tree. The
// output before the restart, after it, and on the PG 18.3 arm must agree.
// M0149-0001h1a81b.
func TestPort_ViewdefSurvivesRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	setup := `create table tz3 (t int, s text, u numeric);
insert into tz3 values (1, 'a', 1.5), (2, 'b', 2.5);
create view v as select t + 1 as m from tz3;
create view v1 as select t, s from tz3;
create view v2 as select s, count(*) as c from tz3 where t > 0 group by s order by s;
create view v4 (x, y) as select t, s from tz3;
create view v6 as select distinct s from tz3;`
	query := `select pg_get_viewdef('v') || pg_get_viewdef('v1') || pg_get_viewdef('v2') ||
  pg_get_viewdef('v4') || pg_get_viewdef('v6') || pg_get_viewdef('v1', true) ||
  pg_get_viewdef('v1'::regclass::oid);
select m from v order by m;
select x, y from v4 order by x;`
	results := map[string]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			before := n.SafePSQL("postgres", query)
			n.Restart()
			after := n.SafePSQL("postgres", query)
			if strings.Contains(after, "{QUERY") {
				t.Errorf("pg_get_viewdef returned a node tree after restart:\n%s", after)
			}
			if before != after {
				t.Errorf("view definitions changed across restart:\nbefore:\n%s\nafter:\n%s", before, after)
			}
			results[kind.name] = after
		})
	}
	if pg, g := results["pg18"], results["goopg"]; pg != "" && g != "" && pg != g {
		t.Errorf("goopg:\n%s\nPG 18.3:\n%s", g, pg)
	}
}

// TestPort_ViewJoinColumnsRestart: the columns of a stored * over JOIN USING
// stay in PostgreSQL's order through a restart, CREATE OR REPLACE and a rename,
// and the mark that says so in the stored text is not shown.
func TestPort_ViewJoinColumnsRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const from = " from a, b join c using (id)"
	setup := `create table a (x int, aid int); insert into a values (1, 2);
create table b (y int, id int); insert into b values (3, 4);
create table c (z int, id int); insert into c values (5, 4);
create view v as select *` + from + `;
create view vv as select * from v;
create materialized view m as select *` + from + `;
create view r as select 0 zero;
create or replace view r as select 0 zero, s.* from (select *` + from + `) s(p, q, r, s, t);
create view n (c1, c2, c3, c4, c5) as select *` + from + `;
alter view n rename column c2 to d2;
alter view v rename column z to w;`
	query := `select * from v; select x, aid, id, y, w from v; select * from vv; select x, aid, id, y, z from vv;
select * from m; select x, aid, id, y, z from m; select p, q, r, s, t from r; select c1, d2, c3, c4, c5 from n;`
	results := map[string]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			before := n.SafePSQL("postgres", query)
			for range 2 { // the second time from rows that a restart read
				n.Restart()
				if after := n.SafePSQL("postgres", query); before != after {
					t.Errorf("before the restart:\n%s\nafter:\n%s", before, after)
				}
				n.SafePSQL("postgres", "alter view v rename column w to w2; alter view v rename column w2 to w")
			}
			results[kind.name] = before
			for _, name := range []string{"v", "vv", "m", "r", "n"} {
				for _, pretty := range []string{"true", "false"} {
					if def := n.SafePSQL("postgres", "select pg_get_viewdef('"+name+"'::regclass, "+pretty+")"); strings.Contains(def, "/*") {
						t.Errorf("pg_get_viewdef(%s): %s", name, def)
					}
				}
			}
			// PostgreSQL reads the rules of relations with relhasrules only. That of
			// vv, whose query has one relation, is a query tree.
			if kind.name == "goopg" {
				if got := n.SafePSQL("postgres", "select count(*) from pg_class where relname in ('v', 'm', 'r', 'n') and relhasrules"); got != "0" {
					t.Errorf("%s views with a rule for PostgreSQL to read, stored as text", got)
				}
			}
		})
	}
	if pg, g := results["pg18"], results["goopg"]; pg != "" && g != "" && pg != g {
		t.Errorf("goopg:\n%s\nPG 18.3:\n%s", g, pg)
	}
}
