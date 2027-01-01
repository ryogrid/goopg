package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CTASTimeTypmods: CREATE TABLE AS keeps a timestamp's precision
// and an interval's range qualifier, both from a source column and from a
// cast, with PG's atttypmod packing (interval: range mask << 16 | 0xFFFF),
// and the typmods survive a restart. M0150-0071 found the columns created
// as plain timestamp / interval.
func TestPort_CTASTimeTypmods(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "ctastime")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE src (a timestamp(2), b timestamptz(1), c interval hour)")
	n.SafePSQL("postgres", "CREATE TABLE c2 AS SELECT * FROM src")
	n.SafePSQL("postgres", "CREATE TABLE c3 AS SELECT '1 h'::interval minute x, "+
		"'2020-01-01 1:2:3.456'::timestamp(2) y, interval '1' year w")

	const q = "SELECT attrelid::regclass, attname, atttypmod, format_type(atttypid, atttypmod) " +
		"FROM pg_attribute WHERE attrelid IN ('c2'::regclass, 'c3'::regclass) AND attnum > 0 " +
		"ORDER BY attrelid, attnum"
	const want = "c2|a|2|timestamp(2) without time zone\n" +
		"c2|b|1|timestamp(1) with time zone\n" +
		"c2|c|67174399|interval hour\n" +
		"c3|x|134283263|interval minute\n" +
		"c3|y|2|timestamp(2) without time zone\n" +
		"c3|w|327679|interval year"
	check := func(when string) {
		if got := n.SafePSQL("postgres", q); got != want {
			t.Errorf("%s:\n got %q\nwant %q", when, got, want)
		}
	}
	check("before restart")
	if got := n.SafePSQL("postgres", "SELECT y, x FROM c3"); got != "2020-01-01 01:02:03.46|01:00:00" {
		t.Errorf("c3 values: got %q", got)
	}
	n.Restart()
	check("after restart")
}
