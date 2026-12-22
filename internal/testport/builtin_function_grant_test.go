package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_BuiltinFunctionGrant: EXECUTE on pg_ls_dir and pg_stat_file is
// revoked from PUBLIC (system_functions.sql); a GRANT is kept in pg_proc over a
// restart, and DROP ROLE and DROP OWNED know about it. The expectations are
// PostgreSQL 18.3's.
func TestPort_BuiltinFunctionGrant(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE ROLE r1; CREATE ROLE r2;
GRANT EXECUTE ON FUNCTION pg_ls_dir(text), pg_stat_file(text, boolean) TO r1;
BEGIN; GRANT EXECUTE ON FUNCTION pg_ls_dir(text) TO r2; ROLLBACK`)

	const denied = "permission denied for function "
	expect := func(what, sql, want string) {
		t.Helper()
		_, stderr, exit := n.PSQLExit("postgres", sql)
		if want == "" && exit != 0 || !strings.Contains(stderr, want) {
			t.Errorf("%s: %s: exit %d, %q, want %q", what, sql, exit, stderr, want)
		}
	}
	check := func(what string) {
		t.Helper()
		expect(what, "SET ROLE r1; SELECT count(*) FROM pg_ls_dir('global')", "")
		expect(what, "SET ROLE r1; SELECT * FROM pg_stat_file('PG_VERSION', true)", "")
		expect(what, "SET ROLE r1; SELECT * FROM pg_ls_dir('global', true, true)", denied+"pg_ls_dir")
		expect(what, "SET ROLE r1; SELECT * FROM pg_stat_file('PG_VERSION')", denied+"pg_stat_file")
		expect(what, "SET ROLE r2; SELECT pg_ls_dir('global')", denied+"pg_ls_dir")
		expect(what, "DROP ROLE r1", "privileges for function pg_ls_dir(text)\nprivileges for function pg_stat_file(text,boolean)")
	}
	check("before the restart")
	n.Restart()
	check("after the restart")

	n.SafePSQL("postgres", "DROP OWNED BY r1; DROP ROLE r1; CREATE ROLE r1")
	expect("after DROP OWNED", "SET ROLE r1; SELECT pg_ls_dir('global')", denied+"pg_ls_dir")
	n.Restart()
	expect("after DROP OWNED and a restart", "SET ROLE r1; SELECT pg_ls_dir('global')", denied+"pg_ls_dir")
}
