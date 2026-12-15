package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_NumericSpecialValuesScan: rows whose numeric column holds NaN or
// ±Infinity are returned by a seq scan, an index scan, a join, a grouping and
// a sort, before and after a restart. goopg used to drop them from every scan
// (the decoder could not read NUMERIC_SPECIAL) while count(*) still counted
// them. The PG 18.3 arm is the oracle. P0-E9.
func TestPort_NumericSpecialValuesScan(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	checks := []struct{ query, want string }{
		{"SELECT count(*) FROM zn", "8"},
		{"SELECT string_agg(t || '=' || coalesce(n::text, 'null'), ',' ORDER BY t) FROM zn",
			"a=NaN,b=Infinity,c=-Infinity,d=0,e=5.5,f=null,g=NaN,h=-Infinity"},
		{"SELECT string_agg(t, ',' ORDER BY n, t) FROM zn", "c,h,d,e,b,a,g,f"},
		{"SELECT string_agg(n::text || ':' || c, ',' ORDER BY n) FROM (SELECT n, count(*) AS c FROM zn GROUP BY n) s",
			"-Infinity:2,0:1,5.5:1,Infinity:1,NaN:2"},
		{"SELECT min(n), max(n), count(n) FROM zn", "-Infinity|NaN|7"},
		{"SELECT string_agg(zn.t || zm.v, ',' ORDER BY zn.t, zm.v) FROM zn JOIN zm ON zn.n = zm.k", "aM-nan,bM-inf,eM-five,gM-nan"},
		{"SELECT string_agg(t, ',' ORDER BY t) FROM zn WHERE n > 1000", "a,b,g"},
		{"SET enable_seqscan = off; SELECT string_agg(k::text, ',' ORDER BY k) FROM zm WHERE k > 0", "5.5,Infinity,NaN"},
	}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `CREATE TABLE zn (n numeric, t text);
INSERT INTO zn VALUES ('NaN','a'),('Infinity','b'),('-Infinity','c'),(0,'d'),(5.5,'e'),(NULL,'f'),('nan','g'),('-inf','h');
CREATE TABLE zm (k numeric PRIMARY KEY, v text);
INSERT INTO zm VALUES ('NaN','M-nan'),('Infinity','M-inf'),(5.5,'M-five')`)
			run := func(when string) {
				for _, c := range checks {
					if got := n.SafePSQL("postgres", c.query); got != c.want {
						t.Errorf("%s: %s = %q, want %q", when, c.query, got, c.want)
					}
				}
			}
			run("before restart")
			n.Restart()
			run("after restart")
		})
	}
}
