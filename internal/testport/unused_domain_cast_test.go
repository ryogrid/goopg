package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_UnusedDomainCastChecked pins M0150-0161: a cast to a domain whose
// value is not otherwise used still runs the domain's constraints — IS [NOT]
// NULL over it is not folded (eval_const_expressions keeps a CoerceToDomain
// with constraints) and pg_typeof evaluates its argument. Expected errors are
// PostgreSQL 18.3's.
func TestPort_UnusedDomainCastChecked(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "unuseddomaincast")
	n.Start()

	n.SafePSQL("postgres", `create domain d as int check (value > 0);
create domain dn as int not null;
create table t61(a int); insert into t61 values (-1)`)
	for _, tc := range []struct{ sql, want string }{
		{"select ((-1)::d) is null", `value for domain d violates check constraint "d_check"`},
		{"select ((-1)::d) is not null", `value for domain d violates check constraint "d_check"`},
		{"select pg_typeof((-1)::d)", `value for domain d violates check constraint "d_check"`},
		{"select 1 where ((-1)::d) is null", `value for domain d violates check constraint "d_check"`},
		{"select (null::dn) is null", "domain dn does not allow null values"},
		{"select pg_typeof(null::dn)", "domain dn does not allow null values"},
		{"select pg_typeof(a::d) from t61", `value for domain d violates check constraint "d_check"`},
	} {
		if _, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", tc.sql, tc.want, err)
		}
	}
	if got := n.SafePSQL("postgres", "select (1::d) is null, pg_typeof(1::d), (null::d) is null"); got != "f|d|t" {
		t.Errorf("valid values: got %q", got)
	}
}
