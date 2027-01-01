package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_GrantOnLanguage: GRANT and REVOKE on a trusted language are stored
// in pg_language.lanacl starting from acldefault (PUBLIC and the owner have
// USAGE), as ExecGrant_Language does; an untrusted one is refused
// (ExecGrant_Language_check). CREATE FUNCTION and DO check USAGE on the
// language for a role that is not a superuser (CreateFunction,
// ExecuteDoStmt). The ACL survives a restart, DROP ROLE names it and DROP
// OWNED removes it. M0150-0012a found every such GRANT reporting success and
// storing nothing. The expected values are PostgreSQL 18.3's.
func TestPort_GrantOnLanguage(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE ROLE r1;
GRANT CREATE ON SCHEMA public TO r1;
GRANT USAGE ON LANGUAGE sql TO r1;
REVOKE USAGE ON LANGUAGE plpgsql FROM PUBLIC;
BEGIN; GRANT USAGE ON LANGUAGE plpgsql TO r1; ROLLBACK`)

	expectErr := func(what, sql, want string) {
		t.Helper()
		_, stderr, exit := n.PSQLExit("postgres", sql)
		if exit == 0 || !strings.Contains(stderr, want) {
			t.Errorf("%s: %s: exit %d, %q, want %q", what, sql, exit, stderr, want)
		}
	}
	expectErr("untrusted", "GRANT USAGE ON LANGUAGE c TO r1", `language "c" is not trusted`)
	expectErr("unknown", "GRANT USAGE ON LANGUAGE nosuch TO r1", `language "nosuch" does not exist`)
	expectErr("privilege", "GRANT SELECT ON LANGUAGE sql TO r1", "invalid privilege type SELECT for language")

	const q = "SELECT lanname || ' ' || coalesce(lanacl::text, 'NULL') FROM pg_language ORDER BY oid"
	want := "internal NULL\nc NULL\n" +
		"sql {=U/postgres,postgres=U/postgres,r1=U/postgres}\n" +
		"plpgsql {postgres=U/postgres}"
	check := func(what string) {
		t.Helper()
		if got := n.SafePSQL("postgres", q); got != want {
			t.Errorf("%s: lanacl:\n%s\nwant:\n%s", what, got, want)
		}
		expectErr(what, "SET ROLE r1; DO 'BEGIN NULL; END'", "permission denied for language plpgsql")
		expectErr(what, "SET ROLE r1; CREATE FUNCTION f1() RETURNS int LANGUAGE plpgsql AS 'BEGIN RETURN 1; END'",
			"permission denied for language plpgsql")
		expectErr(what, "DROP ROLE r1", "privileges for language sql")
	}
	check("before the restart")
	n.SafePSQL("postgres", "SET ROLE r1; CREATE FUNCTION f2() RETURNS int LANGUAGE sql AS 'SELECT 1'; RESET ROLE; DROP FUNCTION f2()")
	n.Restart()
	check("after the restart")

	n.SafePSQL("postgres", "REVOKE CREATE ON SCHEMA public FROM r1; DROP OWNED BY r1; DROP ROLE r1")
	if got, want := n.SafePSQL("postgres", "SELECT lanacl FROM pg_language WHERE lanname = 'sql'"), "{=U/postgres,postgres=U/postgres}"; got != want {
		t.Errorf("after DROP OWNED: %s, want %s", got, want)
	}
}
