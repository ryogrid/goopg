package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RangeBoundsColumn: upper() / lower() of a range column return the
// bound (range_upper / range_lower), typed as the subtype, and pg_typeof of a
// range-array column keeps the [], before and after a restart. M0150-0078
// found upper(a) returning the range and pg_typeof(h) = daterange.
func TestPort_RangeBoundsColumn(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "rangebounds")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE r (a int4range, b tsrange, h daterange[])")
	n.SafePSQL("postgres", `INSERT INTO r VALUES ('[1,5)', '[2020-01-01,2020-02-01)', '{"[2020-01-01,2020-01-05)"}')`)
	const q = "SELECT upper(a), lower(a), upper(b), lower(b), pg_typeof(h), pg_typeof(upper(a)), h FROM r"
	const want = `5|1|2020-02-01 00:00:00|2020-01-01 00:00:00|daterange[]|integer|{"[2020-01-01,2020-01-05)"}`
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("before restart:\n got %q\nwant %q", got, want)
	}
	n.Restart()
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("after restart:\n got %q\nwant %q", got, want)
	}
}
