package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_IntervalInputOverflow: interval input that overflows a field
// raises 22015 "interval field value out of range: <input>", and a months
// total outside int32 raises 22008 "interval out of range", as PG's
// DecodeInterval / DecodeISO8601Interval (overflow-checked Adjust* helpers)
// and itmin2interval do. goopg accumulated into int32 fields unchecked, so
// `interval '2147483647 years 1 decade'` wrapped to `9 years` and
// `'0.1 millennium 2147483647 months'` to a negative interval. Valid
// boundary values and justify_days' own overflow check are covered too.
// The PG 18.3 arm is the oracle (interval.sql's overflow block).
// M0149-0001h1a79a.
func TestPort_IntervalInputOverflow(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		`select interval '2147483648 months'`,
		`select interval '2147483648 days'`,
		`select interval '-2147483648 weeks'`,
		`select interval '2147483647 decades'`,
		`select interval '-2147483648 millennium'`,
		`select interval '1 week 2147483647 days'`,
		`select interval '2147483647 years 1 decade'`,
		`select interval '-2147483648 years -1 millennium'`,
		`select interval '0.1 millennium 2147483647 months'`,
		`select interval '2147483647 months 0.1 yrs'`,
		`select interval '0.1 months 2147483647 days'`,
		`select interval '9223372036854775807 microseconds 0.1 days'`,
		`select interval '-2147483648 days ago'`,
		`select interval '2147483647 years 2147483647 months'`,
		`select interval '1 -12'`,
		`select interval 'P2147483648'`,
		`select interval 'P1-2147483647-2147483647'`,
		`select interval 'P1W2147483647D'`,
		`select interval 'P0.1M2147483647D'`,
		`select interval 'P00-0.1-2147483647'`,
		`select interval '2147483647 months', interval '-2147483648 days', interval '9223372036854775807 microseconds'`,
		`select interval '-2147483647 years -11 months', interval '178956970 years 7 months', interval '1 year 2147483635 months'`,
		`select justify_days(interval '2147483647 months 30 days')`,
		`select justify_days(interval 'infinity'), justify_days(interval '65 days'), '2147483648 months'::text::interval`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			var got []string
			for _, q := range queries {
				out, stderr, rc := n.PSQLExit("postgres", q)
				msg := strings.TrimSpace(out)
				if i := strings.Index(stderr, "ERROR:"); i >= 0 {
					msg = strings.SplitN(stderr[i:], "\n", 2)[0]
				}
				got = append(got, fmt.Sprintf("%s rc=%d", msg, rc))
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
			t.Errorf("%s:\ngoopg: %s\nPG 18.3: %s", q, g[i], pg[i])
		}
	}
}
