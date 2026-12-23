package testport

import (
	"strings"
	"testing"
)

// TestPort_TemplateObjectsRestart: what CREATE DATABASE ... TEMPLATE copied is
// there after a restart, in the copy and in the template, whose tables have the
// same OIDs.
func TestPort_TemplateObjectsRestart(t *testing.T) {
	n := startLoopback(t)
	n.SafePSQL("postgres", `CREATE DATABASE tmpl; CREATE ROLE reader;`)
	n.SafePSQL("tmpl", `
		CREATE SCHEMA ext;
		CREATE EXTENSION postgres_fdw SCHEMA ext;
		CREATE FUNCTION h_eq(int, int) RETURNS bool LANGUAGE sql IMMUTABLE AS 'SELECT $1 = $2';
		CREATE OPERATOR ext.=== (LEFTARG = int, RIGHTARG = int, FUNCTION = h_eq, COMMUTATOR = OPERATOR(ext.===));
		CREATE SERVER s1 TYPE 'ty' FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host 'nowhere');
		GRANT USAGE ON FOREIGN SERVER s1 TO reader;
		CREATE USER MAPPING FOR reader SERVER s1 OPTIONS (password 'pa''ss');
		CREATE TABLE loc (id serial, a int DEFAULT 7 PRIMARY KEY, b text COLLATE "C", CHECK (a OPERATOR(ext.===) a), CHECK (a > 0));
		ALTER TABLE loc ALTER a SET STATISTICS 7, ALTER a SET (n_distinct = 5);
		CREATE FOREIGN TABLE ft (x int OPTIONS (column_name 'a'), y text) SERVER s1 OPTIONS (table_name 'loc');
		CREATE VIEW v AS SELECT a OPERATOR(ext.===) 1 AS eq FROM loc;
		GRANT SELECT ON v, loc_id_seq TO reader;
		ALTER DEFAULT PRIVILEGES GRANT INSERT ON TABLES TO reader;
		CREATE TABLE p (a int) PARTITION BY RANGE (a);
		CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (10);
		INSERT INTO p VALUES (1);`)
	n.SafePSQL("postgres", `CREATE DATABASE copy TEMPLATE tmpl;`)

	const state = `
		SELECT extname, nspname FROM pg_extension JOIN pg_namespace n ON n.oid = extnamespace ORDER BY 1;
		SELECT count(*) FROM pg_depend WHERE deptype = 'e';
		SELECT srvname, srvtype, srvacl, srvoptions, fdwname, fdwhandler::regproc FROM pg_foreign_server JOIN pg_foreign_data_wrapper f ON f.oid = srvfdw;
		SELECT srvname, usename, umoptions FROM pg_user_mappings;
		SELECT oprname, oprcode, oprcom::regoperator FROM pg_operator WHERE oid > 16384;
		EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM ft;
		SELECT relname, relacl FROM pg_class WHERE relname IN ('v', 'loc_id_seq') ORDER BY 1;
		SELECT defaclrole::regrole, defaclobjtype, defaclacl FROM pg_default_acl;
		SELECT count(*) FROM p;
		CREATE TABLE l2 (LIKE loc INCLUDING ALL);
		SELECT attname, attcollation, attstattarget, attoptions, atthasdef FROM pg_attribute WHERE attrelid = 'l2'::regclass AND attnum > 0 ORDER BY attnum;
		DROP TABLE l2;`
	want := n.SafePSQL("tmpl", state)
	for _, line := range []string{"postgres_fdw|ext", "s1|ty|{postgres=U/postgres,reader=U/postgres}|{host=nowhere}|postgres_fdw|ext.postgres_fdw_handler",
		"===|h_eq|ext.===(integer,integer)", "SELECT a, y FROM public.loc", "a|0|7|{n_distinct=5}|t", "b|950||", "postgres|r|{postgres=arwdDxtm/postgres,reader=a/postgres}", "s1|reader|{password=pa'ss}"} {
		if !strings.Contains(want, line) {
			t.Errorf("no %q in\n%s", line, want)
		}
	}
	check := func(when string) {
		t.Helper()
		for _, db := range []string{"tmpl", "copy"} {
			if got := n.SafePSQL(db, state); got != want {
				t.Errorf("%s, database %s\n%s\nwant\n%s", when, db, got, want)
			}
		}
	}
	check("before the restart")
	n.Crash()
	n.Start()
	check("after a crash")
	for range 2 {
		n.Restart()
		check("after a restart")
	}

	for _, db := range []string{"tmpl", "copy"} {
		if got := n.SafePSQL(db, `INSERT INTO loc (b) VALUES ('x') RETURNING id, a; SELECT * FROM v;`); got != "1|7\nf" {
			t.Errorf("INSERT in %s: %q", db, got)
		}
		if _, out, _ := n.PSQLExit(db, `INSERT INTO loc (a) VALUES (-1)`); !strings.Contains(out, "violates check constraint") {
			t.Errorf("CHECK in %s: %q", db, out)
		}
	}

	// A type is not copied, so the template is refused; then the same name again.
	n.SafePSQL("tmpl", `CREATE TYPE en AS ENUM ('a'); CREATE FUNCTION fe(en) RETURNS int LANGUAGE sql AS 'SELECT 1';`)
	if _, out, _ := n.PSQLExit("postgres", `CREATE DATABASE c2 TEMPLATE tmpl`); !strings.Contains(out, `copying the type "en" is not supported`) {
		t.Errorf("template with an enum: %q", out)
	}
	n.SafePSQL("tmpl", `DROP FUNCTION fe(en); DROP TYPE en; DROP EXTENSION plpgsql;`)
	if got := n.SafePSQL("tmpl", `CREATE DATABASE c2 TEMPLATE tmpl;`); got != "" {
		t.Error(got)
	}
	n.SafePSQL("postgres", `DROP DATABASE tmpl;`)
	n.Restart()
	if got := n.SafePSQL("c2", `SELECT extname FROM pg_extension; SELECT srvname FROM pg_foreign_server; SELECT 1 OPERATOR(ext.===) 1`); got != "postgres_fdw\ns1\nt" {
		t.Errorf("c2: %q", got)
	}
}
