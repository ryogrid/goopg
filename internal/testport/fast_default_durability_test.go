package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_FastDefaultsSurviveRestart: after ALTER TABLE ... ADD COLUMN ...
// DEFAULT, rows older than the column read the default, also after a clean and
// a crash restart, later ALTER TABLEs, through an index, and in inherited and
// partition tables. The expected texts are PG 18.3's. P0-E32.
func TestPort_FastDefaultsSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "fast_default")
	n.Start()
	n.SafePSQL("postgres", "CREATE DATABASE fd_db")
	dbs := []string{"postgres", "fd_db"}
	for _, db := range dbs {
		for _, q := range []string{
			"CREATE TABLE fd (a int, gone text, k text); INSERT INTO fd VALUES (1, 'g', 'k1'), (2, 'g', 'k2')",
			"ALTER TABLE fd ADD COLUMN i4 int DEFAULT 3",
			"ALTER TABLE fd ADD COLUMN i2 int2 DEFAULT -5",
			"ALTER TABLE fd ADD COLUMN i8 int8 DEFAULT 5000000000",
			"ALTER TABLE fd ADD COLUMN b bool DEFAULT true",
			"ALTER TABLE fd ADD COLUMN n numeric DEFAULT 123456789.123",
			"ALTER TABLE fd ADD COLUMN f4 float4 DEFAULT 1.5",
			"ALTER TABLE fd ADD COLUMN f8 float8 DEFAULT -2.25",
			"ALTER TABLE fd ADD COLUMN t text DEFAULT 'hi there'",
			"ALTER TABLE fd ADD COLUMN e text DEFAULT ''",
			"ALTER TABLE fd ADD COLUMN l varchar(300) DEFAULT '" + longText + "'",
			"ALTER TABLE fd ADD COLUMN c char(5) DEFAULT 'c'",
			"ALTER TABLE fd ADD COLUMN by bytea DEFAULT 'xyz'",
			"ALTER TABLE fd ADD COLUMN nn int NOT NULL DEFAULT 11",
			"ALTER TABLE fd ADD COLUMN nul int",
			"INSERT INTO fd (a, k) VALUES (3, 'k3')",
			"INSERT INTO fd (a, k, i4) VALUES (4, 'k4', NULL)",
			"CREATE INDEX ON fd (i4)",
			// A later DEFAULT is for new rows only.
			"CREATE TABLE fd_sd (a int); INSERT INTO fd_sd VALUES (1); ALTER TABLE fd_sd ADD COLUMN b int DEFAULT 3; ALTER TABLE fd_sd ALTER COLUMN b SET DEFAULT 8; INSERT INTO fd_sd VALUES (2)",
			// The type change rewrites the rows.
			"CREATE TABLE fd_ct (a int); INSERT INTO fd_ct VALUES (1); ALTER TABLE fd_ct ADD COLUMN b int DEFAULT 3; ALTER TABLE fd_ct ALTER COLUMN b TYPE text; INSERT INTO fd_ct VALUES (2, 'x')",
		} {
			n.SafePSQL(db, q)
		}
	}
	// Only here: in another database rows do not reach a partition (M0150-0001)
	// and a parent's scan misses its children (M0150-0028).
	n.SafePSQL("postgres", "CREATE TABLE fd_par (a int); INSERT INTO fd_par VALUES (1); CREATE TABLE fd_chi () INHERITS (fd_par); INSERT INTO fd_chi VALUES (2); ALTER TABLE fd_par ADD COLUMN d int DEFAULT 9")
	n.SafePSQL("postgres", "CREATE TABLE fd_pt (a int) PARTITION BY LIST (a); CREATE TABLE fd_pt1 PARTITION OF fd_pt FOR VALUES IN (1); INSERT INTO fd_pt VALUES (1); ALTER TABLE fd_pt ADD COLUMN d text DEFAULT 'pd'")
	check := func(what, firstK string) {
		t.Helper()
		if got := n.SafePSQL("postgres", "SELECT * FROM fd_pt; SELECT * FROM fd_par ORDER BY a"); got != "1|pd\n1|9\n2|9" {
			t.Errorf("%s: partition and child table give\n%s\nwant\n1|pd\n1|9\n2|9", what, got)
		}
		for _, db := range dbs {
			for _, c := range [][2]string{
				{"SELECT a, k, i4, i2, i8, b, n, f4, f8, t, e, length(l), octet_length(c), by, nn, nul FROM fd WHERE a < 3 ORDER BY a",
					"1|" + firstK + "|3|-5|5000000000|t|123456789.123|1.5|-2.25|hi there||300|5|\\x78797a|11|\n" +
						"2|k2|3|-5|5000000000|t|123456789.123|1.5|-2.25|hi there||300|5|\\x78797a|11|"},
				{"SELECT count(*), sum(i4), count(i4) FROM fd", "4|9|3"},
				{"SELECT string_agg(a::text, ' ' ORDER BY a) FROM fd WHERE i4 = 3", "1 2 3"},
				{"SET enable_seqscan = off; SELECT string_agg(a::text, ' ' ORDER BY a) FROM fd WHERE i4 = 3", "1 2 3"},
				{"SELECT * FROM fd_sd ORDER BY a", "1|3\n2|8"},
				{"SELECT * FROM fd_ct ORDER BY a", "1|3\n2|x"},
			} {
				if got := n.SafePSQL(db, c[0]); got != c[1] {
					t.Errorf("%s, database %s: %s\n%s\nwant\n%s", what, db, c[0], got, c[1])
				}
			}
		}
	}
	check("before a restart", "k1")
	n.Restart()
	check("after a restart", "k1")
	// Each rewrites the table's pg_attribute rows from the reloaded columns, or
	// the old rows themselves.
	for _, db := range dbs {
		for _, q := range []string{
			"UPDATE fd SET k = 'new' WHERE a = 1",
			"ALTER TABLE fd ADD COLUMN extra int DEFAULT 77",
			"ALTER TABLE fd DROP COLUMN gone",
			"ALTER TABLE fd_sd RENAME COLUMN b TO bb",
		} {
			n.SafePSQL(db, q)
		}
	}
	check("after more changes", "new")
	n.Stop(tapnode.StopImmediate)
	n.Start()
	check("after a crash", "new")
	if got := n.SafePSQL("postgres", "SELECT string_agg(extra::text, ' ') FROM fd WHERE a < 3"); got != "77 77" {
		t.Errorf("extra after a crash = %q, want 77 77", got)
	}
}

const longText = "0123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789" +
	"0123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789" +
	"0123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789"

// TestPort_FastDefaultsOfPGPrimary: a goopg standby reads the attmissingval
// values PG 18.3 wrote, of types whose default goopg itself does not store. P0-E32.
func TestPort_FastDefaultsOfPGPrimary(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	primary := tapnode.NewPG(t, repo, "primary")
	primary.Start()
	for _, q := range []string{
		"CREATE TABLE fd (a int); INSERT INTO fd VALUES (1)",
		"ALTER TABLE fd ADD COLUMN i int DEFAULT 3",
		"ALTER TABLE fd ADD COLUMN n numeric(6,2) DEFAULT 1.5",
		"ALTER TABLE fd ADD COLUMN d date DEFAULT '2020-02-03'",
		"ALTER TABLE fd ADD COLUMN ts timestamp DEFAULT '2020-02-03 04:05:06'",
		"ALTER TABLE fd ADD COLUMN u uuid DEFAULT 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'",
		"ALTER TABLE fd ADD COLUMN arr int[] DEFAULT '{1,2}'",
		"ALTER TABLE fd ADD COLUMN j json DEFAULT '{\"k\": 1}'",
		"ALTER TABLE fd ADD COLUMN big text DEFAULT repeat('ab', 5000)",
	} {
		primary.SafePSQL("postgres", q)
	}
	standby := tapnode.InitFromBackupGoopg(t, repo, "goopg_standby", primary, primary.Backup("bkp"), true)
	standby.Start()
	const q = "SELECT a, i, n, d, ts, u, arr, j, length(big) FROM fd"
	want := primary.SafePSQL("postgres", q)
	for _, what := range []string{"standby", "restarted standby"} {
		if got := standby.SafePSQL("postgres", q); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", what, got, want)
		}
		standby.Restart()
	}
}
