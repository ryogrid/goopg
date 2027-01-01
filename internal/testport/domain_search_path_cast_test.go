package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_DomainCastFollowsSearchPath: a cast to a bare domain name takes the
// first domain of that name along search_path (TypenameGetTypid), not
// public's. M0150-0116 found `a.d` and `public.d` under search_path a, public
// casting to public.d. Messages are PG 18.3's.
func TestPort_DomainCastFollowsSearchPath(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "domainpath")
	n.Start()

	n.SafePSQL("postgres", "CREATE SCHEMA a; CREATE DOMAIN public.d AS int CHECK (VALUE > 0); CREATE DOMAIN a.d AS int CHECK (VALUE < 0)")
	const violates = `value for domain d violates check constraint "d_check"`
	for _, c := range []struct{ path, sql, want, err string }{
		{"a, public", "SELECT (-5)::d", "-5", ""},
		{"a, public", "SELECT 5::d", "", violates},
		{"a, public", "SELECT CAST('-3' AS d)", "-3", ""},
		{"public, a", "SELECT 5::d", "5", ""},
		{"public, a", "SELECT (-5)::d", "", violates},
		{"a, public", "SELECT 5::public.d", "5", ""},
	} {
		out, err := n.PSQL("postgres", "SET search_path = "+c.path+"; "+c.sql)
		switch {
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("search_path %s: %s = %q, %v; want the error %q", c.path, c.sql, out, err, c.err)
		case c.err == "" && (err != nil || out != c.want):
			t.Errorf("search_path %s: %s = %q, %v; want %q", c.path, c.sql, out, err, c.want)
		}
	}
}
