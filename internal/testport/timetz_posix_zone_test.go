package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TimetzAtNumericZoneIsPOSIX: a numeric zone string in AT TIME ZONE
// is a POSIX zone, which counts hours WEST of Greenwich, so
// `'10:00+01'::timetz at time zone '+05'` is 04:00:00-05. goopg used the
// ISO sign and returned 14:00:00+05 (filed 2026-11-18); the M0149-0001h1a75
// rework of the time zone arguments fixed it, and this pins the filed repro
// and its neighbours against the PG 18.3 arm. M0149-0001h1a49.
func TestPort_TimetzAtNumericZoneIsPOSIX(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		`select '10:00+01'::timetz at time zone '+05', '10:00+01'::timetz at time zone '-05', '10:00+01'::timetz at time zone '+05:30'`,
		`select '10:00+01'::timetz at time zone 'UTC+3', '10:00+01'::timetz at time zone 'EST', '10:00+01'::timetz at time zone 'Asia/Tokyo'`,
		`select '10:00+01'::timetz at time zone interval '+05:00', timezone('+05', '10:00+01'::timetz), '10:00+01'::timetz at time zone '5'`,
		`select '2020-01-01 10:00+00'::timestamptz at time zone '+05', '2020-01-01 10:00'::timestamp at time zone '+05', '2020-01-01 10:00+00'::timestamptz at time zone 'UTC-2'`,
		`select '10:00'::time at time zone '+05', '10:00+01'::timetz at local`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			var got []string
			for _, q := range queries {
				got = append(got, n.SafePSQL("postgres", "set timezone = 'UTC'; "+q))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, q := range queries {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}
