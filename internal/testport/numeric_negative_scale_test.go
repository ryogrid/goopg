package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_NumericNegativeScale: numeric(p, s) takes a negative scale (PG
// 15+): a cast rounds to 10^-s, a column declares it with
// make_numeric_typmod's packing (scale in an 11-bit signed field), the
// precision check uses p - s digits, and a scale outside -1000..1000 is
// refused. M0150-0077 found numeric(3,-1) a syntax error.
func TestPort_NumericNegativeScale(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "numnegscale")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE t (a numeric(3,-1), b numeric(2,4))")
	n.SafePSQL("postgres", "INSERT INTO t VALUES (1234, 0.0049)")
	for _, c := range []struct{ q, want string }{
		{"SELECT 1.5::numeric(3,-1), 15::numeric(3,-1), 12345::numeric(5,-2), -15::numeric(3,-1)", "0|20|12300|-20"},
		{"SELECT a, b FROM t", "1230|0.0049"},
		{"SELECT atttypmod, format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = 't'::regclass AND attnum > 0 ORDER BY attnum",
			"198659|numeric(3,-1)\n131080|numeric(2,4)"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
	for _, c := range []struct{ q, want string }{
		{"INSERT INTO t VALUES (12345, 0)", "A field with precision 3, scale -1 must round to an absolute value less than 10^4."},
		{"SELECT 1::numeric(3,-1001)", "NUMERIC scale -1001 must be between -1000 and 1000"},
		{"SELECT 1::numeric(3,1001)", "NUMERIC scale 1001 must be between -1000 and 1000"},
	} {
		_, stderr, code := n.PSQLExit("postgres", c.q)
		if code == 0 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d, stderr %q; want %q", c.q, code, stderr, c.want)
		}
	}
}
