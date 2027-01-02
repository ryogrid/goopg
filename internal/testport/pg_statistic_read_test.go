package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PgStatisticRead: pg_catalog.pg_statistic is a relation a
// superuser can read — the live rows ANALYZE wrote, with PG's 31 columns and
// types, a NULL for an unfilled stanumbers / stavalues slot — also after a
// restart, and SELECT stays revoked from PUBLIC. M0150-0142 found 42P01.
// Values are PG 18.3's for the columns whose layout goopg already matches
// (the slot order, staop and stacoll differ: M0150-0173).
func TestPort_PgStatisticRead(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "pgstatisticread")
	n.Start()

	n.SafePSQL("postgres", `create table st(a int, b text, c int);
insert into st select g % 3, 'x' || (g % 2), null from generate_series(1, 30) g;
analyze st;
create role nobody login`)
	const q = `select staattnum, stainherit, stanullfrac, stawidth, stadistinct, stakind1, stanumbers1, stavalues1, stavalues2 is null
		from pg_statistic where starelid = 'st'::regclass order by staattnum`
	const want = "1|f|0|4|3|1|{0.33333334,0.33333334,0.33333334}|{0,1,2}|t\n2|f|0|3|2|1|{0.5,0.5}|{x0,x1}|t\n3|f|1|4|0|0|||t"
	check := func(when string) {
		if got := n.SafePSQL("postgres", q); got != want {
			t.Errorf("%s:\ngot  %q\nwant %q", when, got, want)
		}
	}
	check("after ANALYZE")
	desc := n.SafePSQL("postgres", `select * from pg_statistic limit 0 \gdesc`)
	for _, c := range []string{"starelid|oid", "staattnum|smallint", "stanumbers5|real[]", "stavalues5|anyarray"} {
		if !strings.Contains(desc, c) {
			t.Errorf("\\gdesc lacks %s:\n%s", c, desc)
		}
	}
	if got := strings.Count(desc, "\n") + 1; got != 31 {
		t.Errorf("\\gdesc: %d columns, want 31", got)
	}
	if out, err := n.PSQL("postgres", "set role nobody; select count(*) from pg_statistic"); err == nil || !strings.Contains(err.Error(), "permission denied for table pg_statistic") {
		t.Errorf("as nobody: %q, %v", out, err)
	}
	n.Restart()
	check("after a restart")
}
