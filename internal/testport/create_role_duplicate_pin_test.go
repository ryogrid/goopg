package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CreateRoleDuplicateFails pins CreateRole's duplicate check
// (user.c: ERRCODE_DUPLICATE_OBJECT "role \"%s\" already exists"), from the
// same database and from another one — roles are cluster-wide. M0149-0139
// found the second CREATE ROLE succeeding; owner work fixed it.
func TestPort_CreateRoleDuplicateFails(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.Start()
	p.SafePSQL("postgres", "CREATE ROLE r1 LOGIN; CREATE DATABASE d1")
	for _, db := range []string{"postgres", "d1"} {
		_, stderr, exit := p.PSQLExit(db, "CREATE ROLE r1 LOGIN")
		if exit == 0 || !strings.Contains(stderr, `role "r1" already exists`) {
			t.Errorf("second CREATE ROLE r1 in %s: exit %d stderr %q, want PG's 42710 role \"r1\" already exists", db, exit, stderr)
		}
	}
	if got := p.SafePSQL("postgres", "SELECT count(*) FROM pg_roles WHERE rolname = 'r1'"); got != "1" {
		t.Errorf("pg_roles rows for r1 = %s, want 1", got)
	}
}
