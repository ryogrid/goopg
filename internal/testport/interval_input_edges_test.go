package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_IntervalInputEdges: the interval input and functions that regress
// interval.sql's last mismatches exercised (M0150-0139) —
//   - a unit word is compared on its first TOKMAXLEN (10) bytes, as
//     DecodeUnits does: 'millenniums', 'microseconds', 'mseconds';
//   - an hours:minutes:seconds field that does not fit int64 microseconds, a
//     minute over 59 or a second over 60 is 22015, a signed one that fails
//     is 22007 (DTK_TZ falls through to DTK_NUMBER);
//   - 'D.D:h:m:s' is the number D.D, in days, and a time (ParseDateTime);
//   - interval_hash / interval_hash_extended hash interval_cmp_value;
//   - EXTRACT of a unit interval does not support has no error position.
//
// Outputs are PG 18.3's.
func TestPort_IntervalInputEdges(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "intervaledges")
	n.Start()

	for _, tc := range []struct{ sql, want string }{
		{"select '4 millenniums 5 centuries 4 decades 1 year 4 months 4 days 17 minutes 31 seconds'::interval", "4541 years 4 mons 4 days 00:17:31"},
		{"select '2 microseconds'::interval, '3 mseconds'::interval", "00:00:00.000002|00:00:00.003"},
		{"select interval '2562047788:0:54.775807'", "2562047788:00:54.775807"},
		{"select interval '1.5 2:03'", "1 day 14:03:00"},
		{"select interval_hash('30 days'::interval) = interval_hash('1 month'::interval)", "t"},
		{"select interval_hash('1 day'), interval_hash_extended('1 day', 7), interval_hash('1 month 2 days 03:04:05'), interval_hash('-5 hours')",
			"-2053980660|4955291801159021330|2093561372|-1246347838"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}
	for _, tc := range []struct{ sql, msg string }{
		{"select interval '0.1 2562047788:0:54.775808 ago'", `interval field value out of range: "0.1 2562047788:0:54.775808 ago"`},
		{"select interval '2562047788.1:0:54.775807'", `interval field value out of range: "2562047788.1:0:54.775807"`},
		{"select interval '1:99'", `interval field value out of range: "1:99"`},
		{"select interval '1:00:61'", `interval field value out of range: "1:00:61"`},
		{"select interval '-2562047788:0:54.775808'", `invalid input syntax for type interval: "-2562047788:0:54.775808"`},
		{"select interval '-1:99'", `invalid input syntax for type interval: "-1:99"`},
	} {
		if out, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s: %q, %v; want %s", tc.sql, out, err, tc.msg)
		}
	}
	out, err := n.PSQL("postgres", "SELECT EXTRACT(TIMEZONE FROM INTERVAL '2 days')")
	if err == nil || !strings.Contains(err.Error(), `unit "timezone" not supported for type interval`) || strings.Contains(err.Error(), "LINE 1") {
		t.Errorf("EXTRACT(TIMEZONE FROM interval): %q, %v", out, err)
	}
}
