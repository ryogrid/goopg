package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RenameRoleKeepsPrivileges pins ALTER ROLE … RENAME TO keeping the
// role's privileges: ACLs hold the role's oid in PG, so the renamed role can
// still use its grants at once and relacl shows the new name. M0150-0010
// found the grants lost until a restart (the ACL store was keyed by name);
// owner work fixed it.
func TestPort_RenameRoleKeepsPrivileges(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.Start()
	p.SafePSQL("postgres", "CREATE TABLE t (x int); INSERT INTO t VALUES (1); CREATE ROLE rn LOGIN; GRANT SELECT ON t TO rn; ALTER ROLE rn RENAME TO rn2")
	check := func(when string) {
		t.Helper()
		out, stderr, exit := p.PSQLConnstr("host="+p.Host()+" port="+p.Port()+" dbname=postgres user=rn2", "SELECT count(*) FROM t", true)
		if exit != 0 || strings.TrimSpace(out) != "1" {
			t.Errorf("%s: SELECT as rn2: out %q stderr %q exit %d, want 1", when, out, stderr, exit)
		}
		if acl := p.SafePSQL("postgres", "SELECT relacl::text FROM pg_class WHERE relname = 't'"); !strings.Contains(acl, "rn2=r/") || strings.Contains(acl, "rn=r/") {
			t.Errorf("%s: relacl %q, want an rn2=r entry and no rn entry", when, acl)
		}
	}
	check("after rename")
	p.Restart()
	check("after restart")
}
