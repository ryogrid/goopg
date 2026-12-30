package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CreateRoleMembershipClauses pins CREATE ROLE's membership clauses
// (CreateRole → AddRoleMems): ROLE g1 makes g1 a member of the new role,
// IN ROLE g1 makes the new role a member of g1, and ADMIN g1 adds g1 with the
// admin option. M0150-0011 found pg_auth_members left empty; owner work fixed
// it. Expected rows are PG 18.3's.
func TestPort_CreateRoleMembershipClauses(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.Start()
	p.SafePSQL("postgres", "CREATE ROLE g1; CREATE ROLE g2 ROLE g1; CREATE ROLE g3 IN ROLE g1; CREATE ROLE g4 ADMIN g1")
	const q = `SELECT r.rolname || '>' || m.rolname || ':' || a.admin_option
		FROM pg_auth_members a JOIN pg_roles r ON r.oid = a.roleid JOIN pg_roles m ON m.oid = a.member
		WHERE r.rolname IN ('g1','g2','g3','g4') ORDER BY 1`
	if got, want := p.SafePSQL("postgres", q), "g1>g3:false\ng2>g1:false\ng4>g1:true"; got != want {
		t.Errorf("pg_auth_members:\n%s\nwant:\n%s", got, want)
	}
}
