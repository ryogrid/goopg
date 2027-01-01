package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_UntypedDatetimeArgumentsAreAmbiguous: date_trunc, date_part and
// EXTRACT have overloads for timestamp, timestamptz, date, time and interval,
// so an untyped literal as their datetime argument leaves several
// candidates and PostgreSQL 18.3 raises 42725 "function ... is not unique"
// (func_select_candidate finds no best one). date_trunc(text, timestamptz,
// text) has one candidate and resolves. M0150-0051 found goopg picking
// timestamptz.
func TestPort_UntypedDatetimeArgumentsAreAmbiguous(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "untyped")
	n.AppendConf("timezone = 'UTC'\n")
	n.Start()

	for _, c := range []struct{ q, want string }{
		{"SELECT date_trunc('day', '2020-07-01 12:00+00')", "function date_trunc(unknown, unknown) is not unique"},
		{"SELECT date_part('year', '2020-07-01')", "function date_part(unknown, unknown) is not unique"},
		{"SELECT extract(year from '2020-07-01')", "function pg_catalog.extract(unknown, unknown) is not unique"},
	} {
		_, stderr, exit := n.PSQLExit("postgres", c.q)
		if exit != 3 || !strings.Contains(stderr, c.want) || !strings.Contains(stderr, "Could not choose a best candidate function") {
			t.Errorf("%s: exit %d, stderr %q; want 42725 %q", c.q, exit, stderr, c.want)
		}
	}
	for _, c := range []struct{ q, want string }{
		{"SELECT date_trunc('day', '2020-07-01 12:00+00', 'UTC')", "2020-07-01 00:00:00+00"},
		{"SELECT date_trunc('day', timestamp '2020-07-01 12:00')", "2020-07-01 00:00:00"},
		{"SELECT date_part('year', date '2020-07-01')", "2020"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s: %q, want %q", c.q, got, c.want)
		}
	}
}
