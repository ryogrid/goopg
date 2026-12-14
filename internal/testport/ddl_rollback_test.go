package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const ddlRollbackSetup = `CREATE ROLE r1;
CREATE SCHEMA s1; CREATE SCHEMA s2;
CREATE TABLE t (a int PRIMARY KEY, b text, c int CONSTRAINT ck CHECK (c > 0)); CREATE INDEX ix ON t (b); CREATE TABLE u (a int);
CREATE VIEW v AS SELECT a FROM t;
CREATE FUNCTION f(int) RETURNS int LANGUAGE sql AS 'select $1'; CREATE FUNCTION f2() RETURNS int LANGUAGE sql AS 'select 2';
CREATE PROCEDURE pr() LANGUAGE sql AS 'select 1';
CREATE FUNCTION tf() RETURNS trigger LANGUAGE plpgsql AS 'begin return new; end';
CREATE TRIGGER tr BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION tf();
CREATE RULE ru AS ON DELETE TO u DO INSTEAD NOTHING; CREATE POLICY po ON t USING (true);
CREATE TYPE en AS ENUM ('a', 'b'); CREATE TYPE co AS (x int, y text); CREATE TYPE ra AS RANGE (subtype = int4);
CREATE DOMAIN dm AS int CHECK (value > 0); CREATE SEQUENCE sq; CREATE COLLATION cl (locale = 'C');
CREATE CONVERSION cv FOR 'LATIN1' TO 'UTF8' FROM iso8859_1_to_utf8;
CREATE OPERATOR FAMILY opf USING btree;
CREATE FUNCTION opfn(int, int) RETURNS bool LANGUAGE sql IMMUTABLE AS 'select $1 = $2';
CREATE OPERATOR === (leftarg = int, rightarg = int, function = opfn);
CREATE AGGREGATE ag(int) (sfunc = int4pl, stype = int, initcond = '0');
CREATE TEXT SEARCH DICTIONARY di (template = simple); CREATE TEXT SEARCH CONFIGURATION cf (parser = "default");
ALTER TEXT SEARCH CONFIGURATION cf ADD MAPPING FOR asciiword WITH di;
CREATE FOREIGN DATA WRAPPER fw; CREATE SERVER sv FOREIGN DATA WRAPPER fw; CREATE FOREIGN TABLE ft (a int) SERVER sv;
CREATE PUBLICATION pu FOR TABLE t; CREATE STATISTICS st ON a, c FROM t;`

// ddlRollbackState reads the catalogs the statements below change. The part
// after the marker is what goopg does not keep over a restart (M0150-0033).
const ddlRollbackState = `SELECT relname, relkind, relnamespace::regnamespace, pg_get_userbyid(relowner), reloptions FROM pg_class WHERE oid >= 16384 AND relname !~ '^pg_toast' ORDER BY 1, 2;
SELECT attrelid::regclass, attname, format_type(atttypid, atttypmod), attnotnull, atthasdef FROM pg_attribute WHERE attnum > 0 AND NOT attisdropped AND attrelid IN (SELECT oid FROM pg_class WHERE oid >= 16384 AND relkind IN ('r', 'v', 'c', 'f')) ORDER BY attrelid, attnum;
SELECT conname, contype FROM pg_constraint WHERE oid >= 16384 ORDER BY 1, 2;
SELECT proname, pronamespace::regnamespace, pg_get_userbyid(proowner), prosrc, provolatile, proconfig FROM pg_proc WHERE oid >= 16384 ORDER BY 1, 2;
SELECT typname, typtype, typnamespace::regnamespace, typnotnull, typdefault FROM pg_type WHERE oid >= 16384 ORDER BY 1, 2;
SELECT enumlabel FROM pg_enum ORDER BY enumsortorder;
SELECT nspname, pg_get_userbyid(nspowner) FROM pg_namespace WHERE oid >= 16384 ORDER BY 1;
SELECT sequencename, sequenceowner, increment_by FROM pg_sequences ORDER BY 1;
SELECT collname FROM pg_collation WHERE oid >= 16384 ORDER BY 1;
SELECT conname FROM pg_conversion WHERE oid >= 16384 ORDER BY 1;
SELECT opfname FROM pg_opfamily WHERE oid >= 16384 ORDER BY 1;
SELECT oprname, oprcanhash FROM pg_operator WHERE oid >= 16384 ORDER BY 1;
SELECT dictname, dictinitoption FROM pg_ts_dict WHERE oid >= 16384 ORDER BY 1;
SELECT cfgname FROM pg_ts_config WHERE oid >= 16384 ORDER BY 1;
SELECT maptokentype FROM pg_ts_config_map WHERE mapcfg >= 16384 ORDER BY 1;
SELECT fdwname, fdwoptions FROM pg_foreign_data_wrapper ORDER BY 1;
SELECT srvname, srvoptions FROM pg_foreign_server ORDER BY 1;
SELECT pubname, pubinsert FROM pg_publication ORDER BY 1;
SELECT pubname, tablename FROM pg_publication_tables ORDER BY 1, 2;
SELECT stxname FROM pg_statistic_ext ORDER BY 1;
SELECT indexrelid::regclass, indisclustered FROM pg_index WHERE indexrelid >= 16384 ORDER BY indexrelid;
SELECT f(5), f2(), 'a'::en, (row(1, 'q')::co).y, 5::dm, 'a' < 'B' COLLATE cl, (SELECT ag(x) FROM (VALUES (1), (2)) q(x));
CALL pr();
SELECT 'marker';
SELECT tgname, tgenabled FROM pg_trigger WHERE NOT tgisinternal ORDER BY 1;
SELECT rulename FROM pg_rewrite WHERE oid >= 16384 AND rulename <> '_RETURN' ORDER BY 1;
SELECT polname FROM pg_policy ORDER BY 1;
SELECT description FROM pg_description WHERE objoid >= 16384 ORDER BY 1;`

var ddlRollbackStatements = []string{
	"CREATE FUNCTION nf() RETURNS int LANGUAGE sql AS 'select 1'",
	"CREATE OR REPLACE FUNCTION f(int) RETURNS int LANGUAGE sql AS 'select $1 + 1'",
	"ALTER FUNCTION f(int) IMMUTABLE",
	"ALTER FUNCTION f(int) RENAME TO fr",
	"ALTER FUNCTION f(int) OWNER TO r1",
	"ALTER FUNCTION f(int) SET SCHEMA s1",
	"ALTER FUNCTION f(int) SET work_mem = '1MB'",
	"DROP FUNCTION f2()",
	"DROP FUNCTION f2(); CREATE FUNCTION f2() RETURNS int LANGUAGE sql AS 'select 9'",
	"CREATE PROCEDURE np() LANGUAGE sql AS 'select 1'",
	"ALTER PROCEDURE pr() RENAME TO pr9",
	"CREATE SCHEMA ns",
	"CREATE SCHEMA ns; CREATE TABLE ns.q (a serial PRIMARY KEY); ALTER TABLE ns.q SET SCHEMA s1; DROP SCHEMA ns",
	"ALTER SCHEMA s1 RENAME TO s9",
	"ALTER SCHEMA s1 OWNER TO r1",
	"DROP SCHEMA s2",
	"CREATE TABLE nt (a int, b serial)",
	"CREATE TABLE a (x int); CREATE INDEX ai ON a (x); ALTER TABLE a RENAME TO a2; DROP INDEX ai; DROP TABLE a2",
	"ALTER TABLE t RENAME TO t9",
	"ALTER TABLE t RENAME COLUMN b TO b9",
	"ALTER TABLE t SET SCHEMA s1",
	"ALTER TABLE t ALTER c SET DEFAULT 5",
	"ALTER TABLE t ALTER c SET NOT NULL",
	"ALTER TABLE t ADD COLUMN z int DEFAULT 3; ALTER TABLE t DROP COLUMN b",
	"SAVEPOINT i; ALTER TABLE t ADD COLUMN z int; RELEASE i; ALTER TABLE t RENAME TO t9",
	"ALTER TABLE t DROP CONSTRAINT t_pkey",
	"ALTER TABLE t DROP CONSTRAINT ck; ALTER TABLE t ADD CONSTRAINT ck CHECK (c > 5); ALTER TABLE t ALTER c TYPE bigint",
	"ALTER TABLE t SET (fillfactor = 50)",
	"ALTER TABLE t CLUSTER ON ix",
	"DROP TABLE u; CREATE TABLE u (z text)",
	"DROP TABLE t CASCADE",
	"CREATE VIEW nv AS SELECT 1 AS x",
	"CREATE OR REPLACE VIEW v AS SELECT a, b FROM t",
	"ALTER VIEW v RENAME TO v9",
	"DROP VIEW v",
	"ALTER INDEX ix RENAME TO ix9",
	"DROP INDEX ix",
	"CREATE TRIGGER ntr AFTER INSERT ON t FOR EACH ROW EXECUTE FUNCTION tf()",
	"DROP TRIGGER tr ON t",
	"ALTER TABLE t DISABLE TRIGGER tr",
	"ALTER RULE ru ON u RENAME TO ru9",
	"DROP RULE ru ON u",
	"DROP POLICY po ON t",
	"CREATE TYPE nsh",
	"ALTER TYPE en ADD VALUE 'c'; ALTER TYPE en RENAME TO en9; CREATE TYPE en AS (x int)",
	"ALTER TYPE en RENAME VALUE 'a' TO 'z'",
	"DROP TYPE en",
	"ALTER TYPE co ADD ATTRIBUTE z int",
	"ALTER TYPE co DROP ATTRIBUTE x",
	"ALTER TYPE co RENAME ATTRIBUTE y TO y9",
	"DROP TYPE co",
	"DROP TYPE ra; CREATE TYPE ra AS ENUM ('q')",
	"ALTER DOMAIN dm ADD CONSTRAINT dc CHECK (value < 100)",
	"ALTER DOMAIN dm DROP CONSTRAINT dm_check",
	"ALTER DOMAIN dm RENAME TO dm9",
	"DROP DOMAIN dm",
	"ALTER SEQUENCE sq INCREMENT 5",
	"ALTER SEQUENCE sq RENAME TO sq9",
	"DROP SEQUENCE sq; CREATE SEQUENCE sq INCREMENT 3",
	"ALTER COLLATION cl RENAME TO cl9",
	"DROP COLLATION cl",
	"ALTER CONVERSION cv RENAME TO cv9",
	"DROP CONVERSION cv",
	"DROP OPERATOR FAMILY opf USING btree",
	"ALTER OPERATOR === (int, int) SET (hashes)",
	"DROP OPERATOR === (int, int)",
	"ALTER AGGREGATE ag(int) RENAME TO ag9",
	"DROP AGGREGATE ag(int)",
	"ALTER TEXT SEARCH DICTIONARY di RENAME TO di9",
	"ALTER TEXT SEARCH CONFIGURATION cf ADD MAPPING FOR word WITH simple",
	"ALTER TEXT SEARCH CONFIGURATION cf DROP MAPPING FOR asciiword",
	"DROP TEXT SEARCH CONFIGURATION cf",
	"ALTER FOREIGN DATA WRAPPER fw OPTIONS (ADD q '1')",
	"ALTER SERVER sv OPTIONS (ADD q '1')",
	"DROP SERVER sv CASCADE",
	"DROP FOREIGN TABLE ft",
	"CREATE PUBLICATION npu FOR TABLE u",
	"ALTER PUBLICATION pu ADD TABLE u; ALTER PUBLICATION pu SET (publish = 'update'); ALTER PUBLICATION pu RENAME TO pu9",
	"DROP PUBLICATION pu",
	"ALTER STATISTICS st RENAME TO st9",
	"DROP STATISTICS st",
	"COMMENT ON TABLE t IS 'changed'",
	"DO $$ BEGIN CREATE TABLE dd (a int); CREATE FUNCTION ddf() RETURNS int LANGUAGE sql AS 'select 1'; END $$",
}

// TestPort_RolledBackDDLLeavesNoTrace: ROLLBACK and ROLLBACK TO reverse every
// kind of DDL, in the running server and after a restart. Run on goopg and on
// PG 18.3. M0149-0001h1a25.
func TestPort_RolledBackDDLLeavesNoTrace(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", ddlRollbackSetup)
		want := n.SafePSQL("postgres", ddlRollbackState)
		for _, ddl := range ddlRollbackStatements {
			for _, sql := range []string{
				"BEGIN;\n" + ddl + ";\nROLLBACK;",
				"BEGIN;\nSAVEPOINT s;\n" + ddl + ";\nROLLBACK TO s;\nCOMMIT;",
			} {
				n.SafePSQL("postgres", sql)
				if got := n.SafePSQL("postgres", ddlRollbackState); got != want {
					t.Fatalf("after\n%s\nthe catalogs changed:\n%s\nwas:\n%s", sql, got, want)
				}
			}
		}
		n.Restart()
		stored := func(state string) string { return strings.Split(state, "marker")[0] }
		if got := n.SafePSQL("postgres", ddlRollbackState); stored(got) != stored(want) {
			t.Errorf("after a restart the catalogs differ:\n%s\nwas:\n%s", got, want)
		}
		n.Stop("fast")
	}
}

// TestPort_FailedCommitUndoesDDL: a COMMIT that fails is a ROLLBACK.
// M0149-0001h1a25.
func TestPort_FailedCommitUndoesDDL(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", "CREATE TABLE p (id int PRIMARY KEY); CREATE TABLE c (id int REFERENCES p DEFERRABLE INITIALLY DEFERRED)")
		n.PSQL("postgres", "BEGIN;\nCREATE FUNCTION nf() RETURNS int LANGUAGE sql AS 'select 1';\nCREATE TABLE nt (a int);\nINSERT INTO c VALUES (1);\nCOMMIT;")
		if got := n.SafePSQL("postgres", "SELECT to_regprocedure('nf()') IS NULL, to_regclass('nt') IS NULL"); got != "t|t" {
			t.Errorf("%s: got %s, want t|t", n.Name(), got)
		}
		n.Stop("fast")
	}
}

// TestPort_RolledBackSequenceRestart: a rolled-back RESTART leaves the counter
// where it was, also after a restart of the server. M0149-0001h1a25.
func TestPort_RolledBackSequenceRestart(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", `CREATE SEQUENCE s; SELECT nextval('s');
CREATE TABLE t (id serial); INSERT INTO t DEFAULT VALUES;`)
		n.SafePSQL("postgres", "BEGIN;\nALTER SEQUENCE s RESTART WITH 1000;\nSELECT nextval('s');\nTRUNCATE t RESTART IDENTITY;\nROLLBACK;")
		n.SafePSQL("postgres", "BEGIN;\nSAVEPOINT p;\nALTER SEQUENCE s RESTART WITH 1000;\nROLLBACK TO p;\nCOMMIT;")
		n.Restart()
		// goopg skips up to 32 values at a restart (M0150-0036).
		if got := n.SafePSQL("postgres", "SELECT nextval('s') BETWEEN 2 AND 34, nextval('t_id_seq') BETWEEN 2 AND 34"); got != "t|t" {
			t.Errorf("%s: got %s, want t|t", n.Name(), got)
		}
		n.Stop("fast")
	}
}

// TestPort_FailedDDLStatementLeavesNoTrace: an error halfway through a
// statement undoes what it had done. M0149-0001h1a25.
func TestPort_FailedDDLStatementLeavesNoTrace(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", "CREATE TABLE a (x int); CREATE INDEX ON a (x); INSERT INTO a VALUES (1); CREATE TABLE b (x int)")
		n.PSQL("postgres", "DROP TABLE a, b, missing")
		n.PSQL("postgres", "DROP TABLE a, b, missing \\bind \\g") // the extended protocol
		if got := n.SafePSQL("postgres", "SELECT x FROM a"); got != "1" {
			t.Errorf("%s: before a restart: got %s, want 1", n.Name(), got)
		}
		n.Restart()
		if got := n.SafePSQL("postgres", "SELECT x, (SELECT count(*) FROM b), (SELECT count(*) FROM pg_index WHERE indrelid = 'a'::regclass) FROM a"); got != "1|0|1" {
			t.Errorf("%s: got %s, want 1|0|1", n.Name(), got)
		}
		n.Stop("fast")
	}
}

// TestPort_RollbackToUndoesReleasedSavepoints: the changes of a savepoint
// released inside another one go when that one is rolled back
// (AtSubCommit_childXids). M0149-0001h1a25.
func TestPort_RollbackToUndoesReleasedSavepoints(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", "CREATE TABLE t (a int); INSERT INTO t VALUES (10)")
		for _, tc := range []struct{ body, want string }{
			{"SAVEPOINT s; SAVEPOINT i; INSERT INTO t VALUES (1); RELEASE i; ROLLBACK TO s;", "10"},
			{"SAVEPOINT s; SAVEPOINT i; SAVEPOINT j; UPDATE t SET a = 11; RELEASE j; RELEASE i; ROLLBACK TO s;", "10"},
			{"SAVEPOINT s; SAVEPOINT i; DELETE FROM t; RELEASE i; ROLLBACK TO s; INSERT INTO t VALUES (20);", "10,20"},
			{"SAVEPOINT s; SAVEPOINT i; INSERT INTO t VALUES (30); RELEASE i; RELEASE s;", "10,20,30"},
		} {
			n.SafePSQL("postgres", "BEGIN;\n"+strings.ReplaceAll(tc.body, "; ", ";\n")+"\nCOMMIT;")
			if got := n.SafePSQL("postgres", "SELECT string_agg(a::text, ',' ORDER BY a) FROM t"); got != tc.want {
				t.Errorf("%s: %s: got %s, want %s", n.Name(), tc.body, got, tc.want)
			}
		}
		n.Stop("fast")
	}
}
