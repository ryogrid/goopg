package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_DomainArrayRowtypeExprWireType: expressions over a domain-array
// column (slice, COALESCE, CASE, GREATEST, NULLIF, a derived column) report
// the domain's array type in RowDescription, and expressions over a
// whole-row reference (COALESCE, ARRAY[], a scalar sublink) report the
// rowtype / its array — as psql \gdesc shows on PG 18.3. M0150-0131 found
// the base type / record; owner work fixed it.
func TestPort_DomainArrayRowtypeExprWireType(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "exprwiretype")
	n.Start()

	n.SafePSQL("postgres", `create domain wd2 as int check (value > 0);
create table wr(a int, c wd2[]); insert into wr values (1, '{1,2}')`)
	for _, tc := range []struct{ sql, want string }{
		{`select c, c[1:1], coalesce(c, c), case when true then c end, c[1] from wr \gdesc`,
			"c|wd2[]\nc|wd2[]\ncoalesce|wd2[]\ncase|wd2[]\nc|integer"},
		{`select wr, coalesce(wr, wr), array[wr], (wr).a from wr \gdesc`,
			"wr|wr\ncoalesce|wr\narray|wr[]\na|integer"},
		{`select greatest(c, c), nullif(c, c) from wr \gdesc`, "greatest|wd2[]\nnullif|wd2[]"},
		{`select (select c from wr limit 1), (select wr from wr limit 1) \gdesc`, "c|wd2[]\nwr|wr"},
		{`select x from (select coalesce(c, c) x from wr) s \gdesc`, "x|wd2[]"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
}
