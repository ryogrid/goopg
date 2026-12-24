package executor

import (
	"strings"
	"testing"
)

// RETURN QUERY EXECUTE runs the text that its expression gives. `EXECUTE
// format(...)` was run as a prepared statement named format, and gave no rows.
func TestPlpgSQLReturnQueryExecute(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	runSQL(t, ctx, "CREATE TABLE c (a int)")
	for _, sql := range []string{
		`CREATE FUNCTION one(q text) RETURNS SETOF int LANGUAGE plpgsql AS $$
DECLARE n int;
BEGIN
  RETURN QUERY EXECUTE q;
  GET DIAGNOSTICS n = ROW_COUNT;
  RETURN NEXT n;
  IF FOUND THEN RETURN NEXT 100; END IF;
  RETURN QUERY EXECUTE 'SELECT $1 + $2' USING 20, 2;
END $$`,
		`CREATE FUNCTION two(name text) RETURNS TABLE (part text, n text) LANGUAGE plpgsql AS $$
BEGIN
  RETURN QUERY EXECUTE format('SELECT %L::text, string_agg(g::text, '' '' ORDER BY g) FROM generate_series(1, 3) g', name);
END $$`,
		`CREATE FUNCTION narrow() RETURNS TABLE (a int, b int) LANGUAGE plpgsql AS $$ BEGIN RETURN QUERY EXECUTE 'SELECT 1'; END $$`,
		`CREATE FUNCTION wide() RETURNS SETOF int LANGUAGE plpgsql AS $$ BEGIN RETURN QUERY SELECT 1, 2; END $$`,
		`CREATE FUNCTION none() RETURNS void LANGUAGE plpgsql AS $$ BEGIN EXECUTE NULL::text; END $$`,
	} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"SELECT * FROM one('SELECT generate_series(1, 3)')", "1 2 3 3 100 22"},
		{"SELECT * FROM one('SELECT 1 WHERE false')", "0 22"},
		{"SELECT * FROM one('INSERT INTO c VALUES (7) RETURNING a')", "7 1 100 22"},
		{"SELECT part || ':' || n FROM two('x''y')", "x'y:1 2 3"},
	} {
		var got []string
		for _, row := range runQuery(t, ctx, tc.sql) {
			got = append(got, row[0].Format())
		}
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%s: %q, want %q", tc.sql, g, tc.want)
		}
	}
	for _, tc := range []struct{ sql, code, message string }{
		{"SELECT * FROM one(NULL)", "22004", "query string argument of EXECUTE is null"},
		{"SELECT * FROM one('')", "42601", "empty query does not return tuples"},
		{"SELECT * FROM one('INSERT INTO c VALUES (1)')", "42601", "INSERT query does not return tuples"},
		{"SELECT * FROM one('CREATE TABLE d (a int)')", "42601", "CREATE TABLE query does not return tuples"},
		{"SELECT * FROM narrow()", "42804", "structure of query does not match function result type"},
		{"SELECT * FROM wide()", "42804", "structure of query does not match function result type"},
		{"SELECT none()", "22004", "query string argument of EXECUTE is null"},
	} {
		_, err := runQueryErr(t, ctx, tc.sql)
		ee, ok := err.(*ExecError)
		if !ok || ee.Code != tc.code || ee.Message != tc.message {
			t.Errorf("%s: %v, want %s: %s", tc.sql, err, tc.code, tc.message)
		}
	}
}
