package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_UserTypeColumnsSurviveRestart: a column of an enum, domain or range
// type, or of an array of one, keeps its type over two restarts and on a
// goopg standby that was running when the type was created, also in a database
// made by CREATE DATABASE. The expected texts are PG 18.3's. P0-E25.
func TestPort_UserTypeColumnsSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	const columns = `SELECT string_agg(attname || ' ' || format_type(atttypid, atttypmod), E'\n' ORDER BY attnum)
  FROM pg_attribute WHERE attrelid = 'ut'::regclass AND attnum > 0 AND NOT attisdropped`
	const wantColumns = `mood mood
moods mood[]
pos posint
poss posint[]
code code
amt amount
dmood dmood
pct percent
arr intarr
span span
spans span_multirange`
	// In enum order, with the values read back through their types.
	const rows = `SELECT string_agg(concat_ws(' ', mood, moods, pos + 1, poss, code, amt * 2, dmood, pct, arr[1], span, spans), E'\n' ORDER BY mood) FROM ut`
	const wantRows = `sad {happy,sad} 6 {1,2} abc 2.46 happy 50 1 [1.5,2.5) {[1,2),[4,5)}
happy {mad} 8 {3} xyz 20.00 sad 60 3 (3,4) {}`

	check := func(n *tapnode.Node, what string) {
		t.Helper()
		for _, db := range []string{"postgres", "ut_db"} {
			if got := n.SafePSQL(db, columns); got != wantColumns {
				t.Errorf("%s, database %s: columns\n%s\nwant\n%s", what, db, got, wantColumns)
			}
			if got := n.SafePSQL(db, rows); got != wantRows {
				t.Errorf("%s, database %s: rows\n%s\nwant\n%s", what, db, got, wantRows)
			}
			if got := n.SafePSQL(db, "SELECT pos FROM ut WHERE mood > 'sad'"); got != "7" {
				t.Errorf("%s, database %s: mood > 'sad' gives %q, want 7", what, db, got)
			}
		}
	}
	// What only a primary does.
	refused := func(n *tapnode.Node, what string) {
		t.Helper()
		for _, db := range []string{"postgres", "ut_db"} {
			for _, c := range [][2]string{
				{"INSERT INTO ut (mood, code) VALUES ('zzz', 'a')", `invalid input value for enum mood: "zzz"`},
				{"INSERT INTO ut (moods, code) VALUES ('{zzz}', 'a')", `invalid input value for enum mood: "zzz"`},
				{"INSERT INTO ut (dmood, code) VALUES ('zzz', 'a')", `invalid input value for enum mood: "zzz"`},
				{"UPDATE ut SET mood = 'Sad'", `invalid input value for enum mood: "Sad"`},
				{"SELECT 'Sad'::mood", `invalid input value for enum mood: "Sad"`},
				{"COPY ut (mood, code) FROM STDIN (DELIMITER ',');\nzzz,a\n\\.\n", `invalid input value for enum mood: "zzz"`},
				{"INSERT INTO ut (pos, code) VALUES (-1, 'a')", `value for domain posint violates check constraint "posint_check"`},
				{"INSERT INTO ut (code) VALUES ('abcdefgh')", "value too long for type character varying(5)"},
				{"INSERT INTO ut (code) VALUES (NULL)", "domain code does not allow null values"},
				{"INSERT INTO ut (amt, code) VALUES (12345, 'a')", "numeric field overflow"},
				{"INSERT INTO ut (pct, code) VALUES (200, 'a')", `value for domain percent violates check constraint "percent_check"`},
				{"INSERT INTO ut (span, code) VALUES ('zz', 'a')", `malformed range literal: "zz"`},
				{"DROP TYPE mood", "cannot drop type mood because other objects depend on it"},
				{"DROP DOMAIN posint", "cannot drop type posint because other objects depend on it"},
			} {
				if _, err := n.PSQL(db, c[0]); err == nil || !strings.Contains(err.Error(), c[1]) {
					t.Errorf("%s, database %s: %s: got error %v, want %s", what, db, c[0], err, c[1])
				}
			}
		}
	}

	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.Start()
	primary.SafePSQL("postgres", "CREATE DATABASE ut_db")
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

	for _, db := range []string{"postgres", "ut_db"} {
		for _, q := range []string{
			// Not in alphabetical order, so that a text comparison shows.
			"CREATE TYPE mood AS ENUM ('sad', 'happy', 'mad')",
			"CREATE DOMAIN posint AS int CHECK (VALUE > 0)",
			"CREATE DOMAIN code AS varchar(5) NOT NULL",
			"CREATE DOMAIN amount AS numeric(5,2)",
			"CREATE DOMAIN dmood AS mood",
			"CREATE DOMAIN percent AS posint CHECK (VALUE < 100)",
			"CREATE DOMAIN intarr AS int[]",
			"CREATE TYPE span AS RANGE (subtype = float8)",
			"CREATE TABLE ut (mood mood, moods mood[], pos posint, poss posint[], code code, amt amount, dmood dmood, pct percent, arr intarr, span span, spans span_multirange)",
			"INSERT INTO ut VALUES ('sad', '{happy,sad}', 5, '{1,2}', 'abc', 1.234, 'happy', 50, '{1,2}', '[1.5,2.5)', '{[1,2),[4,5)}'), ('happy', '{mad}', 7, '{3}', 'xyz', 9.999, 'sad', 60, '{3}', '(3,4)', '{}')",
		} {
			primary.SafePSQL(db, q)
		}
	}
	check(primary, "primary")
	refused(primary, "primary")
	catchup()
	check(standby, "standby")

	for _, what := range []string{"first restart", "second restart"} {
		primary.Restart()
		check(primary, what)
		refused(primary, what)
		// Writes the table's pg_attribute rows again, from the reloaded types.
		for _, db := range []string{"postgres", "ut_db"} {
			primary.SafePSQL(db, "ALTER TABLE ut ADD COLUMN extra mood; ALTER TABLE ut DROP COLUMN extra")
		}
	}
	check(primary, "after ALTER TABLE")
	standby.Restart()
	catchup()
	check(standby, "restarted standby")
}
