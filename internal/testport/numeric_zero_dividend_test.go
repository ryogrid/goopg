package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_NumericZeroDividendScale: a numeric division whose dividend is zero
// prints at select_div_scale's rscale, which comes from the divisor (a zero
// dividend has weight 0), not max(dscale) — 0::numeric / 3 is
// 0.00000000000000000000 in PG. goopg returned 0, and 0.00 for
// 0::numeric / 12345.67, which TPC-DS Q12/Q20/Q98 show for a zero-revenue
// item. numeric division by zero reports no position. The PG 18.3 arm is the
// oracle. P0-E11.
func TestPort_NumericZeroDividendScale(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	checks := []struct{ query, want string }{
		{"SELECT 0::numeric / 3, 0.00::numeric / 7.5", "0.00000000000000000000|0.00000000000000000000"},
		{"SELECT 0::numeric / 12345.67, (-0.0)::numeric / 2", "0.000000000000000000000000|0.00000000000000000000"},
		{"SELECT 0::numeric / 0.001, 0::numeric(30,10) / 3::numeric(30,25)", "0.0000000000000000|0.0000000000000000000000000"},
		{"SELECT 0.0000::numeric / 123456789012345678901234567890", "0.000000000000000000000000000000000000000000000000"},
		{"SELECT sum(x) / 3 FROM (VALUES (0::numeric), (0)) v(x)", "0.00000000000000000000"},
	}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			for _, c := range checks {
				if got := n.SafePSQL("postgres", c.query); got != c.want {
					t.Errorf("%s = %q, want %q", c.query, got, c.want)
				}
			}
			_, stderr, exit := n.PSQLExit("postgres", "SELECT 1::numeric / 0")
			if exit == 0 || !strings.Contains(stderr, "division by zero") || strings.Contains(stderr, "LINE 1") {
				t.Errorf("1::numeric / 0: exit=%d stderr=%q, want division by zero with no position", exit, stderr)
			}
		})
	}
}
