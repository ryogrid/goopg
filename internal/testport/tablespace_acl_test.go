package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_GrantOnTablespace: GRANT and REVOKE on a tablespace are stored in
// the shared pg_tablespace.spcacl starting from acldefault (the owner has
// CREATE, PUBLIC nothing), as ExecGrant_Tablespace does, for pg_default as
// well as for a tablespace of CREATE TABLESPACE. CREATE TABLE and CREATE
// INDEX check CREATE on a tablespace that is not the database's default
// (DefineRelation, DefineIndex). The ACL survives a restart, DROP ROLE names
// it and DROP OWNED removes it. M0150-0012b found every such GRANT reporting
// success and storing nothing. The expected values are PostgreSQL 18.3's.
func TestPort_GrantOnTablespace(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.AppendConf("allow_in_place_tablespaces = on\n")
	n.Start()
	n.SafePSQL("postgres", "CREATE TABLESPACE ts1 LOCATION ''")
	n.SafePSQL("postgres", "CREATE TABLESPACE ts2 LOCATION ''")
	n.SafePSQL("postgres", `CREATE ROLE r1;
GRANT CREATE ON SCHEMA public TO r1;
GRANT CREATE ON TABLESPACE pg_default TO r1;
GRANT CREATE ON TABLESPACE ts1 TO r1 WITH GRANT OPTION;
BEGIN; GRANT CREATE ON TABLESPACE ts2 TO r1; ROLLBACK`)

	expectErr := func(what, sql, want string) {
		t.Helper()
		_, stderr, exit := n.PSQLExit("postgres", sql)
		if exit == 0 || !strings.Contains(stderr, want) {
			t.Errorf("%s: %s: exit %d, %q, want %q", what, sql, exit, stderr, want)
		}
	}
	expectErr("privilege", "GRANT USAGE ON TABLESPACE ts1 TO r1", "invalid privilege type USAGE for tablespace")
	expectErr("unknown", "GRANT CREATE ON TABLESPACE nosuch TO r1", `tablespace "nosuch" does not exist`)

	const q = "SELECT spcname || ' ' || coalesce(spcacl::text, 'NULL') FROM pg_tablespace ORDER BY oid"
	want := "pg_default {postgres=C/postgres,r1=C/postgres}\n" +
		"pg_global NULL\n" +
		"ts1 {postgres=C/postgres,r1=C*/postgres}\n" +
		"ts2 NULL"
	check := func(what string) {
		t.Helper()
		if got := n.SafePSQL("postgres", q); got != want {
			t.Errorf("%s: spcacl:\n%s\nwant:\n%s", what, got, want)
		}
		expectErr(what, "SET ROLE r1; CREATE TABLE t2 (i int) TABLESPACE ts2", "permission denied for tablespace ts2")
		expectErr(what, "SET ROLE r1; CREATE INDEX ON t1 (i) TABLESPACE ts2", "permission denied for tablespace ts2")
		expectErr(what, "DROP ROLE r1", "privileges for tablespace pg_default")
	}
	n.SafePSQL("postgres", "SET ROLE r1; CREATE TABLE t1 (i int) TABLESPACE ts1")
	check("before the restart")
	n.Restart()
	check("after the restart")

	n.SafePSQL("postgres", "DROP TABLE t1; REVOKE CREATE ON SCHEMA public FROM r1; DROP OWNED BY r1; DROP ROLE r1")
	if got, want := n.SafePSQL("postgres", q), "pg_default {postgres=C/postgres}\npg_global NULL\nts1 {postgres=C/postgres}\nts2 NULL"; got != want {
		t.Errorf("after DROP OWNED:\n%s\nwant:\n%s", got, want)
	}
}
