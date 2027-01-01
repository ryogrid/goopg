package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_MakeInterval: make_interval(years, months, weeks, days, hours,
// mins, secs) takes positional or named arguments, all defaulted, and
// raises PG's overflow errors (timestamp.c make_interval): 22008
// "interval out of range" for a field that overflows or an infinite / NaN
// secs, and float8's "value out of range: overflow" for secs := 1e308.
// M0150-0074 found the function missing.
func TestPort_MakeInterval(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "makeinterval")
	n.Start()

	for _, c := range []struct{ q, want string }{
		{"SELECT make_interval(1, 2), make_interval(days => 3), make_interval()", "1 year 2 mons|3 days|00:00:00"},
		{"SELECT make_interval(years => 1, months => 2, weeks => 3, days => 4, hours => 5, mins => 6, secs => 7.5)",
			"1 year 2 mons 25 days 05:06:07.5"},
		{"SELECT make_interval(years := 1, months := -1, weeks := 5, days := -7, hours := 25, mins := -180)",
			"11 mons 28 days 22:00:00"},
		{"SELECT make_interval(hours := -2, mins := -10, secs := -25.3)", "-02:10:25.3"},
		{"SELECT pg_typeof(make_interval(1))", "interval"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
	for _, c := range []struct{ q, want string }{
		{"SELECT make_interval(years := 178956971)", "interval out of range"},
		{"SELECT make_interval(years := -1, months := -2147483648)", "interval out of range"},
		{"SELECT make_interval(weeks := 306783379)", "interval out of range"},
		{"SELECT make_interval(weeks := 1, days := 2147483647)", "interval out of range"},
		{"SELECT make_interval(secs := 1e18)", "interval out of range"},
		{"SELECT make_interval(mins := 1, secs := 9223372036800.0)", "interval out of range"},
		{"SELECT make_interval(secs := 'inf')", "interval out of range"},
		{"SELECT make_interval(secs := 'NaN')", "interval out of range"},
		{"SELECT make_interval(secs := 1e308)", "value out of range: overflow"},
	} {
		_, stderr, code := n.PSQLExit("postgres", c.q)
		if code == 0 || !strings.Contains(stderr, "ERROR:  "+c.want) {
			t.Errorf("%s: exit %d, stderr %q; want ERROR %q", c.q, code, stderr, c.want)
		}
	}
}
