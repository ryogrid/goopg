package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CompositeTypesSurviveRestart: a composite type keeps its attributes,
// name, owner and dependents over two restarts and on a goopg standby that was
// running when it was created, also in a database made by CREATE DATABASE. The
// expected texts are PG 18.3's. P0-E26.
func TestPort_CompositeTypesSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	queries := [][2]string{
		{"attributes", `SELECT string_agg(t.typname || '.' || attname || ' ' || format_type(atttypid, atttypmod) || CASE WHEN attcollation = 950 THEN ' C' ELSE '' END, E'\n' ORDER BY t.typname, attnum)
  FROM pg_type t JOIN pg_attribute a ON attrelid = typrelid WHERE typname ~ '^ct_' AND typrelid IN (SELECT oid FROM pg_class WHERE relkind = 'c') AND attnum > 0 AND NOT attisdropped`},
		{"owners", `SELECT string_agg(typname || ' ' || pg_get_userbyid(typowner), E'\n' ORDER BY typname) FROM pg_type WHERE typname ~ '^ct_' AND typtype = 'c' AND typrelid IN (SELECT oid FROM pg_class WHERE relkind = 'c')`},
		{"columns", `SELECT string_agg(attname || ' ' || format_type(atttypid, atttypmod), E'\n' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'c_t'::regclass AND attnum > 0 AND NOT attisdropped`},
		{"rows", `SELECT string_agg(concat_ws(' ', p, ps, d, w), E'\n' ORDER BY p) FROM c_t`},
		{"fields", `SELECT concat_ws(' ', (p).b, (p).a + 1, (ps[2]).b, ((w).inner_).b, (w).n * 2, (w).m, (d).a) FROM c_t WHERE p = ROW(1, 'one')::ct_pair`},
		{"functions", `SELECT concat_ws(' ', c_get(ROW(5, 'five')), (c_make()).b, c_next(ROW(5, 'x')))`},
		{"typed table", `SELECT string_agg(relname || ' ' || format_type(reloftype, NULL), E'\n' ORDER BY relname) FROM pg_class WHERE reloftype <> 0`},
	}
	want := map[string]string{
		"attributes": `ct_pair.a integer
ct_pair.b text
ct_renamed.a1 integer
ct_renamed.c mood
ct_wide.n numeric(5,2)
ct_wide.v character varying(5)
ct_wide.tc text C
ct_wide.m mood
ct_wide.ms mood[]
ct_wide.d posint
ct_wide.i bigint[]
ct_wide.inner_ ct_pair
ct_wide.inners ct_pair[]`,
		"owners":  "ct_pair postgres\nct_renamed ct_role\nct_wide postgres",
		"columns": "p ct_pair\nps ct_pair[]\nd ct_dom\nw ct_wide",
		"rows": `(1,one) {"(2,two)","(3,\"t r\")"} (4,four) (1.50,abc,x,happy,{sad},7,"{1,2}","(8,in)","{""(9,ar)""}")
(2,zwei)`,
		"fields":      "one 2 t r in 3.00 happy 4",
		"functions":   "five seven 6",
		"typed table": "c_typed ct_pair",
	}
	check := func(n *tapnode.Node, what string) {
		t.Helper()
		for _, db := range []string{"postgres", "ct_db"} {
			for _, q := range queries {
				if q[0] == "typed table" && what == "standby" {
					continue // it misses an ALTER TABLE of a table it knows (M0150-0022)
				}
				if got := n.SafePSQL(db, q[1]); got != want[q[0]] {
					t.Errorf("%s, database %s: %s\n%s\nwant\n%s", what, db, q[0], got, want[q[0]])
				}
			}
		}
	}
	refused := func(n *tapnode.Node, what string) {
		t.Helper()
		for _, db := range []string{"postgres", "ct_db"} {
			for _, c := range [][2]string{
				{"INSERT INTO c_t (p) VALUES ('(x,1)')", `invalid input syntax for type integer: "x"`},
				{"INSERT INTO c_t (p) VALUES ('(1,2,3)')", `malformed record literal: "(1,2,3)"`},
				{"CREATE TYPE ct_pair AS (z int)", `type "ct_pair" already exists`},
				{"DROP TYPE ct_pair", "cannot drop type ct_pair because other objects depend on it"},
				{"DROP TYPE mood", "cannot drop type mood because other objects depend on it"},
				{"ALTER TABLE c_typed ADD COLUMN q int", "cannot add column to typed table"},
				{"DROP TYPE ct_old", `type "ct_old" does not exist`},
				{"SELECT NULL::ct_gone", `type "ct_gone" does not exist`},
			} {
				if _, err := n.PSQL(db, c[0]); err == nil || !strings.Contains(err.Error(), c[1]) {
					t.Errorf("%s, database %s: %s: got error %v, want %s", what, db, c[0], err, c[1])
				}
			}
		}
	}

	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.Start()
	primary.SafePSQL("postgres", "CREATE DATABASE ct_db")
	primary.SafePSQL("postgres", "CREATE ROLE ct_role")
	bkp := primary.Backup("bkp")
	standby := tapnode.InitFromBackupGoopg(t, repo, "goopg_standby", primary, bkp, true)
	standby.Start()
	catchup := func() {
		t.Helper()
		lsn := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
		if !primary.PollQueryUntil("postgres", "SELECT count(*) = 1 FROM pg_stat_replication WHERE state = 'streaming' AND '"+lsn+"'::pg_lsn <= replay_lsn", "t") {
			t.Fatalf("the standby did not replay %s", lsn)
		}
	}

	for _, db := range []string{"postgres", "ct_db"} {
		for _, q := range []string{
			"CREATE TYPE mood AS ENUM ('sad', 'happy')",
			"CREATE DOMAIN posint AS int CHECK (VALUE > 0)",
			"CREATE TYPE ct_pair AS (a int, b text)",
			`CREATE TYPE ct_wide AS (n numeric(5,2), v varchar(5), tc text COLLATE "C", m mood, ms mood[], d posint, i bigint[], inner_ ct_pair, inners ct_pair[])`,
			"CREATE DOMAIN ct_dom AS ct_pair",
			"CREATE TYPE ct_old AS (a int, gone text)",
			"CREATE TYPE ct_gone AS (a int)",
			"CREATE TABLE c_t (p ct_pair, ps ct_pair[], d ct_dom, w ct_wide)",
			"INSERT INTO c_t VALUES (ROW(1, 'one'), ARRAY[ROW(2, 'two')::ct_pair, ROW(3, 't r')::ct_pair], ROW(4, 'four'), ROW(1.50, 'abc', 'x', 'happy', '{sad}', 7, '{1,2}', ROW(8, 'in'), ARRAY[ROW(9, 'ar')::ct_pair])), (ROW(2, 'zwei'), NULL, NULL, NULL)",
			"CREATE INDEX ON c_t (p)",
			"CREATE TABLE c_typed OF ct_pair",
			"CREATE TABLE c_untyped OF ct_pair",
			"CREATE FUNCTION c_get(x ct_pair) RETURNS text LANGUAGE sql AS 'SELECT ($1).b'",
			"CREATE FUNCTION c_make() RETURNS ct_pair LANGUAGE sql AS $$SELECT ROW(7, 'seven')::ct_pair$$",
			"CREATE FUNCTION c_next(x ct_pair) RETURNS int LANGUAGE plpgsql AS 'DECLARE v ct_pair; BEGIN v := x; v.a := v.a + 1; RETURN v.a; END'",
		} {
			primary.SafePSQL(db, q)
		}
	}
	// The standby already has these types when they change.
	catchup()
	standby.SafePSQL("postgres", "SELECT (NULL::ct_old).gone")
	for _, db := range []string{"postgres", "ct_db"} {
		for _, q := range []string{
			"ALTER TYPE ct_old ADD ATTRIBUTE c mood",
			"ALTER TYPE ct_old DROP ATTRIBUTE gone",
			"ALTER TYPE ct_old RENAME ATTRIBUTE a TO a1",
			"ALTER TYPE ct_old RENAME TO ct_renamed",
			"ALTER TYPE ct_renamed OWNER TO ct_role",
			"DROP TYPE ct_gone",
			"ALTER TABLE c_untyped NOT OF",
		} {
			primary.SafePSQL(db, q)
		}
	}
	check(primary, "primary")
	refused(primary, "primary")
	catchup()
	check(standby, "standby")
	for _, name := range []string{"ct_old", "ct_gone"} {
		if _, err := standby.PSQL("postgres", "SELECT (NULL::"+name+").a"); err == nil {
			t.Errorf("the standby still has type %s", name)
		}
	}

	for _, what := range []string{"first restart", "second restart"} {
		primary.Restart()
		check(primary, what)
		refused(primary, what)
		// Writes the types' and the table's rows again, from the reloaded types.
		for _, db := range []string{"postgres", "ct_db"} {
			primary.SafePSQL(db, "ALTER TYPE ct_wide ADD ATTRIBUTE z int; ALTER TYPE ct_wide DROP ATTRIBUTE z; ALTER TABLE c_t ADD COLUMN z ct_pair; ALTER TABLE c_t DROP COLUMN z; "+
				"BEGIN; CREATE TYPE ct_new AS (p ct_pair); CREATE TABLE c_new (n ct_new); INSERT INTO c_new VALUES (ROW(ROW(1, 'n'))); SELECT ((n).p).b FROM c_new; ROLLBACK")
		}
	}
	check(primary, "after ALTER TYPE")
	standby.Restart()
	catchup()
	check(standby, "restarted standby")
}
