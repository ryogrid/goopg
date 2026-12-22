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
