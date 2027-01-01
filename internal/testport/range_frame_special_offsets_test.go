package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RangeFrameSpecialValuesAndUntypedOffsets: a RANGE frame offset
// written as an untyped literal takes the type of the in_range support
// function ('inf' for numeric and float8, '1 year' for interval, '2 days'
// for date), NaN and infinite values follow in_range_numeric_numeric /
// in_range_float8_float8 (NaN sorts last; an infinite offset reaches every
// row or only the infinite ones), and a NaN, -inf or negative offset is
// 22013. M0150-0052 found 'inf' offsets failing with "operator - requires
// integer operands". The expected rows are PostgreSQL 18.3's.
func TestPort_RangeFrameSpecialValuesAndUntypedOffsets(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "rangeinf")
	n.Start()

	const vals = "(1,'-Infinity'),(2,'-1'),(3,'0'),(4,'1'),(5,'Infinity'),(6,'NaN')"
	q := func(typ, frame string) string {
		return "WITH t(id, x) AS (SELECT a, b::" + typ + " FROM (VALUES " + vals + ") v(a, b)) " +
			"SELECT string_agg(id || ':' || first_value || '-' || last_value, ' ' ORDER BY id) FROM " +
			"(SELECT id, first_value(id) OVER w, last_value(id) OVER w FROM t WINDOW w AS (" + frame + ")) s"
	}
	for _, c := range []struct{ q, want string }{
		{q("numeric", "ORDER BY x RANGE BETWEEN 'inf' PRECEDING AND 'inf' FOLLOWING"), "1:1-5 2:1-5 3:1-5 4:1-5 5:1-5 6:6-6"},
		{q("float8", "ORDER BY x RANGE BETWEEN 'inf' PRECEDING AND 'inf' FOLLOWING"), "1:1-5 2:1-5 3:1-5 4:1-5 5:1-5 6:6-6"},
		{q("numeric", "ORDER BY x RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING"), "1:1-1 2:2-3 3:2-4 4:3-4 5:5-5 6:6-6"},
		{q("float8", "ORDER BY x DESC RANGE BETWEEN 1 PRECEDING AND 'inf' FOLLOWING"), "1:1-1 2:3-1 3:4-1 4:4-1 5:5-1 6:6-6"},
		{q("numeric", "ORDER BY x RANGE BETWEEN 'inf' FOLLOWING AND 'inf' FOLLOWING"), "1:1-5 2:5-5 3:5-5 4:5-5 5:5-5 6:6-6"},
		{"WITH t(id, x) AS (VALUES (1,interval '1 year'),(2,'2 years'),(3,'5 years'),(4,'infinity')) SELECT string_agg(id || ':' || f || '-' || l, ' ' ORDER BY id) FROM (SELECT id, first_value(id) OVER w f, last_value(id) OVER w l FROM t WINDOW w AS (ORDER BY x DESC RANGE BETWEEN '1 year' PRECEDING AND '1 year' FOLLOWING)) s", "1:2-1 2:2-1 3:3-3 4:4-4"},
		{"WITH t(id, x) AS (VALUES (1,date '2020-01-01'),(2,'2020-01-03')) SELECT string_agg(id || ':' || s, ' ' ORDER BY id) FROM (SELECT id, sum(id) OVER (ORDER BY x RANGE BETWEEN '2 days' PRECEDING AND CURRENT ROW) s FROM t) x", "1:1 2:3"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s\n got %q\nwant %q", c.q, got, c.want)
		}
	}
	for _, c := range []struct{ q, want string }{
		{"WITH t(id, x) AS (VALUES (1,1::numeric),(2,2)) SELECT sum(id) OVER (ORDER BY x RANGE BETWEEN 'nan' PRECEDING AND CURRENT ROW) FROM t", "invalid preceding or following size in window function"},
		{"WITH t(id, x) AS (VALUES (1,1::numeric),(2,2)) SELECT sum(id) OVER (ORDER BY x RANGE BETWEEN '-inf' PRECEDING AND CURRENT ROW) FROM t", "invalid preceding or following size in window function"},
		{"WITH t(id, x) AS (VALUES (1,interval '1 year'),(2,'2 years')) SELECT sum(id) OVER (ORDER BY x RANGE BETWEEN '-1 year' PRECEDING AND '1 year' FOLLOWING) FROM t", "invalid preceding or following size in window function"},
		{"WITH t(id, x) AS (VALUES (1,1),(2,2)) SELECT sum(id) OVER (ORDER BY x RANGE BETWEEN 'inf' PRECEDING AND CURRENT ROW) FROM t", `invalid input syntax for type integer: "inf"`},
	} {
		if _, err := n.PSQL("postgres", c.q); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.q, err, c.want)
		}
	}
}
