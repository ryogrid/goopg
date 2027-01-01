package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_DomainNullCoercion: a NULL coerced to a domain meets its NOT NULL
// and CHECK constraints however it gets there — a cast, an INSERT, or an
// EXECUTE argument (EvaluateParams coerces NULL too). M0150-0113 found the
// cast letting NULL through; owner work fixed the cast, and EXECUTE p(NULL)
// still did. Messages are PG 18.3's.
func TestPort_DomainNullCoercion(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "domainnull")
	n.Start()

	n.SafePSQL("postgres", "CREATE DOMAIN d1 AS text NOT NULL; CREATE DOMAIN d3 AS int CHECK (VALUE IS NOT NULL); CREATE TABLE td (a d1)")
	for _, c := range []struct{ sql, want string }{
		{"SELECT NULL::d1", "domain d1 does not allow null values"},
		{"SELECT CAST(NULL::text AS d1)", "domain d1 does not allow null values"},
		{"INSERT INTO td VALUES (NULL)", "domain d1 does not allow null values"},
		{"PREPARE p(d1) AS SELECT $1; EXECUTE p(NULL)", "domain d1 does not allow null values"},
		{"PREPARE r(d3) AS SELECT $1; EXECUTE r(NULL)", `value for domain d3 violates check constraint "d3_check"`},
	} {
		out, err := n.PSQL("postgres", c.sql)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q, %v; want the error %q", c.sql, out, err, c.want)
		}
	}
	if got := n.SafePSQL("postgres", "PREPARE s(int) AS SELECT $1 IS NULL; EXECUTE s(NULL)"); got != "t" {
		t.Errorf("EXECUTE s(NULL) for an int parameter: %q, want t", got)
	}
}
