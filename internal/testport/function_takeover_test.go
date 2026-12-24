package testport

import (
	"strings"
	"testing"
)

// A statement about a function without a schema means the first on the search
// path. It was looked up twice, in random order and in all schemas: once to check
// the owner and once to change it, so a role could change functions of others.
func TestPort_FunctionOfAnotherSchemaIsNotChanged(t *testing.T) {
	db := openSessions(t, newRewriteCluster(t, "function-takeover"))
	steps := []sessionStep{
		{session: "S", sql: `CREATE ROLE victim; CREATE ROLE att; CREATE SCHEMA v AUTHORIZATION victim; CREATE SCHEMA a AUTHORIZATION att;
			GRANT USAGE ON SCHEMA v TO att; SET ROLE victim; CREATE FUNCTION v.f(int) RETURNS int LANGUAGE sql AS 'SELECT 1'; RESET ROLE`},
		{session: "A", sql: `SET SESSION AUTHORIZATION att; SET search_path = a`},
		{session: "A", sql: `ALTER FUNCTION f(int) OWNER TO att`, want: "ERROR: function f(integer) does not exist"},
		{session: "A", sql: `ALTER FUNCTION v.f(int) OWNER TO att`, want: "ERROR: must be owner of function f"},
	}
	for range 40 {
		steps = append(steps,
			sessionStep{session: "A", sql: `CREATE FUNCTION f(int) RETURNS int LANGUAGE sql AS 'SELECT 2'`},
			sessionStep{session: "A", sql: `ALTER FUNCTION f(int) OWNER TO att; ALTER FUNCTION f(int) SECURITY DEFINER; ALTER ROUTINE f(int) SET work_mem = '1MB'`},
			sessionStep{session: "A", sql: `REVOKE ALL ON FUNCTION f(int) FROM PUBLIC; COMMENT ON FUNCTION f(int) IS 'att'`},
			sessionStep{session: "A", sql: `ALTER FUNCTION f(int) RENAME TO g; ALTER FUNCTION g(int) RENAME TO f; DROP FUNCTION f(int)`})
	}
	steps = append(steps, sessionStep{session: "S",
		sql:  `SELECT pronamespace::regnamespace, proowner::regrole, prosecdef, proconfig IS NULL, proacl IS NULL, obj_description(oid, 'pg_proc') IS NULL, v.f(0) FROM pg_proc WHERE proname IN ('f', 'g') AND oid >= 16384`,
		want: "v|victim|false|true|true|true|1"})
	runSessionSteps(t, db, steps)
}

// A function and a procedure can have the same name. The owner check found the name
// ambiguous then and left the statement alone, which changed one of the two.
func TestPort_FunctionAndProcedureOfOneNameKeepTheirOwner(t *testing.T) {
	db := openSessions(t, newRewriteCluster(t, "function-procedure-owner"))
	steps := []sessionStep{
		{session: "S", sql: `CREATE ROLE victim; CREATE ROLE att; CREATE SCHEMA v AUTHORIZATION victim; CREATE SCHEMA a AUTHORIZATION att;
			GRANT USAGE ON SCHEMA v TO att; SET ROLE victim; CREATE FUNCTION v.f(int) RETURNS int LANGUAGE sql AS 'SELECT 1';
			CREATE PROCEDURE v.f(text) LANGUAGE sql AS 'SELECT 1';
			CREATE AGGREGATE v.ag(int) (SFUNC = int4pl, STYPE = int, INITCOND = '0'); RESET ROLE`},
		{session: "A", sql: `SET SESSION AUTHORIZATION att; SET search_path = a`},
		{session: "A", sql: `ALTER ROUTINE v.f SECURITY DEFINER`, want: "ERROR: routine name \"v.f\" is not unique"},
		{session: "A", sql: `ALTER FUNCTION v.f SECURITY DEFINER`, want: "ERROR: must be owner of function v.f"},
		{session: "A", sql: `ALTER PROCEDURE v.f SECURITY DEFINER`, want: "ERROR: must be owner of procedure v.f"},
		{session: "A", sql: `ALTER FUNCTION v.f OWNER TO att`, want: "ERROR: must be owner of function f"},
		{session: "A", sql: `COMMENT ON FUNCTION v.f IS 'att'`, want: "ERROR: must be owner of function v.f"},
		{session: "A", sql: `DROP FUNCTION v.f`, want: "ERROR: must be owner of function v.f"},
		{session: "A", sql: `DROP PROCEDURE v.f`, want: "ERROR: must be owner of procedure v.f"},
		{session: "A", sql: `CREATE OR REPLACE AGGREGATE a.ag(int) (SFUNC = int4pl, STYPE = int, INITCOND = '7')`, want: "ERROR: must be owner of function ag"},
		{session: "A", sql: `ALTER AGGREGATE ag(int) OWNER TO att`, want: "ERROR: aggregate ag does not exist"},
		{session: "S", sql: `GRANT CREATE ON SCHEMA v TO att`},
		{session: "A", sql: `CREATE OR REPLACE FUNCTION v.f(int) RETURNS int LANGUAGE sql AS 'SELECT 2'`, want: "ERROR: must be owner of function f"},
		{session: "A", sql: `CREATE OR REPLACE PROCEDURE v.f(text) LANGUAGE sql AS 'SELECT 2'`, want: "ERROR: must be owner of function f"},
		{session: "S", sql: `SELECT string_agg(prokind::text || prosecdef || proowner::regrole, ' ' ORDER BY prokind), v.f(0) FROM pg_proc WHERE pronamespace = 'v'::regnamespace`,
			want: "afalsevictim ffalsevictim pfalsevictim|1"},
	}
	runSessionSteps(t, db, steps)
}

// Without a schema these statements mean the first object on the search path. The
// owner check took one of any schema, the statement the one in public.
func TestPort_ObjectsOfPublicAreNotTakenForOthers(t *testing.T) {
	db := openSessions(t, newRewriteCluster(t, "public-object-takeover"))
	create := []string{`CREATE COLLATION co (LOCALE = 'C')`, `CREATE CONVERSION cv FOR 'LATIN1' TO 'UTF8' FROM iso8859_1_to_utf8`,
		`CREATE TEXT SEARCH CONFIGURATION tc (PARSER = pg_catalog."default")`, `CREATE TEXT SEARCH DICTIONARY td (TEMPLATE = pg_catalog.simple)`,
		`CREATE TABLE tt (a int, b int)`, `CREATE STATISTICS st ON a, b FROM tt`}
	steps := []sessionStep{
		{session: "S", sql: `CREATE ROLE victim; CREATE ROLE att; CREATE SCHEMA a AUTHORIZATION att; GRANT CREATE ON SCHEMA public TO victim`},
		{session: "A", sql: `SET SESSION AUTHORIZATION att; SET search_path = a`},
		{session: "V", sql: `SET SESSION AUTHORIZATION victim; SET search_path = public`},
	}
	for _, s := range []string{"A", "V"} {
		schema := map[string]string{"A": "a.", "V": "public."}[s]
		for _, sql := range create {
			sql = strings.NewReplacer(" co ", " "+schema+"co ", " cv ", " "+schema+"cv ", " tc ", " "+schema+"tc ", " td ", " "+schema+"td ",
				" st ", " "+schema+"st ").Replace(sql)
			steps = append(steps, sessionStep{session: s, sql: sql})
		}
	}
	steps = append(steps, sessionStep{session: "A", sql: `SET search_path = public`})
	for _, o := range [][2]string{{"collation", "co"}, {"conversion", "cv"}, {"text search configuration", "tc"}, {"text search dictionary", "td"},
		{"statistics", "st"}} {
		kind := o[0]
		if kind == "statistics" {
			kind = "statistics object"
		}
		denied := "ERROR: must be owner of " + kind + " " + o[1]
		steps = append(steps,
			sessionStep{session: "A", sql: "ALTER " + o[0] + " " + o[1] + " RENAME TO x", want: denied},
			sessionStep{session: "A", sql: "ALTER " + o[0] + " " + o[1] + " SET SCHEMA a", want: denied},
			sessionStep{session: "A", sql: "DROP " + o[0] + " " + o[1], want: denied})
		if !strings.HasPrefix(o[0], "text") {
			steps = append(steps,
				sessionStep{session: "A", sql: "ALTER " + o[0] + " " + o[1] + " OWNER TO att", want: denied})
		}
		if kind == "collation" || o[0] == "statistics" { // COMMENT ignores the others
			steps = append(steps, sessionStep{session: "A", sql: "COMMENT ON " + o[0] + " " + o[1] + " IS 'att'", want: denied})
		}
	}
	// The own ones are found through the path, and those outside of it are not.
	steps = append(steps, sessionStep{session: "A", sql: `SET search_path = a, public`})
	for _, o := range []string{"COLLATION co", "CONVERSION cv", "TEXT SEARCH CONFIGURATION tc", "TEXT SEARCH DICTIONARY td", "STATISTICS st"} {
		steps = append(steps, sessionStep{session: "A", sql: "ALTER " + o + " RENAME TO x"})
	}
	steps = append(steps,
		sessionStep{session: "S", sql: `SELECT (SELECT string_agg(collnamespace::regnamespace || '.' || collname || ' ' || collowner::regrole, ', ' ORDER BY collname) FROM pg_collation WHERE oid >= 16384),
			(SELECT string_agg(connamespace::regnamespace || '.' || conname || ' ' || conowner::regrole, ', ' ORDER BY conname) FROM pg_conversion WHERE oid >= 16384)`,
			want: "public.co victim, a.x att|public.cv victim, a.x att"},
		sessionStep{session: "S", sql: `SELECT (SELECT string_agg(cfgnamespace::regnamespace || '.' || cfgname, ', ' ORDER BY cfgname) FROM pg_ts_config WHERE oid >= 16384),
			(SELECT string_agg(dictnamespace::regnamespace || '.' || dictname, ', ' ORDER BY dictname) FROM pg_ts_dict WHERE oid >= 16384),
			(SELECT string_agg(stxnamespace::regnamespace || '.' || stxname, ', ' ORDER BY stxname) FROM pg_statistic_ext)`,
			want: "public.tc, a.x|public.td, a.x|public.st, a.x"},
		sessionStep{session: "A", sql: `SET search_path = pg_catalog`},
		sessionStep{session: "A", sql: `ALTER COLLATION x RENAME TO y`, want: "ERROR: collation \"x\" does not exist"},
		sessionStep{session: "A", sql: `DROP COLLATION IF EXISTS x`},
		sessionStep{session: "A", sql: `DROP STATISTICS a.x; DROP COLLATION a.x; DROP CONVERSION a.x`})
	runSessionSteps(t, db, steps)
}
