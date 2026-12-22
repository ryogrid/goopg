package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_AtTimeZoneOnTimestamps: AT TIME ZONE, AT LOCAL, timezone(), the zone
// argument of date_trunc and make_timestamptz, and timestamptz → date all
// follow the zone they are given or the session zone, as timestamptz_zone,
// timestamp_zone, the *_izone forms, timestamptz_trunc_zone,
// make_timestamptz_at_timezone and timestamptz_date do. The PG 18.3 arm is the
// oracle. M0149-0001h1a75.
func TestPort_AtTimeZoneOnTimestamps(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	cases := []struct{ zone, query, want string }{
		{"UTC", "SELECT '2020-07-01 00:00+00'::timestamptz AT TIME ZONE 'Asia/Tokyo'", "2020-07-01 09:00:00"},
		{"UTC", "SELECT '2020-07-01 00:00'::timestamp AT TIME ZONE 'Asia/Tokyo'", "2020-06-30 15:00:00+00"},
		{"UTC", "SELECT timezone('Asia/Tokyo', '2020-07-01 00:00+00'::timestamptz)", "2020-07-01 09:00:00"},
		{"UTC", "SELECT '2020-07-01 00:00+00'::timestamptz AT TIME ZONE INTERVAL '+05:30'", "2020-07-01 05:30:00"},
		{"Asia/Tokyo", "SELECT '2020-07-01 00:00'::timestamp AT TIME ZONE INTERVAL '-03:00'", "2020-07-01 12:00:00+09"},
		{"UTC", "SELECT '2020-07-01 00:00'::timestamp AT TIME ZONE 'UTC+3'", "2020-07-01 03:00:00+00"},
		{"UTC", "SELECT '2020-07-01 00:00'::timestamp AT TIME ZONE 'EST'", "2020-07-01 05:00:00+00"},
		{"UTC", "SELECT '2020-03-08 02:30'::timestamp AT TIME ZONE 'America/New_York'", "2020-03-08 07:30:00+00"},
		{"UTC", "SELECT '2020-11-01 01:30'::timestamp AT TIME ZONE 'America/New_York'", "2020-11-01 06:30:00+00"},
		{"Asia/Tokyo", "SELECT '2020-07-01 00:00+00'::timestamptz AT LOCAL", "2020-07-01 09:00:00"},
		{"Asia/Tokyo", "SELECT '2020-07-01 00:00'::timestamp AT LOCAL", "2020-07-01 00:00:00+09"},
		{"UTC", "SELECT pg_typeof(date '2020-07-01' AT TIME ZONE 'UTC')", "timestamp without time zone"},
		{"UTC", "SELECT '12:00+00'::timetz AT TIME ZONE INTERVAL '-03:00'", "09:00:00-03"},
		{"UTC", "SELECT '12:00+00'::timetz AT TIME ZONE '-03:00'", "15:00:00+03"},
		{"Asia/Tokyo", "SELECT now() AT TIME ZONE 'UTC' = (now() - interval '9 hours')::timestamp", "t"},
		{"UTC", "SELECT date_trunc('day', '2020-07-01 12:00+00'::timestamptz, 'asia/tokyo')", "2020-06-30 15:00:00+00"},
		{"UTC", "SELECT date_trunc('month', '2020-07-01 12:00+00'::timestamptz, 'America/New_York')", "2020-07-01 04:00:00+00"},
		{"Asia/Tokyo", "SELECT date_trunc('day', '2020-01-01 20:00+00'::timestamptz)", "2020-01-02 00:00:00+09"},
		{"America/New_York", "SELECT date_trunc('hour', '2020-11-01 06:30+00'::timestamptz)", "2020-11-01 01:00:00-05"},
		{"UTC", "SELECT make_timestamptz(2020, 7, 1, 0, 0, 0, 'asia/tokyo')", "2020-06-30 15:00:00+00"},
		{"Asia/Tokyo", "SELECT make_timestamptz(2020, 7, 1, 0, 0, 0)", "2020-07-01 00:00:00+09"},
		{"UTC", "SELECT make_timestamptz(2020, 7, 1, 0, 0, 0, '+05')", "2020-06-30 19:00:00+00"},
		{"Asia/Tokyo", "SELECT '2020-01-01 20:00+00'::timestamptz::date, date('2020-01-01 20:00+00'::timestamptz)", "2020-01-02|2020-01-02"},
		// A dynamic abbreviation means what it meant at that time.
		{"UTC", "SELECT '2011-03-27 02:00:00'::timestamp AT TIME ZONE 'MSK'", "2011-03-26 22:00:00+00"},
		{"UTC", "SELECT date_trunc('day', '2001-02-16 20:38:40+00'::timestamptz, 'VET')", "2001-02-16 04:00:00+00"},
		{"UTC", "SELECT date_trunc('week', 'infinity'::timestamptz, 'GMT')", "infinity"},
	}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			for _, c := range cases {
				got := n.SafePSQL("postgres", "SET timezone = '"+c.zone+"';\n"+c.query)
				if got != c.want {
					t.Errorf("[%s] %s = %q, want %q", c.zone, c.query, got, c.want)
				}
			}
			errs := []struct{ query, want string }{
				{"SELECT '2020-07-01 00:00'::timestamp AT TIME ZONE INTERVAL '1 day'", `interval time zone "1 day" must not include months or days`},
				{"SELECT '2020-07-01 00:00+00'::timestamptz AT TIME ZONE 'nosuch'", `time zone "nosuch" not recognized`},
				{"SELECT date_trunc('ago', 'infinity'::timestamptz)", `unit "ago" not recognized for type timestamp with time zone`},
				{"SELECT date_trunc('timezone', '2020-07-01'::timestamp)", `unit "timezone" not supported for type timestamp without time zone`},
				{"SELECT make_timestamptz(2014, 12, 10, 10, 10, 10, '+16')", `numeric time zone "+16" out of range`},
			}
			for _, e := range errs {
				_, err := n.PSQL("postgres", e.query)
				if err == nil || !strings.Contains(err.Error(), e.want) {
					t.Errorf("%s: error %v, want %q", e.query, err, e.want)
				}
			}
		})
	}
}
