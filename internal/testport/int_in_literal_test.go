package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_IntegerInUnknownLiterals: an integer operand IN (or NOT IN, = ANY)
// a list of quoted literals compares the literals as integers, as PG's
// transformAExprIn coerces each with int4in: '02000', ' 2001', '+3' and
// '0x0b' are numbers, not text. goopg compared their text, so leading zeros,
// spaces and signs never matched. The PG 18.3 arm is the oracle. P0-E10.
func TestPort_IntegerInUnknownLiterals(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	checks := []struct{ query, want string }{
		{"SELECT count(*) FROM (VALUES (2000), (2001), (2002)) v(y) WHERE y IN ('02000', ' 2001')", "2"},
		{"SELECT count(*) FROM (VALUES (2000), (2001), (2002)) v(y) WHERE y NOT IN ('02000', '+2001')", "1"},
		{"SELECT count(*) FROM ti WHERE a IN ('01', ' 2', '+3', '4 ')", "4"},
		{"SELECT count(*) FROM ti WHERE b IN ('01', ' 2', '+3', '4 ')", "4"},
		{"SELECT count(*) FROM ti WHERE c IN ('01', ' 2', '+3', '4 ')", "4"},
		{"SELECT count(*) FROM ti WHERE a NOT IN ('01',' 2','+3','4 ','05','06','07','08','09','010','011','012','013','014','015','016','017','018','019','020','021')", "19"},
		{"SELECT count(*) FROM ti WHERE a IN ('1_0', '0x0b', '0o14', '0b1101')", "4"},
		{"SELECT count(*) FROM ti WHERE (a, t) IN (('01', 'r1'), (' 2', 'r2'))", "2"},
		{"SELECT count(*) FROM ti WHERE a IN ('5', 6, '07')", "3"},
	}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", "CREATE TABLE ti (a int, b int8, c int2, t text); INSERT INTO ti SELECT g, g, g, 'r' || g FROM generate_series(1, 40) g")
			for _, c := range checks {
				if got := n.SafePSQL("postgres", c.query); got != c.want {
					t.Errorf("%s = %q, want %q", c.query, got, c.want)
				}
			}
		})
	}
}
