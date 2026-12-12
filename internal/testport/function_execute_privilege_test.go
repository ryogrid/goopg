package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_FunctionExecutePrivilege: a routine whose EXECUTE was revoked from
// PUBLIC is refused wherever PG 18.3 refuses it, and still runs for its owner,
// a grantee, a member of a grantee, and through a SECURITY DEFINER function.
// M0150-0002.
func TestPort_FunctionExecutePrivilege(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE ROLE u1; CREATE ROLE u2; CREATE ROLE g; GRANT g TO u2; GRANT CREATE ON SCHEMA public TO u1, u2;
CREATE TABLE t(a int); INSERT INTO t VALUES (1); GRANT ALL ON t TO u1; CREATE TABLE own1(a int); ALTER TABLE own1 OWNER TO u1;
CREATE FUNCTION pf() RETURNS int LANGUAGE sql AS 'select 1';
CREATE FUNCTION pp(int) RETURNS int LANGUAGE plpgsql AS 'begin return $1; end';
CREATE FUNCTION srf() RETURNS SETOF int LANGUAGE sql AS 'select 1';
CREATE FUNCTION srp() RETURNS SETOF int LANGUAGE plpgsql AS 'begin return next 1; end';
CREATE FUNCTION tabf() RETURNS TABLE(x int, y int) LANGUAGE sql AS 'select 1, 2';
CREATE FUNCTION strf(int) RETURNS int STRICT LANGUAGE sql AS 'select 1';
CREATE FUNCTION sd() RETURNS int LANGUAGE sql SECURITY DEFINER AS 'select pf()';
CREATE FUNCTION si() RETURNS int LANGUAGE sql AS 'select pf()';
CREATE PROCEDURE pr() LANGUAGE sql AS 'select 1'; CREATE PROCEDURE prp(x int) LANGUAGE plpgsql AS 'begin null; end';
CREATE FUNCTION trf() RETURNS trigger LANGUAGE plpgsql AS 'begin return new; end';
CREATE TRIGGER tr BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION trf();
CREATE FUNCTION opf(int, int) RETURNS bool LANGUAGE sql AS 'select $1 < $2';
CREATE FUNCTION sf(int, int) RETURNS int LANGUAGE sql AS 'select $1 + $2'; CREATE FUNCTION ff(int) RETURNS int LANGUAGE sql AS 'select $1';
CREATE VIEW v AS SELECT pf() AS x; GRANT SELECT ON v TO u1;
REVOKE EXECUTE ON ALL ROUTINES IN SCHEMA public FROM PUBLIC;
GRANT EXECUTE ON FUNCTION sd(), si() TO PUBLIC; GRANT EXECUTE ON FUNCTION pp(int) TO g`)

	check := func(what string) {
		t.Helper()
		for _, c := range []struct{ role, sql, denied string }{
			{"u1", "SELECT pf()", "function pf"},
			{"u1", "SELECT pp(1)", "function pp"},
			{"u1", "SELECT * FROM srf()", "function srf"},
			{"u1", "SELECT srf()", "function srf"},
			{"u1", "SELECT srf() FROM t WHERE false", "function srf"},
			{"u1", "SELECT * FROM srp()", "function srp"},
			{"u1", "SELECT srp()", "function srp"},
			{"u1", "SELECT * FROM tabf()", "function tabf"},
			{"u1", "SELECT si()", "function pf"},
			{"u1", "SELECT * FROM v", "function pf"},
			{"u1", "SELECT a FROM t WHERE pf() = 1", "function pf"},
			{"u1", "CALL pr()", "procedure pr"},
			{"u1", "CALL prp(1)", "procedure prp"},
			{"u1", "UPDATE t SET a = pf()", "function pf"},
			{"u1", "DO $$ BEGIN PERFORM pf(); END $$", "function pf"},
			{"u1", "CREATE TRIGGER tr1 BEFORE INSERT ON own1 FOR EACH ROW EXECUTE FUNCTION trf()", "function trf"},
			{"u1", "CREATE OPERATOR >>> (FUNCTION = opf, LEFTARG = int, RIGHTARG = int)", "function opf"},
			{"u1", "CREATE AGGREGATE ag(int) (SFUNC = sf, STYPE = int)", "function sf"},
			{"u1", "CREATE AGGREGATE ag(int) (SFUNC = int4pl, STYPE = int, FINALFUNC = ff)", "function ff"},
			{"u1", "SELECT sd()", ""},
			{"u1", "SELECT strf(NULL)", ""},
			{"u1", "INSERT INTO t VALUES (2)", ""}, // a trigger fires without a check
			{"u2", "SELECT pp(1)", ""},
			{"u2", "SELECT pf()", "function pf"},
			{"postgres", "SELECT pf(), srf(); CALL pr()", ""},
		} {
			_, stderr, exit := n.PSQLExit("postgres", "SET ROLE "+c.role+"; "+c.sql)
			if c.denied == "" && exit != 0 || c.denied != "" && !strings.HasSuffix(strings.SplitN(stderr+"\n", "\n", 2)[0], "ERROR:  permission denied for "+c.denied) {
				t.Errorf("%s, as %s: %s: %q, want denied %q", what, c.role, c.sql, stderr, c.denied)
			}
		}
	}
	check("first run")
	n.Restart()
	check("after a restart")

	// A cached plan follows a later GRANT and REVOKE, and the owner may call.
	n.SafePSQL("postgres", `PREPARE q AS SELECT pf(); GRANT EXECUTE ON FUNCTION pf() TO u1; SET ROLE u1; EXECUTE q`)
	_, stderr, _ := n.PSQLExit("postgres", `PREPARE q AS SELECT pf(); SET ROLE u1; EXECUTE q; RESET ROLE; REVOKE EXECUTE ON FUNCTION pf() FROM u1; SET ROLE u1; EXECUTE q`)
	if !strings.Contains(stderr, "permission denied for function pf") {
		t.Errorf("cached plan after REVOKE: %q", stderr)
	}
	n.SafePSQL("postgres", `ALTER FUNCTION pf() OWNER TO u2; SET ROLE u2; SELECT pf()`)
}
