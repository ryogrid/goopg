package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SchemaNamesAreExact: "Sc" and sc are two schemas, in every kind of
// object, on the search_path and after a restart.
func TestPort_SchemaNamesAreExact(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "schemas")
	n.Start()
	n.SafePSQL("postgres", `CREATE SCHEMA "S 1"; CREATE TABLE "S 1"."T 1" (a int PRIMARY KEY); INSERT INTO "S 1"."T 1" VALUES (1);
CREATE SCHEMA "Sc"; CREATE SCHEMA sc; CREATE SCHEMA "a, b";
CREATE TABLE "Sc".t (a int); CREATE TABLE sc.t (a int); INSERT INTO "Sc".t VALUES (1); INSERT INTO sc.t VALUES (2); CREATE INDEX i ON "Sc".t (a); CREATE INDEX i ON sc.t (a);
CREATE FUNCTION "Sc".f() RETURNS int LANGUAGE sql AS 'SELECT 1'; CREATE FUNCTION sc.f() RETURNS int LANGUAGE sql AS 'SELECT 2';
CREATE SEQUENCE "Sc".s START 5; CREATE SEQUENCE sc.s START 9;
CREATE VIEW "Sc".v AS SELECT a + 10 AS a FROM "Sc".t; CREATE VIEW sc.v AS SELECT a + 20 AS a FROM sc.t;
CREATE STATISTICS "Sc".st ON a, (a + 1) FROM "Sc".t; CREATE STATISTICS sc.st ON a, (a + 1) FROM sc.t;
CREATE PUBLICATION p FOR TABLES IN SCHEMA "Sc"; GRANT USAGE ON SCHEMA "Sc" TO PUBLIC;
SET search_path = "Sc"; CREATE TABLE t2 (a int); SET search_path = "a, b"; CREATE TABLE t3 (a int)`)
	const all = `TABLE "S 1"."T 1"; SELECT "Sc".t.a, sc.t.a, "Sc".f(), sc.f() FROM "Sc".t, sc.t; SELECT * FROM "Sc".v, sc.v; SELECT nextval('"Sc".s') >= 5, nextval('sc.s') >= 9;
SELECT tablename FROM pg_publication_tables ORDER BY 1; SELECT nspname, nspacl::text LIKE '%,=U/%' FROM pg_namespace WHERE lower(nspname) = 'sc' ORDER BY nspname;
SELECT c.oid::regclass FROM pg_class c WHERE relname IN ('t2', 't3') ORDER BY relname; SELECT stxnamespace::regnamespace FROM pg_statistic_ext ORDER BY 1;
SELECT set_config('search_path', '"Sc", sc, Sc, "a, b"', false); SELECT current_schemas(false); TABLE t; SET search_path = 'SC'; SELECT current_schema() IS NULL`
	const want = "1\n1|2|1|2\n11|22\nt|t\nt\nt2\nSc|t\nsc|f\n\"Sc\".t2\n\"a, b\".t3\n\"Sc\"\nsc\n\"Sc\", sc, Sc, \"a, b\"\n{Sc,sc,\"a, b\"}\n1\nt"
	check := func(when string) {
		t.Helper()
		if got := n.SafePSQL("postgres", all); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, want)
		}
	}
	check("before a restart")
	n.Restart()
	check("after a restart")
	n.Stop(tapnode.StopImmediate)
	n.Start()
	check("after a crash")

	n.SafePSQL("postgres", `BEGIN; ALTER SCHEMA sc RENAME TO sd; DROP FUNCTION sd.f(); ROLLBACK`)
	if got := n.SafePSQL("postgres", `SELECT sc.f(); SELECT a FROM sc.t`); got != "2\n2" {
		t.Errorf("after a rolled back rename: %s", got)
	}
	n.SafePSQL("postgres", `DROP SCHEMA "Sc" CASCADE; ALTER SCHEMA sc RENAME TO "SC"`)
	for _, when := range []string{"after the rename", "after the rename and a restart"} {
		if got := n.SafePSQL("postgres", `SELECT a, "SC".f() FROM "SC".t; SELECT nextval('"SC".s') >= 9; SELECT count(*) FROM pg_namespace WHERE nspname IN ('Sc', 'sc')`); got != "2|2\nt\n0" {
			t.Errorf("%s: %s", when, got)
		}
		n.Restart()
	}
}

