package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_GrantIsTransactional: GRANT and REVOKE take effect in a transaction
// block, a multi-statement query and the extended protocol, go away with a
// rollback of any kind, and check their arguments and the caller's rights.
// Every expected text is PG 18.3's. M0146-0161a.
func TestPort_GrantIsTransactional(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE ROLE r1; CREATE ROLE r2; CREATE ROLE r3; CREATE TABLE t(a int, b int); CREATE SCHEMA s;
CREATE TABLE s.x(a int); CREATE SEQUENCE s.q; CREATE VIEW s.v AS SELECT 1;
CREATE FUNCTION f(int) RETURNS int LANGUAGE sql AS 'select 1';
CREATE FUNCTION f2() RETURNS int LANGUAGE sql AS 'select 1'; CREATE FUNCTION f2(text) RETURNS int LANGUAGE sql AS 'select 1';
CREATE PROCEDURE p(a int) LANGUAGE sql AS 'select 1';
CREATE FUNCTION s.g(double precision, int[]) RETURNS int LANGUAGE sql AS 'select 1'`)

	relacl := func(rel string) string { return "SELECT relacl FROM pg_class WHERE oid = '" + rel + "'::regclass" }
	for _, c := range []struct{ name, sql, query, want string }{
		{"commit", "BEGIN; GRANT SELECT ON t TO PUBLIC; COMMIT", relacl("t"), "{postgres=arwdDxtm/postgres,=r/postgres}"},
		{"rollback", "BEGIN; REVOKE SELECT ON t FROM PUBLIC; GRANT INSERT ON t TO r1; ROLLBACK", relacl("t"), "{postgres=arwdDxtm/postgres,=r/postgres}"},
		{"rollback to", "BEGIN; SAVEPOINT a; GRANT INSERT ON t TO r1; ROLLBACK TO a; GRANT DELETE ON t TO r2; COMMIT", relacl("t"), "{postgres=arwdDxtm/postgres,=r/postgres,r2=d/postgres}"},
		{"one live pg_attribute row", "", "SELECT count(*) FROM pg_attribute WHERE attrelid = 't'::regclass AND attnum > 0", "2"},
		{"multi-statement", `CREATE TABLE m(a int)\; GRANT SELECT ON m TO PUBLIC;`, relacl("m"), "{postgres=arwdDxtm/postgres,=r/postgres}"},
		{"extended protocol", "BEGIN;\nGRANT INSERT ON m TO r1 \\bind \\g\nCOMMIT;", relacl("m"), "{postgres=arwdDxtm/postgres,=r/postgres,r1=a/postgres}"},
		{"disconnect", "INSERT INTO t VALUES (1, 1); BEGIN; GRANT ALL ON m TO PUBLIC; TRUNCATE t; CREATE TABLE leaked(a int)",
			relacl("m") + "; SELECT count(*), to_regclass('leaked') IS NULL FROM t", "{postgres=arwdDxtm/postgres,=r/postgres,r1=a/postgres}\n1|t"},
		{"two grantors", `CREATE TABLE d(a int); GRANT SELECT, INSERT ON d TO r1 WITH GRANT OPTION; SET ROLE r1; GRANT SELECT ON d TO r2;
GRANT INSERT ON d TO r2 GRANTED BY CURRENT_USER; RESET ROLE; GRANT SELECT ON d TO r2`,
			relacl("d"), "{postgres=arwdDxtm/postgres,r1=a*r*/postgres,r2=ar/r1,r2=r/postgres}"},
		{"revoke from one grantor", "REVOKE SELECT ON d FROM r2", relacl("d"), "{postgres=arwdDxtm/postgres,r1=a*r*/postgres,r2=ar/r1}"},
		{"grant option for", "REVOKE GRANT OPTION FOR SELECT ON d FROM r1 CASCADE", relacl("d"), "{postgres=arwdDxtm/postgres,r1=a*r/postgres,r2=a/r1}"},
		{"owner", "REVOKE ALL ON d FROM r1 CASCADE; REVOKE ALL ON d FROM CURRENT_USER", relacl("d"), "{}"},
		{"all in schema", `GRANT SELECT ON ALL TABLES IN SCHEMA s TO r1; GRANT USAGE ON ALL SEQUENCES IN SCHEMA s TO r1;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA s TO r1; REVOKE EXECUTE ON ALL ROUTINES IN SCHEMA s FROM PUBLIC`,
			"SELECT string_agg(relname || relacl::text, ' ' ORDER BY relname) FROM pg_class WHERE relnamespace = 's'::regnamespace; SELECT proacl FROM pg_proc WHERE proname = 'g'",
			"q{postgres=rwU/postgres,r1=U/postgres} v{postgres=arwdDxtm/postgres,r1=r/postgres} x{postgres=arwdDxtm/postgres,r1=r/postgres}\n{postgres=X/postgres,r1=X/postgres}"},
		{"function after a rollback", "BEGIN; GRANT EXECUTE ON FUNCTION f(int) TO r3; ROLLBACK; GRANT EXECUTE ON FUNCTION f(integer) TO r2",
			"SELECT proacl FROM pg_proc WHERE proname = 'f'", "{=X/postgres,postgres=X/postgres,r2=X/postgres}"},
		{"schema after a rollback", "BEGIN; GRANT USAGE ON SCHEMA s TO r3; ROLLBACK; GRANT USAGE ON SCHEMA s TO r2",
			"SELECT nspacl FROM pg_namespace WHERE nspname = 's'", "{postgres=UC/postgres,r2=U/postgres}"},
		{"database after a rollback", "BEGIN; GRANT CONNECT ON DATABASE postgres TO r3; ROLLBACK; GRANT CONNECT ON DATABASE postgres TO r2",
			"SELECT datacl FROM pg_database WHERE datname = 'postgres'", "{=Tc/postgres,postgres=CTc/postgres,r2=c/postgres}"},
		{"table and column privileges", "CREATE TABLE c(a int); GRANT SELECT(a), INSERT ON c TO r1", relacl("c") + "; SELECT attacl FROM pg_attribute WHERE attrelid = 'c'::regclass AND attnum = 1",
			"{postgres=arwdDxtm/postgres,r1=a/postgres}\n{r1=r/postgres}"},
		{"table revoke reaches columns", "REVOKE SELECT ON c FROM r1", "SELECT attacl IS NULL FROM pg_attribute WHERE attrelid = 'c'::regclass AND attnum = 1", "t"},
		{"member of the owner", "CREATE ROLE grp; GRANT grp TO r2; CREATE TABLE gt(a int); ALTER TABLE gt OWNER TO grp; SET ROLE r2; GRANT SELECT ON gt TO r1",
			relacl("gt"), "{grp=arwdDxtm/grp,r1=r/grp}"},
		{"creator of a schema", "GRANT CREATE ON DATABASE postgres TO r3; SET ROLE r3; CREATE SCHEMA s3; GRANT USAGE ON SCHEMA s3 TO r1; RESET ROLE; CREATE SCHEMA AUTHORIZATION r2; GRANT USAGE ON SCHEMA r2 TO r1",
			"SELECT nspacl FROM pg_namespace WHERE nspname IN ('r2', 's3') ORDER BY nspname", "{r2=UC/r2,r1=U/r2}\n{r3=UC/r3,r1=U/r3}"},
	} {
		if c.sql != "" {
			if _, err := n.PSQL("postgres", c.sql); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
		if got := strings.TrimSpace(n.SafePSQL("postgres", c.query)); got != c.want {
			t.Errorf("%s: %s\nwant: %s", c.name, got, c.want)
		}
	}

	for _, c := range []struct{ sql, want string }{
		{"GRANT SELECT ON nope TO r1", `relation "nope" does not exist`},
		{"GRANT SELECT ON t TO nobody", `role "nobody" does not exist`},
		{"GRANT USAGE ON t TO r1", "invalid privilege type USAGE for table"},
		{"GRANT EXECUTE ON t TO r1", "invalid privilege type EXECUTE for relation"},
		{"GRANT foo ON t TO r1", `unrecognized privilege type "foo"`},
		{"GRANT SELECT ON SEQUENCE t TO r1", `"t" is not a sequence`},
		{"GRANT SELECT ON t TO PUBLIC WITH GRANT OPTION", "grant options can only be granted to roles"},
		{"GRANT SELECT ON t TO r1 GRANTED BY r2", "grantor must be current user"},
		{"GRANT USAGE ON SCHEMA nope TO r1", `schema "nope" does not exist`},
		{"GRANT SELECT ON ALL TABLES IN SCHEMA nope TO r1", `schema "nope" does not exist`},
		{"GRANT EXECUTE ON FUNCTION nof(int) TO r1", "function nof(integer) does not exist"},
		{"GRANT EXECUTE ON FUNCTION nof TO r1", `could not find a function named "nof"`},
		{"GRANT EXECUTE ON FUNCTION f2 TO r1", `function name "f2" is not unique`},
		{"GRANT EXECUTE ON PROCEDURE f(int) TO r1", "f(integer) is not a procedure"},
		{"GRANT EXECUTE ON FUNCTION p(int) TO r1", "p(integer) is not a function"},
		{"GRANT USAGE ON FOREIGN SERVER nope TO r1", `server "nope" does not exist`},
		{"GRANT USAGE ON FOREIGN DATA WRAPPER nope TO r1", `foreign-data wrapper "nope" does not exist`},
		{"BEGIN READ ONLY; GRANT SELECT ON t TO r1", "cannot execute GRANT in a read-only transaction"},
		{"SET ROLE r3; GRANT SELECT ON d TO r1", "permission denied for table d"},
		{"SET ROLE r3; GRANT USAGE ON SCHEMA s TO r1", "permission denied for schema s"},
		{"SET ROLE r3; GRANT SELECT ON t TO r1", `WARNING:  no privileges were granted for "t"`},
		{"GRANT SELECT ON d TO r1 WITH GRANT OPTION; SET ROLE r1; GRANT SELECT, INSERT ON d TO r2", `WARNING:  not all privileges were granted for "d"`},
		{"REVOKE SELECT ON d FROM r1", "dependent privileges exist"},
		{"CREATE TABLE ci(a int); GRANT SELECT ON ci TO r1 WITH GRANT OPTION; SET ROLE r1; GRANT SELECT ON ci TO r2 WITH GRANT OPTION; SET ROLE r2; GRANT SELECT ON ci TO r1 WITH GRANT OPTION",
			"grant options cannot be granted back to your own grantor"},
	} {
		_, stderr, _ := n.PSQLExit("postgres", c.sql)
		if !strings.Contains(stderr, c.want) {
			t.Errorf("%s: %q\nwant: %s", c.sql, stderr, c.want)
		}
	}
}
