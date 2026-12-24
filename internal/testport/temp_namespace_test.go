package testport

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// sessionQuery runs sql on conn and returns the rows of its last result as
// "a|b c|d", or the message of the error.
func sessionQuery(conn *sql.Conn, query string, args ...any) string {
	rows, err := conn.QueryContext(context.Background(), query, args...)
	if err != nil {
		return "ERROR: " + strings.TrimPrefix(err.Error(), "pq: ")
	}
	defer rows.Close()
	var out []string
	for {
		out = out[:0]
		cols, _ := rows.Columns()
		for rows.Next() {
			vals, ptrs := make([]sql.NullString, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "ERROR: " + err.Error()
			}
			cells := make([]string, len(cols))
			for i, v := range vals {
				cells[i] = v.String
			}
			out = append(out, strings.Join(cells, "|"))
		}
		if !rows.NextResultSet() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return "ERROR: " + strings.TrimPrefix(err.Error(), "pq: ")
	}
	return strings.Join(out, " ")
}

type sessionStep struct {
	session  string
	sql      string
	want     string // a prefix, if it is an error
	extended bool   // with a parameter, $1 = 0
}

func runSessionSteps(t *testing.T, db *sql.DB, steps []sessionStep) map[string]*sql.Conn {
	t.Helper()
	conns := map[string]*sql.Conn{}
	for i, s := range steps {
		conn := conns[s.session]
		if conn == nil {
			var err error
			if conn, err = db.Conn(context.Background()); err != nil {
				t.Fatal(err)
			}
			conns[s.session] = conn
			t.Cleanup(func() { conn.Close() })
		}
		var args []any
		if s.extended {
			args = []any{0}
		}
		got := sessionQuery(conn, s.sql, args...)
		if got != s.want && !(strings.HasPrefix(s.want, "ERROR") && strings.HasPrefix(got, s.want)) {
			t.Errorf("step %d, session %s: %s\n got  %s\n want %s", i, s.session, s.sql, got, s.want)
		}
	}
	return conns
}

// A temporary relation hides the permanent one of its name in its own session
// and nowhere else. It used to take the permanent one out of the catalog of
// all sessions, and other sessions read and wrote it. The expected values are
// those of PostgreSQL 18.3.
func TestPort_TemporaryNamesPerSession(t *testing.T) {
	c := newRewriteCluster(t, "temp-namespace")
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conns := runSessionSteps(t, db, []sessionStep{
		{session: "A", sql: `CREATE TABLE t (a int PRIMARY KEY, b text); INSERT INTO t VALUES (1, 'perm'); CREATE VIEW v AS SELECT b FROM t; CREATE TABLE ch (a int REFERENCES t); CREATE SEQUENCE sq; CREATE TABLE cls (r regclass); INSERT INTO cls VALUES ('t')`},
		{session: "A", sql: `SELECT (count(*) + $1::int)::text FROM t`, extended: true, want: "1"},
		{session: "B", sql: `SELECT (count(*) + $1::int)::text FROM t`, extended: true, want: "1"},
		{session: "A", sql: `CREATE TEMP TABLE t (a int PRIMARY KEY, c int); INSERT INTO t VALUES (100, 1), (101, 2), (102, 3)`},
		// Reading and writing, also with plans made before.
		{session: "A", sql: `SELECT (count(*) + $1::int)::text FROM t`, extended: true, want: "3"},
		{session: "B", sql: `SELECT (count(*) + $1::int)::text FROM t`, extended: true, want: "1"},
		{session: "A", sql: `SELECT * FROM public.t`, want: "1|perm"},
		{session: "A", sql: `SELECT max(a) FROM pg_temp.t`, want: "102"},
		{session: "A", sql: `SELECT * FROM v`, want: "perm"},
		{session: "A", sql: `CREATE TABLE upd (a int); CREATE VIEW vupd AS SELECT a FROM upd WHERE a > 0; CREATE TEMP TABLE upd (a int); INSERT INTO vupd VALUES (1), (2); UPDATE vupd SET a = 3 WHERE a = 2; DELETE FROM vupd WHERE a = 1; SELECT (SELECT count(*) FROM upd), (SELECT sum(a) FROM public.upd)`, want: "0|3"},
		{session: "B", sql: `INSERT INTO t VALUES (2, 'B'); SELECT count(*) FROM t`, want: "2"},
		{session: "B", sql: `CREATE TEMP TABLE t (z int); INSERT INTO t VALUES (5); SELECT * FROM t`, want: "5"},
		{session: "A", sql: `SELECT min(a) FROM t`, want: "100"},
		{session: "A", sql: `SELECT * FROM cls`, want: "public.t"},
		{session: "A", sql: `SELECT 't'::regclass, 'public.t'::regclass`, want: "t|public.t"},
		// Constraints belong to the permanent table.
		{session: "A", sql: `INSERT INTO ch VALUES (1)`},
		{session: "A", sql: `INSERT INTO ch VALUES (100)`, want: "ERROR: insert or update on table"},
		{session: "A", sql: `CREATE TABLE no (a int REFERENCES t)`, want: "ERROR: constraints on permanent tables may reference only permanent tables"},
		{session: "A", sql: `CREATE TEMP TABLE no (a int REFERENCES public.t)`, want: "ERROR: constraints on temporary tables may reference only temporary tables"},
		// Indexes and sequences.
		{session: "A", sql: `CREATE INDEX ti ON t (c); CREATE INDEX ti ON public.t (b); SELECT indexname, schemaname = 'public' FROM pg_indexes WHERE indexname IN ('ti', 't_pkey') ORDER BY 1, 2`,
			want: "t_pkey|false t_pkey|true ti|false ti|true"},
		{session: "A", sql: `CREATE TEMP SEQUENCE sq; SELECT nextval('sq'), nextval('sq'), nextval('public.sq')`, want: "1|2|1"},
		{session: "B", sql: `SELECT nextval('sq')`, want: "2"},
		{session: "A", sql: `CREATE TEMP TABLE w (id serial, x int); INSERT INTO w (x) VALUES (1), (2); SELECT max(id), pg_get_serial_sequence('w', 'id') FROM w`, want: "2|pg_temp.w_id_seq"},
		{session: "B", sql: `SELECT * FROM w`, want: `ERROR: relation "w" does not exist`},
		// The search path can name pg_temp.
		{session: "A", sql: `SET search_path = public, pg_temp; SELECT min(a) FROM t`, want: "1"},
		{session: "A", sql: `RESET search_path; SELECT min(a) FROM t`, want: "100"},
		// DDL and rollback.
		{session: "A", sql: `BEGIN; DROP TABLE t; CREATE TEMP TABLE t (n int); INSERT INTO t VALUES (3); SELECT * FROM t`, want: "3"},
		{session: "A", sql: `ROLLBACK; SELECT count(*) FROM t`, want: "3"},
		{session: "A", sql: `ALTER TABLE t RENAME TO t9; SELECT count(*) FROM t`, want: "2"},
		{session: "A", sql: `ALTER TABLE t9 RENAME TO t; SELECT count(*) FROM t`, want: "3"},
		{session: "A", sql: `ALTER TABLE t SET SCHEMA public`, want: "ERROR: cannot move objects into or out of temporary schemas"},
		{session: "A", sql: `CREATE TEMP TABLE public.no (a int)`, want: "ERROR: cannot create temporary relation in non-temporary schema"},
		{session: "A", sql: `CREATE FUNCTION f(x int) RETURNS int LANGUAGE plpgsql AS $$ BEGIN DROP TABLE IF EXISTS ft; CREATE TEMP TABLE ft AS SELECT x AS y; RETURN (SELECT y FROM ft); END $$; SELECT f(1), f(2)`, want: "1|2"},
		{session: "B", sql: `SELECT f(3), f(4)`, want: "3|4"},
		{session: "A", sql: `SELECT * FROM ft`, want: "2"},
		{session: "A", sql: `DROP TABLE t; SELECT count(*) FROM t`, want: "2"},
		{session: "A", sql: `CREATE TEMP TABLE t (d int); SELECT count(*) FROM t`, want: "0"},
		// CONCURRENTLY is ignored: the index keeps its OID.
		{session: "A", sql: `CREATE TEMP TABLE rt (a int, b text); INSERT INTO rt VALUES (1, 'x'); CREATE INDEX rti ON rt (b); CREATE TABLE rto AS SELECT oid, relfilenode FROM pg_class WHERE relname = 'rti'`},
		{session: "A", sql: `REINDEX INDEX CONCURRENTLY rti`},
		{session: "A", sql: `REINDEX TABLE CONCURRENTLY rt`},
		{session: "A", sql: `SELECT o.relfilenode <> c.relfilenode FROM rto o JOIN pg_class c USING (oid)`, want: "true"},
		// Messages do not name a schema that is on the search path.
		{session: "A", sql: `CREATE TABLE dp (a int); CREATE VIEW dv AS SELECT a FROM dp`},
		{session: "A", sql: `DROP TABLE dp`, want: "ERROR: cannot drop table dp because other objects depend on it"},
		{session: "A", sql: `CREATE TEMP TABLE ds (a serial)`},
		{session: "A", sql: `DROP SEQUENCE ds_a_seq`, want: "ERROR: cannot drop sequence ds_a_seq because other objects depend on it"},
		{session: "A", sql: `DISCARD TEMP; SELECT count(*) FROM t`, want: "2"},
		{session: "B", sql: `SELECT * FROM t`, want: "5"},
		{session: "A", sql: `CREATE TEMP TABLE t (d int)`},
	})
	// The end of a session takes its own relations along, not those of others.
	if err := conns["A"].Raw(func(any) error { return fmt.Errorf("close") }); err == nil {
		t.Fatal("no error")
	}
	conns["A"].Close()
	db.SetMaxIdleConns(0)
	runSessionSteps(t, db, []sessionStep{{session: "C", sql: `SELECT count(*) FROM t`, want: "2"}})
	if got := sessionQuery(conns["B"], `SELECT * FROM t`); got != "5" {
		t.Errorf("B reads %q from its temporary table, want 5", got)
	}
}

// Temporary relations of a killed server are gone after its restart, the
// permanent ones of the same names are not.
func TestPort_TemporaryNamesAfterCrash(t *testing.T) {
	for _, checkpoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("checkpoint=%v", checkpoint), func(t *testing.T) {
			c := newRewriteCluster(t, "temp-crash")
			db, err := sql.Open("postgres", c.DSN())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			steps := []sessionStep{
				{session: "A", sql: `CREATE TABLE t (a serial PRIMARY KEY, b int); INSERT INTO t (b) VALUES (1); CREATE SEQUENCE sq`},
				{session: "A", sql: `CREATE TEMP TABLE t (a serial PRIMARY KEY, x int); INSERT INTO t (x) VALUES (8), (9); CREATE TEMP SEQUENCE sq; CREATE TEMP TABLE only_temp (a int); CREATE TEMP VIEW tv AS SELECT * FROM t`},
			}
			if checkpoint {
				steps = append(steps, sessionStep{session: "A", sql: `CHECKPOINT`})
			}
			runSessionSteps(t, db, steps)
			restartAfter(t, c, true)
			db2, err := sql.Open("postgres", c.DSN())
			if err != nil {
				t.Fatal(err)
			}
			defer db2.Close()
			runSessionSteps(t, db2, []sessionStep{
				{session: "A", sql: `SELECT * FROM t`, want: "1|1"},
				{session: "A", sql: `INSERT INTO t (b) VALUES (2); SELECT count(DISTINCT a) FROM t`, want: "2"},
				{session: "A", sql: `SELECT * FROM only_temp`, want: `ERROR: relation "only_temp" does not exist`},
				{session: "A", sql: `SELECT relname FROM pg_class WHERE relname IN ('t', 't_pkey', 't_a_seq', 'sq', 'tv', 'only_temp') ORDER BY 1`, want: "sq t t_a_seq t_pkey"},
				{session: "A", sql: `CREATE TEMP TABLE t (q int); SELECT count(*) FROM t`, want: "0"},
			})
		})
	}
}

// A command on an index finds a temporary index first, also when the search path
// names other schemas.
func TestPort_TemporaryIndexCommands(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	n := startLoopback(t)
	if got := n.SafePSQL("postgres", `CREATE TABLE perm (a int); CREATE INDEX i ON perm (a); CREATE SCHEMA s; SET search_path = s, public;
		CREATE TEMP TABLE foo (a int PRIMARY KEY, b int UNIQUE); CREATE INDEX i ON foo (a);
		DROP INDEX i; CREATE INDEX i ON foo (a DESC); REINDEX INDEX i; ALTER INDEX i RENAME TO j; ALTER INDEX j SET (fillfactor = 50); COMMENT ON INDEX j IS 'x'; DROP INDEX j;
		SELECT count(*) FROM pg_class WHERE relname IN ('i', 'j'); DROP INDEX i; SELECT count(*) FROM pg_class WHERE relname IN ('i', 'j')`); got != "1\n0" {
		t.Errorf("%s", got)
	}
}

// TestPort_TemporaryTypeCommands changes types of the temporary schema: they
// have no catalog rows, so DISCARD TEMP must leave nothing.
func TestPort_TemporaryTypeCommands(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	n := startLoopback(t)
	if got := n.SafePSQL("postgres", `CREATE TYPE pg_temp.shell; CREATE TYPE pg_temp.c AS (a int);
		CREATE TYPE pg_temp.e AS ENUM ('a'); CREATE DOMAIN pg_temp.d AS int NOT NULL;
		ALTER TYPE pg_temp.c RENAME TO c2; ALTER TYPE pg_temp.e RENAME TO e2; ALTER DOMAIN pg_temp.d RENAME TO d2;
		ALTER TYPE pg_temp.e2 ADD VALUE 'b'; ALTER TYPE pg_temp.e2 RENAME VALUE 'a' TO 'x';
		SELECT 'x'::pg_temp.e2, 'b'::pg_temp.e2; DISCARD TEMP;
		SELECT count(*) FROM pg_type WHERE typname IN ('shell', 'c2', 'e2', 'd2'); SELECT count(*) FROM pg_enum`); got != "x|b\n0\n0" {
		t.Errorf("%s", got)
	}
}
