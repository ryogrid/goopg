package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_GrantOnBuiltinWithNullProacl: a GRANT or REVOKE on a built-in
// function or aggregate whose proacl initdb left NULL (everybody may call it)
// is stored like ExecGrant_Function stores it: acldefault (PUBLIC and the
// bootstrap superuser) plus the change. It survives a restart, a rolled-back
// GRANT stores nothing, and another database's row stays NULL. M0150-0012
// found every such GRANT reporting success and storing nothing. The expected
// values are PostgreSQL 18.3's.
func TestPort_GrantOnBuiltinWithNullProacl(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE ROLE r1;
GRANT EXECUTE ON FUNCTION lower(text) TO r1;
GRANT EXECUTE ON FUNCTION sum(integer) TO r1 WITH GRANT OPTION;
REVOKE EXECUTE ON FUNCTION upper(text) FROM PUBLIC;
BEGIN; GRANT EXECUTE ON FUNCTION abs(integer) TO r1; ROLLBACK;
CREATE DATABASE d2`)
	const q = `SELECT oid::regprocedure || ' ' || coalesce(proacl::text, 'NULL') FROM pg_proc
		WHERE oid IN ('lower(text)'::regprocedure, 'upper(text)'::regprocedure,
		              'abs(integer)'::regprocedure, 'sum(integer)'::regprocedure) ORDER BY 1`
	want := "abs(integer) NULL\n" +
		"lower(text) {=X/postgres,postgres=X/postgres,r1=X/postgres}\n" +
		"sum(integer) {=X/postgres,postgres=X/postgres,r1=X*/postgres}\n" +
		"upper(text) {postgres=X/postgres}"
	check := func(what string) {
		t.Helper()
		if got := n.SafePSQL("postgres", q); got != want {
			t.Errorf("%s: proacl:\n%s\nwant:\n%s", what, got, want)
		}
		if got, want := n.SafePSQL("d2", q), "abs(integer) NULL\nlower(text) NULL\nsum(integer) NULL\nupper(text) NULL"; got != want {
			t.Errorf("%s: proacl in d2:\n%s\nwant:\n%s", what, got, want)
		}
	}
	check("before the restart")
	n.Restart()
	check("after the restart")

	n.SafePSQL("postgres", "REVOKE ALL ON FUNCTION lower(text) FROM r1; REVOKE ALL ON FUNCTION sum(integer) FROM r1 CASCADE; DROP ROLE r1")
	if got, want := n.SafePSQL("postgres", "SELECT proacl FROM pg_proc WHERE oid = 'lower(text)'::regprocedure"), "{=X/postgres,postgres=X/postgres}"; got != want {
		t.Errorf("after REVOKE: %s, want %s", got, want)
	}
}
