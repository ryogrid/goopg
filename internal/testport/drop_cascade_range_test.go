package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_DropCascadeDependentRange: DROP DOMAIN / DROP TYPE … CASCADE drops
// a range type over it, with its multirange and arrays, from the registry
// and the pg_type heap (findDependentObjects reaches the range through
// pg_range's subtype); the names stay gone across a restart. M0150-0121
// found the range kept; owner work fixed it. Output is PG 18.3's.
func TestPort_DropCascadeDependentRange(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "dropcascaderange")
	n.Start()

	n.SafePSQL("postgres", `create domain mydomain as int4;
create type mydomainrange as range(subtype=mydomain);
drop domain mydomain cascade;
create type two_ints as (a int, b int);
create type two_ints_range as range(subtype=two_ints);
drop type two_ints cascade`)
	const left = "select count(*) from pg_type where typname like '%mydomain%' or typname like '%two_ints%'"
	if got := n.SafePSQL("postgres", left); got != "0" {
		t.Errorf("%s pg_type rows left, want 0", got)
	}
	if out, err := n.PSQL("postgres", "select '[1,2)'::mydomainrange"); err == nil || !strings.Contains(err.Error(), `type "mydomainrange" does not exist`) {
		t.Errorf("cast to the dropped range: %q, %v", out, err)
	}
	n.Restart()
	if got := n.SafePSQL("postgres", left); got != "0" {
		t.Errorf("after a restart: %s pg_type rows left, want 0", got)
	}
	// The names can be used again, as the regress cases do.
	n.SafePSQL("postgres", "create domain mydomain as int4; create type mydomainrange as range(subtype=mydomain)")
}
