package executor

import (
	"strings"
	"testing"
)

// TestPgTimezoneNamesSRF: pg_timezone_names() is callable in FROM as PG's
// set-returning function (datetime.c), with the view's columns and rows —
// psql's timezone tab completion runs `SELECT quote_literal(name) FROM
// pg_catalog.pg_timezone_names() WHERE …`. M0095-0004d1.
func TestPgTimezoneNamesSRF(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	for _, c := range []struct{ sql, want string }{
		{"SELECT name, abbrev, utc_offset::text, is_dst FROM pg_catalog.pg_timezone_names() WHERE name = 'UTC'", "UTC|UTC|00:00:00|f"},
		{"SELECT pg_catalog.quote_literal(name) FROM pg_timezone_names() WHERE name = 'Asia/Tokyo'", "'Asia/Tokyo'"},
		{"SELECT (SELECT count(*) FROM pg_timezone_names()) = (SELECT count(*) FROM pg_timezone_names)", "t"},
		{"SELECT n FROM pg_timezone_names() AS t(n) WHERE n = 'UTC'", "UTC"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.sql)), ";"); got != c.want {
			t.Errorf("%s\ngot  %s\nwant %s", c.sql, got, c.want)
		}
	}
}
